package kfd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

// PodTracker is optional. It reads individual Pods in one configured namespace.
// Never infer a device allocation from a Pod name or a resource request.
type PodTracker struct {
	namespace, node string
	lookup          func(context.Context, string) (podInfo, error)
}

type podInfo struct {
	Metadata struct {
		UID               string
		DeletionTimestamp *time.Time
	}
	Spec struct {
		NodeName   string
		Containers []struct{ Name string }
	}
	Status struct{ Phase string }
}

func (p podInfo) matches(node string, s Session) bool {
	if p.Metadata.UID == "" || p.Metadata.DeletionTimestamp != nil || p.Spec.NodeName != node || (s.PodUID != "" && s.PodUID != p.Metadata.UID) {
		return false
	}
	if p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed" {
		return false
	}
	if s.Container == "" {
		return true
	}
	for _, c := range p.Spec.Containers {
		if c.Name == s.Container {
			return true
		}
	}
	return false
}

// EnablePodTracking must be called before serving requests.
func (s *APIServer) EnablePodTracking(namespace, node string) error {
	if !validName(namespace) || node == "" {
		return fmt.Errorf("pod tracking needs a namespace and node name")
	}
	const base = "/var/run/secrets/kubernetes.io/serviceaccount/"
	ca, err := os.ReadFile(base + "ca.crt")
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return fmt.Errorf("invalid Kubernetes service account CA")
	}
	client := &http.Client{
		Timeout:       3 * time.Second,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	s.pods = &PodTracker{namespace: namespace, node: node, lookup: func(ctx context.Context, name string) (podInfo, error) {
		var pod podInfo
		// Re-read the projected token so rotation does not stop cleanup.
		token, err := os.ReadFile(base + "token")
		if err != nil {
			return pod, err
		}
		req, err := http.NewRequestWithContext(ctx, "GET", "https://kubernetes.default.svc/api/v1/namespaces/"+namespace+"/pods/"+name, nil)
		if err != nil {
			return pod, err
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		resp, err := client.Do(req)
		if err != nil {
			return pod, err
		}
		defer resp.Body.Close()
		if resp.StatusCode == 404 {
			return pod, nil
		}
		if resp.StatusCode != 200 {
			return pod, fmt.Errorf("Kubernetes returned %d", resp.StatusCode)
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&pod); err != nil {
			return pod, err
		}
		if pod.Metadata.UID == "" {
			return pod, fmt.Errorf("missing pod UID")
		}
		return pod, nil
	}}
	s.state.Sys.PodNamespace = namespace
	return nil
}

func (s *APIServer) TrackPods(ctx context.Context) {
	if s.pods == nil {
		return
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.reconcilePods(ctx)
		}
	}
}

func (s *APIServer) reconcilePods(ctx context.Context) {
	gpus, _ := s.state.GetAll()
	// Collect distinct identities without holding the state lock across I/O.
	names := map[string]map[string]bool{}
	for _, g := range gpus {
		for _, session := range g.Sessions {
			if session.Verified {
				if names[session.Pod] == nil {
					names[session.Pod] = map[string]bool{}
				}
				names[session.Pod][session.PodUID] = true
			}
		}
	}
	for name, uids := range names {
		if ctx.Err() != nil {
			return
		}
		pod, err := s.pods.lookup(ctx, name)
		if err != nil {
			log.Printf("session reconciliation for %s failed: %v", name, err)
			continue
		}
		f := s.state
		f.mu.Lock()
		for i := range f.GPUs {
			g := &f.GPUs[i]
			for key, session := range g.Sessions {
				if session.Verified && session.Pod == name && uids[session.PodUID] && !pod.matches(s.pods.node, session) {
					delete(g.Sessions, key)
					g.dirty = true
				}
			}
		}
		if err := f.flushLocked(); err != nil {
			log.Printf("pod session cleanup: %v", err)
		}
		f.mu.Unlock()
	}
}
