package master

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	"hwmon/internal/proto"
)

// Report is the answer to a status query.
type Report struct {
	Time     time.Time       `json:"time"`
	Machines []MachineReport `json:"machines"`
	Detail   bool            `json:"-"`
	Text     string          `json:"text"`
}

type MachineReport struct {
	Name     string          `json:"name"`
	State    string          `json:"state"` // OK, WARN, CRITICAL, OFFLINE
	Notes    []string        `json:"notes,omitempty"`
	LastSeen *time.Time      `json:"last_seen,omitempty"`
	Snapshot *proto.Snapshot `json:"snapshot,omitempty"`
}

var units = map[string]struct{ label, unit string }{
	proto.CPULoad: {"CPU load", "%"}, proto.CPUTemp: {"CPU temperature", "°C"}, proto.CPUPower: {"CPU power", " W"},
	proto.GPULoad: {"GPU load", "%"}, proto.GPUTemp: {"GPU temperature", "°C"}, proto.GPUPower: {"GPU power", " W"},
	proto.BoardPower: {"Whole-board power", " W"},
	proto.NVMeTemp:   {"NVMe temperature", "°C"}, proto.BoardTemp: {"Board temperature", "°C"},
	proto.MemUsed: {"RAM use", "%"}, proto.DiskUsed: {"Disk use", "%"}, proto.LoadPerCPU: {"Load per CPU", ""},
}

func metricText(metric string, v float64) string {
	if metric == proto.LoadPerCPU {
		return fmt.Sprintf("%.2f", v)
	}
	return fmt.Sprintf("%.0f%s", v, units[metric].unit)
}

func eventText(ev Event) string {
	held := span(ev.At.Sub(ev.Since))
	r := ev.Rule
	if r.Metric == proto.Offline {
		switch ev.Kind {
		case Resolved:
			return fmt.Sprintf("✅ RECOVERED %s: online again after %s", ev.Machine, held)
		case Reminder:
			return fmt.Sprintf("🔁 STILL OFFLINE %s: no data for %s", ev.Machine, held)
		}
		return fmt.Sprintf("🔴 OFFLINE %s: no data for %s", ev.Machine, held)
	}
	what, val := units[r.Metric].label, metricText(r.Metric, ev.Value)
	limit := metricText(r.Metric, r.Above)
	switch ev.Kind {
	case Resolved:
		return fmt.Sprintf("✅ RECOVERED %s: %s is %s; it was high for %s", ev.Machine, what, val, held)
	case Reminder:
		return fmt.Sprintf("🔁 STILL %s %s: %s is %s, high for %s (limit %s)", strings.ToUpper(r.Severity), ev.Machine, what, val, held, limit)
	}
	icon := "🟠"
	if r.Severity == Critical {
		icon = "🔴"
	}
	return fmt.Sprintf("%s %s %s: %s is %s, above %s for %s", icon, strings.ToUpper(r.Severity), ev.Machine, what, val, limit, held)
}

func span(d time.Duration) string {
	switch {
	case d < 0:
		return "0s"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func (r *Report) render() {
	var b strings.Builder
	count := map[string]int{}
	for _, m := range r.Machines {
		count[m.State]++
	}
	fmt.Fprintf(&b, "Health report %s\n", r.Time.Format("2006-01-02 15:04 MST"))
	var parts []string
	for _, s := range []string{"CRITICAL", "OFFLINE", "WARN", "OK"} {
		if count[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", count[s], s))
		}
	}
	if len(parts) == 0 {
		parts = []string{"no machines enrolled"}
	}
	b.WriteString(strings.Join(parts, ", ") + "\n")
	icon := map[string]string{"OK": "🟢", "WARN": "🟠", "CRITICAL": "🔴", "OFFLINE": "⚫"}
	for _, m := range r.Machines {
		fmt.Fprintf(&b, "\n%s %s: %s\n", icon[m.State], m.Name, m.State)
		for _, n := range m.Notes {
			fmt.Fprintf(&b, "  ! %s\n", n)
		}
		if m.Snapshot != nil {
			renderSnapshot(&b, m.Snapshot, r.Detail)
		}
	}
	r.Text = strings.TrimRight(b.String(), "\n")
}

// RenderSnapshot describes one reading; `hwmon probe` uses it too.
func RenderSnapshot(s *proto.Snapshot) string {
	var b strings.Builder
	renderSnapshot(&b, s, true)
	return b.String()
}

func renderSnapshot(b *strings.Builder, s *proto.Snapshot, detail bool) {
	get := func(metric string) string {
		if v, ok := s.Metrics[metric]; ok {
			return metricText(metric, v)
		}
		return "n/a"
	}
	fmt.Fprintf(b, "  CPU %s, %s, %s", get(proto.CPULoad), get(proto.CPUTemp), get(proto.CPUPower))
	if len(s.Load) == 3 {
		fmt.Fprintf(b, ", load %.1f/%.1f/%.1f on %d CPUs", s.Load[0], s.Load[1], s.Load[2], s.CPUs)
	}
	if _, ok := s.Metrics[proto.BoardPower]; ok {
		fmt.Fprintf(b, ", whole board %s", get(proto.BoardPower))
	}
	b.WriteString("\n")
	opt := func(p *float64, unit string) string {
		if p == nil {
			return "n/a"
		}
		return fmt.Sprintf("%.0f%s", *p, unit)
	}
	for _, g := range s.GPUs {
		fmt.Fprintf(b, "  GPU%d %s, %s, %s, memory %s of %s MB (%s)\n", g.Index, opt(g.Load, "%"), opt(g.Temp, "°C"),
			opt(g.PowerW, " W"), opt(g.MemUsedMB, ""), opt(g.MemTotalMB, ""), clean(g.Name))
	}
	fmt.Fprintf(b, "  RAM %s, disk %s, NVMe %s, board %s\n", get(proto.MemUsed), get(proto.DiskUsed), get(proto.NVMeTemp), get(proto.BoardTemp))
	if !detail {
		return
	}
	if s.Model != "" {
		fmt.Fprintf(b, "  Model: %s\n", clean(s.Model))
	}
	for _, m := range proto.Metrics {
		if why := s.Unavailable[m]; why != "" {
			fmt.Fprintf(b, "  %s unavailable: %s\n", units[m].label, clean(why))
		}
	}
	for _, d := range s.Disks {
		fmt.Fprintf(b, "  Disk %s: %.0f%% used, %.0f GB free\n", clean(d.Mount), d.UsedPct, d.FreeGB)
	}
	list := func(title string, ps []proto.Proc, val func(proto.Proc) string) {
		if len(ps) == 0 {
			return
		}
		fmt.Fprintf(b, "  Top by %s:\n", title)
		for _, p := range ps {
			fmt.Fprintf(b, "    %s  %s (%d)\n", val(p), clean(p.Name), p.PID)
		}
	}
	list("CPU (100% = one core)", s.TopCPU, func(p proto.Proc) string { return fmt.Sprintf("%.0f%%", p.CPU) })
	list("RAM", s.TopMem, func(p proto.Proc) string { return fmt.Sprintf("%.0f MB", p.MemMB) })
	list("GPU memory", s.TopGPU, func(p proto.Proc) string { return fmt.Sprintf("%.0f MB", p.GPUMemMB) })
}

// clean keeps agent-supplied text on one short line: a process can choose its
// own name, including newlines that would forge report lines.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80])
	}
	return s
}
