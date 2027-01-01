package kfd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const maxDuration = 7 * 24 * 60 * 60
const maxPages = 4096

func deadline(now time.Time, seconds int) Lifetime {
	if seconds == 0 {
		return Lifetime{}
	}
	return Lifetime{ExpiresAt: now.UTC().Add(time.Duration(seconds) * time.Second)}
}

func decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			http.Error(w, "request too large", 413)
		} else {
			http.Error(w, err.Error(), 400)
		}
		return false
	}
	if dec.Decode(new(any)) != io.EOF {
		http.Error(w, "expected one JSON object", 400)
		return false
	}
	return true
}

func (s *APIServer) control(w http.ResponseWriter, r *http.Request) {
	i, err := strconv.Atoi(r.PathValue("gpu"))
	if err != nil || i < 0 {
		http.Error(w, "invalid GPU index", 400)
		return
	}
	g, ok := s.state.GetGPU(i)
	if !ok {
		http.Error(w, "GPU not found", 404)
		return
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if strings.HasSuffix(r.URL.Path, "/faults") {
			writeJSON(w, g.Faults)
			return
		}
		if g.Sessions == nil {
			g.Sessions = map[string]Session{}
		}
		writeJSON(w, g.Sessions)
		return
	}
	var update change
	var problem *controlError
	code := http.StatusOK
	switch {
	case r.Method == http.MethodPost:
		code = http.StatusCreated
		update, problem = s.createSession(w, r, g)
	case r.PathValue("name") != "":
		name := r.PathValue("name")
		update = func(_ *FleetState, g *GPUState) *controlError {
			if _, ok := g.Sessions[name]; !ok {
				return missing("session not found")
			}
			delete(g.Sessions, name)
			return nil
		}
	default:
		update, problem = faultRequest(w, r)
	}
	if problem != nil {
		http.Error(w, problem.message, problem.code)
		return
	}
	if update == nil {
		return
	} // decodeBody already wrote the error
	result, problem := s.state.apply(i, func(f *FleetState, current *GPUState) *controlError {
		if current.UUID != g.UUID || current.ProfileSlug != g.ProfileSlug {
			return conflict("GPU changed, refresh and retry")
		}
		return update(f, current)
	})
	if problem != nil {
		http.Error(w, problem.message, problem.code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(result)
}

func faultRequest(w http.ResponseWriter, r *http.Request) (change, *controlError) {
	clear := r.Method == http.MethodDelete
	switch r.PathValue("kind") {
	case "crash", "overheat", "ecc-error":
		var in *struct{ DurationSeconds int }
		if !clear {
			if !decodeBody(w, r, &in) {
				return nil, nil
			}
			if in == nil || in.DurationSeconds < 0 || in.DurationSeconds > maxDuration {
				return nil, invalid("durationSeconds must be 0–604800")
			}
		}
		kind := r.PathValue("kind")
		return func(f *FleetState, g *GPUState) *controlError {
			var life Lifetime
			if !clear {
				life = deadline(f.now(), in.DurationSeconds)
			}
			switch kind {
			case "crash":
				g.Faults.Crash = nil
				if !clear {
					g.Faults.Crash = &life
				}
			case "overheat":
				g.Faults.Heat = nil
				if !clear {
					g.Faults.Heat = &Reading{life, 105}
				}
			case "ecc-error":
				g.Faults.ECC = nil
				if !clear {
					g.Faults.ECC = &Reading{life, 1}
				}
			}
			return nil
		}, nil
	case "throttling":
		var in struct {
			Reason                        string
			LimitPercent, DurationSeconds int
		}
		if !clear {
			if !decodeBody(w, r, &in) {
				return nil, nil
			}
			if (in.Reason != "power" && in.Reason != "thermal") || in.LimitPercent < 1 || in.LimitPercent > 99 || in.DurationSeconds < 0 || in.DurationSeconds > maxDuration {
				return nil, invalid("expected power or thermal, limitPercent 1–99 and durationSeconds 0–604800")
			}
		}
		return func(f *FleetState, g *GPUState) *controlError {
			g.Faults.Throttle = nil
			if !clear {
				g.Faults.Throttle = &Throttle{deadline(f.now(), in.DurationSeconds), in.Reason, in.LimitPercent}
			}
			return nil
		}, nil
	case "memory":
		var in struct{ RetiredPages, PendingPages, DurationSeconds int }
		if !clear {
			if !decodeBody(w, r, &in) {
				return nil, nil
			}
			if in.RetiredPages < 0 || in.PendingPages < 0 || in.RetiredPages > maxPages || in.PendingPages > maxPages-in.RetiredPages || in.RetiredPages+in.PendingPages == 0 || in.DurationSeconds < 0 || in.DurationSeconds > maxDuration {
				return nil, invalid("expected 1–4096 total pages and durationSeconds 0–604800")
			}
		}
		return func(f *FleetState, g *GPUState) *controlError {
			g.Faults.Pages = nil
			if !clear {
				g.Faults.Pages = &Pages{deadline(f.now(), in.DurationSeconds), in.RetiredPages, in.PendingPages}
			}
			return nil
		}, nil
	case "interconnect":
		var in struct {
			PeerGPU         *int
			State           string
			DurationSeconds int
		}
		if clear {
			j, err := strconv.Atoi(r.URL.Query().Get("peerGPU"))
			if err != nil {
				return nil, invalid("peerGPU is required")
			}
			in.PeerGPU = &j
			in.State = "up"
		} else if !decodeBody(w, r, &in) {
			return nil, nil
		}
		if in.PeerGPU == nil || (in.State != "down" && in.State != "up") || in.DurationSeconds < 0 || in.DurationSeconds > maxDuration || (in.State == "up" && in.DurationSeconds != 0) {
			return nil, invalid("expected peerGPU and state down or up, duration allowed only for down (0–604800)")
		}
		return func(f *FleetState, g *GPUState) *controlError {
			j := *in.PeerGPU
			if j < 0 || j >= len(f.GPUs) {
				return missing("peer GPU not found")
			}
			if !g.hasLink(f.GPUs[j]) {
				return invalid("GPUs must be different xGMI peers")
			}
			f.setLink(g.Index, j, in.State == "down", deadline(f.now(), in.DurationSeconds))
			return nil
		}, nil
	default:
		return nil, missing("unknown fault")
	}
}

func (g GPUState) hasLink(peer GPUState) bool {
	return g.PCIBDF != peer.PCIBDF && g.XGMI && peer.XGMI
}

var label = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

func validName(s string) bool { return len(s) <= 63 && label.MatchString(s) }
func validPod(s string) bool {
	if len(s) > 253 {
		return false
	}
	for _, part := range strings.Split(s, ".") {
		if !validName(part) {
			return false
		}
	}
	return true
}

func (s *APIServer) createSession(w http.ResponseWriter, r *http.Request, g GPUState) (change, *controlError) {
	var in struct {
		Name, Namespace, Pod, Container            string
		ComputePercent, MemoryMiB, DurationSeconds int
	}
	if !decodeBody(w, r, &in) {
		return nil, nil
	}
	if !validName(in.Name) {
		return nil, invalid("name must be a lowercase DNS label (1–63 characters)")
	}
	if in.ComputePercent < 0 || in.ComputePercent > 100 || in.MemoryMiB < 0 || (in.MemoryMiB == 0 && in.ComputePercent == 0) || in.DurationSeconds < 0 || in.DurationSeconds > maxDuration {
		return nil, invalid("expected positive compute or memory, computePercent 0–100 and durationSeconds 0–604800")
	}
	session := Session{Name: in.Name, Compute: in.ComputePercent, Memory: in.MemoryMiB, Namespace: in.Namespace, Pod: in.Pod, Container: in.Container}
	if in.Namespace != "" || in.Pod != "" || in.Container != "" {
		if !validName(in.Namespace) || !validPod(in.Pod) || (in.Container != "" && !validName(in.Container)) {
			return nil, invalid("provide a valid namespace and pod, optionally a container")
		}
		if s.pods != nil {
			if g.Virtual {
				return nil, conflict("cannot bind pods to display-only GPUs")
			}
			if in.Namespace != s.pods.namespace {
				return nil, invalid("pod is outside the configured namespace")
			}
			pod, err := s.pods.lookup(r.Context(), in.Pod)
			if err != nil {
				return nil, &controlError{503, "Kubernetes lookup failed"}
			}
			if !pod.matches(s.pods.node, session) {
				return nil, conflict("no active matching pod on this node")
			}
			session.PodUID = pod.Metadata.UID
			session.Verified = true
		}
	}
	return func(f *FleetState, g *GPUState) *controlError {
		if g.Faults.Crash != nil || g.Busy {
			return conflict("recover the GPU or clear manual Busy before starting sessions")
		}
		if _, exists := g.Sessions[in.Name]; exists {
			return conflict("session name already in use on this GPU")
		}
		compute, mem := g.reserved()
		available := g.MemoryTotalMB - max(g.baseMemory, g.MemoryUsedMB) - mem
		if len(g.Sessions) >= 128 || session.Compute > 100-compute || session.Memory > available {
			return conflict(fmt.Sprintf("session capacity exceeded (free %d%% compute, %d MiB, %d slots)", 100-compute, available, 128-len(g.Sessions)))
		}
		if g.Sessions == nil {
			g.Sessions = make(map[string]Session)
		}
		session.Lifetime = deadline(f.now(), in.DurationSeconds)
		g.Sessions[in.Name] = session
		return nil
	}, nil
}

func writeControlMetrics(w io.Writer, g GPUState) {
	limit, retired, pending := 100, 0, 0
	if t := g.Faults.Throttle; t != nil {
		limit = t.LimitPercent
	}
	if p := g.Faults.Pages; p != nil {
		retired, pending = p.Retired, p.Pending
	}
	fmt.Fprintf(w, "gpu_throttle_limit_percent{gpu_id=%q} %d\n", strconv.Itoa(g.Index), limit)
	fmt.Fprintf(w, "gpu_retired_pages{gpu_id=%q} %d\n", strconv.Itoa(g.Index), retired)
	fmt.Fprintf(w, "gpu_pending_pages{gpu_id=%q} %d\n", strconv.Itoa(g.Index), pending)
	fmt.Fprintf(w, "gpu_active_sessions{gpu_id=%q} %d\n", strconv.Itoa(g.Index), len(g.Sessions))
	for _, s := range g.Sessions {
		labels := fmt.Sprintf(`gpu_id="%d",session=%q,namespace=%q,pod=%q,container=%q`, g.Index, s.Name, s.Namespace, s.Pod, s.Container)
		fmt.Fprintf(w, "gpu_session_compute_percent{%s} %d\n", labels, s.Compute)
		fmt.Fprintf(w, "gpu_session_memory_bytes{%s} %d\n", labels, int64(s.Memory)<<20)
	}
}
