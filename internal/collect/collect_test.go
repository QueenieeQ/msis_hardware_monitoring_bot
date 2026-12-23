package collect

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hwmon/internal/proto"
)

func write(t *testing.T, root, name, body string) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPower(t *testing.T) {
	sys := t.TempDir()
	c := &Collector{Sys: sys}
	write(t, sys, "class/powercap/intel-rapl:0/name", "package-0\n")
	write(t, sys, "class/powercap/intel-rapl:0/max_energy_range_uj", "1000000000\n")
	write(t, sys, "class/powercap/intel-rapl:0/energy_uj", "990000000\n")
	write(t, sys, "class/powercap/intel-rapl:0:0/name", "core\n") // must not be double counted
	write(t, sys, "class/powercap/intel-rapl:0:0/energy_uj", "5\n")
	read := func() *counters { k := &counters{}; k.energy, k.energyErr = c.energy(); return k }
	a := read()
	write(t, sys, "class/powercap/intel-rapl:0/energy_uj", "110000000\n") // wrapped
	if w, reason := watts(a, read(), 2); reason != "" || w != 60 {
		t.Fatalf("got %v %q, want 60 W", w, reason)
	}
	if _, reason := watts(&counters{}, &counters{energyErr: "x"}, 1); reason != "x" {
		t.Fatal("error reason lost")
	}
}

func TestTemps(t *testing.T) {
	sys := t.TempDir()
	h := "class/hwmon/hwmon0/"
	write(t, sys, h+"name", "k10temp")
	write(t, sys, h+"temp1_input", "80000")
	write(t, sys, h+"temp1_label", "Tctl")
	write(t, sys, h+"temp2_input", "70000")
	write(t, sys, h+"temp2_label", "Tdie")
	write(t, sys, "class/hwmon/hwmon1/name", "nct6798")
	write(t, sys, "class/hwmon/hwmon1/temp1_input", "122000")
	write(t, sys, "class/hwmon/hwmon1/temp1_label", "SYSTIN")
	s := &proto.Snapshot{Metrics: map[string]float64{}, Unavailable: map[string]string{}}
	(&Collector{Sys: sys}).temps(s)
	if s.Metrics[proto.CPUTemp] != 70 {
		t.Errorf("cpu temp %v, want Tdie 70", s.Metrics[proto.CPUTemp])
	}
	if _, ok := s.Metrics[proto.BoardTemp]; ok || s.Unavailable[proto.BoardTemp] == "" {
		t.Error("a bogus board sensor must be unavailable")
	}
}

func TestGPUParsing(t *testing.T) {
	g, err := parseGPUs("0, RTX 3060, 31, 0, 500, 12288, 10.60\n1, Tesla, 50, [N/A], 1, 2, [N/A]\n")
	if err != nil || len(g) != 2 || *g[0].PowerW != 10.6 || g[1].Load != nil || g[1].PowerW != nil {
		t.Fatalf("%+v %v", g, err)
	}
	if m := parseApps("10, 100\n10, 50\n11, [N/A]\n"); len(m) != 1 || m[10] != 150 {
		t.Fatalf("%v", m)
	}
}

func TestHungGPUDoesNotBlock(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "smi")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if r := newGPUReader(bin).read(); r.err != errGPUHung {
		t.Fatalf("got %v", r.err)
	}
	if d := time.Since(start); d > gpuTimeout+time.Second {
		t.Fatalf("blocked for %v", d)
	}
	if r := newGPUReader("no-such-binary-x").read(); r.err == nil {
		t.Fatal("a missing nvidia-smi must be an error")
	}
}

func TestProcNameWithParens(t *testing.T) {
	proc := t.TempDir()
	write(t, proc, "42/stat", "42 (a) b (c)) S 1 1 1 0 -1 0 0 0 0 0 30 20 0 0 20 0 1 0 777 0 256 0")
	p := (&Collector{Proc: proc}).procs()[procKey{42, 777}]
	if p.name != "a) b (c)" || p.ticks != 50 || p.rss == 0 {
		t.Fatalf("%+v", p)
	}
}

func boardSnapshot(c *Collector) *proto.Snapshot {
	s := &proto.Snapshot{Metrics: map[string]float64{}, Unavailable: map[string]string{}}
	c.rails(s)
	c.temps(s)
	c.gpus(s)
	return s
}

func wantMetrics(t *testing.T, s *proto.Snapshot, want map[string]float64) {
	t.Helper()
	for k, v := range want {
		if got, ok := s.Metrics[k]; !ok || got != v {
			t.Errorf("%s = %v (present %v), want %v", k, got, ok, v)
		}
	}
}

func fakeTree(t *testing.T, compatible string) *Collector {
	c := &Collector{Proc: t.TempDir(), Sys: t.TempDir(), gpu: newGPUReader("no-such-binary-x")}
	write(t, c.Proc, "device-tree/compatible", compatible)
	return c
}

func TestJetsonNano(t *testing.T) {
	c := fakeTree(t, "nvidia,p3450-0000\x00nvidia,tegra210\x00")
	write(t, c.Sys, "devices/gpu.0/load", "360\n")
	for i, z := range [][2]string{{"AO-therm", "45000"}, {"CPU-therm", "41500"}, {"GPU-therm", "39000"}, {"PMIC-Die", "100000"}} {
		dir := "class/thermal/thermal_zone" + string(rune('0'+i))
		write(t, c.Sys, dir+"/type", z[0])
		write(t, c.Sys, dir+"/temp", z[1])
	}
	iio := "bus/i2c/drivers/ina3221x/6-0040/iio:device0/"
	for i, rail := range [][2]string{{"POM_5V_GPU", "1200"}, {"POM_5V_IN", "5400"}, {"POM_5V_CPU", "900"}} {
		n := string(rune('0' + i))
		write(t, c.Sys, iio+"rail_name_"+n, rail[0])
		write(t, c.Sys, iio+"in_power"+n+"_input", rail[1])
	}
	s := boardSnapshot(c)
	wantMetrics(t, s, map[string]float64{proto.GPULoad: 36, proto.GPUTemp: 39, proto.CPUTemp: 41.5,
		proto.BoardPower: 5.4, proto.CPUPower: 0.9, proto.GPUPower: 1.2})
	for _, x := range s.Temps {
		if x.Label == "PMIC-Die" {
			t.Error("PMIC-Die is a fixed 100 °C, not a reading")
		}
	}
}

func TestJetsonPowerNotReadable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read everything")
	}
	c := fakeTree(t, "nvidia,tegra210\x00")
	f := "bus/i2c/drivers/ina3221x/6-0040/iio:device0/rail_name_0"
	write(t, c.Sys, f, "POM_5V_IN")
	os.Chmod(filepath.Join(c.Sys, f), 0)
	if s := boardSnapshot(c); !strings.HasPrefix(s.Unavailable[proto.BoardPower], "no permission") {
		t.Error(s.Unavailable[proto.BoardPower])
	}
}

func TestJetsonOrinCombinedRails(t *testing.T) {
	c := fakeTree(t, "nvidia,tegra234\x00")
	h := "class/hwmon/hwmon3/"
	write(t, c.Sys, h+"name", "ina3221")
	for i, rail := range [][3]string{{"VDD_IN", "5000", "1000"}, {"VDD_CPU_GPU_CV", "5000", "200"}} {
		n := string(rune('1' + i))
		write(t, c.Sys, h+"in"+n+"_label", rail[0])
		write(t, c.Sys, h+"in"+n+"_input", rail[1])
		write(t, c.Sys, h+"curr"+n+"_input", rail[2])
	}
	s := boardSnapshot(c)
	wantMetrics(t, s, map[string]float64{proto.BoardPower: 5})
	if _, ok := s.Metrics[proto.CPUPower]; ok {
		t.Error("a combined rail must not be reported as CPU power")
	}
}

func TestRaspberryPi(t *testing.T) {
	c := fakeTree(t, "raspberrypi,4-model-b\x00brcm,bcm2711\x00")
	write(t, c.Sys, "class/thermal/thermal_zone0/type", "cpu-thermal")
	write(t, c.Sys, "class/thermal/thermal_zone0/temp", "52100")
	s := boardSnapshot(c)
	wantMetrics(t, s, map[string]float64{proto.CPUTemp: 52.1})
	if len(s.GPUs) != 0 || s.Unavailable[proto.GPULoad] == "" || s.Unavailable[proto.BoardPower] == "" {
		t.Errorf("%+v", s)
	}
}

func TestAMDGPU(t *testing.T) {
	c := &Collector{Proc: t.TempDir(), Sys: t.TempDir(), gpu: newGPUReader("no-such-binary-x")}
	d := "class/drm/card1/device/"
	write(t, c.Sys, d+"gpu_busy_percent", "42")
	write(t, c.Sys, d+"mem_info_vram_used", "1048576")
	write(t, c.Sys, d+"hwmon/hwmon5/temp1_input", "61000")
	write(t, c.Sys, d+"hwmon/hwmon5/power1_average", "87000000")
	wantMetrics(t, boardSnapshot(c), map[string]float64{proto.GPULoad: 42, proto.GPUTemp: 61, proto.GPUPower: 87})
}
