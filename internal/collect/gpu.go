package collect

import (
	"context"
	"encoding/csv"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"hwmon/internal/proto"
)

const gpuTimeout = 3 * time.Second

// gpuReader runs nvidia-smi. A wedged driver can leave nvidia-smi unkillable,
// so calls never wait past gpuTimeout and never pile up behind a stuck one.
type gpuReader struct {
	bin  string
	mu   sync.Mutex
	busy bool
}

func newGPUReader(bin string) *gpuReader { return &gpuReader{bin: bin} }

type gpuResult struct {
	gpus []proto.GPU
	mem  map[int]float64 // MB by PID
	err  error
}

var errGPUHung = errors.New("nvidia-smi is not responding")

func (g *gpuReader) read() gpuResult {
	// Another reading may be in progress; give it time to finish.
	deadline := time.Now().Add(gpuTimeout)
	for {
		g.mu.Lock()
		if !g.busy {
			g.busy = true
			g.mu.Unlock()
			break
		}
		g.mu.Unlock()
		if time.Now().After(deadline) {
			return gpuResult{err: errGPUHung}
		}
		time.Sleep(20 * time.Millisecond)
	}
	ch := make(chan gpuResult, 1)
	go func() {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		defer cancel()
		ch <- g.query(ctx)
		g.mu.Lock()
		g.busy = false
		g.mu.Unlock()
	}()
	select {
	case r := <-ch:
		return r
	case <-time.After(time.Until(deadline) + 200*time.Millisecond):
		return gpuResult{err: errGPUHung}
	}
}

func (g *gpuReader) query(ctx context.Context) gpuResult {
	out, err := g.run(ctx, "--query-gpu=index,name,temperature.gpu,utilization.gpu,memory.used,memory.total,power.draw")
	if err != nil {
		return gpuResult{err: err}
	}
	gpus, err := parseGPUs(out)
	if err != nil {
		return gpuResult{err: err}
	}
	// Per-process memory is optional; some drivers do not report it.
	apps, _ := g.run(ctx, "--query-compute-apps=pid,used_memory")
	return gpuResult{gpus: gpus, mem: parseApps(apps)}
}

func (g *gpuReader) run(ctx context.Context, query string) (string, error) {
	cmd := exec.CommandContext(ctx, g.bin, query, "--format=csv,noheader,nounits")
	cmd.WaitDelay = 200 * time.Millisecond
	out, err := cmd.Output()
	switch {
	case err == nil:
		return string(out), nil
	case errors.Is(err, exec.ErrNotFound):
		return "", errors.New("no supported GPU found (nvidia-smi is not installed)")
	case ctx.Err() != nil:
		return "", errGPUHung
	}
	return "", errors.New("nvidia-smi failed: " + err.Error())
}

func parseCSV(s string) [][]string {
	r := csv.NewReader(strings.NewReader(s))
	r.TrimLeadingSpace = true
	r.FieldsPerRecord = -1
	rows, _ := r.ReadAll()
	return rows
}

func parseGPUs(s string) ([]proto.GPU, error) {
	var out []proto.GPU
	for _, f := range parseCSV(s) {
		if len(f) != 7 {
			return nil, errors.New("unexpected nvidia-smi output")
		}
		idx, err := strconv.Atoi(strings.TrimSpace(f[0]))
		if err != nil {
			return nil, errors.New("unexpected nvidia-smi output")
		}
		num := func(i int) *float64 { // nil for "[N/A]"
			if v, err := strconv.ParseFloat(strings.TrimSpace(f[i]), 64); err == nil {
				return &v
			}
			return nil
		}
		out = append(out, proto.GPU{Index: idx, Name: strings.TrimSpace(f[1]), Temp: num(2), Load: num(3),
			MemUsedMB: num(4), MemTotalMB: num(5), PowerW: num(6)})
	}
	if len(out) == 0 {
		return nil, errors.New("no NVIDIA GPU found")
	}
	return out, nil
}

func parseApps(s string) map[int]float64 {
	out := map[int]float64{}
	for _, f := range parseCSV(s) {
		if len(f) != 2 {
			continue
		}
		pid, err1 := strconv.Atoi(strings.TrimSpace(f[0]))
		mb, err2 := strconv.ParseFloat(strings.TrimSpace(f[1]), 64)
		if err1 == nil && err2 == nil {
			out[pid] += mb // one row per GPU
		}
	}
	return out
}

// gpus fills the GPU part of s and returns GPU memory by PID.
func (c *Collector) gpus(s *proto.Snapshot) map[int]float64 {
	var r gpuResult
	if g, ok := c.tegraGPU(s); ok {
		// Newer Jetsons ship an nvidia-smi that reports almost nothing.
		r.gpus = []proto.GPU{g}
	} else {
		r = c.gpu.read()
		if amd := c.amdGPUs(len(r.gpus)); len(amd) > 0 {
			r.gpus, r.err = append(r.gpus, amd...), nil
		}
	}
	if r.err != nil {
		for _, m := range []string{proto.GPULoad, proto.GPUTemp, proto.GPUPower} {
			s.Unavailable[m] = r.err.Error()
		}
		return nil
	}
	s.GPUs = r.gpus
	agg := func(metric string, get func(proto.GPU) *float64, sum bool) {
		var total float64
		found := false
		for _, g := range r.gpus {
			v := get(g)
			switch {
			case v == nil:
				continue
			case sum:
				total += *v
			case !found || *v > total:
				total = *v
			}
			found = true
		}
		if found {
			s.Metrics[metric] = total
		} else {
			s.Unavailable[metric] = "not reported by the driver"
		}
	}
	agg(proto.GPULoad, func(g proto.GPU) *float64 { return g.Load }, false)
	agg(proto.GPUTemp, func(g proto.GPU) *float64 { return g.Temp }, false)
	agg(proto.GPUPower, func(g proto.GPU) *float64 { return g.PowerW }, true)
	return r.mem
}
