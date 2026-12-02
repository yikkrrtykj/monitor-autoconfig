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

func TestGatewayQuality(t *testing.T) {
	s := icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, always(1), nil, 5)
	r := ComputeGateways([]GatewayTarget{coreGW}, s, nil, end)[0]
	if r.State != "up" || r.ValidSamples != 30 || r.Loss == nil || *r.Loss != 0 || !near(r.RTTMeanMs, 5) || r.RTTStddevMs == nil || math.Abs(*r.RTTStddevMs-1) > 1e-9 {
		t.Fatalf("up: %+v", r)
	}
	// Loss from valid ICMP samples only: a third of probes fail.
	n := 0
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, func(at time.Time) float64 {
		n++
		if n%3 == 0 && !at.Equal(end) {
			return 0
		}
		return 1
	}, nil, 5)
	r = ComputeGateways([]GatewayTarget{coreGW}, s, nil, end)[0]
	if r.Loss == nil || math.Abs(*r.Loss-10.0/30) > 1e-9 || r.State != "up" {
		t.Fatalf("loss: %+v", r)
	}
	// Scrape failures are not probe failures and never loss.
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, always(1), func(at time.Time) bool {
		return at.Second()%4 != 0
	}, 5)
	r = ComputeGateways([]GatewayTarget{coreGW}, s, nil, end)[0]
	if r.Loss == nil || *r.Loss != 0 || r.ScrapeFailures == 0 || r.ValidSamples >= 30 {
		t.Fatalf("scrape failure counted as loss: %+v", r)
	}
	// Down needs consecutive failures; one failure is lossy.
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, func(at time.Time) float64 {
		return map[bool]float64{true: 0, false: 1}[at.After(end.Add(-5*time.Second))]
	}, nil, 5)
	if r = ComputeGateways([]GatewayTarget{coreGW}, s, nil, end)[0]; r.State != "down" || r.RTTms != nil {
		t.Fatalf("down: %+v", r)
	}
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, func(at time.Time) float64 {
		return map[bool]float64{true: 0, false: 1}[at.Equal(end)]
	}, nil, 5)
	if r = ComputeGateways([]GatewayTarget{coreGW}, s, nil, end)[0]; r.State != "lossy" {
		t.Fatalf("lossy: %+v", r)
	}
	// Stale, no data, source error, duplicate series.
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end.Add(-30*time.Second), 2*time.Second, always(1), nil, 5)
	if r = ComputeGateways([]GatewayTarget{coreGW}, s, nil, end)[0]; r.State != "stale" || r.RTTms != nil {
		t.Fatalf("stale: %+v", r)
	}
	if r = ComputeGateways([]GatewayTarget{coreGW}, nil, nil, end)[0]; r.State != "unknown" || r.Loss != nil {
		t.Fatalf("no data: %+v", r)
	}
	if r = ComputeGateways([]GatewayTarget{coreGW}, nil, map[string]string{coreGW.Job: "timeout"}, end)[0]; r.Reason != "source_error" || r.State != "unknown" {
		t.Fatalf("source error: %+v", r)
	}
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Minute), end, 2*time.Second, always(1), nil, 5)
	s = append(s, s[0])
	if r = ComputeGateways([]GatewayTarget{coreGW}, s, nil, end)[0]; r.Reason != "duplicate_series" {
		t.Fatalf("duplicate: %+v", r)
	}
	// Fewer than three valid samples: no loss figure.
	s = icmp(coreGW.Job, coreGW.Address, end.Add(-2*time.Second), end, 2*time.Second, always(0), nil, 5)
	if r = ComputeGateways([]GatewayTarget{coreGW}, s, nil, end)[0]; r.Loss != nil || r.ValidSamples != 2 {
		t.Fatalf("insufficient: %+v", r)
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
