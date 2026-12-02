package infra

import (
	"math"
	"sort"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/counter"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Sample is one stored Prometheus sample with its own scrape time.
type Sample struct {
	At time.Time
	V  float64
}

// Series is one raw series (labels and samples in time order).
type Series struct {
	Labels  map[string]string
	Samples []Sample
}

// Trend constants (V1 traffic_bc STEP / WINDOW; V1 WAN 1m rate window).
const (
	TrendStep   = 30 * time.Second
	TrendWindow = 15 * time.Minute
	// maxBps is the plausibility bound of any interface rate (V1 1e13).
	maxBps = 1e13
)

// Point is one trend point. BPS is nil when no rate can be stated.
type Point struct {
	T   string   `json:"t"`
	BPS *float64 `json:"bps"`
}

// Direction is one traffic direction of one interface.
type Direction struct {
	BPS      *float64 `json:"bps"`
	SampleAt *string  `json:"sample_at"`
	// Validity: valid, unknown (no rate), stale (the newest sample is older
	// than the domain's max age).
	Validity string  `json:"validity"`
	Reason   string  `json:"reason,omitempty"`
	Points   []Point `json:"points"`
	// Steps counts classified sample steps in the window by kind (reset,
	// reboot, gap, invalid, ...): breaks are explicit, never smoothed.
	Steps map[string]int `json:"steps,omitempty"`
}

// RateMode selects how a point's sample pair is chosen.
type RateMode int

const (
	// ModeWindow: the oldest and newest samples inside (t-Window, t] (the
	// V1 WAN definition rate(ifHC*[1m])*8, without Prometheus' reset
	// repair or boundary extrapolation).
	ModeWindow RateMode = iota
	// ModeStep: the newest sample in (t-Lookback, t] and the newest in
	// (t-Step-Lookback, t-Step] (V1 traffic_bc: consecutive 30 s steps,
	// lookback 35 s).
	ModeStep
)

// RateRules configure one domain.
type RateRules struct {
	Mode     RateMode
	Window   time.Duration // ModeWindow
	Lookback time.Duration // ModeStep
	// MaxElapsed bounds the time between the two samples of a point
	// (ModeStep: min(max_age, 1.5 x step) in V1).
	MaxElapsed time.Duration
	// MaxGap is the largest distance between consecutive samples: a
	// larger gap (missed scrapes) breaks the rate (counter.Gap).
	MaxGap time.Duration
	// MaxAge is the staleness bound of the current value (V1: 40 s Remote
	// OB, 95 s business VLAN).
	MaxAge time.Duration
}

// Active tells whether the interface was usable at a sample time (oper
// status up and scrape up at that exact scrape); nil means no condition.
type Active func(at time.Time) bool

// Epoch gives the counter discontinuity epoch at a sample time (V1
// ifCounterDiscontinuityTime); "" when unknown. A change between two
// samples is a reboot / discontinuity, never traffic.
type Epoch func(at time.Time) (string, bool)

// counterSamples converts raw samples: values beyond exact float64
// integers, negative or fractional values are invalid (V1
// MAX_EXACT_COUNTER) and break the series.
func counterSamples(raw []Sample, epoch Epoch) ([]counter.Sample, []bool) {
	out := make([]counter.Sample, 0, len(raw))
	ok := make([]bool, 0, len(raw))
	for _, s := range raw {
		v, good := counter.FromFloat(s.V)
		e := ""
		if epoch != nil {
			var have bool
			e, have = epoch(s.At)
			good = good && have
		}
		out = append(out, counter.Sample{Value: v, At: s.At, Epoch: e})
		ok = append(ok, good)
	}
	return out, ok
}

// ComputeDirection computes the trend of one counter direction on the
// grid ending at end (aligned to TrendStep), and the current value. A
// point has a rate only when both samples exist, the interface was active
// at both, and every step between them is a normal increment: a reset,
// reboot, discontinuity, missed scrape or invalid value yields no rate
// for every point spanning it. Missing data is never 0.
func ComputeDirection(raw []Sample, active Active, epoch Epoch, rules RateRules, end, now time.Time) Direction {
	sort.SliceStable(raw, func(i, j int) bool { return raw[i].At.Before(raw[j].At) })
	// Duplicate sample times are not one source sample: drop both.
	var clean []Sample
	for i := 0; i < len(raw); i++ {
		if i+1 < len(raw) && raw[i+1].At.Equal(raw[i].At) {
			j := i
			for j+1 < len(raw) && raw[j+1].At.Equal(raw[i].At) {
				j++
			}
			i = j
			continue
		}
		clean = append(clean, raw[i])
	}
	samples, valid := counterSamples(clean, epoch)
	d := Direction{Steps: map[string]int{}}
	// broken[i] is true when the step from i-1 to i is not a normal
	// increment (or either sample is unusable).
	broken := make([]bool, len(samples))
	cr := counter.Rules{Bits: 64, MaxGap: rules.MaxGap, MaxRate: maxBps / 8}
	for i := 1; i < len(samples); i++ {
		if !valid[i] || !valid[i-1] {
			broken[i] = true
			d.Steps["invalid"]++
			continue
		}
		st := counter.Classify(samples[i-1], samples[i], cr)
		d.Steps[string(st.Kind)]++
		broken[i] = st.Kind != counter.Normal
	}
	usable := func(i int) bool { return valid[i] && (active == nil || active(samples[i].At)) }
	// newest index with At in (from, to]
	newest := func(from, to time.Time) int {
		k := sort.Search(len(samples), func(i int) bool { return samples[i].At.After(to) }) - 1
		if k >= 0 && samples[k].At.After(from) {
			return k
		}
		return -1
	}
	oldest := func(from, to time.Time) int {
		k := sort.Search(len(samples), func(i int) bool { return samples[i].At.After(from) })
		if k < len(samples) && !samples[k].At.After(to) {
			return k
		}
		return -1
	}
	rateAt := func(t time.Time) (*float64, int) {
		var i0, i1 int
		switch rules.Mode {
		case ModeWindow:
			i0, i1 = oldest(t.Add(-rules.Window), t), newest(t.Add(-rules.Window), t)
		default:
			i1 = newest(t.Add(-rules.Lookback), t)
			prev := t.Add(-TrendStep)
			i0 = newest(prev.Add(-rules.Lookback), prev)
		}
		if i0 < 0 || i1 < 0 || i0 >= i1 || !usable(i0) || !usable(i1) {
			return nil, i1
		}
		elapsed := samples[i1].At.Sub(samples[i0].At)
		if rules.MaxElapsed > 0 && elapsed > rules.MaxElapsed {
			return nil, i1
		}
		for k := i0 + 1; k <= i1; k++ {
			if broken[k] || !usable(k) {
				return nil, i1
			}
		}
		bps := float64(samples[i1].Value-samples[i0].Value) * 8 / elapsed.Seconds()
		if math.IsNaN(bps) || bps < 0 || bps >= maxBps {
			return nil, i1
		}
		return &bps, i1
	}
	end = end.Truncate(TrendStep)
	var lastRate *float64
	lastIdx := -1
	for t := end.Add(-TrendWindow); !t.After(end); t = t.Add(TrendStep) {
		bps, idx := rateAt(t)
		d.Points = append(d.Points, Point{T: stamp(t), BPS: bps})
		if t.Equal(end) {
			lastRate, lastIdx = bps, idx
		}
	}
	switch {
	case len(samples) == 0:
		d.Validity, d.Reason = "unknown", "no_samples"
	case lastIdx < 0:
		d.Validity, d.Reason = "stale", "no_recent_sample"
	case now.Sub(samples[lastIdx].At) > rules.MaxAge || samples[lastIdx].At.After(now):
		d.Validity, d.Reason = "stale", "sample_too_old"
	case lastRate == nil:
		d.Validity, d.Reason = "unknown", breakReason(broken, valid, samples, active, lastIdx)
	default:
		d.Validity, d.BPS = "valid", lastRate
		s := stamp(samples[lastIdx].At)
		d.SampleAt = &s
	}
	if len(d.Steps) == 0 {
		d.Steps = nil
	}
	return d
}

func breakReason(broken, valid []bool, samples []counter.Sample, active Active, i int) string {
	switch {
	case !valid[i]:
		return "invalid_sample"
	case active != nil && !active(samples[i].At):
		return "interface_not_active"
	case i == 0:
		return "single_sample"
	case broken[i]:
		return "counter_break"
	}
	return "counter_break_in_window"
}

func stamp(t time.Time) string { return timefmt.Format(t) }
