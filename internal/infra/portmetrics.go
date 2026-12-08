package infra

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"time"
)

// V2.0-C C9 / C-R01: current operational state, traffic, error and discard
// rates, capacity and utilisation of any port, for the Inspector.
//
// The values are computed at the topology refresh from the stored counters
// of the V1 switch ifmib job (snmp_exporter: target_ip + ifIndex). A GET
// only reads the published result and never queries Prometheus or starts
// an SNMP walk.
//
// Attribution follows B2-R01 (binding.go): a sample belongs to the port
// only inside a segment of its binding: the window in which the Workspace's
// verified device held the scraped address, intersected with the window in
// which the ifIndex mapped one stable port in one boot epoch, and outside
// every window in which another device (of any Workspace) held the address.
// The binding is read before the requests and again after them; a subject
// whose binding changed in between is not published as current. Current
// values come only from the current segment: an address reused by another
// event, a replaced physical port or an ifIndex renumbering never lends its
// samples. Rates follow the B2-R02 counter rules; continuity is confirmed
// only with a discontinuity value, a successful scrape and a known boot
// instant (sysUpTime) at every sample used, otherwise it is unverified.

// PortJob is the job carrying per-port interface counters.
const PortJob = "infra-switch-ifmib"

// portCounterMetrics are the counters of a port.
var portCounterMetrics = []string{"ifHCInOctets", "ifHCOutOctets", "ifInErrors", "ifOutErrors", "ifInDiscards", "ifOutDiscards"}

func init() {
	for _, m := range portCounterMetrics {
		allowedRawMetrics[m] = true
	}
	allowedRawMetrics["ifHighSpeed"] = true
}

const (
	// PortMetricsWindow is the counter window read per refresh.
	PortMetricsWindow = 3 * time.Minute
	// PortMaxAge is the staleness bound of a current value (V1 switch
	// ifmib, as business VLAN).
	PortMaxAge = 95 * time.Second
	// MaxPortSubjects bounds the ports of one refresh (per Workspace).
	MaxPortSubjects = 2048
	// portBindingWindow is the attribution window: it covers the counter
	// window and the sysUpTime samples (600 s job) that date boots.
	portBindingWindow = wanUptimeWindow
)

// PortSubject is one port to measure: the stable port and its device, the
// device's current management address (target_ip) and the port's current
// ifIndex as the topology knows them. They are checked against the binding
// history; they are never trusted by themselves.
type PortSubject struct {
	Key      string // caller's key (device|port)
	DeviceID string
	PortID   string
	Address  string
	IfIndex  int
}

// PortMetrics are the current values of one port. A nil value means no
// trustworthy value (with a reason), never zero.
type PortMetrics struct {
	Status      string   `json:"status"`     // up, down, unknown
	SampledAt   *string  `json:"sampled_at"` // of the status
	InBPS       *float64 `json:"in_bps"`
	OutBPS      *float64 `json:"out_bps"`
	InErrors    *float64 `json:"in_errors_per_s"`
	OutErrors   *float64 `json:"out_errors_per_s"`
	InDiscards  *float64 `json:"in_discards_per_s"`
	OutDiscards *float64 `json:"out_discards_per_s"`
	// CapacityBPS is the port's current ifHighSpeed (bits/s) in the
	// current segment; nil when not known (utilisation is then unknown).
	CapacityBPS    *float64 `json:"capacity_bps"`
	InUtilization  *float64 `json:"in_utilization"` // fraction of capacity
	OutUtilization *float64 `json:"out_utilization"`
	// FieldSampledAt is the newest sample behind each value.
	FieldSampledAt map[string]string `json:"field_sampled_at,omitempty"`
	// ValidUntil: the values are current until the first of their max
	// ages and the end of the binding segment; nil without values.
	ValidUntil *string `json:"valid_until"`
	// Validity: valid (every rate computed), partial, unknown or stale.
	Validity string `json:"validity"`
	// Continuity of the computed rates: confirmed (discontinuity, scrape
	// and boot evidence at every sample used) or unverified; empty
	// without rates.
	Continuity string `json:"continuity,omitempty"`
	// Binding is the attribution state of the port (bound, or why not).
	Binding string `json:"binding"`
	IfIndex int    `json:"if_index,omitempty"`
	Epoch   string `json:"boot_epoch,omitempty"`
	// Reasons per field without a value (reset, discontinuity, gap,
	// invalid, no_samples, stale, capacity_unknown, ...) and "binding" /
	// "budget" / "source" for the port as a whole.
	Reasons map[string]string `json:"reasons,omitempty"`
	Source  string            `json:"source"`
}

// ErrPortBindingRead marks a failed attribution read (as opposed to a
// failed Prometheus request).
var ErrPortBindingRead = errors.New("port binding read failed")

// UnknownPortMetrics is the value of a port that was not measured.
func UnknownPortMetrics(scope, reason string) PortMetrics {
	return PortMetrics{Status: "unknown", Validity: "unknown", Binding: "unknown", Source: "prometheus:" + PortJob, Reasons: map[string]string{scope: reason}}
}

// SelectPortSubjects applies the per-refresh budget with a stable rule: the
// subjects in key order (device, then port), the first budget of them. The
// rest are returned so the caller states port_budget_exceeded for them; a
// port is never dropped silently or by map order.
func SelectPortSubjects(subjects []PortSubject, budget int) (kept, over []PortSubject) {
	if budget <= 0 {
		budget = MaxPortSubjects
	}
	s := append([]PortSubject(nil), subjects...)
	sort.SliceStable(s, func(i, j int) bool { return s[i].Key < s[j].Key })
	if len(s) <= budget {
		return s, nil
	}
	return s[:budget], s[budget:]
}

// PortMetricsQueries are the bounded requests of a refresh: the counters,
// status, discontinuity and speed of the bound (target, ifIndex) pairs, the
// scrape status of the targets, and sysUpTime for boot evidence.
func PortMetricsQueries(targets []string, indexes []int) []string {
	var ts, idx []string
	seenT, seenI := map[string]bool{}, map[int]bool{}
	for _, t := range targets {
		if _, ok := ipv4(t); ok && !seenT[t] {
			seenT[t] = true
			ts = append(ts, t)
		}
	}
	for _, i := range indexes {
		if i > 0 && !seenI[i] {
			seenI[i] = true
			idx = append(idx, strconv.Itoa(i))
		}
	}
	sort.Strings(ts)
	sort.Strings(idx)
	if len(ts) == 0 || len(idx) == 0 {
		return nil
	}
	var out []string
	metrics := append(append([]string{}, portCounterMetrics...), "ifOperStatus", "ifCounterDiscontinuityTime", "ifHighSpeed")
	if sel, err := selector(metrics, PortJob, [][3]string{inSet("target_ip", ts, false), inSet("ifIndex", idx, false)}, PortMetricsWindow); err == nil {
		out = append(out, sel)
	}
	if sel, err := selector([]string{"up"}, PortJob, [][3]string{inSet("target_ip", ts, false)}, PortMetricsWindow); err == nil {
		out = append(out, sel)
	}
	if sel, err := selector([]string{"sysUpTime"}, UptimeJob, [][3]string{inSet("target_ip", ts, false)}, wanUptimeWindow); err == nil {
		out = append(out, sel)
	}
	return out
}

// PortReader reads the current values of ports of one Workspace.
type PortReader struct {
	Reader     Reader
	Attributor Attributor
	// Budget bounds the ports of one refresh (MaxPortSubjects when 0).
	Budget int
}

func portSubjects(subjects []PortSubject) []Subject {
	out := make([]Subject, 0, len(subjects))
	for _, s := range subjects {
		out = append(out, Subject{Key: s.Key, Address: s.Address, IfIndex: s.IfIndex})
	}
	return out
}

// Read measures subjects of ws at now: the binding is resolved, the bound
// pairs are requested (at most three requests), the binding is resolved
// again, and the values are computed from the samples of the current
// segment only. Every subject gets an entry: a value or a reason. A failed
// binding read or request returns an error (the caller states the ports
// unknown; a partial source never yields a rate).
func (p PortReader) Read(ctx context.Context, ws string, subjects []PortSubject, now time.Time) (map[string]PortMetrics, error) {
	out := make(map[string]PortMetrics, len(subjects))
	kept, over := SelectPortSubjects(subjects, p.Budget)
	for _, s := range over {
		out[s.Key] = UnknownPortMetrics("budget", "port_budget_exceeded")
	}
	if len(kept) == 0 {
		return out, nil
	}
	if p.Attributor == nil || p.Reader == nil {
		for _, s := range kept {
			out[s.Key] = UnknownPortMetrics("binding", "attribution_unavailable")
		}
		return out, nil
	}
	from := now.Add(-portBindingWindow)
	pre, err := p.Attributor.Resolve(ctx, ws, portSubjects(kept), nil, from, now)
	if err != nil {
		return nil, errors.Join(ErrPortBindingRead, err)
	}
	// Only pairs bound now are requested; a subject without a current
	// binding is never queried.
	var targets []string
	var indexes []int
	for _, s := range kept {
		if subjectBindingReason(pre, s, now) != "" {
			continue
		}
		targets = append(targets, s.Address)
		for _, sg := range pre.Get(s.Key).Segments {
			indexes = append(indexes, sg.IfIndex)
		}
	}
	var series []Series
	for _, q := range PortMetricsQueries(targets, indexes) {
		raw, err := p.Reader.QueryRawSamples(ctx, q, now)
		if err != nil {
			return nil, err
		}
		series = append(series, convert(raw)...)
	}
	post, err := p.Attributor.Resolve(ctx, ws, portSubjects(kept), nil, from, now)
	if err != nil {
		return nil, errors.Join(ErrPortBindingRead, err)
	}
	// A binding that changed while the requests ran is not current; a
	// subject bound only after the requests was not requested.
	for k, b := range post.By {
		if old, ok := pre.By[k]; !ok || old.Fingerprint != b.Fingerprint {
			b.State = BindingChanged
			post.By[k] = b
		}
	}
	post.Active = post.Active && pre.Active
	for k, v := range ComputePortMetrics(series, kept, post, now) {
		out[k] = v
	}
	return out, nil
}

// subjectBindingReason is why a subject has no current attribution ("" if
// it has one that matches the topology's device, port and ifIndex).
func subjectBindingReason(bind Bindings, s PortSubject, now time.Time) string {
	if !bind.Active {
		return BindingInactive
	}
	b := bind.Get(s.Key)
	if b.State != BindingBound {
		return b.State
	}
	seg, ok := b.SegmentAt(now)
	switch {
	case !ok:
		return "not_current"
	case seg.DeviceID != s.DeviceID || seg.PortID != s.PortID || seg.IfIndex != s.IfIndex:
		// The topology names another device, port or ifIndex than the
		// trusted binding: neither is served as current.
		return "mismatch"
	}
	return ""
}

// targetSeries are the series of one target: port metrics keyed by
// metric|ifIndex, the scrape status and sysUpTime.
type targetSeries struct {
	ports  map[string][]Series
	up     []Series
	uptime []Series
}

// ComputePortMetrics computes the current values of each subject from raw
// series and the attribution (pure: tests and the refresh use the same
// function).
func ComputePortMetrics(series []Series, subjects []PortSubject, bind Bindings, now time.Time) map[string]PortMetrics {
	byTarget := map[string]*targetSeries{}
	get := func(t string) *targetSeries {
		ts, ok := byTarget[t]
		if !ok {
			ts = &targetSeries{ports: map[string][]Series{}}
			byTarget[t] = ts
		}
		return ts
	}
	for _, s := range series {
		switch {
		case s.Labels["job"] == UptimeJob && s.Labels["__name__"] == "sysUpTime":
			ts := get(s.Labels["target_ip"])
			ts.uptime = append(ts.uptime, s)
		case s.Labels["job"] != PortJob:
		case s.Labels["__name__"] == "up":
			ts := get(s.Labels["target_ip"])
			ts.up = append(ts.up, s)
		default:
			ts := get(s.Labels["target_ip"])
			k := s.Labels["__name__"] + "|" + s.Labels["ifIndex"]
			ts.ports[k] = append(ts.ports[k], s)
		}
	}
	rules := RateRules{Mode: ModeWindow, Window: time.Minute + 30*time.Second, MaxGap: 75 * time.Second, MaxAge: PortMaxAge}
	out := make(map[string]PortMetrics, len(subjects))
	for _, sub := range subjects {
		ts := byTarget[sub.Address]
		if ts == nil {
			ts = &targetSeries{ports: map[string][]Series{}}
		}
		out[sub.Key] = computePort(sub, bind, ts, rules, now)
	}
	return out
}

func computePort(sub PortSubject, bind Bindings, ts *targetSeries, rules RateRules, now time.Time) PortMetrics {
	m := PortMetrics{Status: "unknown", Validity: "unknown", Source: "prometheus:" + PortJob, Reasons: map[string]string{}, FieldSampledAt: map[string]string{}}
	fail := func(scope, reason string) PortMetrics {
		m.Reasons = map[string]string{scope: reason}
		m.FieldSampledAt = nil
		return m
	}
	if reason := subjectBindingReason(bind, sub, now); reason != "" {
		m.Binding = reason
		return fail("binding", "binding_"+reason)
	}
	b := bind.Get(sub.Key)
	seg, _ := b.SegmentAt(now)
	m.Binding, m.IfIndex, m.Epoch = BindingBound, seg.IfIndex, seg.Epoch
	if len(ts.up) != 1 {
		return fail("source", "scrape_status_missing_or_duplicate")
	}
	if len(ts.uptime) > 1 {
		return fail("source", "duplicate_series")
	}
	indexes := map[int]bool{}
	for _, sg := range b.Segments {
		indexes[sg.IfIndex] = true
	}
	// merged returns the samples of metric taken, at each time, from the
	// ifIndex the binding maps then (outside other holders' windows).
	duplicate := false
	merged := func(metric string) []Sample {
		var out []Sample
		for idx := range indexes {
			found := ts.ports[metric+"|"+strconv.Itoa(idx)]
			if len(found) > 1 {
				duplicate = true
				return nil
			}
			for _, x := range samplesOf(found) {
				if sg, ok := b.SegmentAt(x.At); ok && sg.IfIndex == idx {
					out = append(out, x)
				}
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
		return out
	}
	oper, disc, speed := merged("ifOperStatus"), merged("ifCounterDiscontinuityTime"), merged("ifHighSpeed")
	counters := map[string][]Sample{}
	for _, c := range portCounterMetrics {
		counters[c] = merged(c)
	}
	if duplicate {
		return fail("source", "duplicate_series")
	}
	upS := ts.up[0].Samples
	curKey := seg.Key()
	var uptAttr []Sample
	for _, s := range samplesOf(ts.uptime) {
		if _, ok := b.SegmentAt(s.At); ok {
			uptAttr = append(uptAttr, s)
		}
	}
	bootAt := boots(uptAttr)
	curBoot := bootBefore(bootAt, now)
	var latestDisc float64
	haveLatestDisc := false
	for _, s := range disc {
		if sg, ok := b.SegmentAt(s.At); ok && sg.Key() == curKey && !s.At.After(now) {
			latestDisc, haveLatestDisc = s.V, true
		}
	}
	requireDisc := len(disc) > 0
	scraped := func(at time.Time) bool { u, ok := valueAt(upS, at); return ok && u == 1 }
	current := func(at time.Time) bool {
		sg, ok := b.SegmentAt(at)
		if !ok || sg.Key() != curKey {
			return false
		}
		if !curBoot.IsZero() && !bootBefore(bootAt, at).Equal(curBoot) {
			return false
		}
		if haveLatestDisc {
			v, ok := valueAt(disc, at)
			if !ok || v != latestDisc {
				return false
			}
		}
		return true
	}
	ev := Evidence{
		// A counter sample counts only from a successful scrape.
		Active:          scraped,
		IntervalBlocked: b.OverlapsOther,
		CurrentSegment:  current,
		Segment: func(at time.Time) (string, bool) {
			sg, ok := b.SegmentAt(at)
			if !ok {
				return "", false
			}
			k := sg.Key()
			if requireDisc {
				v, ok := valueAt(disc, at)
				if !ok {
					return "", false
				}
				k += "|d" + strconv.FormatFloat(v, 'f', -1, 64)
			}
			if bt := bootBefore(bootAt, at); !bt.IsZero() {
				k += "|b" + strconv.FormatInt(bt.Unix(), 10)
			}
			return k, true
		},
		// Confirmed only with all three facts at the sample: a constant
		// discontinuity value alone does not exclude a reboot.
		Confirmed: func(at time.Time) bool {
			if bootBefore(bootAt, at).IsZero() {
				return false
			}
			_, ok := valueAt(disc, at)
			return ok && scraped(at)
		},
	}
	var validUntil time.Time
	limit := func(at time.Time) {
		if u := at.Add(PortMaxAge); validUntil.IsZero() || u.Before(validUntil) {
			validUntil = u
		}
	}
	// Status: the newest sample of the current segment, from a successful
	// scrape, within the max age.
	if s, ok := newestCurrent(oper, current, scraped); ok && now.Sub(s.At) <= PortMaxAge {
		switch s.V {
		case 1:
			m.Status = "up"
		case 2:
			m.Status = "down"
		}
		at := stamp(s.At)
		m.SampledAt = &at
		m.FieldSampledAt["status"] = at
		limit(s.At)
	} else if ok {
		m.Reasons["status"] = "stale"
	} else {
		m.Reasons["status"] = "no_samples"
	}
	fields := []struct {
		name, field string
		dst         **float64
		scale       float64
	}{
		{"ifHCInOctets", "in_bps", &m.InBPS, 1},
		{"ifHCOutOctets", "out_bps", &m.OutBPS, 1},
		// Packet counters: ComputeDirection states bits (x8) per second.
		{"ifInErrors", "in_errors_per_s", &m.InErrors, 1.0 / 8},
		{"ifOutErrors", "out_errors_per_s", &m.OutErrors, 1.0 / 8},
		{"ifInDiscards", "in_discards_per_s", &m.InDiscards, 1.0 / 8},
		{"ifOutDiscards", "out_discards_per_s", &m.OutDiscards, 1.0 / 8},
	}
	have, unverified, stale := 0, false, false
	for _, f := range fields {
		samples := counters[f.name]
		if len(samples) == 0 {
			m.Reasons[f.field] = "no_samples"
			continue
		}
		d := ComputeDirection(samples, ev, rules, now, now)
		if d.BPS == nil {
			m.Reasons[f.field] = directionReason(d)
			stale = stale || d.Validity == "stale"
			continue
		}
		v := *d.BPS * f.scale
		*f.dst = &v
		have++
		if d.SampleAt != nil {
			m.FieldSampledAt[f.field] = *d.SampleAt
			if t, err := time.Parse(time.RFC3339Nano, *d.SampleAt); err == nil {
				limit(t)
			}
		}
		if d.Continuity != "confirmed" {
			unverified = true
		}
	}
	// Capacity: the current segment's newest ifHighSpeed (Mbit/s).
	if s, ok := newestCurrent(speed, current, scraped); ok && now.Sub(s.At) <= PortMaxAge && s.V > 0 {
		c := s.V * 1e6
		m.CapacityBPS = &c
		m.FieldSampledAt["capacity_bps"] = stamp(s.At)
	} else {
		m.Reasons["capacity_bps"] = "capacity_unknown"
	}
	frac := func(v *float64, field string) *float64 {
		if v == nil || m.CapacityBPS == nil {
			m.Reasons[field] = "capacity_or_rate_unknown"
			return nil
		}
		x := *v / *m.CapacityBPS
		return &x
	}
	m.InUtilization, m.OutUtilization = frac(m.InBPS, "in_utilization"), frac(m.OutBPS, "out_utilization")
	switch {
	case have == len(fields):
		m.Validity = "valid"
	case have > 0:
		m.Validity = "partial"
	case stale || m.Reasons["status"] == "stale":
		m.Validity = "stale"
	}
	if have > 0 {
		m.Continuity = "confirmed"
		if unverified {
			m.Continuity = "unverified"
		}
	}
	if have > 0 || m.SampledAt != nil {
		if u := b.ValidUntil(now); !u.IsZero() && u.Before(validUntil) {
			validUntil = u
		}
		if !validUntil.IsZero() {
			s := stamp(validUntil)
			m.ValidUntil = &s
		}
	}
	if len(m.Reasons) == 0 {
		m.Reasons = nil
	}
	if len(m.FieldSampledAt) == 0 {
		m.FieldSampledAt = nil
	}
	return m
}

// newestCurrent is the newest sample of the current segment taken by a
// successful scrape.
func newestCurrent(s []Sample, current, scraped func(time.Time) bool) (Sample, bool) {
	for i := len(s) - 1; i >= 0; i-- {
		if current(s[i].At) && scraped(s[i].At) {
			return s[i], true
		}
	}
	return Sample{}, false
}

// directionReason names why a direction has no current value: the kind
// of counter break (reset, discontinuity, reboot, gap, invalid) when the
// window has one, otherwise the rate rules' reason.
func directionReason(d Direction) string {
	if d.Reason == "counter_break_in_window" || d.Reason == "" {
		// The continuity key includes ifCounterDiscontinuityTime and the
		// boot instant: a key change (counter.Reboot) is a discontinuity.
		for _, k := range [][2]string{{"reboot", "discontinuity"}, {"reset", "reset"}, {"undetermined", "reset"}, {"gap", "gap"}, {"invalid", "invalid"}, {"duplicate", "invalid"}} {
			if d.Steps[k[0]] > 0 {
				return k[1]
			}
		}
	}
	if d.Reason != "" {
		return d.Reason
	}
	return "insufficient_samples"
}
