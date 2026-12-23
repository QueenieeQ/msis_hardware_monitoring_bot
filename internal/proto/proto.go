// Package proto defines the messages exchanged by agents and the master.
package proto

import "time"

// Message types.
const (
	Telemetry  = "telemetry"
	StatusReq  = "status_req"
	StatusResp = "status_resp"
)

// Metric names usable in alert rules.
const (
	CPULoad    = "cpu_load"     // percent of all cores
	CPUTemp    = "cpu_temp"     // °C, hottest package
	CPUPower   = "cpu_power"    // W, sum of CPU packages
	GPULoad    = "gpu_load"     // percent, busiest GPU
	GPUTemp    = "gpu_temp"     // °C, hottest GPU
	GPUPower   = "gpu_power"    // W, sum of GPUs
	BoardPower = "board_power"  // W, whole-board input rail (Jetson)
	NVMeTemp   = "nvme_temp"    // °C, hottest drive
	BoardTemp  = "board_temp"   // °C
	MemUsed    = "mem_used"     // percent
	DiskUsed   = "disk_used"    // percent, fullest filesystem
	LoadPerCPU = "load_per_cpu" // 1-minute load average / CPU count
	Offline    = "offline"      // synthetic, evaluated by the master
)

// Metrics lists every valid metric name.
var Metrics = []string{CPULoad, CPUTemp, CPUPower, GPULoad, GPUTemp, GPUPower, BoardPower,
	NVMeTemp, BoardTemp, MemUsed, DiskUsed, LoadPerCPU, Offline}

// Message is the envelope for everything on the wire.
type Message struct {
	Type     string    `json:"type"`
	ID       string    `json:"id,omitempty"`
	Snapshot *Snapshot `json:"snapshot,omitempty"`
}

// Snapshot is one reading of a machine. A metric that could not be read is
// absent from Metrics and has a reason in Unavailable; it is never zero.
type Snapshot struct {
	Time        time.Time          `json:"time"`
	Interval    float64            `json:"interval_s"`
	Hostname    string             `json:"hostname"`
	Model       string             `json:"model,omitempty"` // boards such as Raspberry Pi and Jetson
	CPUs        int                `json:"cpus"`
	Load        []float64          `json:"load,omitempty"` // 1, 5, 15 min
	Metrics     map[string]float64 `json:"metrics"`
	Unavailable map[string]string  `json:"unavailable,omitempty"`
	Temps       []Temp             `json:"temps,omitempty"`
	GPUs        []GPU              `json:"gpus,omitempty"`
	Disks       []Disk             `json:"disks,omitempty"`
	TopCPU      []Proc             `json:"top_cpu,omitempty"`
	TopMem      []Proc             `json:"top_mem,omitempty"`
	TopGPU      []Proc             `json:"top_gpu,omitempty"`
}

type Temp struct {
	Chip    string  `json:"chip"`
	Label   string  `json:"label"`
	Celsius float64 `json:"celsius"`
}

// GPU fields are nil when the driver does not report them.
type GPU struct {
	Index      int      `json:"index"`
	Name       string   `json:"name"`
	Temp       *float64 `json:"temp,omitempty"`
	Load       *float64 `json:"load,omitempty"`
	MemUsedMB  *float64 `json:"mem_used_mb,omitempty"`
	MemTotalMB *float64 `json:"mem_total_mb,omitempty"`
	PowerW     *float64 `json:"power_w,omitempty"`
}

type Disk struct {
	Mount   string  `json:"mount"`
	UsedPct float64 `json:"used_pct"`
	FreeGB  float64 `json:"free_gb"`
}

type Proc struct {
	PID      int     `json:"pid"`
	Name     string  `json:"name"`
	CPU      float64 `json:"cpu"` // percent of one core
	MemMB    float64 `json:"mem_mb"`
	GPUMemMB float64 `json:"gpu_mem_mb,omitempty"`
}
