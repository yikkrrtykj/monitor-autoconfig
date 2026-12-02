package infra

import (
	"strings"
	"testing"
	"time"
)

func res(metric, job, addr string, extra map[string]string, samples []Sample) Series {
	l := map[string]string{"__name__": metric, "job": job, "target_ip": addr}
	for k, v := range extra {
		l[k] = v
	}
	return Series{Labels: l, Samples: samples}
}

func every(step time.Duration, from, to time.Time, f func(time.Time) float64) []Sample {
	return gen(from, to, step, func(at time.Time) (float64, bool) { return f(at), true })
}

func TestResources(t *testing.T) {
	a := "192.0.2.60"
	rs := []Resource{{ID: "res:" + a, ResourceFile: ResourceFile{Name: "core", Address: a, Vendor: "cisco"}},
		{ID: "res:192.0.2.61", ResourceFile: ResourceFile{Name: "hs", Address: "192.0.2.61", Vendor: "hillstone"}}}
	from := end.Add(-10 * time.Minute)
	c := func(v float64) func(time.Time) float64 { return func(time.Time) float64 { return v } }
	series := []Series{
		res("cpmCPUTotal5minRev", ResourceJob, a, map[string]string{"cpmCPUTotalIndex": "1"}, every(2*time.Minute, from, end, c(12))),
		res("cpmCPUTotal5minRev", ResourceJob, a, map[string]string{"cpmCPUTotalIndex": "2"}, every(2*time.Minute, from, end, c(40))),
		res("ciscoMemoryPoolUsed", ResourceJob, a, map[string]string{"ciscoMemoryPoolType": "1"}, every(2*time.Minute, from, end, c(300))),
		res("ciscoMemoryPoolFree", ResourceJob, a, map[string]string{"ciscoMemoryPoolType": "1"}, every(2*time.Minute, from, end, c(700))),
		// The I/O pool is not mixed into the processor fraction.
		res("ciscoMemoryPoolUsed", ResourceJob, a, map[string]string{"ciscoMemoryPoolType": "2"}, every(2*time.Minute, from, end, c(999))),
		res("sysUpTime", UptimeJob, a, nil, every(10*time.Minute, from, end, c(360000))),
		res("ifInErrors", ErrorsJob, a, map[string]string{"ifIndex": "1"}, every(30*time.Second, from, end, func(at time.Time) float64 { return float64(at.Unix() / 60) })),
		res("ifInErrors", ErrorsJob, a, map[string]string{"ifIndex": "2"}, every(30*time.Second, from, end, c(5))),
		// A counter reset is not an increase.
		res("ifInDiscards", ErrorsJob, a, map[string]string{"ifIndex": "2"}, every(30*time.Second, from, end, func(at time.Time) float64 {
			if at.After(end.Add(-time.Minute)) {
				return 0
			}
			return 100
		})),
	}
	out := ComputeResources(rs, series, nil, end)
	d := out[0]
	if !near(d.CPUPercent.Value, 40) || d.CPUCount != 2 || !near(d.MemoryUsedFraction.Value, 0.3) || !near(d.UptimeSeconds.Value, 3600) {
		t.Fatalf("cisco: %+v", d)
	}
	if !near(d.ErrorPorts.Value, 1) || !near(d.DiscardPorts.Value, 0) || d.Stack.State != "unsupported" {
		t.Fatalf("errors: %+v / %+v", d.ErrorPorts, d.DiscardPorts)
	}
	if h := out[1]; h.CPUPercent.State != "unsupported" || h.CPUPercent.Value != nil || h.MemoryUsedFraction.State != "unsupported" {
		t.Fatalf("non-cisco: %+v", h)
	}
	// Stale CPU, missing processor pool, source error: never a value.
	late := end.Add(10 * time.Minute)
	if d := ComputeResources(rs[:1], series, nil, late)[0]; d.CPUPercent.Value != nil || d.CPUPercent.State != "stale" || d.MemoryUsedFraction.Value != nil {
		t.Fatalf("stale: %+v", d)
	}
	if d := ComputeResources(rs[:1], series[:2], nil, end)[0]; d.MemoryUsedFraction.Reason != "processor_pool_missing" || d.UptimeSeconds.State != "unknown" || d.ErrorPorts.State != "unknown" {
		t.Fatalf("missing: %+v", d)
	}
	if d := ComputeResources(rs[:1], nil, map[string]string{ResourceJob: "timeout"}, end)[0]; d.CPUPercent.Reason != "source_error" {
		t.Fatalf("source error: %+v", d)
	}
	qs := ResourceQueries(rs)
	if len(qs) != 3 || strings.Contains(strings.Join([]string{qs[0].PromQL, qs[1].PromQL, qs[2].PromQL}, " "), "192.0.2.61") {
		t.Fatalf("queries %+v", qs)
	}
}
