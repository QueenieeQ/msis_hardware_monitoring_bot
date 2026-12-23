package master

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"hwmon/internal/proto"
)

// History logs every reading to a time-series database (VictoriaMetrics).
// Readings wait in memory while the database is unreachable. Monitoring and
// alerts do not depend on it.
type History struct {
	url    string
	client *http.Client

	mu      sync.Mutex
	batches []*bytes.Buffer
	size    int
	dropped int
}

const (
	batchBytes   = 1 << 20
	maxWaiting   = 64 << 20 // about a day for ten machines
	historyEvery = 5 * time.Second
)

func NewHistory(url string) *History {
	return &History{url: strings.TrimRight(url, "/"), client: &http.Client{Timeout: 15 * time.Second}}
}

// Add queues one reading.
func (h *History) Add(machine string, at time.Time, s *proto.Snapshot) {
	if h.url == "" {
		return
	}
	line := encode(machine, at, s)
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := len(h.batches); n == 0 || h.batches[n-1].Len()+len(line) > batchBytes {
		h.batches = append(h.batches, &bytes.Buffer{})
	}
	h.batches[len(h.batches)-1].Write(line)
	h.size += len(line)
	for h.size > maxWaiting {
		h.size -= h.batches[0].Len()
		h.batches = h.batches[1:]
		h.dropped++
	}
}

// Run writes queued readings until ctx ends, then tries once more.
func (h *History) Run(ctx context.Context) {
	if h.url == "" {
		log.Print("tsdb_url is empty: readings are not logged")
		return
	}
	failing := false
	flush := func(ctx context.Context) {
		err := h.flush(ctx)
		if err != nil && !failing {
			log.Printf("history: %v; keeping readings in memory until the database is back", err)
		} else if err == nil && failing {
			log.Print("history: database is back, waiting readings were saved")
		}
		failing = err != nil
	}
	tick := time.NewTicker(historyEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			last, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			flush(last)
			return
		case <-tick.C:
			flush(ctx)
		}
	}
}

func (h *History) flush(ctx context.Context) error {
	for {
		h.mu.Lock()
		if h.dropped > 0 {
			log.Printf("history: memory limit reached, dropped %d MB of the oldest readings", h.dropped)
			h.dropped = 0
		}
		if len(h.batches) == 0 {
			h.mu.Unlock()
			return nil
		}
		b := h.batches[0]
		h.batches = h.batches[1:]
		h.size -= b.Len()
		h.mu.Unlock()

		if err := h.post(ctx, b.Bytes()); err != nil {
			h.mu.Lock()
			h.batches = append([]*bytes.Buffer{b}, h.batches...)
			h.size += b.Len()
			h.mu.Unlock()
			return err
		}
	}
}

func (h *History) post(ctx context.Context, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, "POST", h.url+"/api/v1/import/prometheus", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("database answered %s: %s", resp.Status, clean(string(msg)))
	}
	return nil
}

var labelEscape = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// encode writes a reading in the Prometheus text format. Agent-supplied text
// becomes a label, so its length and number are limited: every new label
// value costs the database a new series.
func encode(machine string, at time.Time, s *proto.Snapshot) []byte {
	var b bytes.Buffer
	ts := strconv.FormatInt(at.UnixMilli(), 10)
	put := func(name string, v *float64, labels ...string) {
		if v == nil {
			return
		}
		fmt.Fprintf(&b, `hwmon_%s{machine="%s"`, name, machine)
		for i := 0; i < len(labels); i += 2 {
			fmt.Fprintf(&b, `,%s="%s"`, labels[i], labelEscape.Replace(clean(labels[i+1])))
		}
		fmt.Fprintf(&b, "} %s %s\n", strconv.FormatFloat(*v, 'f', -1, 64), ts)
	}
	for _, m := range proto.Metrics {
		if v, ok := s.Metrics[m]; ok {
			put(m, &v)
		}
	}
	seen := map[string]int{}
	for _, t := range s.Temps[:min(len(s.Temps), 128)] {
		// Two RAM modules, for example, report under the same name.
		label, key := t.Label, t.Chip+"\x00"+t.Label
		if seen[key]++; seen[key] > 1 {
			label = fmt.Sprintf("%s #%d", label, seen[key])
		}
		put("sensor_celsius", &t.Celsius, "chip", t.Chip, "sensor", label)
	}
	for i, g := range s.GPUs[:min(len(s.GPUs), 32)] {
		id := []string{"gpu", strconv.Itoa(i), "model", g.Name}
		put("gpu_device_load", g.Load, id...)
		put("gpu_device_temp", g.Temp, id...)
		put("gpu_device_power", g.PowerW, id...)
		put("gpu_device_mem_used_mb", g.MemUsedMB, id...)
	}
	for _, d := range s.Disks[:min(len(s.Disks), 32)] {
		put("disk_device_used", &d.UsedPct, "mount", d.Mount)
		put("disk_device_free_gb", &d.FreeGB, "mount", d.Mount)
	}
	return b.Bytes()
}
