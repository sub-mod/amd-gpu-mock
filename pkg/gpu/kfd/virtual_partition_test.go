package kfd

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// Record device operations without touching the host's /dev.
type partitionProbe struct{ removed []int }

func (*partitionProbe) Reconcile(*Profile) error { return nil }
func (*partitionProbe) RestoreDevice(int) error  { return nil }
func (b *partitionProbe) RemoveDevice(i int) error {
	b.removed = append(b.removed, i)
	return nil
}

// This is an SPX startup profile. Only the dashboard changes mode.
func TestDashboardPartitionCrashPreservesDevice(t *testing.T) {
	p := profilesForTest(t)["mi300x"]
	root := t.TempDir()
	backend := new(partitionProbe)
	renderer := NewRenderer(p, root)
	renderer.SetDeviceBackend(backend)
	if err := renderer.RenderAll(); err != nil {
		t.Fatal(err)
	}
	state := NewFleetState(p, "mi300x")
	api := NewAPIServer(state, renderer)
	post := func(path string) {
		t.Helper()
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d, %s", path, rec.Code, rec.Body.String())
		}
	}
	gpu, ok := state.GetGPU(0)
	if !ok {
		t.Fatal("missing GPU 0")
	}
	binding := filepath.Join(root, "sys/module/amdgpu/drivers/pci:amdgpu", gpu.PCIBDF)
	if _, err := os.Stat(binding); err != nil {
		t.Fatal(err)
	}
	post("/api/partitions/set?mode=DPX")
	if devices, _ := state.GetAll(); len(devices) != 16 {
		t.Fatalf("got %d dashboard devices, want 16", len(devices))
	}
	post("/api/actions/crash?gpu=0")
	if _, err := os.Stat(binding); err != nil {
		t.Errorf("physical mock binding missing after virtual crash of GPU 0 at %s: %v", gpu.PCIBDF, err)
	}
	if len(backend.removed) > 0 {
		t.Errorf("virtual crash removed backend devices %v", backend.removed)
	}
}
