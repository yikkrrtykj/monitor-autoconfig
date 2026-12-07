package infra

import (
	"testing"
	"time"
)

// merge joins the per-metric series of two icmp() ranges.
func merge(a, b []Series) []Series {
	out := make([]Series, len(a))
	for i := range a {
		out[i] = Series{Labels: a[i].Labels, Samples: append(append([]Sample(nil), a[i].Samples...), b[i].Samples...)}
	}
	return out
}

// TestGatewayMixedCadenceCoverage (V2.0-D F02): coverage is the time valid
// probes cover, each at most MaxProbeGap, so a window that mixes the V1
// 5 s and the F02 2 s player cadence is measured correctly, a slower
// cadence than a job's own is never inflated into coverage, and holes are
// never coverage.
func TestGatewayMixedCadenceCoverage(t *testing.T) {
	player := GatewayTarget{ID: "p", Name: "p", Kind: "player", Address: "10.9.1.11", Job: PlayerPingJob, Key: false}
	at := end
	one := func(tg GatewayTarget, s []Series, iv map[string]time.Duration) GatewayResult {
		return ComputeGateways([]GatewayTarget{tg}, s, nil, v1Quality, iv, at)[0]
	}
	if g := MaxProbeGap(PlayerPingJob, nil); g != 7500*time.Millisecond {
		t.Fatalf("player gap cap %s", g)
	}
	if g := MaxProbeGap("infra-core-ping", nil); g != 3*time.Second {
		t.Fatalf("core gap cap %s", g)
	}
	if d := JobInterval(PlayerPingJob, nil); d != 2*time.Second {
		t.Fatalf("player default interval %s", d)
	}

	// 1. First half of the 300 s window at 5 s, second half at 2 s, every
	// probe answered: full coverage, zero loss, RTT statistics.
	mid := at.Add(-150 * time.Second)
	mixed := merge(icmp(player.Job, player.Address, at.Add(-300*time.Second), mid.Add(-time.Second), 5*time.Second, always(1), nil, 5),
		icmp(player.Job, player.Address, mid, at, 2*time.Second, always(1), nil, 5))
	r := one(player, mixed, nil)
	if r.Coverage < 0.99 || r.Loss == nil || *r.Loss != 0 || r.Quality != "good" || r.RTTMeanMs == nil {
		t.Fatalf("mixed 5 s / 2 s: %+v", r)
	}
	// Count x 2 s (the old rule) would report 105 x 2 / 300 = 0.70 here
	// and drop the loss; count x 5 s would claim 1.75.
	if r.ValidSamples != 105 {
		t.Fatalf("premise: %d samples", r.ValidSamples)
	}

	// 2. A V1 stack at 5 s with every fifth probe lost: loss 20 %,
	// measured (not unknown).
	n := 0
	lossy := icmp(player.Job, player.Address, at.Add(-300*time.Second), at, 5*time.Second, func(time.Time) float64 {
		n++
		if n%5 == 0 {
			return 0
		}
		return 1
	}, func(x time.Time) bool { return true }, 5)
	r = one(player, lossy, nil)
	if r.Loss == nil || *r.Loss < 0.19 || *r.Loss > 0.21 || r.Quality != Degraded {
		t.Fatalf("5 s loss: %+v", r)
	}

	// 3. An infrastructure job (2 s) scraped only every 5 s is missing
	// samples: each probe covers at most 3 s, coverage 0.6, loss unknown.
	core := coreGW
	slow := icmp(core.Job, core.Address, at.Add(-60*time.Second), at, 5*time.Second, always(1), nil, 5)
	r = one(core, slow, nil)
	if r.Coverage > 0.65 || r.Coverage < 0.55 || r.Loss != nil || r.QualityReason != "insufficient_coverage" {
		t.Fatalf("slow infra cadence inflated: %+v", r)
	}

	// 4. A 60 s hole in a 2 s player stream: the hole is not coverage.
	holed := merge(icmp(player.Job, player.Address, at.Add(-300*time.Second), at.Add(-120*time.Second), 2*time.Second, always(1), nil, 5),
		icmp(player.Job, player.Address, at.Add(-60*time.Second), at, 2*time.Second, always(1), nil, 5))
	r = one(player, holed, nil)
	// 180 s + 60 s of probes, the first probe after the hole covers only
	// the 7.5 s cap of the 60 s gap.
	if want := (180.0 + 60 + 7.5) / 300; r.Coverage > want+0.01 || r.Coverage < want-0.02 {
		t.Fatalf("hole coverage %.3f, want about %.3f", r.Coverage, want)
	}

	// 5. Consecutive failures are counted across the slower cadence, but
	// not across a hole longer than the cap.
	fails := merge(icmp(player.Job, player.Address, at.Add(-300*time.Second), at.Add(-31*time.Second), 5*time.Second, always(1), nil, 5),
		icmp(player.Job, player.Address, at.Add(-30*time.Second), at, 5*time.Second, always(0), nil, 5))
	r = one(player, fails, nil)
	if r.ConsecutiveFailures != 7 || r.Reachability != Down {
		t.Fatalf("5 s consecutive failures: %+v", r)
	}
	gap := merge(icmp(player.Job, player.Address, at.Add(-300*time.Second), at.Add(-40*time.Second), 2*time.Second, always(0), nil, 5),
		icmp(player.Job, player.Address, at.Add(-10*time.Second), at, 2*time.Second, always(0), nil, 5))
	r = one(player, gap, nil)
	if r.ConsecutiveFailures != 6 {
		t.Fatalf("failures counted across a hole: %d", r.ConsecutiveFailures)
	}

	// 6. A configured interval wins over the default.
	r = one(player, mixed, map[string]time.Duration{PlayerPingJob: 5 * time.Second})
	if r.IntervalSeconds != 5 || r.Coverage < 0.99 {
		t.Fatalf("configured interval: %+v", r)
	}
}
