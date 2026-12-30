package main

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The machine Dragonfly runs on, read from /proc and /sys, which show the whole
// machine even inside a container. On a cloud host that is the virtual machine
// around it.
type hostReading struct {
	CPU       float64 // % of all CPUs, since the previous reading
	HasCPU    bool
	Threads   int
	MemUsed   uint64
	MemTotal  uint64
	DiskUsed  uint64
	DiskTotal uint64
	Temp      float64 // °C; 0: no sensor
}

type hostMeter struct {
	proc, sys, disk string
	mu              sync.Mutex
	busy, total     uint64
	last            hostReading
	at              time.Time
}

var host = &hostMeter{proc: "/proc", sys: "/sys", disk: "/"}

// read measures now. The first CPU reading has nothing to compare with.
func (h *hostMeter) read() hostReading {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := hostReading{Threads: runtime.NumCPU()}
	if busy, total, ok := cpuTimes(filepath.Join(h.proc, "stat")); ok {
		if h.total > 0 && total > h.total && busy >= h.busy {
			r.CPU, r.HasCPU = float64(busy-h.busy)/float64(total-h.total)*100, true
		}
		h.busy, h.total = busy, total
	}
	r.MemUsed, r.MemTotal = memoryNow(filepath.Join(h.proc, "meminfo"))
	var fs syscall.Statfs_t
	if syscall.Statfs(h.disk, &fs) == nil {
		size := uint64(fs.Bsize)
		used := (fs.Blocks - fs.Bfree) * size
		r.DiskUsed, r.DiskTotal = used, used+fs.Bavail*size // as df counts it
	}
	r.Temp = cpuTemperature(h.sys)
	h.last, h.at = r, time.Now()
	return r
}

func (h *hostMeter) latest() (hostReading, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last, !h.at.IsZero()
}

func cpuTimes(path string) (busy, total uint64, ok bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	line, _, _ := strings.Cut(string(raw), "\n")
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, false
	}
	for i, f := range fields[1:] {
		if i >= 8 { // guest time is already part of user time
			break
		}
		n, _ := strconv.ParseUint(f, 10, 64)
		total += n
		if i != 3 && i != 4 { // idle, iowait
			busy += n
		}
	}
	return busy, total, total > 0
}

func memoryNow(path string) (used, total uint64) {
	raw, _ := os.ReadFile(path)
	values := map[string]uint64{}
	for _, line := range strings.Split(string(raw), "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if fields := strings.Fields(rest); ok && len(fields) > 0 {
			n, _ := strconv.ParseUint(fields[0], 10, 64)
			values[key] = n * 1024
		}
	}
	total = values["MemTotal"]
	if free := values["MemAvailable"]; free <= total {
		used = total - free
	}
	return used, total
}

// cpuTemperature is the hottest reading of the processor's own sensor.
func cpuTemperature(sys string) float64 {
	hottest := func(paths []string) float64 {
		top := 0.0
		for _, p := range paths {
			raw, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			if n, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64); err == nil && n > 0 && n < 150000 {
				top = math.Max(top, n/1000)
			}
		}
		return top
	}
	named := func(pattern string, names ...string) (dirs []string) {
		paths, _ := filepath.Glob(filepath.Join(sys, pattern))
		for _, p := range paths {
			raw, _ := os.ReadFile(p)
			if contains(names, strings.TrimSpace(string(raw))) {
				dirs = append(dirs, filepath.Dir(p))
			}
		}
		return dirs
	}
	for _, dir := range named("class/hwmon/hwmon*/name", "coretemp", "k10temp", "zenpower", "cpu_thermal", "soc_thermal") {
		paths, _ := filepath.Glob(filepath.Join(dir, "temp*_input"))
		if t := hottest(paths); t > 0 {
			return t
		}
	}
	for _, dir := range named("class/thermal/thermal_zone*/type", "x86_pkg_temp", "cpu-thermal", "cpu_thermal", "soc-thermal") {
		if t := hottest([]string{filepath.Join(dir, "temp")}); t > 0 {
			return t
		}
	}
	return 0
}
