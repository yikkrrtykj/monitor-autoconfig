package infra

import (
	"math"
	"testing"
	"time"
)

// gen returns samples every interval from start to end (inclusive) with
// value f(i, at).
func gen(start, end time.Time, interval time.Duration, f func(at time.Time) (float64, bool)) []Sample {
	var out []Sample
	for at := start; !at.After(end); at = at.Add(interval) {
		if v, ok := f(at); ok {
			out = append(out, Sample{At: at, V: v})
		}
	}
	return out
}

var (
	end          = t0.Add(time.Hour)
	wanTestRules = RateRules{Mode: ModeWindow, Window: time.Minute, MaxGap: time.Minute, MaxAge: time.Minute}
	obRules      = RateRules{Mode: ModeStep, Lookback: 35 * time.Second, MaxElapsed: 40 * time.Second, MaxGap: 15 * time.Second, MaxAge: 40 * time.Second}
	vlanRule     = RateRules{Mode: ModeStep, Lookback: 35 * time.Second, MaxElapsed: 45 * time.Second, MaxGap: 45 * time.Second, MaxAge: 95 * time.Second}
)

// linear: 1 Mbit/s = 125000 octets per second.
func linear(base float64) func(at time.Time) (float64, bool) {
	return func(at time.Time) (float64, bool) { return base + at.Sub(t0).Seconds()*125000, true }
}

func last(d Direction) *float64 { return d.Points[len(d.Points)-1].BPS }

func nulls(d Direction) int {
	n := 0
	for _, p := range d.Points {
		if p.BPS == nil {
			n++
		}
	}
	return n
}

func TestRatesNormalTrafficAndGenuineZero(t *testing.T) {
	for _, r := range []RateRules{wanTestRules, obRules, vlanRule} {
		raw := gen(end.Add(-20*time.Minute), end, 10*time.Second, linear(1e9))
		d := ComputeDirection(raw, Evidence{}, r, end, end.Add(time.Second))
		if d.Validity != "valid" || d.BPS == nil || math.Abs(*d.BPS-1e6) > 1e-6 || len(d.Points) != 31 || nulls(d) != 0 {
			t.Fatalf("mode %d: %+v", r.Mode, d)
		}
		if *d.SampleAt != stamp(end) {
			t.Fatalf("sample time %s", *d.SampleAt)
		}
		zero := gen(end.Add(-20*time.Minute), end, 10*time.Second, func(time.Time) (float64, bool) { return 42, true })
		z := ComputeDirection(zero, Evidence{}, r, end, end)
		if z.Validity != "valid" || z.BPS == nil || *z.BPS != 0 {
			t.Fatalf("genuine zero must be 0 and valid: %+v", z)
		}
	}
}

func TestRatesResetRebootGapAreBreaksNotTraffic(t *testing.T) {
	resetAt := end.Add(-5 * time.Minute)
	reset := gen(end.Add(-20*time.Minute), end, 10*time.Second, func(at time.Time) (float64, bool) {
		if at.Before(resetAt) {
			return 9e12 + at.Sub(t0).Seconds()*125000, true
		}
		return at.Sub(resetAt).Seconds() * 125000, true
	})
	for _, r := range []RateRules{wanTestRules, obRules, vlanRule} {
		d := ComputeDirection(reset, Evidence{}, r, end, end)
		for _, p := range d.Points {
			if p.BPS != nil && math.Abs(*p.BPS-1e6) > 1e-6 {
				t.Fatalf("mode %d: spike or repaired value %v at %s", r.Mode, *p.BPS, p.T)
			}
		}
		if d.Steps["reset"] != 0 || d.Steps["undetermined"] != 1 {
			// Without an epoch a decrease cannot be told from a reboot.
			t.Fatalf("steps %+v", d.Steps)
		}
		if nulls(d) == 0 || d.Validity != "valid" {
			t.Fatalf("reset window: nulls %d validity %s", nulls(d), d.Validity)
		}
	}
	// Reboot / discontinuity: the epoch changes; the counter restarts low
	// but a value above the previous one would still not be traffic.
	rebootAt := end.Add(-3 * time.Minute)
	epoch := func(at time.Time) (string, bool) {
		if at.Before(rebootAt) {
			return "disc-1", true
		}
		return "disc-2", true
	}
	grow := gen(end.Add(-20*time.Minute), end, 10*time.Second, linear(1e9))
	d := ComputeDirection(grow, Evidence{Segment: epoch}, obRules, end, end)
	if d.Steps["reboot"] != 1 {
		t.Fatalf("reboot steps %+v", d.Steps)
	}
	for _, p := range d.Points {
		ts, _ := time.Parse(time.RFC3339Nano, p.T)
		if p.BPS != nil && !ts.Before(rebootAt) && ts.Before(rebootAt.Add(30*time.Second)) {
			t.Fatalf("rate across the discontinuity at %s", p.T)
		}
	}
	// Missed scrapes: Remote OB needs continuity (gap > 15 s breaks);
	// a long gap breaks every mode.
	missing := gen(end.Add(-20*time.Minute), end, 10*time.Second, func(at time.Time) (float64, bool) {
		if at.After(end.Add(-65*time.Second)) && at.Before(end.Add(-35*time.Second)) {
			return 0, false
		}
		return 1e9 + at.Sub(t0).Seconds()*125000, true
	})
	if d := ComputeDirection(missing, Evidence{}, obRules, end.Add(-30*time.Second), end.Add(-30*time.Second)); last(d) != nil {
		t.Fatalf("OB rate across a missed scrape: %v", *last(d))
	}
	longGap := gen(end.Add(-20*time.Minute), end, 10*time.Second, func(at time.Time) (float64, bool) {
		return 1e9 + at.Sub(t0).Seconds()*125000, at.Before(end.Add(-10*time.Minute)) || at.After(end.Add(-2*time.Minute))
	})
	d = ComputeDirection(longGap, Evidence{}, wanTestRules, end, end)
	for _, p := range d.Points {
		ts, _ := time.Parse(time.RFC3339Nano, p.T)
		if ts.After(end.Add(-10*time.Minute).Add(time.Minute)) && ts.Before(end.Add(-2*time.Minute)) && p.BPS != nil {
			t.Fatalf("gap filled at %s", p.T)
		}
	}
}

func TestRatesInvalidDuplicateStaleInactive(t *testing.T) {
	// Above 2^53 a Prometheus float cannot carry a 1-octet change.
	big := gen(end.Add(-5*time.Minute), end, 10*time.Second, func(at time.Time) (float64, bool) {
		return float64(1<<53) + 1e6 + at.Sub(t0).Seconds()*125000, true
	})
	if d := ComputeDirection(big, Evidence{}, wanTestRules, end, end); d.Validity == "valid" || d.Steps["invalid"] == 0 {
		t.Fatalf("beyond exact float: %+v", d)
	}
	// Two values at one sample time (duplicate series merged by mistake).
	dup := gen(end.Add(-5*time.Minute), end, 10*time.Second, linear(1e9))
	dup = append(dup, Sample{At: end, V: 5})
	if d := ComputeDirection(dup, Evidence{}, wanTestRules, end, end); last(d) == nil || d.SampleAt == nil || *d.SampleAt == stamp(end) {
		// The duplicated newest sample is dropped; the previous sample serves.
		t.Fatalf("duplicate sample time: %+v", d)
	}
	// Stale: the newest sample is older than the max age.
	old := gen(end.Add(-20*time.Minute), end.Add(-50*time.Second), 10*time.Second, linear(1e9))
	if d := ComputeDirection(old, Evidence{}, obRules, end, end); d.Validity != "stale" || d.BPS != nil {
		t.Fatalf("stale: %+v", d)
	}
	if d := ComputeDirection(nil, Evidence{}, obRules, end, end); d.Validity != "unknown" || d.Reason != "no_samples" {
		t.Fatalf("no samples: %+v", d)
	}
	// Interface not oper-up at the newest sample: no rate, not 0.
	down := func(at time.Time) bool { return at.Before(end.Add(-15 * time.Second)) }
	raw := gen(end.Add(-5*time.Minute), end, 10*time.Second, linear(1e9))
	if d := ComputeDirection(raw, Evidence{Active: down}, obRules, end, end); d.BPS != nil || d.Reason != "interface_not_active" {
		t.Fatalf("inactive: %+v", d)
	}
}

// The WAN definition is V1 rate(x[1m])*8 on monotonic data: the same
// value for constant traffic, and short-interval / irregular scrapes keep
// the true average between the real sample times.
func TestRatesUseRealSampleTimes(t *testing.T) {
	raw := []Sample{{At: end.Add(-50 * time.Second), V: 0}, {At: end.Add(-37 * time.Second), V: 125000 * 13},
		{At: end.Add(-2 * time.Second), V: 125000 * 48}}
	d := ComputeDirection(raw, Evidence{}, wanTestRules, end, end)
	if d.BPS == nil || math.Abs(*d.BPS-1e6) > 1e-6 {
		t.Fatalf("irregular samples: %+v", d)
	}
}

// B2-R02: the current value is evaluated at the refresh instant, not at
// the last 30 s grid point: the newest sample is never ignored.
func TestRatesCurrentValueAtEvaluationInstant(t *testing.T) {
	at := end.Add(29 * time.Second) // 10:00:29-like: grid point is end
	raw := gen(end.Add(-20*time.Minute), end.Add(20*time.Second), 10*time.Second, linear(1e9))
	d := ComputeDirection(raw, Evidence{}, wanTestRules, at, at)
	if d.SampleAt == nil || *d.SampleAt != stamp(end.Add(20*time.Second)) || !near(d.BPS, 1e6) {
		t.Fatalf("newest sample ignored: %+v", d)
	}
	if last := d.Points[len(d.Points)-1]; last.T != stamp(end) {
		t.Fatalf("grid end %s", last.T)
	}
}

// B2-R02: duplicates and unattributable samples break the series; the
// continuity of the current value is stated.
func TestRatesDuplicatesUnattributedAndContinuity(t *testing.T) {
	raw := gen(end.Add(-5*time.Minute), end, 10*time.Second, linear(1e9))
	mid := end.Add(-30 * time.Second)
	raw = append(raw, Sample{At: mid, V: 7})
	d := ComputeDirection(raw, Evidence{}, wanTestRules, end, end)
	if d.Steps["duplicate"] != 1 || d.BPS != nil {
		// The 1 m window spans the duplicate: no rate.
		t.Fatalf("duplicate inside the window: %+v", d)
	}
	// A sample outside the subject's binding (another holder) is not
	// attributable: the rate spanning it is not stated.
	raw = gen(end.Add(-5*time.Minute), end, 10*time.Second, linear(1e9))
	ev := Evidence{Segment: func(at time.Time) (string, bool) { return "s", !at.Equal(end.Add(-20 * time.Second)) }}
	if d := ComputeDirection(raw, ev, wanTestRules, end, end); d.BPS != nil || d.Steps["unattributed"] == 0 {
		t.Fatalf("unattributed sample used: %+v", d)
	}
	ev.Segment = func(at time.Time) (string, bool) { return "s", at.After(end.Add(-95 * time.Second)) }
	if d := ComputeDirection(raw, ev, wanTestRules, end, end); d.BPS == nil || d.Reason != "" || d.Continuity != "unverified" {
		t.Fatalf("attributed tail: %+v", d)
	}
	ev.Confirmed = func(time.Time) bool { return true }
	if d := ComputeDirection(raw, ev, wanTestRules, end, end); d.Continuity != "confirmed" {
		t.Fatalf("continuity: %+v", d)
	}
	ev.Confirmed = func(at time.Time) bool { return !at.Equal(end) }
	if d := ComputeDirection(raw, ev, wanTestRules, end, end); d.Continuity != "unverified" || d.BPS == nil {
		t.Fatalf("partial evidence: %+v", d)
	}
}
