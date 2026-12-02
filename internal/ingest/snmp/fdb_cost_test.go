package snmp

import (
	"fmt"
	"os"
	"runtime"
	"sort"
	"testing"
	"time"
)

// TestFDBDefaultLimitsCost fills the cache to its default bounds (many
// devices with large tables in several Workspaces) and reports memory,
// update and lookup cost, the longest lock hold, Workspace fairness and
// expiry. Enable with MONITOR_V2_B1_PERF=1.
func TestFDBDefaultLimitsCost(t *testing.T) {
	if os.Getenv("MONITOR_V2_B1_PERF") != "1" {
		t.Skip("set MONITOR_V2_B1_PERF=1")
	}
	limits := DefaultFDBLimits()
	c := NewFDBCache(limits, 15*time.Minute)
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	table := func(dev, n int) []FDBEntry {
		out := make([]FDBEntry, n)
		for i := range out {
			out[i] = FDBEntry{MAC: fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", dev>>8, dev&0xff, i>>16, (i>>8)&0xff, i&0xff), FDBID: 40, IfIndex: 1 + i%48}
		}
		return out
	}
	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	// 4 Workspaces; the first ("greedy") tries 600 devices × 2000 entries =
	// 1.2 M; the others 150 devices × 1000 each.
	var upd []time.Duration
	dev := 0
	fill := func(ws string, devices, entries int) {
		for d := 0; d < devices; d++ {
			dev++
			tb := table(dev, entries)
			st := time.Now()
			c.Update(ws, fmt.Sprintf("10.%d.%d.%d", dev>>16, (dev>>8)&0xff, dev&0xff),
				FDBAttribution{DeviceID: fmt.Sprint("d", dev), Epoch: "sb-1", Confirmed: true}, t0, tb, true)
			upd = append(upd, time.Since(st))
		}
	}
	fill("ws-greedy", 600, 2000)
	for _, ws := range []string{"ws-b", "ws-c", "ws-d"} {
		fill(ws, 150, 1000)
	}
	// Second round: every switch is read again (complete tables); a
	// Workspace over its fair share shrinks, so a late Workspace fits.
	t0 = t0.Add(time.Minute)
	dev = 0
	fill("ws-greedy", 600, 2000)
	for _, ws := range []string{"ws-b", "ws-c", "ws-d"} {
		fill(ws, 150, 1000)
	}
	runtime.GC()
	runtime.ReadMemStats(&m1)
	st := c.Stats()
	var lk []time.Duration
	for i := 0; i < 20000; i++ {
		mac := table(1+i%dev, 1+i%500)[i%500%len(table(1+i%dev, 1+i%500))].MAC
		s := time.Now()
		c.Lookup("ws-b", mac, t0)
		lk = append(lk, time.Since(s))
	}
	sort.Slice(upd, func(a, b int) bool { return upd[a] < upd[b] })
	sort.Slice(lk, func(a, b int) bool { return lk[a] < lk[b] })
	heap := float64(m1.HeapInuse-m0.HeapInuse) / (1 << 20)
	t.Logf("B1-R FDB default limits: devices=%d entries=%d per_ws=%v truncated_ws=%d truncated_global=%d rejected=%d heap=%.1fMB (%.0f B/entry) update_p50=%s update_p99=%s lookup_p50=%s lookup_p99=%s lookup_max_lock=%dµs",
		st.Devices, st.Entries, st.Workspaces, st.Counters.TruncatedWorkspace, st.Counters.TruncatedGlobal, st.Counters.Rejected, heap,
		heap*(1<<20)/float64(max(st.Entries, 1)), upd[len(upd)/2], upd[len(upd)*99/100], lk[len(lk)/2], lk[len(lk)*99/100], st.Counters.LookupMaxHeldMicros)
	if st.Entries > limits.MaxEntries || st.Workspaces["ws-greedy"] > limits.MaxEntries/4 {
		t.Fatalf("bounds exceeded: %+v", st)
	}
	for _, ws := range []string{"ws-b", "ws-c", "ws-d"} {
		if st.Workspaces[ws] == 0 {
			t.Fatalf("workspace %s starved by ws-greedy: %v", ws, st.Workspaces)
		}
	}
	s := time.Now()
	c.Expire(t0.Add(time.Hour))
	if st := c.Stats(); st.Entries != 0 || st.Devices != 0 {
		t.Fatalf("expiry left %+v", st)
	}
	t.Logf("B1-R FDB expiry of the full cache: %s", time.Since(s))
}
