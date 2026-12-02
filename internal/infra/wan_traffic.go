package infra

import (
	"strconv"
	"time"
)

// WANJob is the V1 job of firewall interface counters; its address label
// is instance (prometheus-gen-config.sh: no target_ip relabel).
const (
	WANJob          = "firewall-snmp"
	WANTargetLabel  = "instance"
	WANIfIndexLabel = "ifIndex"
)

// wanRules: V1 rate(ifHC*[1m])*8 by target + ifIndex. Stricter (labelled
// in the contract): a counter decrease, a discontinuity or an invalid
// value inside the window yields no rate instead of Prometheus' reset
// repair; the current value is stale after 60 s or three scrapes.
func wanRules(interval time.Duration) RateRules {
	age := 3 * interval
	if age < time.Minute {
		age = time.Minute
	}
	return RateRules{Mode: ModeWindow, Window: time.Minute, MaxGap: time.Minute, MaxAge: age}
}

// WANQuery builds the single WAN request of a refresh: raw In/Out
// counters of every line with a target and ifIndex, over the trend
// window plus the rate window.
func WANQuery(lines []Line) (Query, bool) {
	var targets, indexes []string
	for _, l := range lines {
		if l.MetricTarget == "" || l.MetricIfIndex <= 0 || l.State == LineHistorical {
			continue
		}
		targets = append(targets, l.MetricTarget)
		indexes = append(indexes, strconv.Itoa(l.MetricIfIndex))
	}
	if len(targets) == 0 {
		return Query{}, false
	}
	sel, err := selector([]string{"ifHCInOctets", "ifHCOutOctets"}, WANJob,
		[][3]string{inSet(WANTargetLabel, targets, false), inSet(WANIfIndexLabel, indexes, false)}, TrendWindow+time.Minute)
	if err != nil {
		return Query{}, false
	}
	return Query{Domain: "wan", PromQL: sel}, true
}

// WANLine is one line with its traffic.
type WANLine struct {
	Line
	In  Direction `json:"in"`
	Out Direction `json:"out"`
	// InUtilization / OutUtilization are fractions of the trusted
	// capacity of that direction; nil when the capacity or the rate is
	// not trusted (UtilizationReason says which).
	InUtilization     *float64 `json:"in_utilization"`
	OutUtilization    *float64 `json:"out_utilization"`
	UtilizationReason string   `json:"utilization_reason,omitempty"`
	// Quality: ok, stale, unknown, duplicate_series, no_identity,
	// source_error, historical.
	Quality string `json:"quality"`
	Source  string `json:"source"`
}

// WANTotal is the WAN sum over counted lines (VIP / logical lines only,
// never physical member views, never Tunnel or SVI traffic).
type WANTotal struct {
	InBPS  *float64 `json:"in_bps"`
	OutBPS *float64 `json:"out_bps"`
	// Complete is true only when every counted line has a valid rate;
	// otherwise the total is not stated (no partial sum is shown as the
	// total).
	Complete     bool    `json:"complete"`
	CountedLines int     `json:"counted_lines"`
	ValidLines   int     `json:"valid_lines"`
	InPoints     []Point `json:"in_points"`
	OutPoints    []Point `json:"out_points"`
}

// WANResult is the WAN domain of a snapshot.
type WANResult struct {
	Lines []WANLine `json:"lines"`
	Total WANTotal  `json:"total"`
	Error string    `json:"error,omitempty"`
}

// ComputeWAN computes line traffic from raw counter series. series is the
// result of WANQuery (nil with fetchErr set on failure).
func ComputeWAN(lines []Line, series []Series, fetchErr string, interval time.Duration, end, now time.Time) WANResult {
	res := WANResult{Lines: []WANLine{}, Error: fetchErr}
	rules := wanRules(interval)
	for _, l := range lines {
		wl := WANLine{Line: l, Source: WANJob}
		switch {
		case l.State == LineUnbound || l.MetricTarget == "":
			wl.Quality = "no_identity"
		case fetchErr != "":
			wl.Quality = "source_error"
		default:
			want := map[string]string{"job": WANJob, WANTargetLabel: l.MetricTarget, WANIfIndexLabel: strconv.Itoa(l.MetricIfIndex)}
			in := pick(series, with(want, "__name__", "ifHCInOctets"))
			out := pick(series, with(want, "__name__", "ifHCOutOctets"))
			if len(in) > 1 || len(out) > 1 {
				// Duplicate series of one interface are never chosen or summed.
				wl.Quality = "duplicate_series"
				break
			}
			from := parseStamp(l.ValidFrom)
			wl.In = attributed(ComputeDirection(samplesOf(in), nil, nil, rules, end, now), from)
			wl.Out = attributed(ComputeDirection(samplesOf(out), nil, nil, rules, end, now), from)
			wl.Quality = directionQuality(wl.In, wl.Out)
			if l.State == LineStale && wl.Quality == "ok" {
				wl.Quality = "ok_inventory_stale"
			}
		}
		if wl.Quality != "ok" && wl.Quality != "ok_inventory_stale" {
			wl.In, wl.Out = emptyDirection(wl.In, wl.Quality, end), emptyDirection(wl.Out, wl.Quality, end)
		}
		wl.InUtilization, wl.OutUtilization, wl.UtilizationReason = utilization(wl)
		res.Lines = append(res.Lines, wl)
	}
	res.Total = wanTotal(res.Lines, end)
	return res
}

func with(m map[string]string, k, v string) map[string]string {
	out := map[string]string{k: v}
	for a, b := range m {
		out[a] = b
	}
	return out
}

func samplesOf(s []Series) []Sample {
	if len(s) == 0 {
		return nil
	}
	return append([]Sample(nil), s[0].Samples...)
}

func parseStamp(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// attributed drops trend points before the line's current generation
// started: they belong to another port or device (history is never
// stitched across a generation).
func attributed(d Direction, from time.Time) Direction {
	if from.IsZero() {
		return d
	}
	for i, p := range d.Points {
		if t := parseStamp(p.T); t.Before(from.Add(time.Minute)) {
			d.Points[i].BPS = nil
		}
	}
	if d.SampleAt != nil && parseStamp(*d.SampleAt).Before(from) {
		d.BPS, d.SampleAt, d.Validity, d.Reason = nil, nil, "unknown", "before_generation"
	}
	return d
}

func emptyDirection(d Direction, reason string, end time.Time) Direction {
	if len(d.Points) == 0 {
		d.Points = grid(end)
	}
	if d.Validity == "" {
		d.Validity = "unknown"
	}
	d.BPS, d.SampleAt = nil, nil
	if d.Reason == "" {
		d.Reason = reason
	}
	return d
}

func directionQuality(in, out Direction) string {
	switch {
	case in.Validity == "valid" && out.Validity == "valid":
		return "ok"
	case in.Validity == "stale" || out.Validity == "stale":
		return "stale"
	}
	return "unknown"
}

func utilization(l WANLine) (*float64, *float64, string) {
	switch l.Capacity.State {
	case "configured", "partial":
	case "untrusted":
		return nil, nil, "capacity_not_line_specific"
	case "conflict":
		return nil, nil, "capacity_conflict"
	default:
		return nil, nil, "capacity_unknown"
	}
	frac := func(bps, cap *float64) *float64 {
		if bps == nil || cap == nil || *cap <= 0 {
			return nil
		}
		v := *bps / *cap
		return &v
	}
	in, out := frac(l.In.BPS, l.Capacity.DownBps), frac(l.Out.BPS, l.Capacity.UpBps)
	reason := ""
	switch {
	case l.In.BPS == nil || l.Out.BPS == nil:
		reason = "rate_unknown"
	case l.Capacity.State == "partial":
		reason = "capacity_one_direction_unknown"
	}
	return in, out, reason
}

func wanTotal(lines []WANLine, end time.Time) WANTotal {
	t := WANTotal{InPoints: []Point{}, OutPoints: []Point{}}
	var counted []WANLine
	for _, l := range lines {
		if l.Counted() {
			counted = append(counted, l)
		}
	}
	t.CountedLines = len(counted)
	if len(counted) == 0 {
		t.InPoints, t.OutPoints = grid(end), grid(end)
		return t
	}
	var in, out float64
	for _, l := range counted {
		if l.In.BPS != nil && l.Out.BPS != nil {
			t.ValidLines++
			in += *l.In.BPS
			out += *l.Out.BPS
		}
	}
	if t.ValidLines == t.CountedLines {
		t.Complete = true
		t.InBPS, t.OutBPS = &in, &out
	}
	sum := func(get func(WANLine) []Point) []Point {
		ref := grid(end)
		pts := make([]Point, 0, len(ref))
		for i, p := range ref {
			var total float64
			ok := true
			for _, l := range counted {
				ps := get(l)
				if i >= len(ps) || ps[i].T != p.T || ps[i].BPS == nil {
					ok = false
					break
				}
				total += *ps[i].BPS
			}
			pt := Point{T: p.T}
			if ok {
				v := total
				pt.BPS = &v
			}
			pts = append(pts, pt)
		}
		return pts
	}
	t.InPoints = sum(func(l WANLine) []Point { return l.In.Points })
	t.OutPoints = sum(func(l WANLine) []Point { return l.Out.Points })
	return t
}

// grid is the trend grid ending at end with no values.
func grid(end time.Time) []Point {
	end = end.Truncate(TrendStep)
	var out []Point
	for t := end.Add(-TrendWindow); !t.After(end); t = t.Add(TrendStep) {
		out = append(out, Point{T: stamp(t)})
	}
	return out
}
