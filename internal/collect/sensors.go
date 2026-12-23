package collect

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"hwmon/internal/proto"
)

func readTrim(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}

// temps reads every hwmon temperature and derives the CPU, NVMe and board metrics.
func (c *Collector) temps(s *proto.Snapshot) {
	best := map[string]float64{}
	keep := func(metric string, v float64) {
		if old, ok := best[metric]; !ok || v > old {
			best[metric] = v
		}
	}
	var tctl []float64
	haveTdie := false
	files, _ := filepath.Glob(filepath.Join(c.Sys, "class/hwmon/hwmon*/temp*_input"))
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		milli, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
		v := milli / 1000
		// Unconnected board inputs report values such as -62, 0 or 127.
		if err != nil || v <= 0 || v >= 125 {
			continue
		}
		chip := readTrim(filepath.Join(filepath.Dir(f), "name"))
		label := readTrim(strings.TrimSuffix(f, "_input") + "_label")
		if label == "" {
			label = strings.TrimSuffix(filepath.Base(f), "_input")
		}
		s.Temps = append(s.Temps, proto.Temp{Chip: chip, Label: label, Celsius: v})

		switch {
		case chip == "coretemp" && strings.HasPrefix(label, "Package"):
			keep(proto.CPUTemp, v)
		case chip == "k10temp" || chip == "zenpower":
			// Tctl carries a fan-control offset on some Ryzens; prefer Tdie.
			if label == "Tdie" {
				haveTdie = true
				keep(proto.CPUTemp, v)
			} else if label == "Tctl" {
				tctl = append(tctl, v)
			}
		case chip == "cpu_thermal":
			keep(proto.CPUTemp, v)
		case chip == "nvme" && (label == "Composite" || label == "temp1"):
			keep(proto.NVMeTemp, v)
		case label == "SYSTIN" || label == "Motherboard" || chip == "acpitz":
			if v < 100 { // floating inputs can also sit just above 100
				keep(proto.BoardTemp, v)
			}
		}
	}
	if !haveTdie {
		for _, v := range tctl {
			keep(proto.CPUTemp, v)
		}
	}
	c.zones(s, best)
	for _, m := range []string{proto.CPUTemp, proto.NVMeTemp, proto.BoardTemp} {
		if v, ok := best[m]; ok {
			s.Metrics[m] = v
		} else {
			s.Unavailable[m] = "no sensor found"
		}
	}
}

type energy struct{ uj, wrap uint64 }

// energy reads the RAPL package counters. AMD CPUs use the same sysfs names.
func (c *Collector) energy() (map[string]energy, string) {
	dirs, _ := filepath.Glob(filepath.Join(c.Sys, "class/powercap/intel-rapl:*"))
	out := map[string]energy{}
	reason := "no RAPL support"
	for _, d := range dirs {
		if !strings.HasPrefix(readTrim(filepath.Join(d, "name")), "package") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(d, "energy_uj"))
		if err != nil {
			if os.IsPermission(err) {
				return nil, "no permission to read RAPL"
			}
			reason = "RAPL read failed"
			continue
		}
		uj, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
		if err != nil {
			continue
		}
		wrap, _ := strconv.ParseUint(readTrim(filepath.Join(d, "max_energy_range_uj")), 10, 64)
		out[d] = energy{uj, wrap}
	}
	if len(out) == 0 {
		return nil, reason
	}
	return out, ""
}

func watts(a, b *counters, dt float64) (float64, string) {
	if b.energyErr != "" {
		return 0, b.energyErr
	}
	if dt <= 0 {
		return 0, "no time elapsed"
	}
	var uj uint64
	for d, cur := range b.energy {
		old, ok := a.energy[d]
		if !ok {
			return 0, "waiting for a second reading"
		}
		delta := cur.uj - old.uj
		if cur.uj < old.uj { // counter wrapped
			if cur.wrap < old.uj {
				return 0, "RAPL counter reset"
			}
			delta = cur.wrap - old.uj + cur.uj
		}
		uj += delta
	}
	return float64(uj) / 1e6 / dt, ""
}
