package infra

import (
	"math"
	"sort"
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

// WANUptimeJob is the V1 job of the firewall's sysUpTime (system_uptime
// module, address in target_ip, SNMP_UPTIME_SCRAPE_INTERVAL default 600 s).
const (
	WANUptimeJob    = "infra-fw-snmp"
	wanUptimeWindow = TrendWindow + time.Minute + 20*time.Minute
)

// wanTargets returns the targets and ifIndexes of the lines with traffic.
func wanTargets(lines []Line) (targets, indexes []string) {
	for _, l := range lines {
		if l.MetricTarget == "" || l.MetricIfIndex <= 0 || l.State == LineHistorical || l.State == LineUnbound {
			continue
		}
		targets = append(targets, l.MetricTarget)
		indexes = append(indexes, strconv.Itoa(l.MetricIfIndex))
	}
	return targets, indexes
}

// WANQueries builds the WAN requests of a refresh: raw In/Out counters
// and ifCounterDiscontinuityTime of every line (one request), the scrape
// up of the targets, and the firewall sysUpTime (boot evidence), over the
// trend window plus the rate window.
func WANQueries(lines []Line) []Query {
	targets, indexes := wanTargets(lines)
	if len(targets) == 0 {
		return nil
	}
	var out []Query
	if sel, err := selector([]string{"ifHCInOctets", "ifHCOutOctets", "ifCounterDiscontinuityTime"}, WANJob,
		[][3]string{inSet(WANTargetLabel, targets, false), inSet(WANIfIndexLabel, indexes, false)}, TrendWindow+time.Minute); err == nil {
		out = append(out, Query{Domain: "wan", PromQL: sel})
	}
	if sel, err := selector([]string{"up"}, WANJob, [][3]string{inSet(WANTargetLabel, targets, false)}, TrendWindow+time.Minute); err == nil {
		out = append(out, Query{Domain: "wan", PromQL: sel})
	}
	if sel, err := selector([]string{"sysUpTime"}, WANUptimeJob, [][3]string{inSet("target_ip", targets, false)}, wanUptimeWindow); err == nil {
		out = append(out, Query{Domain: "wan", PromQL: sel})
	}
	return out
}

// WANSubjects are the attribution subjects of the lines (B2-R01).
func WANSubjects(lines []Line) []Subject {
	var out []Subject
	for _, l := range lines {
		if l.MetricTarget == "" || l.MetricIfIndex <= 0 || l.State == LineHistorical || l.State == LineUnbound {
			continue
		}
		out = append(out, Subject{Key: l.ID, Address: l.MetricTarget, IfIndex: l.MetricIfIndex})
	}
	return out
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
	// Binding is the attribution state of the line's interface (bound,
	// unbound, no_port, untrusted, changed, ...; B2-R01).
	Binding string `json:"binding"`
}

// WANTotal is the WAN sum over counted lines (VIP / logical lines only,
// never physical member views, never Tunnel or SVI traffic).
type WANTotal struct {
	InBPS  *float64 `json:"in_bps"`
	OutBPS *float64 `json:"out_bps"`
	// Complete is true only when every counted line has a valid rate;
	// otherwise the total is not stated (no partial sum is shown as the
	// total).
	Complete     bool `json:"complete"`
	CountedLines int  `json:"counted_lines"`
	// Continuity: confirmed when every summed rate is, else unverified.
	Continuity string `json:"continuity,omitempty"`
	// Ambiguous counts counted lines left out of the total because their
	// identity is ambiguous (B2-R03); the total is then not complete.
	Ambiguous  int     `json:"ambiguous_lines"`
	ValidLines int     `json:"valid_lines"`
	InPoints   []Point `json:"in_points"`
	OutPoints  []Point `json:"out_points"`
}

// WANResult is the WAN domain of a snapshot.
type WANResult struct {
	Lines []WANLine `json:"lines"`
	Total WANTotal  `json:"total"`
	Error string    `json:"error,omitempty"`
}

// ComputeWAN computes line traffic from raw series (WANQueries) and the
// attribution of each line. fetchErr is the error of any WAN request: a
// partial source never yields a rate.
func ComputeWAN(lines []Line, series []Series, fetchErr string, bind Bindings, interval time.Duration, end, now time.Time) WANResult {
	res := WANResult{Lines: []WANLine{}, Error: fetchErr}
	rules := wanRules(interval)
	idx := byTarget(series, WANTargetLabel)
	uptime := byTarget(series, "target_ip")
	for _, l := range lines {
		wl := WANLine{Line: l, Source: WANJob, Binding: BindingUnbound}
		b := bind.Get(l.ID)
		if l.MetricTarget != "" && l.State != LineUnbound && l.State != LineHistorical {
			wl.Binding = b.State
		}
		switch {
		case l.State == LineHistorical:
			wl.Quality = "historical"
		case l.State == LineUnbound || l.MetricTarget == "":
			wl.Quality = "no_identity"
		case fetchErr != "":
			wl.Quality = "source_error"
		case !bind.Active:
			wl.Quality, wl.Binding = "workspace_inactive", BindingInactive
		case b.State != BindingBound:
			wl.Quality = "no_device_binding"
		default:
			seg, ok := b.SegmentAt(end)
			switch {
			case !ok:
				wl.Quality = "no_device_binding"
			case l.DeviceID != "" && l.DeviceID != seg.DeviceID || l.PortID != "" && l.PortID != seg.PortID:
				// The inventory names another device or port than the
				// trusted binding: neither is served as current.
				wl.Quality = "binding_mismatch"
			default:
				wl.DeviceID, wl.PortID = seg.DeviceID, seg.PortID
				wl.Quality = wanDirections(&wl, b, seg, idx, uptime, rules, end, now)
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

func wanDirections(wl *WANLine, b Binding, curSeg Seg, idx, uptime map[string][]Series, rules RateRules, end, now time.Time) string {
	l := wl.Line
	mine := idx[WANJob+"|"+l.MetricTarget]
	want := map[string]string{"job": WANJob, WANTargetLabel: l.MetricTarget, WANIfIndexLabel: strconv.Itoa(l.MetricIfIndex)}
	in := pick(mine, with(want, "__name__", "ifHCInOctets"))
	out := pick(mine, with(want, "__name__", "ifHCOutOctets"))
	disc := pick(mine, with(want, "__name__", "ifCounterDiscontinuityTime"))
	up := pick(mine, map[string]string{"__name__": "up", "job": WANJob, WANTargetLabel: l.MetricTarget})
	upt := pick(uptime[WANUptimeJob+"|"+l.MetricTarget], map[string]string{"__name__": "sysUpTime", "job": WANUptimeJob, "target_ip": l.MetricTarget})
	if len(in) > 1 || len(out) > 1 || len(disc) > 1 || len(up) > 1 || len(upt) > 1 {
		// Duplicate series of one interface are never chosen or summed.
		return "duplicate_series"
	}
	var uptAttr []Sample
	for _, s := range samplesOf(upt) {
		if _, ok := b.SegmentAt(s.At); ok {
			uptAttr = append(uptAttr, s)
		}
	}
	ev := wanEvidence(b, curSeg, samplesOf(disc), samplesOf(up), boots(uptAttr), end)
	wl.In = ComputeDirection(samplesOf(in), ev, rules, end, now)
	wl.Out = ComputeDirection(samplesOf(out), ev, rules, end, now)
	q := directionQuality(wl.In, wl.Out)
	if l.State == LineStale && q == "ok" {
		q = "ok_inventory_stale"
	}
	return q
}

// wanEvidence builds the per-sample evidence of one WAN interface: the
// attribution segment, the discontinuity value (required at every sample
// when the series exists), the boot instant from sysUpTime, and the
// scrape up at the same timestamp (V1 requires up at the sample time).
func wanEvidence(b Binding, curSeg Seg, disc, up []Sample, bootAt []time.Time, end time.Time) Evidence {
	haveDisc, haveUp := len(disc) > 0, len(up) > 0
	curKey := curSeg.Key()
	curBoot := bootBefore(bootAt, end)
	var latestDiscVal float64
	haveLatestDisc := false
	if haveDisc {
		for _, s := range disc {
			if sg, ok := b.SegmentAt(s.At); ok && sg.Key() == curKey && !s.At.After(end) {
				latestDiscVal = s.V
				haveLatestDisc = true
			}
		}
	}
	ev := Evidence{
		IntervalBlocked: b.OverlapsOther,
		CurrentSegment: func(at time.Time) bool {
			sg, ok := b.SegmentAt(at)
			if !ok || sg.Key() != curKey {
				return false
			}
			if !curBoot.IsZero() && !bootBefore(bootAt, at).Equal(curBoot) {
				return false
			}
			if haveLatestDisc {
				v, ok := valueAt(disc, at)
				if !ok || v != latestDiscVal {
					return false
				}
			}
			return true
		},
	}
	if haveUp {
		ev.Active = func(at time.Time) bool { v, ok := valueAt(up, at); return ok && v == 1 }
	}
	ev.Segment = func(at time.Time) (string, bool) {
		seg, ok := b.SegmentAt(at)
		if !ok {
			return "", false
		}
		key := seg.Key()
		if haveDisc {
			v, ok := valueAt(disc, at)
			if !ok {
				return "", false
			}
			key += "|d" + strconv.FormatFloat(v, 'f', -1, 64)
		}
		if bt := bootBefore(bootAt, at); !bt.IsZero() {
			key += "|b" + strconv.FormatInt(bt.Unix(), 10)
		}
		return key, true
	}
	// Confirmed continuity needs all three facts at the sample: the
	// discontinuity time, a successful scrape (a reboot fails at least one
	// scrape of the 10 s job) and a boot instant known from sysUpTime
	// (without it a reboot whose discontinuity time stays 0 is invisible).
	// Limit: a reboot inside one scrape interval with no failed scrape and
	// no sysUpTime sample since is not detected.
	ev.Confirmed = func(at time.Time) bool {
		if !haveDisc || !haveUp || bootBefore(bootAt, at).IsZero() {
			return false
		}
		_, ok := valueAt(disc, at)
		u, ok2 := valueAt(up, at)
		return ok && ok2 && u == 1
	}
	return ev
}

// bootSlack absorbs scrape jitter when two sysUpTime samples state the
// same boot instant.
const bootSlack = 10 * time.Second

// boots derives the distinct boot instants (sample time - sysUpTime) of a
// device. A 32-bit sysUpTime wrap reads as a boot: the series breaks,
// which is conservative.
func boots(upt []Sample) []time.Time {
	var out []time.Time
	for _, s := range upt {
		if s.V < 0 || math.IsNaN(s.V) || math.IsInf(s.V, 0) {
			continue
		}
		bt := s.At.Add(-time.Duration(s.V * float64(10*time.Millisecond)))
		if n := len(out); n > 0 && absDur(bt.Sub(out[n-1])) <= bootSlack {
			continue
		}
		out = append(out, bt)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Before(out[j]) })
	return out
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func bootBefore(bs []time.Time, at time.Time) time.Time {
	var out time.Time
	for _, b := range bs {
		if b.After(at) {
			break
		}
		out = b
	}
	return out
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

func emptyDirection(d Direction, reason string, end time.Time) Direction {
	if len(d.Points) == 0 {
		d.Points = grid(end)
	}
	if d.Validity == "" || d.Validity == "valid" {
		d.Validity = "unknown"
	}
	d.BPS, d.SampleAt, d.Continuity = nil, nil, ""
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
	for _, l := range lines {
		if l.Ambiguous && l.State != LineHistorical {
			t.Ambiguous++
		}
	}
	if len(counted) == 0 {
		t.InPoints, t.OutPoints = grid(end), grid(end)
		return t
	}
	var in, out float64
	t.Continuity = "confirmed"
	for _, l := range counted {
		if l.In.BPS != nil && l.Out.BPS != nil {
			t.ValidLines++
			in += *l.In.BPS
			out += *l.Out.BPS
			if l.In.Continuity != "confirmed" || l.Out.Continuity != "confirmed" {
				t.Continuity = "unverified"
			}
		}
	}
	if t.ValidLines == t.CountedLines && t.Ambiguous == 0 {
		t.Complete = true
		t.InBPS, t.OutBPS = &in, &out
	} else {
		t.Continuity = ""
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
	if t.Ambiguous > 0 {
		// A total missing an ambiguous exit is not the WAN total.
		t.InPoints, t.OutPoints = grid(end), grid(end)
		return t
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
