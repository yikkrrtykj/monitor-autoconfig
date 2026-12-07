package infra

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// WAN history (V2.0-D F01; V1 WAN traffic history parity). The live view
// carries only the 15-minute trend window; this read covers a preset or a
// custom range of up to 7 days and never presents the live window as the
// history.
//
// Identity: a line key is metric_target + ifIndex (V1). Each generation of
// a key froze its trusted (device, port) binding; a point of generation g
// is served only while the B0 attribution segment of that address and
// ifIndex names g's port (or, for a generation without a port, any single
// trusted segment) for the whole rate window. History is therefore never
// joined by today's ifIndex or address: a replaced device, a re-indexed
// port or another holder of the address yields a gap, not borrowed data.
//
// Rates: Prometheus rate() of ifHCIn/OutOctets x 8 over the window, with
// every window that contains a counter decrease (resets) or a change of
// ifCounterDiscontinuityTime removed (stricter than Prometheus' reset
// repair, as the live view). A window with fewer than two samples has no
// rate. A failed query is an error of that line, never zeros.

// WAN history bounds.
const (
	WANHistoryMaxLines  = 4
	WANHistoryMaxSpan   = 7 * 24 * time.Hour
	WANHistoryPoints    = 240
	wanHistoryMinStep   = 15 * time.Second
	wanHistoryMinWindow = time.Minute // V1 rate(...[1m])
	// wanHistoryMaxQueries bounds the Prometheus requests of one read
	// (two per generation in range).
	wanHistoryMaxQueries = 24
	// WANHistoryMaxInFlight bounds concurrent history reads.
	WANHistoryMaxInFlight = 4
)

// WANHistoryPresets are the fixed history windows.
var WANHistoryPresets = map[string]time.Duration{
	"5m": 5 * time.Minute, "15m": 15 * time.Minute, "30m": 30 * time.Minute,
	"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour,
}

// RangeReader is the Prometheus range access of history reads (selectors
// are built by the server only).
type RangeReader interface {
	QueryRange(ctx context.Context, promql string, start, end time.Time, step time.Duration) ([]prom.RawSeries, error)
}

// WANHistoryRequest is a validated request.
type WANHistoryRequest struct {
	LineIDs    []string
	Start, End time.Time
}

// ParseWANHistory validates line keys and a preset or a custom range.
func ParseWANHistory(ids []string, preset, start, end string, now time.Time) (WANHistoryRequest, error) {
	bad := func(reason, m string) (WANHistoryRequest, error) {
		return WANHistoryRequest{}, apperr.Reasoned(apperr.CodeBadRequest, reason, m, nil)
	}
	if len(ids) == 0 || len(ids) > WANHistoryMaxLines {
		return bad("wan_history_lines", "between 1 and 4 lines")
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || len(id) > 160 || seen[id] {
			return bad("wan_history_lines", "invalid or repeated line")
		}
		seen[id] = true
	}
	r := WANHistoryRequest{LineIDs: ids}
	switch {
	case preset != "" && start == "" && end == "":
		d, ok := WANHistoryPresets[preset]
		if !ok {
			return bad("wan_history_range", "unknown range")
		}
		r.End = now.UTC().Truncate(time.Second)
		r.Start = r.End.Add(-d)
	case preset == "" && start != "" && end != "":
		s, err1 := time.Parse(time.RFC3339, start)
		e, err2 := time.Parse(time.RFC3339, end)
		if err1 != nil || err2 != nil {
			return bad("wan_history_range", "start and end must be RFC 3339")
		}
		r.Start, r.End = s.UTC().Truncate(time.Second), e.UTC().Truncate(time.Second)
		if r.End.Sub(r.Start) < time.Minute || r.End.After(now.Add(time.Minute)) || r.End.Sub(r.Start) > WANHistoryMaxSpan || now.Sub(r.Start) > WANHistoryMaxSpan+time.Hour {
			return bad("wan_history_range", "range must be ordered, at least 1 min, not in the future and at most 7 d within the last 7 d")
		}
	default:
		return bad("wan_history_range", "give a range or start and end")
	}
	return r, nil
}

// wanHistoryStep returns the evaluation step and rate window of a span:
// at most WANHistoryPoints points, never below the client's 15 s step;
// the window covers the step so every sample counts.
func wanHistoryStep(span time.Duration) (step, window time.Duration) {
	step = time.Duration(math.Ceil(float64(span)/float64(WANHistoryPoints)/float64(time.Second))) * time.Second
	if step < wanHistoryMinStep {
		step = wanHistoryMinStep
	}
	window = step
	if window < wanHistoryMinWindow {
		window = wanHistoryMinWindow
	}
	return step, window
}

// WANHistoryPoint is one point; a nil rate is a gap.
type WANHistoryPoint struct {
	T      string   `json:"t"`
	InBPS  *float64 `json:"in_bps"`
	OutBPS *float64 `json:"out_bps"`
}

// WANHistoryGeneration is one generation of the line inside the range.
type WANHistoryGeneration struct {
	Generation int    `json:"generation"`
	DeviceID   string `json:"device_id,omitempty"`
	PortID     string `json:"port_id,omitempty"`
	From       string `json:"from"`
	To         string `json:"to"`
	// EndReason: device_replaced, port_changed, binding_gained,
	// binding_lost, removed; empty for the current generation.
	EndReason string `json:"end_reason,omitempty"`
	// Attribution: bound, or the binding state that kept it from data.
	Attribution string `json:"attribution"`
	Error       string `json:"error,omitempty"`
}

// WANHistoryLine is the history of one line.
type WANHistoryLine struct {
	ID          string                 `json:"id"`
	Name        string                 `json:"name"`
	Role        string                 `json:"role"`
	Observation string                 `json:"observation"`
	State       string                 `json:"state"`
	Capacity    Capacity               `json:"capacity"`
	Generations []WANHistoryGeneration `json:"generations"`
	Points      []WANHistoryPoint      `json:"points"`
	// Coverage counts grid points with a rate per direction.
	InPoints  int `json:"in_points"`
	OutPoints int `json:"out_points"`
	// Gaps counts points without a rate by reason: no_generation (the
	// line did not exist), not_attributed (no trusted segment of the
	// generation's port), no_rate (missing samples, a counter reset or a
	// discontinuity), source_error.
	Gaps  map[string]int `json:"gaps"`
	Error string         `json:"error,omitempty"`
}

// WANHistoryResult is one history read.
type WANHistoryResult struct {
	Start             string           `json:"start"`
	End               string           `json:"end"`
	StepSeconds       int              `json:"step_seconds"`
	RateWindowSeconds int              `json:"rate_window_seconds"`
	Source            string           `json:"source"`
	Lines             []WANHistoryLine `json:"lines"`
	// Partial is true when any line had a source error.
	Partial bool `json:"partial"`
}

// wanGen is one generation with its parsed window.
type wanGen struct {
	Line
	from, to time.Time // to zero while current
}

// lineGenerations returns every generation of id in inv (current last).
func lineGenerations(inv Inventory, id string) (cur *Line, gens []wanGen) {
	add := func(l Line) {
		g := wanGen{Line: l, from: parseStamp(l.ValidFrom)}
		if l.ValidTo != "" {
			g.to = parseStamp(l.ValidTo)
		}
		gens = append(gens, g)
	}
	for _, l := range inv.History {
		if l.ID == id {
			add(l)
		}
	}
	for i := range inv.Lines {
		if inv.Lines[i].ID == id {
			cur = &inv.Lines[i]
			add(inv.Lines[i])
		}
	}
	sort.SliceStable(gens, func(i, j int) bool { return gens[i].Generation < gens[j].Generation })
	return cur, gens
}

// wanRateQuery is the strict rate selector of one direction of one
// interface: rate x 8, minus windows with a counter decrease or a
// discontinuity change. Labels are validated values (IPv4, integer).
func wanRateQuery(metric, target string, ifIndex int, window time.Duration) (string, error) {
	m := [][3]string{equal(WANTargetLabel, target), equal(WANIfIndexLabel, strconv.Itoa(ifIndex))}
	ctr, err := selector([]string{metric}, WANJob, m, window)
	if err != nil {
		return "", err
	}
	disc, err := selector([]string{"ifCounterDiscontinuityTime"}, WANJob, m, window)
	if err != nil {
		return "", err
	}
	return "(rate(" + ctr + ") * 8) unless on(" + WANTargetLabel + "," + WANIfIndexLabel + ") (resets(" + ctr + ") > 0)" +
		" unless on(" + WANTargetLabel + "," + WANIfIndexLabel + ") (changes(" + disc + ") > 0)", nil
}

// WANHistory reads the RX/TX history of up to four lines of ws. ids are the
// keys as the caller sees them (redacted for readers without identity
// values); the body is redacted the same way.
func (r *Runtime) WANHistory(ctx context.Context, ws string, req WANHistoryRequest, identityValues bool) (json.RawMessage, error) {
	if r.o.History == nil {
		return nil, apperr.New(apperr.CodeUnavailable, "wan history is not enabled")
	}
	select {
	case r.histSem <- struct{}{}:
		defer func() { <-r.histSem }()
	default:
		return nil, apperr.Reasoned(apperr.CodeRateLimited, "wan_history_busy", "too many history reads in progress", nil)
	}
	inv, err := r.o.Store.Load(ctx, ws)
	if err != nil {
		return nil, err
	}
	// Resolve the caller's keys (a redacted key maps to exactly one line).
	byCaller := map[string]string{}
	all := map[string]bool{}
	for _, l := range append(append([]Line{}, inv.Lines...), inv.History...) {
		all[l.ID] = true
	}
	for id := range all {
		k := id
		if !identityValues {
			k = redactString(id, r.redactKey, true)
		}
		byCaller[k] = id
	}
	res, err := readWANHistory(ctx, r.o.History, r.o.Attributor, ws, inv, req, byCaller)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(res)
	if err != nil || identityValues {
		return body, err
	}
	return Redact(body, r.redactKey)
}

func readWANHistory(ctx context.Context, rr RangeReader, attr Attributor, ws string, inv Inventory, req WANHistoryRequest, keys map[string]string) (WANHistoryResult, error) {
	step, window := wanHistoryStep(req.End.Sub(req.Start))
	// Grid aligned to the step so equal requests share points.
	first := req.Start.Truncate(step)
	if first.Before(req.Start) {
		first = first.Add(step)
	}
	var grid []time.Time
	for t := first; !t.After(req.End); t = t.Add(step) {
		grid = append(grid, t)
	}
	res := WANHistoryResult{Start: timefmt.Format(req.Start), End: timefmt.Format(req.End), StepSeconds: int(step / time.Second),
		RateWindowSeconds: int(window / time.Second), Source: WANJob, Lines: []WANHistoryLine{}}
	queries := 0
	for _, key := range req.LineIDs {
		id, ok := keys[key]
		if !ok {
			return WANHistoryResult{}, apperr.Reasoned(apperr.CodeNotFound, "wan_line_not_found", "line not found", nil)
		}
		cur, gens := lineGenerations(inv, id)
		hl := WANHistoryLine{ID: id, Generations: []WANHistoryGeneration{}, Gaps: map[string]int{}}
		latest := gens[len(gens)-1].Line
		if cur != nil {
			latest = *cur
		}
		hl.Name, hl.Role, hl.Observation, hl.State, hl.Capacity = latest.Name, latest.Role, latest.Observation, latest.State, latest.Capacity
		in := make([]*float64, len(grid))
		out := make([]*float64, len(grid))
		covered := make([]bool, len(grid))
		attributed := make([]bool, len(grid))
		failed := make([]bool, len(grid))
		for _, g := range gens {
			// The generation's part of the range (a point needs its whole
			// rate window inside the generation).
			from, to := g.from, g.to
			if to.IsZero() || to.After(req.End) {
				to = req.End
			}
			if from.Before(req.Start.Add(-window)) {
				from = req.Start.Add(-window)
			}
			if !to.After(from) || g.MetricTarget == "" || g.MetricIfIndex <= 0 {
				continue
			}
			hg := WANHistoryGeneration{Generation: g.Generation, DeviceID: g.DeviceID, PortID: g.PortID,
				From: g.ValidFrom, To: g.ValidTo, Attribution: BindingUnbound}
			if g.State == LineHistorical {
				hg.EndReason = g.StateReason
			}
			for i, t := range grid {
				if !t.Before(g.from) && (g.to.IsZero() || t.Before(g.to)) {
					covered[i] = true
				}
			}
			subject := Subject{Key: id, Address: g.MetricTarget, IfIndex: g.MetricIfIndex}
			var b Binding
			if attr != nil {
				bs, err := attr.Resolve(ctx, ws, []Subject{subject}, nil, from, to)
				if err != nil {
					return WANHistoryResult{}, err
				}
				if !bs.Active {
					hg.Attribution = BindingInactive
				} else {
					b = bs.Get(id)
					hg.Attribution = b.State
				}
			}
			// pointOK: the whole window [t-window, t] lies in one trusted
			// segment of this generation's port and inside the generation.
			pointOK := func(t time.Time) bool {
				w0 := t.Add(-window)
				if w0.Before(g.from) || !g.to.IsZero() && !t.Before(g.to) {
					return false
				}
				a, ok1 := b.SegmentAt(w0)
				c, ok2 := b.SegmentAt(t)
				if !ok1 || !ok2 || a.Key() != c.Key() || b.OverlapsOther(w0, t) {
					return false
				}
				if g.PortID != "" && c.PortID != g.PortID || g.DeviceID != "" && c.DeviceID != g.DeviceID {
					return false
				}
				return true
			}
			found := false
			for i, t := range grid {
				if covered[i] && pointOK(t) {
					attributed[i], found = true, true
				}
			}
			if !found {
				hl.Generations = append(hl.Generations, hg)
				continue
			}
			for _, dir := range []struct {
				metric string
				dst    []*float64
			}{{"ifHCInOctets", in}, {"ifHCOutOctets", out}} {
				if queries >= wanHistoryMaxQueries {
					hg.Error = "budget_exceeded"
					break
				}
				q, err := wanRateQuery(dir.metric, g.MetricTarget, g.MetricIfIndex, window)
				if err != nil {
					hg.Error = "invalid_identity"
					break
				}
				queries++
				qs, qe := first, req.End
				raw, err := rr.QueryRange(ctx, q, qs, qe, step)
				if err != nil {
					hg.Error = classify(ctx, err)
					break
				}
				if len(raw) > 1 {
					// Two series for one interface are never chosen or summed.
					hg.Error = "duplicate_series"
					break
				}
				if len(raw) == 0 {
					continue
				}
				vals := map[int64]float64{}
				for _, s := range raw[0].Samples {
					vals[int64(math.Round(s.T))] = s.V
				}
				for i, t := range grid {
					if !attributed[i] || !pointOK(t) {
						continue
					}
					if v, ok := vals[t.Unix()]; ok && v >= 0 && v <= maxBps && !math.IsNaN(v) {
						x := v
						dir.dst[i] = &x
					}
				}
			}
			if hg.Error != "" {
				for i, t := range grid {
					if pointOK(t) {
						failed[i] = true
						in[i], out[i] = nil, nil
					}
				}
				hl.Error = hg.Error
			}
			hl.Generations = append(hl.Generations, hg)
		}
		hl.Points = make([]WANHistoryPoint, len(grid))
		for i, t := range grid {
			hl.Points[i] = WANHistoryPoint{T: timefmt.Format(t), InBPS: in[i], OutBPS: out[i]}
			if in[i] != nil {
				hl.InPoints++
			}
			if out[i] != nil {
				hl.OutPoints++
			}
			if in[i] != nil && out[i] != nil {
				continue
			}
			switch {
			case failed[i]:
				hl.Gaps["source_error"]++
			case !covered[i]:
				hl.Gaps["no_generation"]++
			case !attributed[i]:
				hl.Gaps["not_attributed"]++
			default:
				hl.Gaps["no_rate"]++
			}
		}
		if hl.Error != "" {
			res.Partial = true
		}
		res.Lines = append(res.Lines, hl)
	}
	return res, nil
}

func classify(ctx context.Context, err error) string {
	var qe *prom.QueryError
	if errors.As(err, &qe) {
		return qe.Kind
	}
	if ctx.Err() != nil {
		return "timeout"
	}
	return "unavailable"
}
