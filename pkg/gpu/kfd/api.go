package kfd

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
)

// APIServer serves GPU status and control endpoints.
type APIServer struct {
	state    *FleetState
	renderer *Renderer
	mux      *http.ServeMux
	pods     *PodTracker
	fixed    bool
}

func NewAPIServer(state *FleetState, renderer *Renderer) *APIServer {
	s := &APIServer{state: state, renderer: renderer, mux: http.NewServeMux()}
	if renderer != nil {
		state.publish = renderer.publishGPU
		s.fixed = renderer.profile.DeviceDefault.Partition.Mode == "DPX"
	}
	for _, pattern := range []string{
		"GET /api/gpus/{gpu}/faults", "PUT /api/gpus/{gpu}/faults/{kind}", "DELETE /api/gpus/{gpu}/faults/{kind}",
		"GET /api/gpus/{gpu}/sessions", "POST /api/gpus/{gpu}/sessions", "DELETE /api/gpus/{gpu}/sessions/{name}",
	} {
		s.mux.HandleFunc(pattern, s.control)
	}
	s.mux.HandleFunc("/api/gpus", s.handleGPUs)
	for _, method := range []string{"GET", "PUT", "PATCH"} {
		s.mux.HandleFunc(method+" /api/gpus/{gpu}", s.handleGPU)
	}
	s.mux.HandleFunc("/api/system", s.handleSystem)
	for _, action := range []string{"crash", "recover", "busy", "idle", "overheat", "ecc-error"} {
		s.mux.HandleFunc("POST /api/actions/"+action, s.handleAction)
	}
	s.mux.HandleFunc("/api/profiles", s.handleProfiles)
	s.mux.HandleFunc("POST /api/profiles/switch", s.handleSwitchProfile)
	s.mux.HandleFunc("POST /api/profiles/switch-tray", s.handleSwitchTray)
	s.mux.HandleFunc("/api/trays", s.handleTrays)
	s.mux.HandleFunc("/api/trays/layout", s.handleTrayLayout)
	s.mux.HandleFunc("/api/partitions", s.handlePartitions)
	s.mux.HandleFunc("POST /api/partitions/set", s.handleSetPartition)
	s.mux.HandleFunc("/metrics", s.handleMetrics)
	s.mux.HandleFunc("/healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /{$}", s.handleDashboard)
	return s
}

func (s *APIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *APIServer) Start(addr string) error {
	log.Printf("API server listening on %s", addr)
	return http.ListenAndServe(addr, s)
}

func (s *APIServer) handleGPUs(w http.ResponseWriter, r *http.Request) {
	s.state.mu.RLock()
	gpus, sys := s.state.allLocked()
	trays := s.state.traysLocked()
	s.state.mu.RUnlock()
	writeJSON(w, map[string]any{"gpus": gpus, "system": sys, "trays": trays})
}

func (s *APIServer) handleGPU(w http.ResponseWriter, r *http.Request) {
	idx := parseGPUIndex(r.URL.Path, "/api/gpus/")
	if idx < 0 {
		http.Error(w, "invalid gpu index", http.StatusBadRequest)
		return
	}

	if r.Method == http.MethodPatch || r.Method == http.MethodPut {
		s.patchGPU(w, r, idx)
		return
	}
	gpu, ok := s.state.GetGPU(idx)
	if !ok {
		http.Error(w, "gpu not found", http.StatusNotFound)
		return
	}
	writeJSON(w, gpu)
}

func (s *APIServer) handleSystem(w http.ResponseWriter, r *http.Request) {
	_, sys := s.state.GetAll()
	writeJSON(w, sys)
}

// Legacy buttons toggle just their own effect. Recover clears faults and
// manual load, but a named session is owned by its caller until release.
func (s *APIServer) handleAction(w http.ResponseWriter, r *http.Request) {
	i := parseQueryIndex(r)
	if i < 0 {
		http.Error(w, "?gpu=N required", 400)
		return
	}
	q := r.URL.Query()
	number := func(key string, fallback int) int {
		if !q.Has(key) {
			return fallback
		}
		v, err := strconv.Atoi(q.Get(key))
		if err != nil {
			return -1
		}
		return v
	}
	duration := number("durationSeconds", 0)
	if duration < 0 || duration > maxDuration {
		http.Error(w, "durationSeconds must be 0–604800", 400)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/actions/")
	g, problem := s.state.apply(i, func(f *FleetState, g *GPUState) *controlError {
		life := deadline(f.now(), duration)
		faults := &g.Faults
		switch name {
		case "crash":
			if faults.Crash != nil {
				faults.Crash = nil
			} else {
				faults.Crash = &life
			}
		case "overheat":
			temp := number("temp", 105)
			if temp < 0 || temp > 200 {
				return invalid("invalid temp")
			}
			if faults.Heat != nil {
				faults.Heat = nil
			} else {
				faults.Heat = &Reading{life, temp}
			}
		case "ecc-error":
			n := number("count", 1)
			if n <= 0 || n > 1<<30 {
				return invalid("invalid count")
			}
			if faults.ECC != nil {
				faults.ECC = nil
			} else {
				faults.ECC = &Reading{life, n}
			}
		case "busy", "idle", "recover":
			if duration != 0 {
				return invalid("use a session for timed load")
			}
			if name == "busy" && !g.Busy {
				if len(g.Sessions) > 0 || faults.Crash != nil {
					return conflict("manual load requires a working GPU with no sessions")
				}
				util, mem := number("util", 85), number("mem", 70)
				if util < 0 || util > 100 || mem < 0 || mem > 100 {
					return invalid("util and mem must be 0–100")
				}
				g.Busy = true
				g.MemoryUsedMB = g.MemoryTotalMB * mem / 100
				g.UtilizationPct, g.PowerW, g.ClockGFXMHz = util, g.PowerCapW*util/100, g.maxClock
			} else {
				if name == "recover" {
					f.clearFaults(i)
					g.ECCErrors = 0
				}
				g.UtilizationPct, g.MemoryUsedMB, g.Busy = 0, g.baseMemory, false
				if p := f.Profiles[g.ProfileSlug]; p != nil {
					d := p.DeviceDefault
					g.PowerW = min(int(d.Power.CurrentSocketPowerW), g.PowerCapW)
					g.TemperatureC = int(d.Thermal.EdgeTempC)
					g.ClockGFXMHz, g.ClockMemMHz = int(d.Clocks.CurrentGFXClkMHz), int(d.Clocks.CurrentMemClkMHz)
				}
			}
		}
		return nil
	})
	if problem != nil {
		http.Error(w, problem.message, problem.code)
		return
	}
	writeJSON(w, g)
}

// Only telemetry is writable via the older generic patch route. A patch
// cannot replace identity, fault timers or session reservations.
func (s *APIServer) patchGPU(w http.ResponseWriter, r *http.Request, i int) {
	var patch map[string]*int
	if !decodeBody(w, r, &patch) {
		return
	}
	g, problem := s.state.apply(i, telemetryPatch(patch))
	if problem != nil {
		http.Error(w, problem.message, problem.code)
		return
	}
	writeJSON(w, g)
}

// UpdateGPU retains the existing Go API for numeric telemetry updates.
func (f *FleetState) UpdateGPU(index int, raw json.RawMessage) (GPUState, bool) {
	var patch map[string]*int
	if err := json.Unmarshal(raw, &patch); err != nil {
		return GPUState{}, false
	}
	g, problem := f.apply(index, telemetryPatch(patch))
	return g, problem == nil
}

func telemetryPatch(patch map[string]*int) change {
	return func(_ *FleetState, g *GPUState) *controlError {
		next := *g
		if len(patch) == 0 {
			return invalid("expected telemetry fields")
		}
		for key, value := range patch {
			if value == nil {
				return invalid("null value for " + key)
			}
			v := *value
			if v < 0 || v > 1<<30 {
				return invalid("invalid value for " + key)
			}
			switch key {
			case "temperature_c":
				next.TemperatureC = v
			case "power_w":
				next.PowerW = v
			case "power_cap_w":
				next.PowerCapW = v
			case "utilization_pct":
				next.UtilizationPct = v
			case "memory_used_mb":
				next.MemoryUsedMB = v
			case "clock_gfx_mhz":
				next.ClockGFXMHz = v
			case "clock_mem_mhz":
				next.ClockMemMHz = v
			case "ecc_errors":
				next.ECCErrors = v
			default:
				return invalid("unknown or read-only field " + key)
			}
		}
		_, mem := g.reserved()
		if next.UtilizationPct > 100 || next.MemoryUsedMB > next.MemoryTotalMB-mem || next.TemperatureC > 200 {
			return invalid("telemetry outside GPU limits")
		}
		*g = next
		return nil
	}
}

func (s *APIServer) handleProfiles(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.state.ProfileCatalog)
}

func (s *APIServer) handleSwitchProfile(w http.ResponseWriter, r *http.Request) {
	if s.fixed {
		http.Error(w, "fixed DPX/NPS2 topology: drain claims and restart with a new startup configuration", http.StatusConflict)
		return
	}

	slug := r.URL.Query().Get("profile")
	if slug == "" {
		http.Error(w, "?profile=<slug> required", http.StatusBadRequest)
		return
	}
	s.state.mu.Lock()
	gpus, ok := s.state.switchProfileLocked(slug)
	if !ok {
		s.state.mu.Unlock()
		http.Error(w, "profile not found: "+slug, http.StatusNotFound)
		return
	}
	if s.renderer != nil {
		if p, exists := s.state.Profiles[slug]; exists {
			if err := s.renderer.SwitchProfile(p); err != nil {
				log.Printf("warning: sysfs re-render failed: %v", err)
			} else {
				log.Printf("sysfs re-rendered for profile: %s", slug)
			}
		}
	}
	s.state.mu.Unlock()
	log.Printf("Fleet switched to profile: %s", slug)
	writeJSON(w, gpus)
}

func (s *APIServer) handleSwitchTray(w http.ResponseWriter, r *http.Request) {
	if s.fixed {
		http.Error(w, "fixed DPX/NPS2 topology: drain claims and restart with a new startup configuration", http.StatusConflict)
		return
	}

	idx := parseQueryIndex(r)
	slug := r.URL.Query().Get("profile")
	if idx < 0 || slug == "" {
		http.Error(w, "?gpu=N&profile=<slug> required", http.StatusBadRequest)
		return
	}
	gpus, ok := s.state.SwitchTrayProfile(idx, slug)
	if !ok {
		http.Error(w, "gpu or profile not found", http.StatusNotFound)
		return
	}
	trayIdx := idx / ServerTraySize(len(gpus))
	log.Printf("Server Tray %d (GPUs %d-%d) switched to profile: %s",
		trayIdx, gpus[0].Index, gpus[len(gpus)-1].Index, slug)
	writeJSON(w, gpus)
}

func (s *APIServer) handleTrays(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.state.GetTrayInfo())
}

func (s *APIServer) handleTrayLayout(w http.ResponseWriter, r *http.Request) {
	gpus, _ := s.state.GetAll()
	currentName := ""
	if len(gpus) > 0 {
		currentName = gpus[0].Name
	}
	canSplit := ProfileAllowsSplit(currentName)

	writeJSON(w, map[string]any{
		"tray_size": ServerTraySize(len(gpus)),
		"can_split": canSplit,
		"gpu_count": len(gpus),
		"profile":   currentName,
	})
}

// Compute partition modes — AMD's GPU partitioning (equivalent of MIG).
// Compute partition modes supported by MI300X/MI325X/MI350X/MI355X.
// SPX=1 (full GPU), DPX=2, QPX=4, CPX=8 (one per XCD).
// TPX (3-way) is not supported on MI300X — removed.
var partitionModes = []map[string]any{
	{"mode": "SPX", "partitions": 1, "description": "Single Partition — full GPU"},
	{"mode": "DPX", "partitions": 2, "description": "Dual Partition"},
	{"mode": "QPX", "partitions": 4, "description": "Quad Partition"},
	{"mode": "CPX", "partitions": 8, "description": "Compute Partition — one per XCD"},
}

func (s *APIServer) handlePartitions(w http.ResponseWriter, r *http.Request) {
	gpus, _ := s.state.GetAll()
	current := "SPX"
	if len(gpus) > 0 {
		current = gpus[0].Partition
	}
	writeJSON(w, map[string]any{
		"current":   current,
		"available": partitionModes,
	})
}

func (s *APIServer) handleSetPartition(w http.ResponseWriter, r *http.Request) {
	if s.fixed {
		http.Error(w, "fixed DPX/NPS2 topology: drain claims and restart with a new startup configuration", http.StatusConflict)
		return
	}

	mode := r.URL.Query().Get("mode")
	if mode == "" {
		http.Error(w, "?mode=SPX|DPX|QPX|CPX required", http.StatusBadRequest)
		return
	}

	var partCount int
	for _, p := range partitionModes {
		if p["mode"] == mode {
			partCount = p["partitions"].(int)
		}
	}
	if partCount == 0 {
		http.Error(w, "invalid mode: "+mode, http.StatusBadRequest)
		return
	}

	f := s.state
	f.mu.Lock()
	if len(f.GPUs) > 0 && (f.GPUs[0].Virtual || mode != "SPX") {
		for _, g := range f.GPUs {
			if !g.Virtual && (len(g.Sessions) > 0 || g.snapshot().Status != "healthy" || g.Busy || g.dirty) {
				f.mu.Unlock()
				http.Error(w, "clear physical faults, manual load and sessions before changing dashboard partitions", 409)
				return
			}
		}
		f.setPartitionLocked(mode, partCount)
	}
	n := len(f.GPUs)
	sys := f.Sys
	f.mu.Unlock()
	log.Printf("Compute partition set to %s (%d partitions per GPU)", mode, partCount)

	writeJSON(w, map[string]any{
		"mode":       mode,
		"partitions": partCount,
		"total_gpus": n,
		"system":     sys,
	})
}

func (s *APIServer) handleMetrics(w http.ResponseWriter, r *http.Request) {
	gpus, _ := s.state.GetAll()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	for _, g := range gpus {
		writeControlMetrics(w, g)
		for _, peer := range gpus {
			if g.hasLink(peer) {
				up := 1
				if _, failed := g.Faults.Links[peer.Index]; failed {
					up = 0
				}
				fmt.Fprintf(w, "gpu_xgmi_link_up{gpu_id=\"%d\",peer_gpu=\"%d\"} %d\n", g.Index, peer.Index, up)
			}
		}
		idx := fmt.Sprintf("%d", g.Index)
		bdf := g.PCIBDF
		model := g.Name
		fmt.Fprintf(w, "gpu_temperature{gpu_id=\"%s\",card_model=\"%s\",pci_bdf=\"%s\"} %d\n", idx, model, bdf, g.TemperatureC)
		fmt.Fprintf(w, "gpu_power{gpu_id=\"%s\",card_model=\"%s\",pci_bdf=\"%s\"} %d\n", idx, model, bdf, g.PowerW)
		fmt.Fprintf(w, "gpu_gfx_activity{gpu_id=\"%s\",card_model=\"%s\",pci_bdf=\"%s\"} %d\n", idx, model, bdf, g.UtilizationPct)
		fmt.Fprintf(w, "gpu_used_vram{gpu_id=\"%s\",card_model=\"%s\",pci_bdf=\"%s\"} %d\n", idx, model, bdf, g.MemoryUsedMB*1024*1024)
		fmt.Fprintf(w, "gpu_total_vram{gpu_id=\"%s\",card_model=\"%s\",pci_bdf=\"%s\"} %d\n", idx, model, bdf, g.MemoryTotalMB*1024*1024)
		fmt.Fprintf(w, "gpu_clock{gpu_id=\"%s\",card_model=\"%s\",clock_type=\"gfx\"} %d\n", idx, model, g.ClockGFXMHz)
		fmt.Fprintf(w, "gpu_clock{gpu_id=\"%s\",card_model=\"%s\",clock_type=\"mem\"} %d\n", idx, model, g.ClockMemMHz)
		fmt.Fprintf(w, "gpu_ecc_uncorrectable{gpu_id=\"%s\",card_model=\"%s\"} %d\n", idx, model, g.ECCErrors)
		fmt.Fprintf(w, "gpu_power_cap{gpu_id=\"%s\",card_model=\"%s\"} %d\n", idx, model, g.PowerCapW)
	}
}

func (s *APIServer) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("ok"))
}

func (s *APIServer) handleDashboard(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(dashboardHTML))
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	json.NewEncoder(w).Encode(v)
}

func parseGPUIndex(path, prefix string) int {
	s := strings.TrimPrefix(path, prefix)
	s = strings.TrimSuffix(s, "/")
	idx, err := strconv.Atoi(s)
	if err != nil {
		return -1
	}
	return idx
}

func parseQueryIndex(r *http.Request) int {
	v := r.URL.Query().Get("gpu")
	if v == "" {
		return -1
	}
	idx, err := strconv.Atoi(v)
	if err != nil {
		return -1
	}
	return idx
}
