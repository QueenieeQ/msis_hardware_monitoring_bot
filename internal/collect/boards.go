package collect

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"hwmon/internal/proto"
)

// number reads a file holding one number and scales it; nil if unreadable.
func number(path string, scale float64) *float64 {
	v, err := strconv.ParseFloat(readTrim(path), 64)
	if err != nil {
		return nil
	}
	v /= scale
	return &v
}

// zones reads the kernel's thermal zones. ARM boards often have only these.
// They fill in metrics that no hwmon sensor provided.
func (c *Collector) zones(s *proto.Snapshot, best map[string]float64) {
	_, haveCPU := best[proto.CPUTemp]
	dirs, _ := filepath.Glob(filepath.Join(c.Sys, "class/thermal/thermal_zone*"))
	for _, d := range dirs {
		kind := readTrim(filepath.Join(d, "type"))
		v := number(filepath.Join(d, "temp"), 1000)
		// Jetson's PMIC zone always says 100 °C.
		if v == nil || *v <= 0 || *v >= 125 || strings.HasPrefix(kind, "PMIC") {
			continue
		}
		s.Temps = append(s.Temps, proto.Temp{Chip: "thermal", Label: kind, Celsius: *v})
		k := strings.ToLower(kind)
		isCPU := strings.Contains(k, "cpu") || k == "x86_pkg_temp" || k == "soc-thermal" || k == "soc_thermal"
		if old, ok := best[proto.CPUTemp]; isCPU && !haveCPU && (!ok || *v > old) {
			best[proto.CPUTemp] = *v
		}
	}
}

// rails reads the INA3221 power monitor of Jetson boards. Rails are matched
// by name because their order differs between boards and releases. A rail that
// combines several parts counts for none of them.
func (c *Collector) rails(s *proto.Snapshot) {
	add := func(name string, w *float64) {
		if w == nil {
			return
		}
		n := strings.ToUpper(name)
		cpu, gpu := strings.Contains(n, "CPU"), strings.Contains(n, "GPU")
		mixed := cpu && gpu || strings.Contains(n, "SOC") || strings.Contains(n, "CV")
		metric := ""
		switch {
		case n == "VDD_IN" || strings.HasSuffix(n, "5V_IN"):
			metric = proto.BoardPower
		case mixed:
			return
		case cpu:
			metric = proto.CPUPower
		case gpu:
			metric = proto.GPUPower
		default:
			return
		}
		s.Metrics[metric] = *w
		delete(s.Unavailable, metric)
	}
	// JetPack 4: milliwatts through the IIO driver.
	names, _ := filepath.Glob(filepath.Join(c.Sys, "bus/i2c/drivers/ina3221x/*/iio:device*/rail_name_*"))
	denied := false
	for _, f := range names {
		if _, err := os.ReadFile(f); os.IsPermission(err) {
			denied = true
		}
		ch := f[strings.LastIndexByte(f, '_')+1:]
		add(readTrim(f), number(filepath.Join(filepath.Dir(f), "in_power"+ch+"_input"), 1000))
	}
	// JetPack 5 and later: millivolts and milliamps through hwmon.
	chips, _ := filepath.Glob(filepath.Join(c.Sys, "class/hwmon/hwmon*"))
	for _, d := range chips {
		if readTrim(filepath.Join(d, "name")) != "ina3221" {
			continue
		}
		for _, ch := range []string{"1", "2", "3"} {
			volts := number(filepath.Join(d, "in"+ch+"_input"), 1000)
			amps := number(filepath.Join(d, "curr"+ch+"_input"), 1000)
			if volts != nil && amps != nil {
				w := *volts * *amps
				add(readTrim(filepath.Join(d, "in"+ch+"_label")), &w)
			}
		}
	}
	if _, ok := s.Metrics[proto.BoardPower]; !ok {
		s.Unavailable[proto.BoardPower] = "no whole-board power sensor"
		if denied {
			s.Unavailable[proto.BoardPower] = "no permission to read the power sensor; update the agent"
		}
	}
}

// tegraGPU reads the integrated GPU of a Jetson. Call it after rails and temps.
func (c *Collector) tegraGPU(s *proto.Snapshot) (proto.GPU, bool) {
	if !strings.Contains(readTrim(filepath.Join(c.Proc, "device-tree/compatible")), "nvidia,tegra") {
		return proto.GPU{}, false
	}
	g := proto.GPU{Name: "Jetson integrated GPU"}
	for _, pattern := range []string{"devices/gpu.0/load", "devices/platform/gpu.0/load", "devices/platform/*.gpu/load",
		"class/devfreq/*.gpu/device/load", "class/devfreq/*.g[apv]1*b/device/load"} {
		files, _ := filepath.Glob(filepath.Join(c.Sys, pattern))
		for _, f := range files {
			if g.Load == nil {
				g.Load = number(f, 10) // in thousandths
			}
		}
	}
	for _, t := range s.Temps {
		if g.Temp == nil && strings.Contains(strings.ToLower(t.Label), "gpu") {
			g.Temp = &t.Celsius
		}
	}
	if w, ok := s.Metrics[proto.GPUPower]; ok {
		g.PowerW = &w
	}
	return g, true
}

// amdGPUs reads GPUs driven by amdgpu. first is the index of the first one.
func (c *Collector) amdGPUs(first int) []proto.GPU {
	var out []proto.GPU
	files, _ := filepath.Glob(filepath.Join(c.Sys, "class/drm/card*/device/gpu_busy_percent"))
	for _, f := range files {
		d := filepath.Dir(f)
		g := proto.GPU{Index: first + len(out), Name: "AMD GPU", Load: number(f, 1),
			MemUsedMB:  number(filepath.Join(d, "mem_info_vram_used"), 1<<20),
			MemTotalMB: number(filepath.Join(d, "mem_info_vram_total"), 1<<20)}
		if p := readTrim(filepath.Join(d, "product_name")); p != "" {
			g.Name = p
		}
		mons, _ := filepath.Glob(filepath.Join(d, "hwmon/hwmon*"))
		for _, m := range mons {
			g.Temp = number(filepath.Join(m, "temp1_input"), 1000)
			if g.PowerW = number(filepath.Join(m, "power1_average"), 1e6); g.PowerW == nil {
				g.PowerW = number(filepath.Join(m, "power1_input"), 1e6)
			}
		}
		out = append(out, g)
	}
	return out
}
