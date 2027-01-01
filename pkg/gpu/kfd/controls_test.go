package kfd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type controlFixture struct {
	t    *testing.T
	api  *APIServer
	sim  *DynamicSimulator
	now  time.Time
	root string
}

func newControls(t *testing.T, render bool) *controlFixture {
	t.Helper()
	x := &controlFixture{t: t, now: time.Unix(1700000000, 0)}
	p := profilesForTest(t)["mi300x"]
	var r *Renderer
	if render {
		x.root = t.TempDir()
		r = NewRenderer(p, x.root)
		r.SetDeviceBackend(&recordingBackend{})
		if err := r.RenderAll(); err != nil {
			t.Fatal(err)
		}
	}
	f := NewFleetState(p, "mi300x")
	f.now = func() time.Time { return x.now }
	x.api = NewAPIServer(f, r)
	x.sim = NewDynamicSimulator(f)
	return x
}

func (x *controlFixture) call(method, path, body string, expected int) string {
	x.t.Helper()
	rec := httptest.NewRecorder()
	x.api.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	if rec.Code != expected {
		x.t.Fatalf("%s %s got %d want %d: %s", method, path, rec.Code, expected, rec.Body.String())
	}
	return rec.Body.String()
}

func (x *controlFixture) gpu(i int) GPUState {
	x.t.Helper()
	var g GPUState
	if err := json.Unmarshal([]byte(x.call("GET", fmt.Sprintf("/api/gpus/%d", i), "", 200)), &g); err != nil {
		x.t.Fatal(err)
	}
	return g
}

func (x *controlFixture) advance(seconds int) {
	x.now = x.now.Add(time.Duration(seconds) * time.Second)
	x.sim.tick()
}

func (x *controlFixture) file(path string) string {
	x.t.Helper()
	data, err := os.ReadFile(filepath.Join(x.root, path))
	if err != nil {
		x.t.Fatal(err)
	}
	return string(data)
}

const faultsURL = "/api/gpus/0/faults/"
const sessionsURL = "/api/gpus/0/sessions"

func TestIndependentFaultDeadlines(t *testing.T) {
	x := newControls(t, true)
	initial := x.gpu(0)
	x.call("PUT", faultsURL+"throttling", `{"reason":"thermal","limitPercent":60,"durationSeconds":4}`, 200)
	x.call("PUT", faultsURL+"memory", `{"retiredPages":2,"pendingPages":1,"durationSeconds":3}`, 200)
	x.call("POST", "/api/actions/overheat?gpu=0&durationSeconds=2", "", 200)
	x.call("POST", "/api/actions/ecc-error?gpu=0&count=4", "", 200)
	g := x.gpu(0)
	if g.PowerW != initial.PowerW*60/100 || g.ClockGFXMHz != initial.ClockGFXMHz*60/100 || g.TemperatureC != 105 || g.ECCErrors != 4 {
		t.Fatalf("overlap %+v", g)
	}
	const pages = "sys/class/drm/card0/device/ras/gpu_vram_bad_pages"
	if v := x.file(pages); strings.Count(v, " : R\n") != 2 || strings.Count(v, " : P\n") != 1 {
		t.Fatal(v)
	}
	if !strings.HasPrefix(x.file("smi/gpu0"), fmt.Sprintf("105 %d ", g.PowerW)) {
		t.Fatal("SMI disagrees")
	}
	x.call("PUT", faultsURL+"crash", `{"durationSeconds":1}`, 200)
	if g = x.gpu(0); g.Status != "crashed" || g.PowerW != 0 || g.ECCErrors != 4 {
		t.Fatal(g)
	}
	x.advance(1)
	if g = x.gpu(0); g.Status != "overheating" || g.TemperatureC != 105 || g.Faults.Throttle == nil {
		t.Fatal(g)
	}
	if !strings.Contains(x.file("sys/module/amdgpu/drivers/pci:amdgpu/"+initial.PCIBDF+"/vendor"), "0x1002") {
		t.Fatal("binding not restored")
	}
	x.advance(1)
	if g = x.gpu(0); g.Status != "ecc_error" || g.Faults.Pages == nil || g.TemperatureC == 105 {
		t.Fatal(g)
	}
	x.advance(1)
	if x.file(pages) != "" || x.gpu(0).Faults.Throttle == nil {
		t.Fatal("page expiry")
	}
	x.call("PUT", faultsURL+"throttling", `{"reason":"power","limitPercent":40,"durationSeconds":5}`, 200)
	x.advance(1)
	if x.gpu(0).Faults.Throttle == nil {
		t.Fatal("old deadline cleared replacement")
	}
	x.advance(4)
	if g = x.gpu(0); g.Faults.Throttle != nil || g.ECCErrors != 4 {
		t.Fatal(g)
	}
	x.call("DELETE", faultsURL+"ecc-error", "", 200)
	if x.gpu(0).Status != "healthy" {
		t.Fatal("recovery")
	}
}

func TestInterconnectSymmetry(t *testing.T) {
	x := newControls(t, true)
	link := func(node, slot int, up bool) {
		t.Helper()
		data := x.file(fmt.Sprintf("sys/class/kfd/kfd/topology/nodes/%d/io_links/%d/properties", node, slot))
		if strings.Contains(data, "flags 0x0000000000000001") != up {
			t.Fatal(data)
		}
	}
	x.call("PUT", faultsURL+"interconnect", `{"peerGPU":1,"state":"down","durationSeconds":2}`, 200)
	x.call("PUT", faultsURL+"interconnect", `{"peerGPU":2,"state":"down"}`, 200)
	link(1, 0, true)
	link(1, 1, false)
	link(2, 1, false)
	link(1, 2, false)
	link(3, 1, false)
	link(2, 2, true)
	if len(x.gpu(0).Faults.Links) != 2 || len(x.gpu(1).Faults.Links) != 1 {
		t.Fatal("link state")
	}
	if !strings.Contains(x.call("GET", "/metrics", "", 200), `gpu_xgmi_link_up{gpu_id="2",peer_gpu="0"} 0`) {
		t.Fatal("peer metric missing")
	}
	x.advance(2)
	link(1, 1, true)
	link(2, 1, true)
	link(1, 2, false)
	x.call("DELETE", "/api/gpus/2/faults/interconnect?peerGPU=0", "", 200)
	link(1, 2, true)
	link(3, 1, true)
	if len(x.gpu(0).Faults.Links) != 0 {
		t.Fatal("reverse recovery")
	}
	x.call("PUT", faultsURL+"interconnect", `{"peerGPU":1,"state":"down"}`, 200)
	x.call("POST", "/api/actions/recover?gpu=1", "", 200)
	link(1, 1, true)
	link(2, 1, true)
}

func TestSessionAccounting(t *testing.T) {
	x := newControls(t, true)
	base := x.gpu(0).MemoryUsedMB
	const job = `{"name":"first","computePercent":40,"memoryMiB":32768,"durationSeconds":30,"namespace":"ml","pod":"job-0","container":"train"}`
	x.call("POST", sessionsURL, job, 201)
	x.call("POST", sessionsURL, job, 409)
	x.call("POST", sessionsURL, `{"name":"b","computePercent":61}`, 409)
	x.call("POST", sessionsURL, `{"name":"b","memoryMiB":196608}`, 409)
	x.call("POST", sessionsURL, `{"name":"b","computePercent":60,"memoryMiB":256}`, 201)
	x.call("POST", "/api/actions/busy?gpu=0", "", 409)
	x.call("POST", "/api/partitions/set?mode=QPX", "", 409)
	x.advance(5)
	g := x.gpu(0)
	if g.UtilizationPct != 100 || g.MemoryUsedMB != base+32768+256 || len(g.Sessions) != 2 || g.Sessions["first"].Verified {
		t.Fatal(g)
	}
	if v := x.file("sys/class/drm/card0/device/mem_info_vram_used"); v != fmt.Sprintln(g.MemoryUsedMB<<20) {
		t.Fatal(v)
	}
	if !strings.Contains(x.call("GET", "/metrics", "", 200), `gpu_session_memory_bytes{gpu_id="0",session="first",namespace="ml",pod="job-0",container="train"} 34359738368`) {
		t.Fatal("missing session attribution")
	}
	x.call("PUT", faultsURL+"memory", `{"retiredPages":1}`, 200)
	x.call("DELETE", sessionsURL+"/b", "", 200)
	x.call("DELETE", sessionsURL+"/b", "", 404)
	if g = x.gpu(0); g.UtilizationPct != 40 || g.MemoryUsedMB != base+32768 || g.Faults.Pages == nil {
		t.Fatal(g)
	}
	x.call("POST", "/api/actions/recover?gpu=0", "", 200)
	if x.gpu(0).UtilizationPct != 40 {
		t.Fatal("lost active session on recovery")
	}
	x.advance(25)
	if g = x.gpu(0); len(g.Sessions) != 0 || g.MemoryUsedMB != base {
		t.Fatal(g)
	}
}

func TestPodSessionLifecycle(t *testing.T) {
	x := newControls(t, false)
	var pod podInfo
	if err := json.Unmarshal([]byte(`{"metadata":{"uid":"abc"},"spec":{"nodeName":"node1","containers":[{"name":"train"}]},"status":{"phase":"Running"}}`), &pod); err != nil {
		t.Fatal(err)
	}
	var lookupErr error
	x.api.pods = &PodTracker{namespace: "ml", node: "node1", lookup: func(ctx context.Context, name string) (podInfo, error) {
		if name != "job-0" {
			t.Fatal(name)
		}
		return pod, lookupErr
	}}
	const job = `{"name":"train","computePercent":35,"namespace":"ml","pod":"job-0","container":"train"}`
	x.call("POST", sessionsURL, strings.Replace(job, "ml", "other", 1), 400)
	x.call("POST", sessionsURL, strings.ReplaceAll(job, "train", "typo"), 409)
	pod.Spec.NodeName = "node2"
	x.call("POST", sessionsURL, job, 409)
	pod.Spec.NodeName = "node1"
	x.call("POST", sessionsURL, `{"name":"manual","computePercent":25}`, 201)
	for _, event := range []string{"replacement", "completion", "deletion", "missing", "failure"} {
		pod.Metadata.UID = "abc"
		pod.Metadata.DeletionTimestamp = nil
		pod.Status.Phase = "Running"
		x.call("POST", sessionsURL, job, 201)
		if session := x.gpu(0).Sessions["train"]; !session.Verified || session.PodUID != "abc" {
			t.Fatal(session)
		}
		lookupErr = errors.New("timeout")
		x.api.reconcilePods(context.Background())
		if x.gpu(0).UtilizationPct != 60 {
			t.Fatal("transient error evicted session")
		}
		lookupErr = nil
		switch event {
		case "replacement":
			pod.Metadata.UID = "def"
		case "completion":
			pod.Status.Phase = "Succeeded"
		case "deletion":
			pod.Metadata.DeletionTimestamp = &x.now
		case "missing":
			pod.Metadata.UID = ""
		case "failure":
			pod.Status.Phase = "Failed"
		}
		x.api.reconcilePods(context.Background())
		if x.gpu(0).UtilizationPct != 25 {
			t.Fatal(event)
		}
	}
}

func TestInvalidControls(t *testing.T) {
	x := newControls(t, false)
	for _, tc := range []struct {
		method, url, body string
		code              int
	}{
		{"POST", faultsURL + "memory", "", 405},
		{"PUT", faultsURL + "memory", `{"pendingPages":-1}`, 400},
		{"PUT", faultsURL + "memory", `{"retiredPages":4096,"pendingPages":1}`, 400},
		{"PUT", faultsURL + "throttling", `{"reason":"power","limitPercent":101}`, 400},
		{"PUT", faultsURL + "interconnect", `{"state":"down","peerGPU":0}`, 400},
		{"PUT", faultsURL + "interconnect", `{"state":"down","peerGPU":8}`, 404},
		{"PUT", faultsURL + "interconnect", `{"state":"down"}`, 400},
		{"POST", sessionsURL, `{"name":"x","computePercent":3,"pod":"p"}`, 400},
		{"POST", sessionsURL, `{"name":"x","memoryMiB":3,"durationSeconds":604801}`, 400},
		{"POST", sessionsURL, `{"name":"x","computePercent":3,"verified":true}`, 400},
		{"POST", sessionsURL, `{"name":"x","computePercent":3}{}`, 400},
		{"PATCH", "/api/gpus/0", `{"index":2,"temperature_c":32}`, 400},
	} {
		x.call(tc.method, tc.url, tc.body, tc.code)
	}
	if g := x.gpu(0); g.Status != "healthy" || len(g.Sessions) > 0 || g.Index != 0 {
		t.Fatal(g)
	}
}

func TestConcurrentSessionAdmission(t *testing.T) {
	x := newControls(t, false)
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("POST", sessionsURL, strings.NewReader(fmt.Sprintf(`{"name":"job-%d","computePercent":10}`, i)))
			rec := httptest.NewRecorder()
			x.api.ServeHTTP(rec, req)
			if rec.Code != 201 && rec.Code != 409 {
				t.Errorf("status %d", rec.Code)
			}
			x.sim.tick()
		}()
	}
	wg.Wait()
	if g := x.gpu(0); len(g.Sessions) != 10 || g.UtilizationPct != 100 {
		t.Fatal(g)
	}
}

func TestDisplayAndStartupPartitions(t *testing.T) {
	x := newControls(t, true)
	before := x.file("smi/gpu0")
	x.call("POST", "/api/partitions/set?mode=CPX", "", 200)
	x.call("PUT", faultsURL+"interconnect", `{"peerGPU":1,"state":"down"}`, 400)
	x.call("PUT", faultsURL+"interconnect", `{"peerGPU":8,"state":"down"}`, 200)
	x.call("POST", sessionsURL, `{"name":"display","memoryMiB":10}`, 201)
	x.call("PUT", faultsURL+"memory", `{"pendingPages":1}`, 200)
	x.sim.onTick = func(*GPUState) { t.Fatal("virtual entry sent to physical callback") }
	x.advance(1)
	if x.file("smi/gpu0") != before {
		t.Fatal("dashboard action altered physical SMI")
	}
	x.call("POST", "/api/partitions/set?mode=SPX", "", 200)
	if g := x.gpu(0); g.Virtual || len(g.Sessions) > 0 || g.Status != "healthy" {
		t.Fatal(g)
	}

	p, err := PartitionProfile(profilesForTest(t)["mi300x"], "DPX")
	if err != nil {
		t.Fatal(err)
	}
	r := NewRenderer(p, x.root)
	r.SetDeviceBackend(&recordingBackend{})
	if err := r.RenderAll(); err != nil {
		t.Fatal(err)
	}
	x.api = NewAPIServer(NewFleetState(p, "mi300x"), r)
	x.call("POST", sessionsURL, `{"name":"too-big","memoryMiB":100000}`, 409)
	x.call("POST", sessionsURL, `{"name":"slice","computePercent":25}`, 201)
	x.call("PUT", faultsURL+"interconnect", `{"peerGPU":1,"state":"down"}`, 400)
	x.call("PUT", faultsURL+"interconnect", `{"peerGPU":2,"state":"down"}`, 200)
	if !strings.Contains(x.file("sys/class/kfd/kfd/topology/nodes/1/io_links/1/properties"), "flags 0x0000000000000000") {
		t.Fatal("DPX peer link did not change")
	}
	if g := x.gpu(1); g.Virtual || len(g.Sessions) > 0 || g.Status != "healthy" {
		t.Fatal("sibling changed", g)
	}
}

func TestRetryAndTimerReplacement(t *testing.T) {
	x := newControls(t, false)
	attempts := 0
	x.api.state.publish = func(g *GPUState, bindingChanged bool) error {
		attempts++
		if bindingChanged {
			t.Fatal("memory controls must not change device nodes")
		}
		if attempts == 1 {
			return errors.New("temporary write error")
		}
		return nil
	}
	x.call("PUT", faultsURL+"memory", `{"retiredPages":2,"durationSeconds":1}`, 500)
	x.sim.tick()
	if attempts != 2 {
		t.Fatal("publication was not retried")
	}
	x.call("PUT", faultsURL+"memory", `{"pendingPages":1}`, 200)
	x.advance(100)
	if p := x.gpu(0).Faults.Pages; p == nil || p.Pending != 1 || !p.ExpiresAt.IsZero() {
		t.Fatal(p)
	}
	x.call("DELETE", faultsURL+"memory", "", 200)
	x.call("DELETE", faultsURL+"memory", "", 200)
}
