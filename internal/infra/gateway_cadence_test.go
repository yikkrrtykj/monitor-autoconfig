package infra

import (
	"math"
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

// dropSamples filters out timestamps where keep(at) returns false.
func dropSamples(in []Series, keep func(time.Time) bool) []Series {
	out := make([]Series, len(in))
	for i := range in {
		var ss []Sample
		for _, s := range in[i].Samples {
			if keep(s.At) {
				ss = append(ss, s)
			}
		}
		out[i] = Series{Labels: in[i].Labels, Samples: ss}
	}
	return out
}

// TestGatewayMixedCadenceCoverage (D-F02 / D-R06): coverage measures time
// actually covered by valid probes at their active/sustained cadence.
// Missing scrapes (4 s, 6 s, longer holes) on a 2 s stream never inherit V1's
// 5 s MaxProbeGap (7.5 s) and never inflate into confirmed coverage.
func TestGatewayMixedCadenceCoverage(t *testing.T) {
	player := GatewayTarget{ID: "p", Name: "p", Kind: "player", Address: "10.9.1.11", Job: PlayerPingJob, Key: false}
	at := end
	one := func(tg GatewayTarget, s []Series, iv map[string]time.Duration) GatewayResult {
		return ComputeGateways([]GatewayTarget{tg}, s, nil, v1Quality, iv, at)[0]
	}

	if g := MaxProbeGap(PlayerPingJob, nil); g != 3*time.Second {
		t.Fatalf("player default gap cap = %s, want 3s", g)
	}
	if g := MaxProbeGap(PlayerPingJob, map[string]time.Duration{PlayerPingJob: 5 * time.Second}); g != 7500*time.Millisecond {
		t.Fatalf("explicit 5s player gap cap = %s, want 7.5s", g)
	}
	if g := MaxProbeGap("infra-core-ping", nil); g != 3*time.Second {
		t.Fatalf("core gap cap %s", g)
	}
	if d := JobInterval(PlayerPingJob, nil); d != 2*time.Second {
		t.Fatalf("player default interval %s", d)
	}

	// 1. Normal legacy 5 s and normal V2 2 s.
	legacyFull := icmp(player.Job, player.Address, at.Add(-300*time.Second), at, 5*time.Second, always(1), nil, 5)
	if r := one(player, legacyFull, nil); r.Coverage < 0.99 || r.Loss == nil || *r.Loss != 0 || r.Quality != "good" {
		t.Fatalf("normal 5 s: %+v", r)
	}
	v2Full := icmp(player.Job, player.Address, at.Add(-300*time.Second), at, 2*time.Second, always(1), nil, 5)
	if r := one(player, v2Full, nil); r.Coverage < 0.99 || r.Loss == nil || *r.Loss != 0 || r.Quality != "good" {
		t.Fatalf("normal 2 s: %+v", r)
	}

	// 2. Mixed 5 s -> 2 s window: full coverage, zero loss, RTT statistics.
	mid := at.Add(-150 * time.Second)
	mixed5to2 := merge(
		icmp(player.Job, player.Address, at.Add(-300*time.Second), mid.Add(-time.Second), 5*time.Second, always(1), nil, 5),
		icmp(player.Job, player.Address, mid, at, 2*time.Second, always(1), nil, 5),
	)
	r := one(player, mixed5to2, nil)
	if r.Coverage < 0.99 || r.Loss == nil || *r.Loss != 0 || r.Quality != "good" || r.RTTMeanMs == nil {
		t.Fatalf("mixed 5 s -> 2 s: %+v", r)
	}
	if r.ValidSamples != 105 {
		t.Fatalf("premise: %d samples", r.ValidSamples)
	}

	// 3. Mixed 2 s -> 5 s window: full coverage, zero loss, RTT statistics.
	mixed2to5 := merge(
		icmp(player.Job, player.Address, at.Add(-300*time.Second), mid, 2*time.Second, always(1), nil, 5),
		icmp(player.Job, player.Address, mid.Add(5*time.Second), at, 5*time.Second, always(1), nil, 5),
	)
	r = one(player, mixed2to5, nil)
	if r.Coverage < 0.99 || r.Loss == nil || *r.Loss != 0 || r.Quality != "good" || r.RTTMeanMs == nil {
		t.Fatalf("mixed 2 s -> 5 s: %+v", r)
	}

	// 4. V1 5 s stack with every fifth probe lost: 20 % loss measured.
	n := 0
	lossy := icmp(player.Job, player.Address, at.Add(-300*time.Second), at, 5*time.Second, func(time.Time) float64 {
		n++
		if n%5 == 0 {
			return 0
		}
		return 1
	}, func(time.Time) bool { return true }, 5)
	r = one(player, lossy, nil)
	if r.Loss == nil || *r.Loss < 0.19 || *r.Loss > 0.21 || r.Quality != Degraded {
		t.Fatalf("5 s loss: %+v", r)
	}

	// 5. Infrastructure job (2 s) scraped only every 5 s: each hole credits 1 x 2 s (0.40), never inflated.
	core := coreGW
	slow := icmp(core.Job, core.Address, at.Add(-60*time.Second), at, 5*time.Second, always(1), nil, 5)
	r = one(core, slow, nil)
	if math.Abs(r.Coverage-0.40) > 0.02 || r.Loss != nil || r.QualityReason != "insufficient_coverage" {
		t.Fatalf("slow infra cadence inflated: %+v", r)
	}

	// 6. 60 s hole in a 2 s player stream: the post-hole sample contributes only 2 s, never 7.5 s.
	holed := merge(
		icmp(player.Job, player.Address, at.Add(-300*time.Second), at.Add(-120*time.Second), 2*time.Second, always(1), nil, 5),
		icmp(player.Job, player.Address, at.Add(-60*time.Second), at, 2*time.Second, always(1), nil, 5),
	)
	r = one(player, holed, nil)
	if want := (180.0 + 60 + 2) / 300; math.Abs(r.Coverage-want) > 0.01 {
		t.Fatalf("hole coverage %.3f, want %.3f", r.Coverage, want)
	}

	// 7. Consecutive failures count across sustained 5 s cadence, but break at a missing-sample hole.
	fails5s := merge(
		icmp(player.Job, player.Address, at.Add(-300*time.Second), at.Add(-31*time.Second), 5*time.Second, always(1), nil, 5),
		icmp(player.Job, player.Address, at.Add(-30*time.Second), at, 5*time.Second, always(0), nil, 5),
	)
	r = one(player, fails5s, nil)
	if r.ConsecutiveFailures != 7 || r.Reachability != Down {
		t.Fatalf("5 s consecutive failures: %+v", r)
	}
	gapHole := merge(
		icmp(player.Job, player.Address, at.Add(-300*time.Second), at.Add(-40*time.Second), 2*time.Second, always(0), nil, 5),
		icmp(player.Job, player.Address, at.Add(-10*time.Second), at, 2*time.Second, always(0), nil, 5),
	)
	r = one(player, gapHole, nil)
	if r.ConsecutiveFailures != 6 {
		t.Fatalf("failures counted across a hole: %d", r.ConsecutiveFailures)
	}

	// 8. Configured interval wins cleanly over defaults.
	r = one(player, mixed5to2, map[string]time.Duration{PlayerPingJob: 5 * time.Second})
	if r.IntervalSeconds != 5 || r.Coverage < 0.99 {
		t.Fatalf("configured interval: %+v", r)
	}
}

// TestGatewayDR06MissingSamplesAndCounterexamples tests deterministic D-R06
// counterexamples where the old 7.5 s cap or naive 1.5x post-gap credit falsely
// reported full/sufficient coverage on 2 s streams with missing samples.
func TestGatewayDR06MissingSamplesAndCounterexamples(t *testing.T) {
	player := GatewayTarget{ID: "p", Name: "p", Kind: "player", Address: "10.9.1.12", Job: PlayerPingJob, Key: false}
	at := end
	start := at.Add(-300 * time.Second)
	full2s := icmp(player.Job, player.Address, start, at, 2*time.Second, always(1), nil, 5)
	eval := func(tg GatewayTarget, s []Series) GatewayResult {
		return ComputeGateways([]GatewayTarget{tg}, s, nil, v1Quality, nil, at)[0]
	}

	// A. Stable 2 s with single missed scrapes (4 s and 6 s gaps): the missed time
	// must NOT be credited as confirmed coverage (old MaxProbeGap=7.5 s gave 1.000).
	missingOneAndTwo := dropSamples(full2s, func(ts time.Time) bool {
		off := ts.Sub(start)
		// Drop 1 scrape at +100 s -> 4 s gap; drop 2 scrapes at +200 s, +202 s -> 6 s gap.
		return off != 100*time.Second && off != 200*time.Second && off != 202*time.Second
	})
	r := eval(player, missingOneAndTwo)
	// Expected covered = 300 - 3 missed scrapes * 2 s = 294 s (0.98), strictly < 0.995.
	wantCov := 294.0 / 300.0
	if math.Abs(r.Coverage-wantCov) > 0.005 {
		t.Fatalf("single 4s+6s gaps coverage = %.4f, want %.4f (lost samples must not be credited)", r.Coverage, wantCov)
	}

	// B. Counterexample 1: 50% missing scrapes on 2 s (every interval is 4 s).
	// Old MaxProbeGap=7.5 s credited 4 s per sample -> Coverage=1.00 (BUG!).
	// D-R06 credits only 2 s per present sample -> Coverage=0.50, Loss=nil.
	every4s := dropSamples(full2s, func(ts time.Time) bool {
		off := int(ts.Sub(start) / time.Second)
		return off%4 == 0
	})
	r4 := eval(player, every4s)
	if math.Abs(r4.Coverage-0.50) > 0.02 || r4.Loss != nil || r4.QualityReason != "insufficient_coverage" {
		t.Fatalf("4s missing stream must be ~0.50 / insufficient_coverage, got %+v", r4)
	}

	// C. Counterexample 2: 66.7% missing scrapes on 2 s (every interval is 6 s).
	// Old MaxProbeGap=7.5 s credited 6 s per sample -> Coverage=1.00 (BUG!).
	// D-R06 credits only 2 s per present sample -> Coverage=0.333, Loss=nil.
	every6s := dropSamples(full2s, func(ts time.Time) bool {
		off := int(ts.Sub(start) / time.Second)
		return off%6 == 0
	})
	r6 := eval(player, every6s)
	if math.Abs(r6.Coverage-1.0/3.0) > 0.02 || r6.Loss != nil || r6.QualityReason != "insufficient_coverage" {
		t.Fatalf("6s missing stream must be ~0.333 / insufficient_coverage, got %+v", r6)
	}

	// D. Counterexample 3: 1 in 3 scrapes missing (pattern 2 s, 4 s, 2 s, 4 s -> 33.3% missing).
	// If the post-hole sample were credited up to MaxProbeGap=3 s instead of 2 s,
	// coverage would be (2+3)/6 = 0.833 >= 0.80 (FALSE PASS!). Correct value is (2+2)/6 = 0.667.
	oneInThreeMissed := dropSamples(full2s, func(ts time.Time) bool {
		off := int(ts.Sub(start) / time.Second)
		return off%6 != 4
	})
	r3 := eval(player, oneInThreeMissed)
	if math.Abs(r3.Coverage-2.0/3.0) > 0.02 || r3.Loss != nil || r3.QualityReason != "insufficient_coverage" {
		t.Fatalf("1-in-3 missed stream must be ~0.667 / insufficient_coverage (not 0.833), got %+v", r3)
	}

	// E. Single isolated 5.0 s gap inside a 2 s failing stream: does NOT switch
	// cadence to 5 s, breaks ConsecutiveFailures, and credits only 2 s.
	isolated5s := merge(
		icmp(player.Job, player.Address, start.Add(time.Second), at.Add(-9*time.Second), 2*time.Second, always(0), nil, 5),
		icmp(player.Job, player.Address, at.Add(-4*time.Second), at, 2*time.Second, always(0), nil, 5),
	)
	ups5s := isolated5s[1].Samples
	if gap := ups5s[len(ups5s)-3].At.Sub(ups5s[len(ups5s)-4].At); gap != 5*time.Second {
		t.Fatalf("premise: isolated gap = %s, want 5s", gap)
	}
	ri := eval(player, isolated5s)
	if ri.ConsecutiveFailures != 3 {
		t.Fatalf("single 5s gap inside 2s stream failed to break consecutive failures: %d", ri.ConsecutiveFailures)
	}
	if ri.Coverage >= 0.995 {
		t.Fatalf("single 5s gap inside 2s stream inflated coverage to %.4f", ri.Coverage)
	}

	// F. Explicit scrape failure (up == 0): incremented in ScrapeFailures, NOT valid
	// coverage and NOT packet loss; breaks ConsecutiveFailures.
	scrapeFailWindow := icmp(player.Job, player.Address, start, at, 2*time.Second, func(ts time.Time) float64 {
		if !ts.Before(at.Add(-10 * time.Second)) {
			return 0 // real probe failure on newest 6 scrapes? No, put scrape failure in between!
		}
		return 1
	}, func(ts time.Time) bool {
		return ts.Sub(start) != 294*time.Second // scrape fails 6 s before end; only 3 failed probes after it
	}, 5)
	rsf := eval(player, scrapeFailWindow)
	if rsf.ScrapeFailures != 1 {
		t.Fatalf("scrape failures = %d, want 1", rsf.ScrapeFailures)
	}
	if rsf.ConsecutiveFailures != 3 {
		t.Fatalf("consecutive failures after scrape failure = %d, want 3", rsf.ConsecutiveFailures)
	}
	if rsf.Loss == nil || *rsf.Loss > 0.05 {
		t.Fatalf("scrape failure should not inflate loss above actual failed probes: %+v", rsf.Loss)
	}

	// G. Missing scrapes when NotBefore cuts an address-reuse window: previously
	// authorized samples before NotBefore are excluded and partial window cannot claim sufficient coverage.
	reused := player
	reused.NotBefore = at.Add(-60 * time.Second)
	rnb := eval(reused, full2s)
	if math.Abs(rnb.Coverage-60.0/300.0) > 0.01 || rnb.Loss != nil || rnb.QualityReason != "insufficient_coverage" {
		t.Fatalf("NotBefore reuse window coverage = %.4f loss=%v, want ~0.20 / nil", rnb.Coverage, rnb.Loss)
	}
	// Missing samples inside the post-NotBefore segment drop coverage below 60/300 too.
	reusedGapped := dropSamples(full2s, func(ts time.Time) bool {
		return !ts.After(reused.NotBefore) || int(ts.Sub(start)/time.Second)%4 == 0
	})
	rnbg := eval(reused, reusedGapped)
	if rnbg.Coverage >= 0.12 {
		t.Fatalf("missing scrapes after NotBefore credited extra coverage: %.4f", rnbg.Coverage)
	}
}
