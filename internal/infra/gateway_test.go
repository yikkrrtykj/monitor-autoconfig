package infra

import (
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
)

func icmp(job, addr string, from, to time.Time, step time.Duration, success func(time.Time) float64, scrapeUp func(time.Time) bool, rttMs float64) []Series {
	b := func(name string, extra map[string]string) Series {
		l := map[string]string{"__name__": name, "job": job, "target_ip": addr}
		for k, v := range extra {
			l[k] = v
		}
		return Series{Labels: l}
	}
	ps, us, rs := b("probe_success", nil), b("up", nil), b("probe_icmp_duration_seconds", map[string]string{"phase": "rtt"})
	i := 0
	for at := from; !at.After(to); at = at.Add(step) {
		ok := scrapeUp == nil || scrapeUp(at)
		us.Samples = append(us.Samples, Sample{At: at, V: map[bool]float64{true: 1, false: 0}[ok]})
		if ok {
			v := success(at)
			ps.Samples = append(ps.Samples, Sample{At: at, V: v})
			if v == 1 {
				// Alternate rtt-1 / rtt+1 ms: mean rtt, stddev 1 ms.
				d := 1.0
				if i%2 == 1 {
					d = -1
				}
				rs.Samples = append(rs.Samples, Sample{At: at, V: (rttMs + d) / 1000})
				i++
			}
		}
	}
	return []Series{ps, us, rs}
}

func always(v float64) func(time.Time) float64 { return func(time.Time) float64 { return v } }

var coreGW = GatewayTarget{ID: "icmp:core", Name: "core", Kind: "core", Address: "192.0.2.50", Job: "infra-core-ping", Key: true}

func f64(v float64) *float64 { return &v }

// v1Quality mirrors the V1 shipped thresholds (.env.example 5 % / 50 ms).
var v1Quality = ICMPQuality{LossPct: f64(5), RTTMs: f64(50)}

func gw(s []Series, fetchErr map[string]string, q ICMPQuality, at time.Time) GatewayResult {
	return ComputeGateways([]GatewayTarget{coreGW}, s, fetchErr, q, nil, at)[0]
}

func TestGatewayQuality(t *testing.T) {
	s := icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, always(1), nil, 5)
	r := gw(s, nil, v1Quality, end)
	if r.State != "up" || r.Reachability != "up" || r.Quality != "good" || r.ValidSamples != 30 || r.Loss == nil || *r.Loss != 0 ||
		!near(r.RTTMeanMs, 5) || r.RTTStddevMs == nil || math.Abs(*r.RTTStddevMs-1) > 1e-9 || r.RTTms == nil {
		t.Fatalf("up: %+v", r)
	}
	// Loss from valid ICMP samples only: a third of probes fail -> over
	// the configured 5 %: degraded, still reachable.
	n := 0
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, func(at time.Time) float64 {
		n++
		if n%3 == 0 && !at.Equal(end) {
			return 0
		}
		return 1
	}, nil, 5)
	r = gw(s, nil, v1Quality, end)
	if r.Loss == nil || math.Abs(*r.Loss-10.0/30) > 1e-9 || r.State != Degraded || r.Reachability != "up" || r.QualityReason != "loss_over_threshold" {
		t.Fatalf("loss: %+v", r)
	}
	// RTT over the configured threshold: degraded.
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, always(1), nil, 80)
	if r = gw(s, nil, v1Quality, end); r.State != Degraded || r.QualityReason != "rtt_over_threshold" {
		t.Fatalf("rtt: %+v", r)
	}
	// Thresholds are never invented: without them quality is unknown.
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, always(1), nil, 5)
	if r = gw(s, nil, ICMPQuality{}, end); r.Reachability != "up" || r.Quality != Unknown || r.QualityReason != "thresholds_unconfigured" {
		t.Fatalf("no thresholds: %+v", r)
	}
	// Scrape failures are not probe failures and never loss; with half the
	// scrapes failed the coverage is too low for a loss figure.
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, always(1), func(at time.Time) bool {
		return at.Second()%4 != 2
	}, 5)
	r = gw(s, nil, v1Quality, end)
	if r.Loss != nil || r.ScrapeFailures == 0 || r.Quality != Unknown || r.QualityReason != "insufficient_coverage" || r.Reachability != "up" {
		t.Fatalf("scrape failure counted as loss: %+v", r)
	}
	// V1: the newest probe failed -> down (consecutive failures counted).
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, func(at time.Time) float64 {
		return map[bool]float64{true: 0, false: 1}[at.After(end.Add(-5*time.Second))]
	}, nil, 5)
	if r = gw(s, nil, v1Quality, end); r.State != Down || r.RTTms != nil || r.ConsecutiveFailures != 3 {
		t.Fatalf("down: %+v", r)
	}
	// Stale, no data, source error, duplicate series.
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end.Add(-30*time.Second), 2*time.Second, always(1), nil, 5)
	if r = gw(s, nil, v1Quality, end); r.State != Stale || r.RTTms != nil {
		t.Fatalf("stale: %+v", r)
	}
	if r = gw(nil, nil, v1Quality, end); r.State != Unknown || r.Loss != nil {
		t.Fatalf("no data: %+v", r)
	}
	if r = gw(nil, map[string]string{coreGW.Job: "timeout"}, v1Quality, end); r.Reason != "source_error" || r.State != Unknown {
		t.Fatalf("source error: %+v", r)
	}
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, always(1), nil, 5)
	s = append(s, s[0])
	if r = gw(s, nil, v1Quality, end); r.Reason != "duplicate_series" {
		t.Fatalf("duplicate: %+v", r)
	}
}

// B2-R04 counterexamples of the f8c01d6 gateway verdicts.
func TestGatewayCounterexamples(t *testing.T) {
	// R04-a: the exporter scrape has failed for 10 s; older successful
	// scrapes must not mask it: unknown (scrape_failed), not up.
	s := icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, always(1), func(at time.Time) bool {
		return at.Before(end.Add(-10 * time.Second))
	}, 5)
	if r := gw(s, nil, v1Quality, end); r.State != Unknown || r.Reachability != Unknown || r.ReachabilityReason != "scrape_failed" || r.SampleAt != nil {
		t.Fatalf("R04-a newest scrape failure masked: %+v", r)
	}
	// R04-b: a single valid sample proves reachability, never quality.
	s = icmp(coreGW.Job, coreGW.Address, end, end, 2*time.Second, always(1), nil, 5)
	if r := gw(s, nil, v1Quality, end); r.Reachability != "up" || r.Quality != Unknown || r.Loss != nil || r.RTTStddevMs != nil || r.RTTMeanMs != nil {
		t.Fatalf("R04-b one sample proved quality: %+v", r)
	}
	// STDDEV needs 30 RTTs: 20 valid samples -> N/A even with full loss
	// coverage of a 1 s job? (core is 2 s: 20 x 2 s / 60 s = 0.67 < 0.8).
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-38*time.Second), end, 2*time.Second, always(1), nil, 5)
	if r := gw(s, nil, v1Quality, end); r.RTTStddevMs != nil || r.Loss != nil || r.Quality != Unknown {
		t.Fatalf("insufficient samples: %+v", r)
	}
	// R04-c: a failure at -46 s, an unknown hole (failed scrapes from
	// -44 s to -4 s), then failures at -2 s and 0 s: two consecutive
	// failures, never three counted across the hole. (V1 rule: the newest
	// probe failed, so the target is down; the run is not inflated.)
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-58*time.Second), end, 2*time.Second, func(at time.Time) float64 {
		if d := end.Sub(at); d == 46*time.Second || d <= 2*time.Second {
			return 0
		}
		return 1
	}, func(at time.Time) bool { d := end.Sub(at); return d < 4*time.Second || d > 44*time.Second }, 5)
	if r := gw(s, nil, v1Quality, end); r.ConsecutiveFailures != 2 || r.State != Down || r.Loss != nil {
		t.Fatalf("R04-c consecutive failures across a hole: %+v", r)
	}
	// A hole right before the newest failures stops the count.
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-58*time.Second), end, 2*time.Second, func(at time.Time) float64 {
		return map[bool]float64{true: 0, false: 1}[end.Sub(at) <= 2*time.Second || end.Sub(at) >= 20*time.Second]
	}, func(at time.Time) bool { return end.Sub(at) != 4*time.Second }, 5)
	if r := gw(s, nil, v1Quality, end); r.ConsecutiveFailures != 2 {
		t.Fatalf("hole crossed: %+v", r)
	}
	// The newest RTT must be valid (> 0, finite).
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, always(1), nil, 5)
	s[2].Samples[len(s[2].Samples)-1].V = 0
	if r := gw(s, nil, v1Quality, end); r.RTTms != nil || r.Quality != Unknown || r.QualityReason != "newest_rtt_invalid" {
		t.Fatalf("newest rtt: %+v", r)
	}
	// Probe missing at the newest scrape: unknown, not up.
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, always(1), nil, 5)
	s[0].Samples = s[0].Samples[:len(s[0].Samples)-1]
	if r := gw(s, nil, v1Quality, end); r.Reachability != Unknown || r.ReachabilityReason != "probe_missing_at_scrape" {
		t.Fatalf("missing probe: %+v", r)
	}
	// Fresh age is max(10 s, 3 x interval): an ISP (1 s) target 9 s old
	// is fresh, 11 s old is stale.
	isp := GatewayTarget{ID: "icmp:isp", Kind: "isp_gateway", Address: "100.64.1.1", Job: "infra-isp-ping", Key: true}
	s = icmp(isp.Job, isp.Address, end.Add(-2*time.Minute), end.Add(-9*time.Second), time.Second, always(1), nil, 5)
	if r := ComputeGateways([]GatewayTarget{isp}, s, nil, v1Quality, nil, end)[0]; r.Reachability != "up" {
		t.Fatalf("9 s fresh: %+v", r)
	}
	if r := ComputeGateways([]GatewayTarget{isp}, s, nil, v1Quality, nil, end.Add(2*time.Second))[0]; r.Reachability != Stale {
		t.Fatalf("11 s stale: %+v", r)
	}
}

func TestGatewayTargetsAndQueries(t *testing.T) {
	cfg := baseConfig()
	inv := discover(Inventory{}, "192.0.2.1", end, true, nil, "", dline("192.0.2.1", 1, "电信", "100.64.1.2", "100.64.1.1"))
	inv = discover(inv, "192.0.2.11", end, true, nil, "", dline("192.0.2.11", 5, "电信", "100.64.1.2", "100.64.1.1"))
	inv = Reconcile(cfg, inv, end)
	ts := GatewayTargets([]Gateway{{ID: "icmp:x", Job: "infra-isp-ping", Key: true, GatewayFile: GatewayFile{Name: "gw", Kind: "isp_gateway", Address: "100.64.1.1"}}}, inv.Lines)
	if len(ts) != 1 {
		// The configured ISP gateway is not added twice; the member line adds nothing.
		t.Fatalf("targets %+v", ts)
	}
	ts = GatewayTargets(nil, inv.Lines)
	if len(ts) != 1 || ts[0].Origin != "isp_inventory" || ts[0].Job != "infra-isp-ping" {
		t.Fatalf("inventory gateway %+v", ts)
	}
	var many []GatewayTarget
	for i := 0; i < 450; i++ {
		many = append(many, GatewayTarget{Job: "infra-srv-ping", Address: "10.0." + strconv.Itoa(i/250) + "." + strconv.Itoa(i%250)})
	}
	qs := GatewayQueries(append(many, coreGW))
	if len(qs) != 4 {
		t.Fatalf("chunks %d", len(qs))
	}
	for _, q := range qs {
		if !strings.Contains(q.PromQL, `phase=~"|rtt"`) || !strings.HasSuffix(q.PromQL, "[60s]") || strings.Contains(q.PromQL, "http") {
			t.Fatalf("query %s", q.PromQL)
		}
	}
}
