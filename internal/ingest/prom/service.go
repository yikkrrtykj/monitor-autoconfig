package prom

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// ContractVersion is part of every cache key: changing templates, labels
// or result semantics invalidates earlier entries.
const ContractVersion = "b0.1"

// Authorizer is what the service needs from auth (B0-5).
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
	cache   *cache
	flights flights
	now     func() time.Time
}

// Options configure a Service.
type Options struct {
	Limits     Limits
	Labels     LabelContract
	CacheTTL   time.Duration
	CacheBytes int64
	Now        func() time.Time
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
	if opts.Labels.Target == "" || opts.Labels.IfIndex == "" {
		return nil, errors.New("label contract is required")
	}
	return &Service{client: client, store: store, authz: authz, labels: opts.Labels, limits: opts.Limits,
		cache: newCache(opts.CacheTTL, opts.CacheBytes, opts.Now), now: opts.Now}, nil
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

// Point is one value at a time; values are never invented: missing data is
// absent, not zero.
type Point struct {
	T string  `json:"t"`
	V float64 `json:"v"`
}

// SeriesResult is one named expression across every binding segment.
type SeriesResult struct {
	Name string `json:"name"`
	Unit string `json:"unit"`
	// Quality: ok (data present and fresh), stale (the newest sample is
	// older than the staleness bound), no_data (the query succeeded and
	// returned nothing: Unknown, never zero), error (a segment failed).
	Quality        string  `json:"quality"`
	Points         []Point `json:"points"`
	InvalidSamples int     `json:"invalid_samples,omitempty"`
	// BoundaryDropped counts points whose rate window crossed the start of
	// a binding window (they would mix two holders' data).
	BoundaryDropped int    `json:"boundary_dropped,omitempty"`
	LatestAt        string `json:"latest_at,omitempty"`
}

// SegmentView shows which binding window produced data.
type SegmentView struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Target  string `json:"target"`
	IfIndex int    `json:"if_index,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Result is a query result.
type Result struct {
	Template string         `json:"template"`
	Status   string         `json:"status"` // ok, partial, no_data, error
	Start    string         `json:"start"`
	End      string         `json:"end"`
	StepSec  int64          `json:"step_seconds"`
	Series   []SeriesResult `json:"series"`
	Segments []SegmentView  `json:"segments"`
	Errors   []string       `json:"errors,omitempty"`
	Cached   bool           `json:"cached"`
	Shared   bool           `json:"shared"`
}

// Counters reports Prometheus requests, merged and cached queries.
func (s *Service) Counters() map[string]int64 {
	entries, bytes := s.cache.stats()
	return map[string]int64{"prometheus_requests": s.client.requests.load(), "merged": s.flights.shared.load(),
		"cache_hits": s.cache.hits.load(), "cache_misses": s.cache.misses.load(), "cache_entries": int64(entries), "cache_bytes": bytes}
}

// PurgeWorkspace drops cached results of ws (binding or rule changes).
func (s *Service) PurgeWorkspace(ws string) int { return s.cache.purgeWorkspace(ws) }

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
	// Align to the step so equal questions share a cache key and a flight.
	req.Start = req.Start.Truncate(req.Step)
	req.End = req.End.Truncate(req.Step)
	if !req.Start.Before(req.End) {
		return t, apperr.New(apperr.CodeBadRequest, "time range is shorter than one step")
	}
	if points := int(req.End.Sub(req.Start)/req.Step) + 1; points > s.limits.MaxPoints {
		return t, apperr.New(apperr.CodeBadRequest, fmt.Sprintf("%d points per series exceeds the limit %d; increase the step", points, s.limits.MaxPoints))
	}
	return t, nil
}

// Query authorises p for the template on ws, resolves the trusted binding,
// and returns the (possibly cached or shared) result. After waiting for
// shared or slow work it checks again that p's rights did not change.
func (s *Service) Query(ctx context.Context, p auth.Principal, ws string, req Request) (*Result, error) {
	t, err := s.validate(&req)
	if err != nil {
		return nil, err
	}
	if !p.Can(t.Action, ws) {
		return nil, apperr.New(apperr.CodeForbidden, "not allowed")
	}
	var binding Binding
	if err := s.store.Read(ctx, func(tx *sql.Tx) error {
		binding, err = resolveBinding(ctx, tx, ws, req.DeviceID, req.PortID, req.Start, req.End, s.limits.MaxSegments)
		return err
	}); err != nil {
		return nil, err
	}
	// The key carries the authorisation scope (Workspace and the action
	// class the template requires), the query semantics (contract version,
	// template, subject), the time range and step, and the binding
	// fingerprint (which moves with any address or ifIndex change).
	key := cacheKey(ws, string(t.Action), t.Name, req.DeviceID, req.PortID, req.Start, req.End, req.Step, binding.Fingerprint)
	if cached, ok := s.cache.get(key); ok {
		out := *cached
		out.Cached = true
		return s.deliver(ctx, p, &out)
	}
	res, shared, err := s.flights.do(ctx, key, func(runCtx context.Context) (*Result, error) {
		// One overall budget for the whole query, whatever the number of
		// segments: a slow Prometheus cannot hold a flight indefinitely.
		runCtx, cancel := context.WithTimeout(runCtx, 3*s.limits.Timeout)
		defer cancel()
		r := s.execute(runCtx, t, req, binding)
		// Only complete answers are cached; a failure or partial result is
		// retried by the next request.
		if r.Status == "ok" || r.Status == "no_data" {
			raw, _ := json.Marshal(r)
			s.cache.put(key, ws, r, int64(len(raw)))
		}
		return r, nil
	})
	if err != nil {
		return nil, err
	}
	out := *res
	out.Shared = shared
	return s.deliver(ctx, p, &out)
}

// deliver is the last step of every path (cache, own or shared flight).
// B0-5: rights may have changed after the request was authorised (while it
// waited for Prometheus or another caller's query). A changed or disabled
// principal gets nothing.
func (s *Service) deliver(ctx context.Context, p auth.Principal, r *Result) (*Result, error) {
	ok, err := s.authz.StillAuthorized(ctx, p)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, apperr.New(apperr.CodeForbidden, "authorisation changed during the query")
	}
	return r, nil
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

// execute runs every expression for every segment. One series per
// expression and segment is expected: more means the selector is ambiguous
// (another job or label set matches) and the segment fails closed.
func (s *Service) execute(ctx context.Context, t Template, req Request, b Binding) *Result {
	r := &Result{Template: t.Name, Start: timefmt.Format(req.Start), End: timefmt.Format(req.End), StepSec: int64(req.Step / time.Second),
		Series: []SeriesResult{}, Segments: []SegmentView{}}
	series := make([]SeriesResult, len(t.Expressions))
	for i, e := range t.Expressions {
		series[i] = SeriesResult{Name: e.Name, Unit: e.Unit, Points: []Point{}}
	}
	failed, samples := 0, 0
	for _, seg := range b.Segments {
		view := SegmentView{From: timefmt.Format(seg.From), To: timefmt.Format(seg.To), Target: seg.Target, IfIndex: seg.IfIndex}
		from, to := seg.From, seg.To
		if from.Before(req.Start) {
			from = req.Start
		}
		for i, e := range t.Expressions {
			raw, err := s.client.QueryRange(ctx, promQL(t, e, s.labels, seg), from, to, req.Step)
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
					at := time.Unix(0, int64(smp.T*1e9)).UTC()
					// A segment never contributes samples outside its window;
					// a closed window excludes its end instant (the next
					// holder's first instant).
					if at.Before(seg.From) || at.After(seg.To) || (seg.Closed && !at.Before(seg.To)) {
						continue
					}
					// A rate window reaching back across the start of this
					// binding would include the previous holder's samples.
					if seg.Opened && t.Window > 0 && at.Before(seg.From.Add(t.Window)) {
						series[i].BoundaryDropped++
						continue
					}
					series[i].Points = append(series[i].Points, Point{T: timefmt.Format(at), V: smp.V})
				}
			}
		}
		r.Segments = append(r.Segments, view)
	}
	staleAfter := 2 * req.Step
	if t.Window > staleAfter {
		staleAfter = t.Window
	}
	anyData := false
	for i := range series {
		if series[i].Quality == "error" {
			continue
		}
		if len(series[i].Points) == 0 {
			series[i].Quality = "no_data"
			continue
		}
		anyData = true
		last := series[i].Points[len(series[i].Points)-1].T
		series[i].LatestAt = last
		lastAt, _ := timefmt.Parse(last)
		if req.End.Sub(lastAt) > staleAfter {
			series[i].Quality = "stale"
		} else {
			series[i].Quality = "ok"
		}
	}
	r.Series = series
	total := len(b.Segments) * len(t.Expressions)
	switch {
	case total == 0:
		r.Status = "no_data"
	case failed == total:
		r.Status = "error"
	case failed > 0:
		r.Status = "partial"
	case !anyData:
		r.Status = "no_data"
	default:
		r.Status = "ok"
	}
	return r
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
