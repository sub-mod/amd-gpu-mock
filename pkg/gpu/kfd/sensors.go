package kfd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// WriteSample refreshes the same effective readings for the exporter and DRM
// consumers. Never run device removal/restoration from a periodic sensor tick.
func (r *Renderer) WriteSample(g *GPUState) error {
	if g.Virtual {
		return nil
	}
	if err := r.WriteSMIState(g); err != nil {
		return err
	}
	dir := filepath.Join(r.rootDir, fmt.Sprintf("sys/class/drm/card%d/device", g.Index))
	for file, value := range map[string]int64{
		"hwmon/hwmon0/temp1_input":    int64(g.TemperatureC) * 1000,
		"hwmon/hwmon0/power1_average": int64(g.PowerW) * 1000000,
		"hwmon/hwmon0/freq1_input":    int64(g.ClockGFXMHz) * 1000000,
		"gpu_busy_percent":            int64(g.UtilizationPct),
		"mem_info_vram_used":          int64(g.MemoryUsedMB) << 20,
	} {
		if err := writeFile(filepath.Join(dir, file), fmt.Sprintln(value)); err != nil {
			return err
		}
	}
	return nil
}

func (r *Renderer) writeFaults(g *GPUState, nodeDir string) error {
	dir := filepath.Join(r.rootDir, fmt.Sprintf("sys/class/drm/card%d/device", g.Index))
	var pages strings.Builder
	if p := g.Faults.Pages; p != nil {
		for n := 0; n < p.Retired+p.Pending; n++ {
			flag := "R"
			if n >= p.Retired {
				flag = "P"
			}
			fmt.Fprintf(&pages, "0x%08x : 0x00001000 : %s\n", n, flag)
		}
	}
	if err := writeFile(filepath.Join(dir, "ras/gpu_vram_bad_pages"), pages.String()); err != nil {
		return err
	}
	if !g.XGMI {
		return nil
	}
	// Match renderKFDTopology's ordering. PCIe occupies slot zero and
	// partitions sharing a BDF do not have an interconnect between them.
	slot := 0
	for _, peer := range r.profile.Devices {
		if peer.PCIBDF == g.PCIBDF {
			continue
		}
		slot++
		path := filepath.Join(nodeDir, fmt.Sprintf("io_links/%d/properties", slot))
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		before, after := "flags 0x0000000000000000", "flags 0x0000000000000001"
		if _, down := g.Faults.Links[peer.Index]; down {
			before, after = after, before
		}
		if strings.Contains(string(data), before) {
			if err := writeFile(path, strings.Replace(string(data), before, after, 1)); err != nil {
				return err
			}
		}
	}
	return nil
}
