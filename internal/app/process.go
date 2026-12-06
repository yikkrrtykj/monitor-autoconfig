package app

import (
	"bufio"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// processStats is the Go process part of System Health. A value that the
// platform does not provide is null with the reason in Unavailable, never 0.
type processStats struct {
	HeapAllocBytes uint64   `json:"heap_alloc_bytes"`
	HeapSysBytes   uint64   `json:"heap_sys_bytes"`
	GCCycles       uint32   `json:"gc_cycles"`
	Goroutines     int      `json:"goroutines"`
	RSSBytes       *int64   `json:"rss_bytes"`
	CPUUserSec     *float64 `json:"cpu_user_seconds"`
	CPUSystemSec   *float64 `json:"cpu_system_seconds"`
	// CPUPercent is the process CPU over the last health interval (both
	// modes, one core = 100); null on the first sample.
	CPUPercent  *float64 `json:"cpu_percent"`
	Unavailable []string `json:"unavailable,omitempty"`
}

type cpuSample struct {
	at  time.Time
	sec float64
}

// readProcess samples the process; prev is the previous CPU sample.
func readProcess(prev *cpuSample, now time.Time) processStats {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	ps := processStats{HeapAllocBytes: ms.HeapAlloc, HeapSysBytes: ms.HeapSys, GCCycles: ms.NumGC, Goroutines: runtime.NumGoroutine()}
	if rss, ok := readRSS(); ok {
		ps.RSSBytes = &rss
	} else {
		ps.Unavailable = append(ps.Unavailable, "rss_bytes: /proc/self/status not readable")
	}
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err == nil {
		u := float64(ru.Utime.Sec) + float64(ru.Utime.Usec)/1e6
		s := float64(ru.Stime.Sec) + float64(ru.Stime.Usec)/1e6
		ps.CPUUserSec, ps.CPUSystemSec = &u, &s
		if prev != nil && !prev.at.IsZero() {
			if dt := now.Sub(prev.at).Seconds(); dt > 0 {
				pct := (u + s - prev.sec) / dt * 100
				ps.CPUPercent = &pct
			}
		}
		if prev != nil {
			*prev = cpuSample{at: now, sec: u + s}
		}
	} else {
		ps.Unavailable = append(ps.Unavailable, "cpu: getrusage failed")
	}
	return ps
}

func readRSS() (int64, bool) {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fs := strings.Fields(line)
		if len(fs) < 2 {
			return 0, false
		}
		kb, err := strconv.ParseInt(fs[1], 10, 64)
		if err != nil {
			return 0, false
		}
		return kb * 1024, true
	}
	return 0, false
}
