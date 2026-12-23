// Package collect reads Linux hardware and process telemetry.
package collect

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"hwmon/internal/proto"
)

const (
	clockTicks = 100 // USER_HZ, fixed at 100 on Linux for /proc
	topN       = 10
	window     = time.Second
)

// Collector samples one machine. Proc and Sys are filesystem roots, so tests
// can point them at fixtures.
type Collector struct {
	Proc, Sys string
	Interval  time.Duration

	gpu  *gpuReader
	mu   sync.Mutex
	prev *counters
}

func New(interval time.Duration) *Collector {
	return &Collector{Proc: "/proc", Sys: "/sys", Interval: interval, gpu: newGPUReader("nvidia-smi")}
}

// counters are the cumulative values that need two readings.
type counters struct {
	at          time.Time
	busy, total uint64
	procs       map[procKey]procStat
	energy      map[string]energy
	energyErr   string
}

type procKey struct {
	pid   int
	start uint64 // guards against PID reuse
}

type procStat struct {
	name  string
	ticks uint64
	rss   uint64
}

// Periodic measures rates since the previous Periodic call.
func (c *Collector) Periodic() *proto.Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	base := c.prev
	if base == nil {
		base = c.read()
		time.Sleep(window)
	}
	cur := c.read()
	c.prev = cur
	return c.build(base, cur)
}

// Fresh measures rates over a new one-second window, so the reading describes
// the machine now. It is safe to call alongside Periodic.
func (c *Collector) Fresh() *proto.Snapshot {
	base := c.read()
	time.Sleep(window)
	return c.build(base, c.read())
}

func (c *Collector) read() *counters {
	k := &counters{at: time.Now()}
	k.busy, k.total = c.cpuTicks()
	k.procs = c.procs()
	k.energy, k.energyErr = c.energy()
	return k
}

func (c *Collector) build(a, b *counters) *proto.Snapshot {
	host, _ := os.Hostname()
	s := &proto.Snapshot{
		Time: b.at, Interval: c.Interval.Seconds(), Hostname: host,
		Metrics: map[string]float64{}, Unavailable: map[string]string{},
	}
	dt := b.at.Sub(a.at).Seconds()

	if b.total > a.total && b.busy >= a.busy {
		s.Metrics[proto.CPULoad] = 100 * float64(b.busy-a.busy) / float64(b.total-a.total)
	} else {
		s.Unavailable[proto.CPULoad] = "no CPU counters"
	}
	if w, reason := watts(a, b, dt); reason == "" {
		s.Metrics[proto.CPUPower] = w
	} else {
		s.Unavailable[proto.CPUPower] = reason
	}
	s.Model = strings.Trim(readTrim(filepath.Join(c.Proc, "device-tree/model")), "\x00")
	c.rails(s)
	s.CPUs = c.cpuCount()
	c.loadAvg(s)
	c.memory(s)
	c.temps(s)
	c.disks(s)
	gpuMem := c.gpus(s)
	c.top(s, a, b, dt, gpuMem)
	return s
}

func (c *Collector) cpuTicks() (busy, total uint64) {
	data, _ := os.ReadFile(filepath.Join(c.Proc, "stat"))
	line, _, _ := strings.Cut(string(data), "\n")
	f := strings.Fields(line)
	if len(f) < 9 || f[0] != "cpu" {
		return 0, 0
	}
	// user nice system idle iowait irq softirq steal; guest is inside user.
	for i, v := range f[1:9] {
		n, _ := strconv.ParseUint(v, 10, 64)
		total += n
		if i != 3 && i != 4 {
			busy += n
		}
	}
	return busy, total
}

func (c *Collector) cpuCount() int {
	data, _ := os.ReadFile(filepath.Join(c.Proc, "stat"))
	n := 0
	for _, l := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(l, "cpu") && !strings.HasPrefix(l, "cpu ") {
			n++
		}
	}
	return n
}

func (c *Collector) loadAvg(s *proto.Snapshot) {
	data, _ := os.ReadFile(filepath.Join(c.Proc, "loadavg"))
	f := strings.Fields(string(data))
	if len(f) < 3 || s.CPUs == 0 {
		s.Unavailable[proto.LoadPerCPU] = "no load average"
		return
	}
	for _, v := range f[:3] {
		x, _ := strconv.ParseFloat(v, 64)
		s.Load = append(s.Load, x)
	}
	s.Metrics[proto.LoadPerCPU] = s.Load[0] / float64(s.CPUs)
}

func (c *Collector) memory(s *proto.Snapshot) {
	data, _ := os.ReadFile(filepath.Join(c.Proc, "meminfo"))
	kb := map[string]float64{}
	for _, l := range strings.Split(string(data), "\n") {
		if f := strings.Fields(l); len(f) >= 2 {
			kb[f[0]], _ = strconv.ParseFloat(f[1], 64)
		}
	}
	total, avail := kb["MemTotal:"], kb["MemAvailable:"]
	if total == 0 || avail == 0 {
		s.Unavailable[proto.MemUsed] = "no memory info"
		return
	}
	s.Metrics[proto.MemUsed] = 100 * (1 - avail/total)
}

func (c *Collector) disks(s *proto.Snapshot) {
	data, _ := os.ReadFile(filepath.Join(c.Proc, "self/mounts"))
	mounts := map[string]string{} // device -> shortest mount point
	for _, l := range strings.Split(string(data), "\n") {
		f := strings.Fields(l)
		if len(f) < 3 || !strings.HasPrefix(f[0], "/dev/") || strings.HasPrefix(f[0], "/dev/loop") ||
			f[2] == "squashfs" || f[2] == "iso9660" {
			continue
		}
		mount := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\134`, `\`).Replace(f[1])
		if old, ok := mounts[f[0]]; !ok || len(mount) < len(old) {
			mounts[f[0]] = mount
		}
	}
	worst := -1.0
	for _, m := range mounts {
		var st syscall.Statfs_t
		if syscall.Statfs(m, &st) != nil || st.Blocks == 0 {
			continue
		}
		used, avail := float64(st.Blocks-st.Bfree), float64(st.Bavail)
		if used+avail == 0 {
			continue
		}
		pct := 100 * used / (used + avail) // same formula as df
		s.Disks = append(s.Disks, proto.Disk{Mount: m, UsedPct: pct, FreeGB: avail * float64(st.Bsize) / 1e9})
		worst = max(worst, pct)
	}
	sort.Slice(s.Disks, func(i, j int) bool { return s.Disks[i].Mount < s.Disks[j].Mount })
	if worst < 0 {
		s.Unavailable[proto.DiskUsed] = "no local filesystem found"
		return
	}
	s.Metrics[proto.DiskUsed] = worst
}

func (c *Collector) procs() map[procKey]procStat {
	out := map[procKey]procStat{}
	entries, _ := os.ReadDir(c.Proc)
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(c.Proc, e.Name(), "stat"))
		if err != nil {
			continue // exited meanwhile
		}
		// The name is in parentheses and may itself contain spaces or ')'.
		text := string(data)
		open, end := strings.IndexByte(text, '('), strings.LastIndexByte(text, ')')
		if open < 0 || end < open {
			continue
		}
		f := strings.Fields(text[end+1:])
		if len(f) < 22 {
			continue
		}
		num := func(i int) uint64 { n, _ := strconv.ParseUint(f[i], 10, 64); return n }
		out[procKey{pid, num(19)}] = procStat{
			name: text[open+1 : end], ticks: num(11) + num(12), rss: num(21) * uint64(os.Getpagesize()),
		}
	}
	return out
}

func (c *Collector) top(s *proto.Snapshot, a, b *counters, dt float64, gpuMem map[int]float64) {
	var all []proto.Proc
	for k, p := range b.procs {
		// A process missing from the base started inside the window.
		ticks := p.ticks - min(p.ticks, a.procs[k].ticks)
		all = append(all, proto.Proc{
			PID: k.pid, Name: p.name, MemMB: float64(p.rss) / (1 << 20), GPUMemMB: gpuMem[k.pid],
			CPU: 100 * float64(ticks) / clockTicks / dt,
		})
	}
	pick := func(key func(proto.Proc) float64) []proto.Proc {
		sort.Slice(all, func(i, j int) bool {
			if x, y := key(all[i]), key(all[j]); x != y {
				return x > y
			}
			return all[i].PID < all[j].PID
		})
		var out []proto.Proc
		for _, p := range all {
			if len(out) == topN || key(p) <= 0 {
				break
			}
			out = append(out, p)
		}
		return out
	}
	s.TopCPU = pick(func(p proto.Proc) float64 { return p.CPU })
	s.TopMem = pick(func(p proto.Proc) float64 { return p.MemMB })
	s.TopGPU = pick(func(p proto.Proc) float64 { return p.GPUMemMB })
}
