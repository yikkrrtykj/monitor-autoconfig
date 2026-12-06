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
	// Continuity of the current value: confirmed (discontinuity and scrape
	// evidence at every sample of the rate) or unverified (the rate is
	// computed but a reboot with a counter restarting higher could not be
	// excluded); empty when there is no current value.
	Continuity string `json:"continuity,omitempty"`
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

// Evidence is what a counter series is checked against, sample by
// sample (B2-R01 / B2-R02).
type Evidence struct {
	Active Active
	// Segment returns the continuity key of a sample: its attribution
	// segment (device, port, ifIndex, boot epoch), counter discontinuity
	// value and boot instant. ok is false when the sample cannot be
	// attributed to the subject (outside its binding, inside another
	// holder's window, no discontinuity value where one is required): it
	// is invalid and breaks the series. A key change between two samples
	// is a discontinuity, never traffic. nil: every sample is one segment.
	Segment func(at time.Time) (string, bool)
	// Confirmed tells whether continuity evidence (a discontinuity value
	// and a successful scrape) exists at the sample. A rate whose samples
	// are not all confirmed is stated with Continuity "unverified". nil:
	// unverified.
	Confirmed func(at time.Time) bool
	// CurrentSegment reports whether at belongs to the subject's currently
	// valid continuity segment (checked for the current value; historical
	// segments remain visible in Points).
	CurrentSegment func(at time.Time) bool
	// IntervalBlocked reports whether another holder occupied the subject at
	// any instant in [from, to], even when no sample landed in that gap.
	IntervalBlocked func(from, to time.Time) bool
}

// counterSamples converts raw samples: values beyond exact float64
// integers, negative or fractional values are invalid (V1
// MAX_EXACT_COUNTER) and break the series, as does an unattributable
// sample.
func counterSamples(raw []Sample, ev Evidence) ([]counter.Sample, []bool, []bool) {
	out := make([]counter.Sample, 0, len(raw))
	ok := make([]bool, 0, len(raw))
	attr := make([]bool, 0, len(raw))
	for _, s := range raw {
		v, good := counter.FromFloat(s.V)
		e, have := "", true
		if ev.Segment != nil {
			e, have = ev.Segment(s.At)
		}
		out = append(out, counter.Sample{Value: v, At: s.At, Epoch: e})
		ok = append(ok, good && have)
		attr = append(attr, have)
	}
	return out, ok, attr
}

// ComputeDirection computes the trend of one counter direction on the
// grid ending at end.Truncate(TrendStep), and the current value at end
// itself (the evaluation instant of the refresh: the newest sample is
// never ignored because it falls after the last grid point). Current
// value, trend points and totals use the same samples and the same
// rules. A rate exists only when both samples exist, are attributable to
// the same segment, the interface was active at both, and every step
// between them is a normal increment: a reset, reboot, discontinuity,
// attribution change, duplicate or invalid sample or missed scrape
// yields no rate for every point spanning it. Missing data is never 0; a
// true zero increment is a valid 0.
func ComputeDirection(raw []Sample, ev Evidence, rules RateRules, end, now time.Time) Direction {
	sort.SliceStable(raw, func(i, j int) bool { return raw[i].At.Before(raw[j].At) })
	d := Direction{Steps: map[string]int{}}
	// Duplicate sample times are not one source sample: drop both and
	// break the series there (the neighbours are not consecutive scrapes
	// of one counter).
	var clean []Sample
	var dupBreak []bool
	pendingBreak := false
	for i := 0; i < len(raw); i++ {
		if i+1 < len(raw) && raw[i+1].At.Equal(raw[i].At) {
			j := i
			for j+1 < len(raw) && raw[j+1].At.Equal(raw[i].At) {
				j++
			}
			i = j
			pendingBreak = true
			d.Steps["duplicate"]++
			continue
		}
		clean = append(clean, raw[i])
		dupBreak = append(dupBreak, pendingBreak)
		pendingBreak = false
	}
	samples, valid, attr := counterSamples(clean, ev)
	// broken[i] is true when the step from i-1 to i is not a normal
	// increment (or either sample is unusable).
	broken := make([]bool, len(samples))
	intervalBroken := make([]bool, len(samples))
	cr := counter.Rules{Bits: 64, MaxGap: rules.MaxGap, MaxRate: maxBps / 8}
	for i := 1; i < len(samples); i++ {
		switch {
		case dupBreak[i]:
			broken[i] = true
		case !attr[i] || !attr[i-1]:
			broken[i] = true
			d.Steps["unattributed"]++
		case ev.IntervalBlocked != nil && ev.IntervalBlocked(samples[i-1].At, samples[i].At):
			broken[i] = true
			intervalBroken[i] = true
			d.Steps["other_holder"]++
		case !valid[i] || !valid[i-1]:
			broken[i] = true
			d.Steps["invalid"]++
		default:
			st := counter.Classify(samples[i-1], samples[i], cr)
			d.Steps[string(st.Kind)]++
			broken[i] = st.Kind != counter.Normal
		}
	}
	usable := func(i int) bool { return valid[i] && (ev.Active == nil || ev.Active(samples[i].At)) }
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
	rateAt := func(t time.Time) (*float64, int, int) {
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
			return nil, i0, i1
		}
		elapsed := samples[i1].At.Sub(samples[i0].At)
		if rules.MaxElapsed > 0 && elapsed > rules.MaxElapsed {
			return nil, i0, i1
		}
		for k := i0 + 1; k <= i1; k++ {
			if broken[k] || !usable(k) {
				return nil, i0, i1
			}
		}
		bps := float64(samples[i1].Value-samples[i0].Value) * 8 / elapsed.Seconds()
		if math.IsNaN(bps) || bps < 0 || bps >= maxBps {
			return nil, i0, i1
		}
		return &bps, i0, i1
	}
	anyIntervalBlocked := func(a, b int) bool {
		if a < 0 {
			a = 0
		}
		for k := a + 1; k <= b; k++ {
			if intervalBroken[k] {
				return true
			}
		}
		return false
	}
	gridEnd := end.Truncate(TrendStep)
	for t := gridEnd.Add(-TrendWindow); !t.After(gridEnd); t = t.Add(TrendStep) {
		bps, _, _ := rateAt(t)
		d.Points = append(d.Points, Point{T: stamp(t), BPS: bps})
	}
	lastRate, i0, lastIdx := rateAt(end)
	prevBoundary := end.Add(-TrendStep)
	if rules.Mode == ModeWindow {
		prevBoundary = end.Add(-rules.Window)
	}
	switch {
	case len(samples) == 0:
		d.Validity, d.Reason = "unknown", "no_samples"
	case lastIdx < 0:
		if ev.CurrentSegment != nil && !ev.CurrentSegment(samples[len(samples)-1].At) {
			d.Validity, d.Reason = "unknown", "current_segment_pending"
		} else {
			d.Validity, d.Reason = "stale", "no_recent_sample"
		}
	case samples[lastIdx].At.After(now):
		d.Validity, d.Reason = "stale", "sample_too_old"
	case ev.CurrentSegment != nil && !ev.CurrentSegment(samples[lastIdx].At):
		d.Validity, d.Reason = "unknown", "current_segment_pending"
	case now.Sub(samples[lastIdx].At) > rules.MaxAge:
		d.Validity, d.Reason = "stale", "sample_too_old"
	case ev.CurrentSegment != nil && ((i0 >= 0 && !ev.CurrentSegment(samples[i0].At)) || (i0 < 0 && !ev.CurrentSegment(prevBoundary))):
		d.Validity, d.Reason = "unknown", "current_segment_pending"
	case ev.IntervalBlocked != nil && ev.IntervalBlocked(samples[lastIdx].At, end):
		d.Validity, d.Reason = "unknown", "other_holder_since_sample"
	case ev.IntervalBlocked != nil && i0 >= 0 && ev.IntervalBlocked(samples[i0].At, end):
		d.Validity, d.Reason = "unknown", "other_holder_in_interval"
	case lastRate == nil:
		if anyIntervalBlocked(i0, lastIdx) {
			d.Validity, d.Reason = "unknown", "other_holder_in_interval"
		} else {
			d.Validity, d.Reason = "unknown", breakReason(broken, valid, attr, samples, ev.Active, lastIdx)
		}
	default:
		if ev.CurrentSegment != nil {
			for k := i0; k <= lastIdx; k++ {
				if !ev.CurrentSegment(samples[k].At) {
					d.Validity, d.Reason = "unknown", "current_segment_pending"
					if len(d.Steps) == 0 {
						d.Steps = nil
					}
					return d
				}
			}
		}
		d.Validity, d.BPS = "valid", lastRate
		s := stamp(samples[lastIdx].At)
		d.SampleAt = &s
		d.Continuity = "confirmed"
		for k := i0; k <= lastIdx; k++ {
			if ev.Confirmed == nil || !ev.Confirmed(samples[k].At) {
				d.Continuity = "unverified"
				break
			}
		}
	}
	if len(d.Steps) == 0 {
		d.Steps = nil
	}
	return d
}

func breakReason(broken, valid, attr []bool, samples []counter.Sample, active Active, i int) string {
	switch {
	case !attr[i]:
		return "not_attributable"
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
