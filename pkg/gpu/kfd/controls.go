package kfd

import (
	"fmt"
	"maps"
	"net/http"
	"time"
)

// Deadlines use the agent clock. Zero means that an explicit clear is required.
type Lifetime struct {
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
}

func (l Lifetime) expired(now time.Time) bool {
	return !l.ExpiresAt.IsZero() && !now.Before(l.ExpiresAt)
}

type Throttle struct {
	Lifetime
	Reason       string `json:"reason"`
	LimitPercent int    `json:"limitPercent"`
}
type Pages struct {
	Lifetime
	Retired int `json:"retiredPages"`
	Pending int `json:"pendingPages"`
}
type Reading struct {
	Lifetime
	Value int `json:"value"`
}

// Each link is keyed by the opposite GPU index on both endpoints.
type Faults struct {
	Crash    *Lifetime        `json:"crash,omitempty"`
	Heat     *Reading         `json:"overheat,omitempty"`
	ECC      *Reading         `json:"ecc,omitempty"`
	Throttle *Throttle        `json:"throttling,omitempty"`
	Pages    *Pages           `json:"memory,omitempty"`
	Links    map[int]Lifetime `json:"interconnect,omitempty"`
}

type Session struct {
	Lifetime
	Name      string `json:"name"`
	Compute   int    `json:"computePercent"`
	Memory    int    `json:"memoryMiB"`
	Namespace string `json:"namespace,omitempty"`
	Pod       string `json:"pod,omitempty"`
	Container string `json:"container,omitempty"`
	PodUID    string `json:"podUID,omitempty"`
	Verified  bool   `json:"verified"`
}

func (g GPUState) reserved() (compute, memory int) {
	for _, s := range g.Sessions {
		compute += s.Compute
		memory += s.Memory
	}
	return
}

// Always project onto a copy. Repeated samples must never multiply a throttle
// into the previous sample or charge an existing session twice.
func (g GPUState) snapshot() GPUState {
	g.Sessions = maps.Clone(g.Sessions)
	f := &g.Faults
	f.Links = maps.Clone(f.Links)
	if len(g.Sessions) > 0 {
		compute, mem := g.reserved()
		g.UtilizationPct = compute
		g.MemoryUsedMB += mem
		g.PowerW = g.PowerCapW * (15*100 + 85*compute) / 10000
		g.ClockGFXMHz = g.minClock + (g.maxClock-g.minClock)*compute/100
	}
	if len(f.Links) > 0 || f.Pages != nil || f.Throttle != nil {
		g.Status = "degraded"
	}
	if f.Throttle != nil {
		g.ClockGFXMHz = g.ClockGFXMHz * f.Throttle.LimitPercent / 100
		g.PowerW = g.PowerW * f.Throttle.LimitPercent / 100
	}
	if f.ECC != nil {
		g.Status = "ecc_error"
		g.ECCErrors = f.ECC.Value
	}
	if f.Heat != nil {
		g.Status = "overheating"
		g.TemperatureC = f.Heat.Value
	}
	if f.Crash != nil {
		g.Status = "crashed"
		g.UtilizationPct, g.PowerW, g.ClockGFXMHz, g.ClockMemMHz, g.TemperatureC = 0, 0, 0, 0, 0
	}
	return g
}

func (g *GPUState) expire(now time.Time) {
	f := &g.Faults
	if f.Crash != nil && f.Crash.expired(now) {
		f.Crash = nil
		g.dirty = true
	}
	if f.Heat != nil && f.Heat.expired(now) {
		f.Heat = nil
		g.dirty = true
	}
	if f.ECC != nil && f.ECC.expired(now) {
		f.ECC = nil
		g.dirty = true
	}
	if f.Throttle != nil && f.Throttle.expired(now) {
		f.Throttle = nil
		g.dirty = true
	}
	if f.Pages != nil && f.Pages.expired(now) {
		f.Pages = nil
		g.dirty = true
	}
	for peer, link := range f.Links {
		if link.expired(now) {
			delete(f.Links, peer)
			g.dirty = true
		}
	}
	for name, s := range g.Sessions {
		if s.expired(now) {
			delete(g.Sessions, name)
			g.dirty = true
		}
	}
}

func (f *FleetState) clearFaults(i int) {
	for peer := range f.GPUs[i].Faults.Links {
		delete(f.GPUs[peer].Faults.Links, i)
		f.GPUs[peer].dirty = true
	}
	f.GPUs[i].Faults = Faults{}
	f.GPUs[i].dirty = true
}

func (f *FleetState) setLink(i, j int, down bool, lifetime Lifetime) {
	for _, pair := range [][2]int{{i, j}, {j, i}} {
		g, peer := &f.GPUs[pair[0]], pair[1]
		if down {
			if g.Faults.Links == nil {
				g.Faults.Links = make(map[int]Lifetime)
			}
			g.Faults.Links[peer] = lifetime
		} else {
			delete(g.Faults.Links, peer)
		}
		g.dirty = true
	}
}

// The caller holds the fleet lock through publication, including the peer
// updates. Failed writes stay dirty for retry on the next simulation tick.
func (f *FleetState) flushLocked() error {
	var first error
	for i := range f.GPUs {
		g := &f.GPUs[i]
		if !g.dirty {
			continue
		}
		if !g.Virtual && f.publish != nil {
			v := g.snapshot()
			unbound := g.Faults.Crash != nil
			if err := f.publish(&v, unbound != g.unbound); err != nil {
				if first == nil {
					first = fmt.Errorf("GPU %d: %w", i, err)
				}
				continue
			}
			g.unbound = unbound
		}
		g.dirty = false
	}
	return first
}

type controlError struct {
	code    int
	message string
}

func invalid(msg string) *controlError  { return &controlError{http.StatusBadRequest, msg} }
func conflict(msg string) *controlError { return &controlError{http.StatusConflict, msg} }
func missing(msg string) *controlError  { return &controlError{http.StatusNotFound, msg} }

type change func(*FleetState, *GPUState) *controlError

func (f *FleetState) apply(i int, update change) (GPUState, *controlError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i < 0 || i >= len(f.GPUs) {
		return GPUState{}, missing("GPU not found")
	}
	g := &f.GPUs[i]
	if problem := update(f, g); problem != nil {
		return GPUState{}, problem
	}
	g.dirty = true
	if err := f.flushLocked(); err != nil {
		return GPUState{}, &controlError{http.StatusInternalServerError, "state updated but publication failed, retrying on next tick: " + err.Error()}
	}
	return g.snapshot(), nil
}
