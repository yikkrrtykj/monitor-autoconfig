package ping

import (
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
)

// probes builds up / probe_success / rtt series with the given labels
// every step over [from, to].
func probes(labels map[string]string, from, to time.Time, step time.Duration, ok func(time.Time) float64, scrape func(time.Time) bool, rttMs float64) []infra.Series {
	mk := func(name string, extra map[string]string) infra.Series {
		l := map[string]string{"__name__": name}
		for k, v := range labels {
			l[k] = v
		}
		for k, v := range extra {
			l[k] = v
		}
		return infra.Series{Labels: l}
	}
	us, ps, rs := mk("up", nil), mk("probe_success", nil), mk("probe_icmp_duration_seconds", map[string]string{"phase": "rtt"})
	for at := from; !at.After(to); at = at.Add(step) {
		up := scrape == nil || scrape(at)
		us.Samples = append(us.Samples, infra.Sample{At: at, V: map[bool]float64{true: 1, false: 0}[up]})
		if up {
			v := ok(at)
			ps.Samples = append(ps.Samples, infra.Sample{At: at, V: v})
			if v == 1 {
				rs.Samples = append(rs.Samples, infra.Sample{At: at, V: rttMs / 1000})
			}
		}
	}
	return []infra.Series{us, ps, rs}
}

func always(float64) func(time.Time) float64 { return func(time.Time) float64 { return 1 } }

func byKey(rs []Result) map[string]Result {
	m := map[string]Result{}
	for _, r := range rs {
		m[r.Key] = r
	}
	return m
}

func TestComputeUsesV1LabelsPerJob(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	var series []infra.Series
	// Infra: target_ip carries the address, instance the display name.
	series = append(series, probes(map[string]string{"job": "infra-core-ping", "target_ip": "10.0.0.1", "instance": "core-1"}, now.Add(-70*time.Second), now, 2*time.Second, always(1), nil, 3)...)
	// Player: instance is the address (V1 relabel), no target_ip.
	series = append(series, probes(map[string]string{"job": "player-ping", "instance": "10.9.1.11", "team": "1", "seat": "1"}, now.Add(-310*time.Second), now, 5*time.Second, always(1), nil, 12)...)
	// Custom: instance is the custom id, target_ip the address. Another
	// custom id probing the same address must not be mixed in.
	cid := "6f1c2a3b-1111-4222-8333-444455556666"
	other := "6f1c2a3b-1111-4222-8333-777788889999"
	series = append(series, probes(map[string]string{"job": "custom-ping", "target_ip": "8.8.8.8", "instance": cid, "custom_id": cid}, now.Add(-70*time.Second), now, 2*time.Second, always(1), nil, 20)...)
	series = append(series, probes(map[string]string{"job": "custom-ping", "target_ip": "8.8.8.8", "instance": other, "custom_id": other}, now.Add(-70*time.Second), now, 2*time.Second, func(time.Time) float64 { return 0 }, nil, 0)...)
	// AP: down, but never infrastructure counted.
	series = append(series, probes(map[string]string{"job": "infra-ap-ping", "target_ip": "10.5.0.7"}, now.Add(-310*time.Second), now, 5*time.Second, func(time.Time) float64 { return 0 }, nil, 0)...)
	// ISP: newest scrape failed -> Unknown, not loss / down.
	series = append(series, probes(map[string]string{"job": "infra-isp-ping", "target_ip": "100.1.1.1"}, now.Add(-70*time.Second), now, time.Second, always(1),
		func(at time.Time) bool { return at.Before(now) }, 5)...)

	in := Input{Series: series, LossPct: 5, RTTMs: 50, Targets: []Target{
		{Key: "infra-core-ping|10.0.0.1", Job: "infra-core-ping", Category: CategoryLAN, Group: GroupCore, Name: "core-1", Address: "10.0.0.1", Scope: "ok"},
		{Key: "player-ping|10.9.1.11", Job: "player-ping", Category: CategoryPlayer, Group: GroupPlayer, Name: "T1-1", Address: "10.9.1.11", Scope: "ok", Team: 1, Seat: 1},
		{Key: "custom:" + cid + ":1", Job: "custom-ping", Category: CategoryCustom, Group: GroupCustom, Name: "dns", Address: "8.8.8.8", CustomID: cid, Generation: 1, Scope: "ok"},
		{Key: "infra-ap-ping|10.5.0.7", Job: "infra-ap-ping", Category: CategoryAP, Group: GroupAP, Name: "ap", Address: "10.5.0.7", Scope: "ok"},
		{Key: "infra-isp-ping|100.1.1.1", Job: "infra-isp-ping", Category: CategoryISP, Group: GroupISP, Name: "isp", Address: "100.1.1.1", Scope: "ok"},
	}}
	got := byKey(Compute(in, now))
	if r := got["infra-core-ping|10.0.0.1"]; r.State != "up" || !r.InfraCounted || len(r.Trend) == 0 {
		t.Fatalf("core: %+v", r)
	}
	// F02: players default to 2 s; a stack still probing every 5 s (V1)
	// is measured by the time its probes cover (coverage 1, loss known).
	if r := got["player-ping|10.9.1.11"]; r.State != "up" || r.InfraCounted || r.WindowSeconds != 300 || r.IntervalSeconds != 2 || r.Coverage != 1 || r.Loss == nil {
		t.Fatalf("player: %+v", r)
	}
	if r := got["custom:"+cid+":1"]; r.State != "up" || r.InfraCounted || r.RTTms == nil || *r.RTTms != 20 {
		t.Fatalf("custom must use its own id only: %+v", r)
	}
	if r := got["infra-ap-ping|10.5.0.7"]; r.State != "down" || r.InfraCounted || r.WindowSeconds != 300 {
		t.Fatalf("ap: %+v", r)
	}
	if r := got["infra-isp-ping|100.1.1.1"]; r.State != "unknown" || r.Reason != "scrape_failed" {
		t.Fatalf("isp scrape failure must be unknown: %+v", r)
	}
	groups, an := Summarize(Compute(in, now))
	if groups[0].Group != GroupCore || an[0].State != "down" {
		t.Fatalf("summary order: %+v %+v", groups, an)
	}
}

func TestComputeGenerationNeverInheritsSamples(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	cid := "6f1c2a3b-1111-4222-8333-444455556666"
	// The address failed until 20 s ago; a new generation started 10 s ago.
	series := probes(map[string]string{"job": "custom-ping", "target_ip": "8.8.8.8", "instance": cid, "custom_id": cid}, now.Add(-70*time.Second), now, 2*time.Second,
		func(at time.Time) float64 {
			if at.Before(now.Add(-20 * time.Second)) {
				return 0
			}
			return 1
		}, nil, 7)
	tgt := Target{Key: "custom:" + cid + ":2", Job: "custom-ping", Category: CategoryCustom, Group: GroupCustom, Address: "8.8.8.8", CustomID: cid, Generation: 2,
		NotBefore: now.Add(-10 * time.Second), Scope: "ok"}
	r := Compute(Input{Series: series, LossPct: 5, RTTMs: 50, Targets: []Target{tgt}}, now)[0]
	for _, p := range r.Trend {
		if !p.OK {
			t.Fatalf("old generation failure leaked into trend: %+v", r.Trend)
		}
	}
	if r.Loss != nil && *r.Loss != 0 {
		t.Fatalf("loss inherited from another generation: %v", *r.Loss)
	}
	if r.ConsecutiveFailures != 0 {
		t.Fatalf("failures inherited: %+v", r)
	}
}

func TestCatalogOrderAndStage(t *testing.T) {
	if !NaturalLess("sw2", "sw10") || NaturalLess("sw10", "sw2") || !NaturalLess("A1", "a2") {
		t.Fatal("natural order")
	}
	if !IsStage("Dist-WuTai-01", DefaultStageTerms) || !IsStage("舞台交换机", DefaultStageTerms) || IsStage("dist-01", DefaultStageTerms) {
		t.Fatal("stage terms")
	}
	for _, c := range []string{CategoryAP, CategoryPlayer, CategoryCustom} {
		if InfraCounted(c) {
			t.Fatalf("%s must never be infra counted", c)
		}
	}
	rs := []Result{{Target: Target{Job: "custom-ping", Name: "a"}}, {Target: Target{Job: "infra-core-ping", Name: "core10"}}, {Target: Target{Job: "infra-core-ping", Name: "core9"}}}
	SortTargets(rs)
	if rs[0].Name != "core9" || rs[1].Name != "core10" || rs[2].Job != "custom-ping" {
		t.Fatalf("order %+v", rs)
	}
}
