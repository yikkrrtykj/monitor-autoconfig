package prom

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// ContractVersion is part of every cache key: changing templates, labels
// or result semantics invalidates earlier entries.
const ContractVersion = "b1.r1"

// Authorizer is what the service needs from auth (B0-5, B0-R03).
type Authorizer interface {
	StillAuthorized(ctx context.Context, p auth.Principal) (bool, error)
}

// Service runs template queries for authorised principals.
type Service struct {
	client  *Client
	store   *storage.Store
	authz   Authorizer
	labels  LabelContract
	limits  Limits
	opts    Options
	cache   *cache
	flights *flights
	now     func() time.Time
	// afterExecute is a test hook between the Prometheus requests and the
	// final binding and authorisation checks.
	afterExecute func()
	// admit is the entry budget (B0-R10): a request holds a slot from its
	// first step (before the binding is read from SQLite) to its return.
	admit         chan struct{}
	admitRejected countingInt
	admitPeak     countingInt
	resolves      countingInt
}

// Options configure a Service.
type Options struct {
	Limits     Limits
	Labels     LabelContract
	CacheTTL   time.Duration
	CacheBytes int64
	// LookbackDelta is how old a sample an instant selector may return. It
	// is sent as lookback_delta on every request (B0-R09), so Prometheus
	// applies this value whatever its own --query.lookback-delta is.
	LookbackDelta time.Duration
	// SourceMaxAge bounds the age of the newest raw sample (or recorded
	// evaluation) for the series to count as fresh.
	SourceMaxAge time.Duration
	Now          func() time.Time
}

// New returns a Service, or an error if the static template table is
// inconsistent.
func New(client *Client, store *storage.Store, authz Authorizer, opts Options) (*Service, error) {
	if err := validateTemplates(); err != nil {
		return nil, err
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.LookbackDelta <= 0 {
		opts.LookbackDelta = 5 * time.Minute
	}
	if opts.SourceMaxAge <= 0 {
		opts.SourceMaxAge = 2 * time.Minute
	}
	if opts.Labels.Target == "" || opts.Labels.IfIndex == "" {
		return nil, errors.New("label contract is required")
	}
	client.lookback = opts.LookbackDelta
	if opts.Limits.MaxRequests <= 0 {
		opts.Limits.MaxRequests = 128
	}
	return &Service{client: client, store: store, authz: authz, labels: opts.Labels, limits: opts.Limits, opts: opts,
		cache:   newCache(opts.CacheTTL, opts.CacheBytes, opts.Now),
		flights: &flights{maxFlights: opts.Limits.MaxFlights, maxWaiters: opts.Limits.MaxWaiters}, now: opts.Now,
		admit: make(chan struct{}, opts.Limits.MaxRequests)}, nil
}

// Request is one template query.
type Request struct {
	Template string
	DeviceID string
	PortID   string
	Start    time.Time
	End      time.Time
	Step     time.Duration
}

// Point is one value at an evaluation instant; values are never invented:
// missing data is absent, not zero.
type Point struct {
	T string  `json:"t"`
	V float64 `json:"v"`
}

// SeriesResult is one named expression across every binding segment.
type SeriesResult struct {
	Name string `json:"name"`
	Unit string `json:"unit"`
	// Quality: historical (the values belong to bindings that are not
	// current health: the binding ended before the request end, or the
	// current binding has no attributable value yet; B0-R10/R12), ok (data and a fresh source sample), stale (the newest
	// source sample of this holder is older than the bound, or none is
	// within the lookback although points exist: Prometheus repeats old
	// values for up to the lookback), unknown (the newest sample belongs to
	// a previous holder, so this holder's freshness cannot be shown),
	// no_data (the query succeeded and returned nothing: Unknown, never
	// zero), error (a segment failed).
	Quality        string  `json:"quality"`
	Points         []Point `json:"points"`
	InvalidSamples int     `json:"invalid_samples,omitempty"`
	// LatestPointAt is the evaluation instant of the last point (not a
	// collection time).
	LatestPointAt string `json:"latest_point_at,omitempty"`
	// SourceSampleAt is the timestamp of the newest raw sample of this
	// holder at FreshnessAt (B0-R06); empty when it cannot be established.
	SourceSampleAt   string  `json:"source_sample_at,omitempty"`
	SourceAgeSeconds float64 `json:"source_age_seconds,omitempty"`
	// RuleEvaluatedAt is the newest recording rule evaluation (recorded
	// templates only).
	RuleEvaluatedAt string `json:"rule_evaluated_at,omitempty"`
	// Freshness: fresh, stale, unknown, ended (binding ended), pending (the
	// current binding has no attributable value yet; B0-R12).
	Freshness string `json:"freshness"`
}

// SegmentView shows which binding window produced data.
type SegmentView struct {
	BindingFrom string `json:"binding_from"`
	From        string `json:"from"`
	To          string `json:"to"`
	// FirstPoint is the first evaluation instant attributable to this
	// binding (B0-R01); empty when no instant of the range qualifies.
	FirstPoint string `json:"first_point,omitempty"`
	Target     string `json:"target"`
	IfIndex    int    `json:"if_index,omitempty"`
	Error      string `json:"error,omitempty"`
}

// Result is a query result.
type Result struct {
	Template string `json:"template"`
	Status   string `json:"status"` // ok, partial, no_data, error
	// Start and End are the served evaluation range: inside the requested
	// range, aligned inwards to the step (never widened).
	Start   string `json:"start"`
	End     string `json:"end"`
	StepSec int64  `json:"step_seconds"`
	// HorizonSeconds is how far before a point its source samples may lie.
	HorizonSeconds int64 `json:"horizon_seconds"`
	// BindingCurrent reports whether the binding still holds at the end of
	// the served range (B0-R10). When false the series are historical.
	BindingCurrent bool `json:"binding_current"`
	// CurrentFrom is set while the current binding has no attributable
	// instant in the served range yet: the first instant at which it will
	// (B0-R12). The series then carry only earlier bindings' history.
	CurrentFrom string         `json:"current_from,omitempty"`
	FreshnessAt string         `json:"freshness_at,omitempty"`
	Series      []SeriesResult `json:"series"`
	Segments    []SegmentView  `json:"segments"`
	Errors      []string       `json:"errors,omitempty"`
	Cached      bool           `json:"cached"`
	Shared      bool           `json:"shared"`
}

// Counters reports Prometheus requests, merged, cached and refused queries.
func (s *Service) Counters() map[string]int64 {
	entries, bytes := s.cache.stats()
	return map[string]int64{"prometheus_requests": s.client.requests.load(), "merged": s.flights.shared.load(),
		"cache_hits": s.cache.hits.load(), "cache_misses": s.cache.misses.load(), "cache_entries": int64(entries), "cache_bytes": bytes,
		"capacity_rejected": s.flights.rejected.load(), "peak_flights": s.flights.peakActive.load(), "peak_waiters": s.flights.peakWait.load(),
		"active_flights": int64(s.flights.active()), "admission_rejected": s.admitRejected.load(), "peak_admitted": s.admitPeak.load(),
		"binding_resolves": s.resolves.load()}
}

// PurgeWorkspace drops cached results of ws.
func (s *Service) PurgeWorkspace(ws string) int { return s.cache.purgeWorkspace(ws) }

func alignUp(t time.Time, step time.Duration) time.Time {
	a := t.Truncate(step)
	if a.Before(t) {
		a = a.Add(step)
	}
	return a
}

func (s *Service) validate(req *Request) (Template, error) {
	t, ok := Templates[req.Template]
	if !ok {
		return t, apperr.New(apperr.CodeNotFound, "unknown query template")
	}
	switch t.Scope {
	case ScopePort:
		if req.PortID == "" {
			return t, apperr.New(apperr.CodeBadRequest, "this template needs a port")
		}
	case ScopeDevice:
		if req.DeviceID == "" || req.PortID != "" {
			return t, apperr.New(apperr.CodeBadRequest, "this template needs a device and no port")
		}
	}
	if req.Step < s.limits.MinStep || req.Step%time.Second != 0 {
		return t, apperr.New(apperr.CodeBadRequest, fmt.Sprintf("step must be whole seconds and at least %s", s.limits.MinStep))
	}
	now := s.now()
	if !req.Start.Before(req.End) || req.End.After(now.Add(time.Minute)) || req.End.Sub(req.Start) > s.limits.MaxRange {
		return t, apperr.New(apperr.CodeBadRequest, fmt.Sprintf("time range must be increasing, not in the future and at most %s", s.limits.MaxRange))
	}
	// Align to the step inwards (B0-R01): the served range never extends
	// beyond the requested one; equal questions share a key.
	req.Start = alignUp(req.Start.UTC(), req.Step)
	req.End = req.End.UTC().Truncate(req.Step)
	if req.Start.After(req.End) {
		return t, apperr.New(apperr.CodeBadRequest, "time range contains no step instant")
	}
	if points := int(req.End.Sub(req.Start)/req.Step) + 1; points > s.limits.MaxPoints {
		return t, apperr.New(apperr.CodeBadRequest, fmt.Sprintf("%d points per series exceeds the limit %d; increase the step", points, s.limits.MaxPoints))
	}
	return t, nil
}

func (s *Service) binding(ctx context.Context, ws string, req Request, t Template) (Binding, error) {
	// The farthest back a source sample of this query can lie: the point
	// horizon, or the freshness probe's lookback.
	reach := t.Horizon(s.opts.LookbackDelta)
	if s.opts.LookbackDelta > reach {
		reach = s.opts.LookbackDelta
	}
	var b Binding
	s.resolves.add()
	err := s.store.Read(ctx, func(tx *sql.Tx) error {
		var err error
		b, err = resolveBinding(ctx, tx, ws, req.DeviceID, req.PortID, req.Start, req.End, reach, s.limits.MaxSegments)
		return err
	})
	return b, err
}

// Query authorises p for the template on ws, resolves the trusted binding,
// and returns the (possibly cached or shared) result.
//
// Linearisation (B0-R02): the binding is read before the Prometheus
// requests and read again after them, each in its own short read
// transaction (no transaction is held across HTTP). The result is returned
// only if both reads give the same fingerprint; it is then linearised at
// the second read. A change made and undone between the two reads (ABA) is
// not detected (COLLECTION-CONTRACT). A different fingerprint discards the
// result (409, retry). The authorisation of the original session is
// checked after that (B0-R03). Prometheus data itself is what Prometheus
// returned at request time.
func (s *Service) Query(ctx context.Context, p auth.Principal, ws string, req Request) (*Result, error) {
	// B0-R10: the entry budget is taken before anything costly (binding
	// reads, cache, flights); a full budget is refused at once.
	select {
	case s.admit <- struct{}{}:
	default:
		s.admitRejected.add()
		return nil, apperr.New(apperr.CodeUnavailable, "metrics request capacity exhausted; retry later")
	}
	defer func() { <-s.admit }()
	s.flights.setPeak(&s.admitPeak, len(s.admit))
	t, err := s.validate(&req)
	if err != nil {
		return nil, err
	}
	if !p.Can(t.Action, ws) {
		return nil, apperr.New(apperr.CodeForbidden, "not allowed")
	}
	binding, err := s.binding(ctx, ws, req, t)
	if err != nil {
		return nil, err
	}
	if err := s.attributable(t, req, binding); err != nil {
		return nil, err
	}
	// B0-R03: cache entries and flights are per principal and
	// authorisation version (SECURITY-CONTRACT), plus Workspace, action
	// class, query semantics, range, step and binding fingerprint.
	key := cacheKey(p.ID, p.AuthzVersion, ws, string(t.Action), t.Name, req.DeviceID, req.PortID, req.Start, req.End, req.Step,
		binding.Fingerprint, s.opts.LookbackDelta, s.opts.SourceMaxAge)
	var res *Result
	shared, cached := false, false
	if hit, ok := s.cache.get(key); ok {
		res, cached = hit, true
	} else {
		res, shared, err = s.flights.do(ctx, key, func(runCtx context.Context) (*Result, error) {
			// One overall budget for the whole query, whatever the number of
			// segments: a slow Prometheus cannot hold a flight indefinitely.
			runCtx, cancel := context.WithTimeout(runCtx, 3*s.limits.Timeout)
			defer cancel()
			return s.execute(runCtx, t, req, binding)
		})
		if errors.Is(err, errCapacity) {
			return nil, apperr.New(apperr.CodeUnavailable, "metrics query capacity exhausted; retry later")
		}
		if err != nil {
			return nil, err
		}
	}
	if s.afterExecute != nil {
		s.afterExecute()
	}
	again, err := s.binding(ctx, ws, req, t)
	if err != nil {
		return nil, err
	}
	if again.Fingerprint != binding.Fingerprint {
		return nil, apperr.New(apperr.CodeConflict, "the device or port binding changed during the query; retry")
	}
	if !cached && (res.Status == "ok" || res.Status == "no_data") {
		// Only complete answers whose two binding reads matched are cached
		// (keyed by that fingerprint).
		raw, _ := json.Marshal(res)
		s.cache.put(key, ws, res, int64(len(raw)))
	}
	ok, err := s.authz.StillAuthorized(ctx, p)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, apperr.New(apperr.CodeForbidden, "authorisation changed during the query")
	}
	out := *res
	out.Cached, out.Shared = cached, shared
	return &out, nil
}

func cacheKey(parts ...any) string {
	h := sha256.New()
	fmt.Fprint(h, ContractVersion)
	for _, p := range parts {
		switch v := p.(type) {
		case time.Time:
			fmt.Fprintf(h, "\x1f%d", v.UnixNano())
		default:
			fmt.Fprintf(h, "\x1f%v", v)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// pointRange returns the evaluation instants of seg that are attributable
// to its binding: t >= BindingFrom+horizon, inside the served range, and
// before the end of a closed window (whose end instant belongs to the next
// holder). ok is false when none qualifies.
func pointRange(req Request, seg Segment, horizon time.Duration) (time.Time, time.Time, bool) {
	first := seg.BindingFrom.Add(horizon)
	if first.Before(req.Start) {
		first = req.Start
	}
	if first.Before(seg.From) {
		first = seg.From
	}
	first = alignUp(first, req.Step)
	last := seg.To
	if last.After(req.End) {
		last = req.End
	}
	if seg.Closed {
		last = last.Add(-time.Millisecond)
	}
	last = last.Truncate(req.Step)
	return first, last, !first.After(last)
}

// execute runs every expression for every segment. One series per
// expression and segment is expected: more means the selector is ambiguous
// (another job or label set matches) and the segment fails closed.
// attributable refuses a query when another holder of a target lies inside
// the full source window of any point it would return (B0-R09): the
// source samples of a point at t lie in (t-horizon, t], so the points of a
// segment draw on (first-horizon, last]. Checked before any cache lookup
// or Prometheus request.
func (s *Service) attributable(t Template, req Request, b Binding) error {
	horizon := t.Horizon(s.opts.LookbackDelta)
	for _, seg := range b.Segments {
		first, last, ok := pointRange(req, seg, horizon)
		if ok && seg.othersIn(first.Add(-horizon), last) {
			return apperr.New(apperr.CodeConflict, "the target address was held by another device within the source window of this query; metrics cannot be attributed")
		}
	}
	return nil
}

func (s *Service) execute(ctx context.Context, t Template, req Request, b Binding) (*Result, error) {
	horizon := t.Horizon(s.opts.LookbackDelta)
	r := &Result{Template: t.Name, Start: timefmt.Format(req.Start), End: timefmt.Format(req.End), StepSec: int64(req.Step / time.Second),
		HorizonSeconds: int64(horizon / time.Second), Series: []SeriesResult{}, Segments: []SegmentView{}}
	series := make([]SeriesResult, len(t.Expressions))
	for i, e := range t.Expressions {
		series[i] = SeriesResult{Name: e.Name, Unit: e.Unit, Points: []Point{}}
	}
	failed, queried, samples := 0, 0, 0
	// B0-R12: current health is decided by the binding that holds at the
	// end of the range (the final segment), never by an earlier one.
	final := len(b.Segments) - 1
	finalQueried := false
	currentPoints := make([]int, len(series))
	for si, seg := range b.Segments {
		view := SegmentView{BindingFrom: timefmt.Format(seg.BindingFrom), From: timefmt.Format(seg.From), To: timefmt.Format(seg.To),
			Target: seg.Target, IfIndex: seg.IfIndex}
		first, last, ok := pointRange(req, seg, horizon)
		if !ok {
			if si == final {
				// Not attributable yet: report when it will be.
				r.CurrentFrom = timefmt.Format(first)
			}
			r.Segments = append(r.Segments, view)
			continue
		}
		finalQueried = finalQueried || si == final
		view.FirstPoint = timefmt.Format(first)
		for i, e := range t.Expressions {
			queried++
			raw, err := s.client.QueryRange(ctx, promQL(t, e, s.labels, seg), first, last, req.Step)
			if err == nil && len(raw) > 1 {
				err = qerr("ambiguous", "%d series matched one binding; refusing to merge them", len(raw))
			}
			if err == nil && len(raw) == 1 {
				samples += len(raw[0].Samples)
				if samples > s.limits.MaxSamples {
					err = qerr("too_large", "more than %d samples", s.limits.MaxSamples)
				}
			}
			if err != nil {
				view.Error = err.Error()
				series[i].Quality = "error"
				r.Errors = append(r.Errors, fmt.Sprintf("%s %s..%s: %s", e.Name, view.From, view.To, err.Error()))
				failed++
				continue
			}
			for _, rs := range raw {
				series[i].InvalidSamples += rs.Invalid
				for _, smp := range rs.Samples {
					at := time.UnixMilli(int64(math.Round(smp.T * 1000))).UTC()
					// Defence in depth: only instants inside the attributable
					// range are kept, whatever Prometheus returned.
					if at.Before(first) || at.After(last) {
						continue
					}
					series[i].Points = append(series[i].Points, Point{T: timefmt.Format(at), V: smp.V})
					if si == final {
						currentPoints[i]++
					}
				}
			}
		}
		r.Segments = append(r.Segments, view)
	}
	if final >= 0 {
		end := b.Segments[final]
		r.BindingCurrent = !end.Closed && !end.To.Before(req.End)
	}
	if !r.BindingCurrent {
		r.CurrentFrom = ""
	}
	// Freshness is probed for the current binding only, and only once it
	// is attributable; an ended binding's freshness would not be shown.
	if r.BindingCurrent && finalQueried {
		s.freshness(ctx, t, req, b.Segments[final], r, series)
	}
	pending := r.BindingCurrent && !finalQueried
	anyData := false
	for i := range series {
		switch {
		case series[i].Quality == "error":
		case len(series[i].Points) == 0:
			series[i].Quality, series[i].Freshness = "no_data", "unknown"
			if pending {
				series[i].Freshness = "pending"
			}
		case pending || (r.BindingCurrent && currentPoints[i] == 0):
			// The current binding has no attributable value: earlier
			// bindings' values stay readable as history; current data is
			// not available yet (pending) or its source is stale.
			anyData = true
			series[i].LatestPointAt = series[i].Points[len(series[i].Points)-1].T
			series[i].Quality = "historical"
			if series[i].Freshness != "stale" && series[i].Freshness != "unknown" {
				series[i].Freshness = "pending"
			}
		case !r.BindingCurrent:
			// The last window ended: its values stay readable as history,
			// never as current health.
			anyData = true
			series[i].LatestPointAt = series[i].Points[len(series[i].Points)-1].T
			series[i].Quality, series[i].Freshness = "historical", "ended"
		default:
			anyData = true
			series[i].LatestPointAt = series[i].Points[len(series[i].Points)-1].T
			switch series[i].Freshness {
			case "fresh":
				series[i].Quality = "ok"
			case "stale":
				series[i].Quality = "stale"
			default:
				series[i].Quality, series[i].Freshness = "unknown", "unknown"
			}
		}
		if series[i].Freshness == "" {
			series[i].Freshness = "unknown"
		}
	}
	r.Series = series
	switch {
	case queried == 0:
		r.Status = "no_data"
	case failed == queried:
		r.Status = "error"
	case failed > 0:
		r.Status = "partial"
	case !anyData:
		r.Status = "no_data"
	default:
		r.Status = "ok"
	}
	return r, nil
}

// freshness establishes, per expression, the newest raw sample of the
// current holder at the reference instant (the end of the served range or
// of the last binding window): query_range evaluation instants are not
// collection times, and Prometheus repeats the last value for up to the
// lookback after scraping stops (B0-R06).
func (s *Service) freshness(ctx context.Context, t Template, req Request, seg Segment, r *Result, series []SeriesResult) {
	ref := req.End
	if seg.To.Before(ref) || (seg.Closed && !seg.To.After(ref)) {
		ref = seg.To.Add(-time.Millisecond)
	}
	r.FreshnessAt = timefmt.Format(ref)
	newest := func(metric string) (time.Time, bool, error) {
		raw, err := s.client.QueryInstant(ctx, freshnessQuery(t, metric, s.labels, seg), ref)
		if err != nil || len(raw) == 0 {
			return time.Time{}, false, err
		}
		if len(raw) > 1 || len(raw[0].Samples) != 1 {
			return time.Time{}, false, qerr("ambiguous", "freshness matched %d series", len(raw))
		}
		return time.UnixMilli(int64(math.Round(raw[0].Samples[0].V * 1000))).UTC(), true, nil
	}
	for i, e := range t.Expressions {
		if series[i].Quality == "error" {
			continue
		}
		at, found, err := newest(e.Source)
		switch {
		case err != nil:
			series[i].Freshness = "unknown"
			r.Errors = append(r.Errors, e.Name+" freshness: "+err.Error())
			continue
		case !found:
			// Nothing within the lookback at ref: scraping stopped longer
			// ago than the lookback (or never happened for this holder).
			series[i].Freshness = "stale"
			continue
		case seg.othersIn(ref.Add(-s.opts.LookbackDelta), ref):
			// The probe's lookback reaches into another holder's window.
			series[i].Freshness = "unknown"
			continue
		case at.Before(seg.BindingFrom):
			// The newest sample belongs to a previous holder.
			series[i].Freshness = "unknown"
			continue
		}
		series[i].SourceSampleAt = timefmt.Format(at)
		series[i].SourceAgeSeconds = ref.Sub(at).Seconds()
		series[i].Freshness = "fresh"
		if ref.Sub(at) > s.opts.SourceMaxAge {
			series[i].Freshness = "stale"
		}
		if t.Recorded {
			ruleAt, found, err := newest(e.Metric)
			// A rule evaluation at T read samples in (T-W, T]: it belongs to
			// this holder only if T-W >= BindingFrom.
			if err != nil || !found || ruleAt.Before(seg.BindingFrom.Add(t.Window)) {
				series[i].Freshness = "stale"
				continue
			}
			if seg.othersIn(ruleAt.Add(-t.Window), ruleAt) {
				// The evaluation read samples of another holder (B0-R12).
				series[i].Freshness = "unknown"
				continue
			}
			series[i].RuleEvaluatedAt = timefmt.Format(ruleAt)
			if ref.Sub(ruleAt) > s.opts.SourceMaxAge {
				series[i].Freshness = "stale"
			}
		}
	}
}

// ParseRequest builds a Request from query parameters (bounded strings;
// times in RFC 3339, step in seconds).
func ParseRequest(template, device, port, start, end, step string) (Request, error) {
	req := Request{Template: template, DeviceID: device, PortID: port}
	for _, v := range []string{template, device, port} {
		if len(v) > 128 || strings.ContainsAny(v, "{}\"\\\n") {
			return req, apperr.New(apperr.CodeBadRequest, "invalid identifier")
		}
	}
	var err error
	if req.Start, err = time.Parse(time.RFC3339Nano, start); err != nil {
		return req, apperr.New(apperr.CodeBadRequest, "start must be RFC 3339")
	}
	if req.End, err = time.Parse(time.RFC3339Nano, end); err != nil {
		return req, apperr.New(apperr.CodeBadRequest, "end must be RFC 3339")
	}
	seconds, err := time.ParseDuration(step + "s")
	if err != nil || len(step) > 6 {
		return req, apperr.New(apperr.CodeBadRequest, "step must be a number of seconds")
	}
	req.Step = seconds
	return req, nil
}

// othersIn reports whether another holder's window intersects (a, b].
func (seg Segment) othersIn(a, b time.Time) bool {
	for _, o := range seg.Others {
		if o.overlaps(a, b) {
			return true
		}
	}
	return false
}
