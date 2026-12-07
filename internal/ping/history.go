package ping

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// History bounds (V1 bigscreen/ping/model.js: maxCompared 4, maxRaw
// 3600 s, maxHistory 7 d, 240 overview buckets).
const (
	MaxCompared    = 4
	MaxRawSpan     = time.Hour
	MaxHistorySpan = 7 * 24 * time.Hour
	HistoryBuckets = 240
	// maxRawSamples bounds one raw read (V1 24 000 expected probes).
	maxRawSamples = 24_000
	// maxAggChunkProbes bounds each batched QueryRawSamples chunk in aggregate mode.
	maxAggChunkProbes = 15_000
	// maxAggTotalProbes bounds total probes read across a 7d history query.
	maxAggTotalProbes = 1_000_000
	// MaxHistoryInFlight bounds concurrent history reads process wide.
	MaxHistoryInFlight = 4
	maxHistoryWaiters  = 16
)

// Presets are the fixed history windows.
var Presets = map[string]time.Duration{
	"5m": 5 * time.Minute, "15m": 15 * time.Minute, "30m": 30 * time.Minute,
	"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour,
}

// RangeReader is the Prometheus access of history reads: server-built
// selectors only (no PromQL reaches a client).
type RangeReader interface {
	QueryRawSamples(ctx context.Context, promql string, at time.Time) ([]prom.RawSeries, error)
	QueryRange(ctx context.Context, promql string, start, end time.Time, step time.Duration) ([]prom.RawSeries, error)
}

// HistoryRequest is a validated history request.
type HistoryRequest struct {
	Keys       []string
	Start, End time.Time
}

// ParseHistory validates keys and a preset or a bounded custom range.
func ParseHistory(keys []string, preset, start, end string, now time.Time) (HistoryRequest, error) {
	bad := func(m string) (HistoryRequest, error) { return HistoryRequest{}, apperr.New(apperr.CodeBadRequest, m) }
	if len(keys) == 0 || len(keys) > MaxCompared {
		return bad("between 1 and 4 targets")
	}
	seen := map[string]bool{}
	for _, k := range keys {
		if k == "" || len(k) > 128 || seen[k] {
			return bad("invalid or repeated target")
		}
		seen[k] = true
	}
	r := HistoryRequest{Keys: keys}
	switch {
	case preset != "" && start == "" && end == "":
		d, ok := Presets[preset]
		if !ok {
			return bad("unknown range")
		}
		r.End = now.Truncate(time.Second)
		r.Start = r.End.Add(-d)
	case preset == "" && start != "" && end != "":
		s, err1 := time.Parse(time.RFC3339, start)
		e, err2 := time.Parse(time.RFC3339, end)
		if err1 != nil || err2 != nil {
			return bad("start and end must be RFC 3339")
		}
		r.Start, r.End = s.UTC().Truncate(time.Second), e.UTC().Truncate(time.Second)
		if !r.End.After(r.Start) || r.End.After(now.Add(time.Minute)) || r.End.Sub(r.Start) > MaxHistorySpan || now.Sub(r.Start) > MaxHistorySpan+time.Hour {
			return bad("range must be ordered, not in the future and at most 7 d within the last 7 d")
		}
	default:
		return bad("give a range or start and end")
	}
	return r, nil
}

// Stats summarise one segment. Percentiles come only from raw samples with
// minimum sample thresholds (P50 >= 1, P95 >= 20, P99 >= 100); an aggregated
// read reports them as null with PercentileSource "unavailable".
type Stats struct {
	Probes           int      `json:"probes"`
	Failures         int      `json:"failures"`
	ScrapeFailures   int      `json:"scrape_failures"`
	Loss             *float64 `json:"loss"`
	RTTSamples       int      `json:"rtt_samples"`
	RTTMinMs         *float64 `json:"rtt_min_ms"`
	RTTMaxMs         *float64 `json:"rtt_max_ms"`
	RTTAvgMs         *float64 `json:"rtt_avg_ms"`
	RTTP50Ms         *float64 `json:"rtt_p50_ms"`
	RTTP95Ms         *float64 `json:"rtt_p95_ms"`
	RTTP99Ms         *float64 `json:"rtt_p99_ms"`
	PercentileSource string   `json:"percentile_source"`
}

// RawPoint is one probe.
type RawPoint struct {
	At    string   `json:"at"`
	Valid bool     `json:"valid"`
	OK    bool     `json:"ok"`
	RTTms *float64 `json:"rtt_ms"`
}

// Bucket is one downsampled interval: min, max, count, failures and the
// sample-weighted mean (sum / count), never a mean of means.
type Bucket struct {
	From           string   `json:"from"`
	To             string   `json:"to"`
	Probes         int      `json:"probes"`
	Failures       int      `json:"failures"`
	ScrapeFailures int      `json:"scrape_failures"`
	RTTSamples     int      `json:"rtt_samples"`
	RTTMinMs       *float64 `json:"rtt_min_ms"`
	RTTMaxMs       *float64 `json:"rtt_max_ms"`
	RTTAvgMs       *float64 `json:"rtt_avg_ms"`
	rttSum         float64
}

// HistorySegment is the history of one probed address: for a custom DNS
// target one resolution generation (never merged with another).
type HistorySegment struct {
	Generation int64      `json:"generation"`
	Address    string     `json:"address"`
	From       string     `json:"from"`
	To         string     `json:"to"`
	Mode       string     `json:"mode"` // raw | aggregate
	StepSecond int        `json:"step_seconds,omitempty"`
	Stats      Stats      `json:"stats"`
	Points     []RawPoint `json:"points,omitempty"`
	Buckets    []Bucket   `json:"buckets,omitempty"`
}

// HistorySeries is the history of one compared target.
type HistorySeries struct {
	Key      string           `json:"key"`
	Name     string           `json:"name"`
	Job      string           `json:"job"`
	Group    string           `json:"group"`
	Segments []HistorySegment `json:"segments"`
	// Unattributed are the ranges of the request whose ownership by the
	// Workspace could not be proven: unavailable, never read (B3-R2-3).
	Unattributed []TimeRange `json:"unattributed,omitempty"`
}

// TimeRange is a half-open time range [From, To).
type TimeRange struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// HistoryResult is a whole history read.
type HistoryResult struct {
	Start  string          `json:"start"`
	End    string          `json:"end"`
	Series []HistorySeries `json:"series"`

	// effStart and digests are the windows the read used: every caller
	// (Singleflight waiters included) revalidates them after the read.
	effStart time.Time
	digests  map[string]string
}

// Window is one address window of a target (a generation for custom DNS).
type Window struct {
	Generation   int64
	Address      string
	From, To     time.Time
	ExcludeFrom  bool
	EndExclusive bool
}

// WindowSource lists the resolution windows of a custom target.
type WindowSource interface {
	Windows(ctx context.Context, ws, id string, from, to time.Time) ([]Segment, error)
}

// HistoryStats exposes Singleflight & admission counters for System Health.
type HistoryStats struct {
	FlightsMerged   int64 `json:"flights_merged"`
	FlightsRejected int64 `json:"flights_rejected"`
	PeakFlights     int64 `json:"peak_flights"`
	PeakWaiters     int64 `json:"peak_waiters"`
	ActiveFlights   int   `json:"active_flights"`
}

type historyFlight struct {
	done    chan struct{}
	waiters int
	res     HistoryResult
	err     error
}

// Historian reads attributed, bounded history with deterministic Singleflight.
type Historian struct {
	Reader     RangeReader
	Windows    WindowSource
	Custom     *CustomStore
	Attributor infra.Attributor
	Store      *storage.Store
	Claims     func() map[string]map[string]bool
	Retention  time.Duration
	Timeout    time.Duration
	Now        func() time.Time
	sem        chan struct{}

	mu         sync.Mutex
	flights    map[string]*historyFlight
	totalWait  int
	maxFlights int
	maxWaiters int
	merged     atomic.Int64
	rejected   atomic.Int64
	peakFlight atomic.Int64
	peakWait   atomic.Int64
}

// NewHistorian returns a historian with its global concurrency bound.
func NewHistorian(r RangeReader, w WindowSource) *Historian {
	h := &Historian{Reader: r, Windows: w, Retention: MaxHistorySpan, Timeout: 5 * time.Second}
	h.Init()
	return h
}

// Init ensures internal synchronization primitives and bounds are ready.
func (h *Historian) Init() {
	if h.Timeout <= 0 {
		h.Timeout = 5 * time.Second
	}
	if h.Retention <= 0 {
		h.Retention = MaxHistorySpan
	}
	if h.sem == nil {
		h.sem = make(chan struct{}, MaxHistoryInFlight)
	}
	if h.flights == nil {
		h.flights = map[string]*historyFlight{}
	}
	if h.maxFlights <= 0 {
		h.maxFlights = MaxHistoryInFlight
	}
	if h.maxWaiters <= 0 {
		h.maxWaiters = maxHistoryWaiters
	}
}

// Stats returns the Historian Singleflight counters.
func (h *Historian) Stats() HistoryStats {
	h.mu.Lock()
	active := len(h.flights)
	h.mu.Unlock()
	return HistoryStats{
		FlightsMerged:   h.merged.Load(),
		FlightsRejected: h.rejected.Load(),
		PeakFlights:     h.peakFlight.Load(),
		PeakWaiters:     h.peakWait.Load(),
		ActiveFlights:   active,
	}
}

func (h *Historian) store() *storage.Store {
	if h.Store != nil {
		return h.Store
	}
	if h.Custom != nil {
		return h.Custom.Store
	}
	return nil
}

// matcher builds the label matcher of one target address (values are
// validated: catalogue job, canonical IPv4, UUID custom id).
func matcher(t Target, addr string) (string, error) {
	j, ok := JobByName(t.Job)
	if !ok {
		return "", errors.New("unknown job")
	}
	if _, err := ParseIPv4(addr); err != nil {
		return "", err
	}
	m := "job=" + strconv.Quote(j.Name) + "," + j.AddrLabel + "=" + strconv.Quote(addr)
	if t.CustomID != "" {
		if !ValidCustomID(t.CustomID) {
			return "", errors.New("invalid custom id")
		}
		m += ",custom_id=" + strconv.Quote(t.CustomID)
	}
	return m, nil
}

type historyTargetMeta struct {
	target    Target
	kind      string
	deleted   bool
	reqRev    int64
	reqGen    int64
	histDevID string
	histJob   string
}

func parseCustomKey(key string) (id string, reqRev, reqGen int64, ok bool) {
	if !strings.HasPrefix(key, "custom:") {
		return "", 0, 0, false
	}
	parts := strings.Split(key, ":")
	if len(parts) < 2 || len(parts) > 3 || !ValidCustomID(parts[1]) {
		return "", 0, 0, false
	}
	id = parts[1]
	if len(parts) == 2 {
		return id, 0, 0, true
	}
	suffix := parts[2]
	if strings.HasPrefix(suffix, "r") {
		v, err := strconv.ParseInt(suffix[1:], 10, 64)
		if err != nil || v < 1 {
			return "", 0, 0, false
		}
		return id, v, 0, true
	}
	v, err := strconv.ParseInt(suffix, 10, 64)
	if err != nil || v < 0 {
		return "", 0, 0, false
	}
	return id, 0, v, true
}

func parseHistoricalDeviceKey(key string) (devID, job string, ok bool) {
	if !strings.HasPrefix(key, "device:") {
		return "", "", false
	}
	rest := strings.TrimPrefix(key, "device:")
	idx := strings.LastIndex(rest, ":")
	if idx <= 0 || idx+1 >= len(rest) {
		return "", "", false
	}
	devID, job = rest[:idx], rest[idx+1:]
	j, exists := JobByName(job)
	if !exists || j.Category == CategoryCustom || j.Category == CategoryPlayer {
		return "", "", false
	}
	return devID, job, true
}

func (h *Historian) resolveMeta(ctx context.Context, ws string, v *View, key string) (historyTargetMeta, error) {
	if v != nil {
		if t, ok := v.Target(key); ok {
			_, rev, gen, isCustom := parseCustomKey(key)
			kind := ""
			if isCustom {
				if rev > 0 {
					kind = KindIPv4
				} else if t.Generation > 0 || gen > 0 {
					kind = KindDNS
				}
				for _, cv := range v.Custom {
					if cv.ID == t.CustomID {
						kind = cv.Kind
						break
					}
				}
			}
			return historyTargetMeta{target: t.Target, kind: kind, reqRev: rev, reqGen: gen}, nil
		}
	}
	if id, rev, gen, ok := parseCustomKey(key); ok {
		if h.Custom == nil {
			return historyTargetMeta{}, apperr.New(apperr.CodeNotFound, "ping target not found")
		}
		ct, found, err := h.Custom.TargetHistoryMeta(ctx, ws, id)
		if err != nil {
			return historyTargetMeta{}, apperr.New(apperr.CodeUnavailable, "target metadata unavailable")
		}
		if !found {
			return historyTargetMeta{}, apperr.New(apperr.CodeNotFound, "ping target not found")
		}
		t := Target{
			Key: key, ID: ct.ID, Job: "custom-ping", Category: CategoryCustom, Group: GroupCustom,
			Name: ct.Name, Address: ct.Address, Origin: OriginCustom, CustomID: ct.ID, CustomGroup: ct.Group,
			Generation: gen, Scope: "ok",
		}
		return historyTargetMeta{target: t, kind: ct.Kind, deleted: ct.Deleted, reqRev: rev, reqGen: gen}, nil
	}
	// A removed configured or player target (<job>|<addr>) keeps the
	// history of its persisted authorization windows (B3-R3).
	if job, addr, ok := strings.Cut(key, "|"); ok && !strings.HasPrefix(key, "custom:") && !strings.HasPrefix(key, "device:") {
		if j, known := JobByName(job); known && j.Category != CategoryCustom {
			if st := h.store(); st != nil {
				waddr, found, err := hasTargetWindow(ctx, st, ws, key)
				if err != nil {
					return historyTargetMeta{}, apperr.New(apperr.CodeUnavailable, "target metadata unavailable")
				}
				if found && waddr == addr {
					origin := OriginConfigured
					if j.Category == CategoryPlayer {
						origin = OriginPlayer
					}
					t := Target{Key: key, ID: key, Job: job, Category: j.Category, Group: j.Group, Name: addr,
						Address: addr, Origin: origin, Scope: "ok"}
					return historyTargetMeta{target: t, deleted: true}, nil
				}
			}
		}
	}
	if devID, job, ok := parseHistoricalDeviceKey(key); ok {
		st := h.store()
		if st == nil {
			return historyTargetMeta{}, apperr.New(apperr.CodeNotFound, "ping target not found")
		}
		var displayName, idState string
		err := st.Read(ctx, func(tx *sql.Tx) error {
			var status string
			if err := tx.QueryRowContext(ctx, `SELECT status FROM workspaces WHERE id=?`, ws).Scan(&status); err != nil {
				return err
			}
			if status != "active" {
				return apperr.New(apperr.CodeConflict, "workspace is inactive")
			}
			return tx.QueryRowContext(ctx, `SELECT display_name, identity_state FROM devices WHERE workspace_id=? AND id=?`, ws, devID).
				Scan(&displayName, &idState)
		})
		if errors.Is(err, sql.ErrNoRows) {
			return historyTargetMeta{}, apperr.New(apperr.CodeNotFound, "ping target not found")
		}
		if err != nil {
			if apperr.As(err).Code == apperr.CodeConflict {
				return historyTargetMeta{}, err
			}
			return historyTargetMeta{}, apperr.New(apperr.CodeUnavailable, "device metadata unavailable")
		}
		if idState != "verified" {
			return historyTargetMeta{}, apperr.New(apperr.CodeConflict, "device identity is not verified")
		}
		j, _ := JobByName(job)
		t := Target{Key: key, ID: devID, Job: job, Category: j.Category, Group: j.Group, Name: displayName,
			Origin: OriginInventory, DeviceID: devID, Scope: "ok"}
		return historyTargetMeta{target: t, deleted: true, histDevID: devID, histJob: job}, nil
	}
	return historyTargetMeta{}, apperr.New(apperr.CodeNotFound, "ping target not found")
}

// HasHistoricalTarget checks whether key resolves for ws without performing Prometheus reads.
func (h *Historian) HasHistoricalTarget(ctx context.Context, ws, key string, start, end time.Time) (bool, error) {
	meta, err := h.resolveMeta(ctx, ws, nil, key)
	if err != nil {
		if apperr.As(err).Code == apperr.CodeNotFound {
			return false, nil
		}
		return false, err
	}
	effStart := h.retentionFloor(start, end)
	if !end.After(effStart) {
		return false, nil
	}
	wins, err := h.resolveWindows(ctx, ws, meta, effStart, end)
	if err != nil {
		if apperr.As(err).Code == apperr.CodeNotFound {
			return false, nil
		}
		return false, err
	}
	return len(wins) > 0, nil
}

func (h *Historian) retentionFloor(reqStart, reqEnd time.Time) time.Time {
	effStart := reqStart
	if h.Now != nil {
		ret := h.Retention
		if ret <= 0 {
			ret = MaxHistorySpan
		}
		floor := h.Now().UTC().Add(-ret)
		if floor.After(effStart) {
			effStart = floor
		}
	}
	_ = reqEnd
	return effStart
}

func (h *Historian) flightKey(ws string, v *View, req HistoryRequest, interval func(job string) time.Duration) string {
	var b strings.Builder
	var cfgGen, customRev int64
	if v != nil {
		cfgGen = v.ConfigGeneration
		customRev = v.CustomRevision
	}
	fmt.Fprintf(&b, "%s|%d|%d|%s|%s", ws, cfgGen, customRev, timefmt.Format(req.Start), timefmt.Format(req.End))
	for _, k := range req.Keys {
		b.WriteByte('|')
		b.WriteString(k)
		if v != nil {
			if t, ok := v.Target(k); ok {
				b.WriteString(":" + t.Scope + ":" + t.DeviceID)
				if interval != nil {
					b.WriteString(":" + interval(t.Job).String())
				}
				if d := v.AttributionDigest(k); d != "" {
					b.WriteString(":" + d)
				}
			}
		}
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// Read resolves the attributed windows of every target and reads each window,
// using bounded Singleflight across identical concurrent requests.
func (h *Historian) Read(ctx context.Context, ws string, v *View, req HistoryRequest, interval func(job string) time.Duration) (HistoryResult, error) {
	h.Init()
	fk := h.flightKey(ws, v, req, interval)

	h.mu.Lock()
	if fl, ok := h.flights[fk]; ok {
		if h.totalWait >= h.maxWaiters {
			h.rejected.Add(1)
			h.mu.Unlock()
			return HistoryResult{}, apperr.New(apperr.CodeUnavailable, "too many history waiters")
		}
		fl.waiters++
		h.totalWait++
		if int64(h.totalWait) > h.peakWait.Load() {
			h.peakWait.Store(int64(h.totalWait))
		}
		h.merged.Add(1)
		h.mu.Unlock()

		select {
		case <-fl.done:
		case <-ctx.Done():
			h.mu.Lock()
			h.totalWait--
			h.mu.Unlock()
			return HistoryResult{}, ctx.Err()
		}
		h.mu.Lock()
		h.totalWait--
		h.mu.Unlock()
		if fl.err != nil {
			return fl.res, fl.err
		}
		return fl.res, h.revalidate(ctx, ws, v, req, fl.res)
	}

	select {
	case h.sem <- struct{}{}:
	default:
		h.rejected.Add(1)
		h.mu.Unlock()
		return HistoryResult{}, apperr.New(apperr.CodeRateLimited, "too many history reads")
	}
	fl := &historyFlight{done: make(chan struct{})}
	h.flights[fk] = fl
	if int64(len(h.flights)) > h.peakFlight.Load() {
		h.peakFlight.Store(int64(len(h.flights)))
	}
	h.mu.Unlock()

	defer func() {
		<-h.sem
		h.mu.Lock()
		delete(h.flights, fk)
		h.mu.Unlock()
		close(fl.done)
	}()

	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.Timeout)
	defer cancel()
	fl.res, fl.err = h.readUncached(fctx, ws, v, req, interval)
	if fl.err != nil {
		return fl.res, fl.err
	}
	return fl.res, h.revalidate(fctx, ws, v, req, fl.res)
}

// revalidate recomputes the actual windows of every read target after the
// Prometheus read and fails the read when any differs from the windows the
// read used (binding, holder or authorization window changed).
func (h *Historian) revalidate(ctx context.Context, ws string, v *View, req HistoryRequest, res HistoryResult) error {
	if len(res.digests) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, h.Timeout)
	defer cancel()
	for _, k := range req.Keys {
		want, ok := res.digests[k]
		if !ok {
			continue
		}
		meta, err := h.resolveMeta(ctx, ws, v, k)
		if err != nil {
			return apperr.New(apperr.CodeConflict, "target attribution changed during history read")
		}
		wins, err := h.resolveWindows(ctx, ws, meta, res.effStart, req.End)
		if err != nil {
			if apperr.As(err).Code == apperr.CodeUnavailable || isWindowBudget(err) {
				return err
			}
			return apperr.New(apperr.CodeConflict, "target attribution changed during history read")
		}
		if windowsDigest(wins) != want {
			return apperr.New(apperr.CodeConflict, "target attribution changed during history read")
		}
	}
	return nil
}

func isWindowBudget(err error) bool { return apperr.ReasonOf(err) == "history_window_budget_exceeded" }

func windowsDigest(wins []Window) string {
	hs := sha256.New()
	for _, w := range wins {
		fmt.Fprintf(hs, "%d|%s|%s|%s|%t|%t\n", w.Generation, w.Address, timefmt.Format(w.From), timefmt.Format(w.To), w.ExcludeFrom, w.EndExclusive)
	}
	return hex.EncodeToString(hs.Sum(nil))
}

func (h *Historian) readUncached(ctx context.Context, ws string, v *View, req HistoryRequest, interval func(job string) time.Duration) (HistoryResult, error) {
	out := HistoryResult{Start: timefmt.Format(req.Start), End: timefmt.Format(req.End)}
	effStart := h.retentionFloor(req.Start, req.End)
	if !req.End.After(effStart) {
		for _, k := range req.Keys {
			meta, err := h.resolveMeta(ctx, ws, v, k)
			if err != nil {
				return out, err
			}
			if meta.deleted {
				return out, apperr.New(apperr.CodeNotFound, "ping target not found")
			}
			out.Series = append(out.Series, HistorySeries{Key: meta.target.Key, Name: meta.target.Name, Job: meta.target.Job, Group: meta.target.Group, Segments: []HistorySegment{}})
		}
		return out, nil
	}
	for _, k := range req.Keys {
		meta, err := h.resolveMeta(ctx, ws, v, k)
		if err != nil {
			return out, err
		}
		t := meta.target
		if t.Scope != "ok" {
			return out, apperr.New(apperr.CodeConflict, "target is not attributable to this workspace")
		}
		wins, err := h.resolveWindows(ctx, ws, meta, effStart, req.End)
		if err != nil {
			return out, err
		}
		if out.digests == nil {
			out.effStart, out.digests = effStart, map[string]string{}
		}
		out.digests[k] = windowsDigest(wins)
		hs := HistorySeries{Key: t.Key, Name: t.Name, Job: t.Job, Group: t.Group, Segments: []HistorySegment{},
			Unattributed: unattributed(wins, effStart, req.End)}
		iv := 2 * time.Second
		if interval != nil {
			if d := interval(t.Job); d > 0 {
				iv = d
			}
		}
		for _, w := range wins {
			seg, err := h.segment(ctx, t, w, iv)
			if err != nil {
				return out, err
			}
			hs.Segments = append(hs.Segments, seg)
		}
		out.Series = append(out.Series, hs)
	}
	return out, nil
}

func maxTime(ts ...time.Time) time.Time {
	var out time.Time
	for _, t := range ts {
		if !t.IsZero() && (out.IsZero() || t.After(out)) {
			out = t
		}
	}
	return out
}

func subtractIntervals(w Window, others []infra.Interval) []Window {
	if !w.To.After(w.From) {
		return nil
	}
	if len(others) == 0 {
		return []Window{w}
	}
	sorted := append([]infra.Interval(nil), others...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].From.Before(sorted[j].From) })
	cur := w
	var out []Window
	for _, o := range sorted {
		if !cur.To.After(cur.From) {
			break
		}
		if o.From.After(cur.To) || (!o.To.IsZero() && !o.To.After(cur.From)) {
			continue
		}
		if o.From.After(cur.From) {
			// Segment before other holder starts [cur.From, o.From)
			left := cur
			left.To = o.From
			left.EndExclusive = true
			if left.To.After(left.From) {
				out = append(out, left)
			}
		}
		if o.To.IsZero() || !o.To.Before(cur.To) {
			return out
		}
		if o.To.After(cur.From) {
			cur.From = o.To
			cur.ExcludeFrom = false // [o.To, ...) half-open
		}
	}
	if cur.To.After(cur.From) {
		out = append(out, cur)
	}
	return out
}

func intersectWindows(w Window, active []EndpointWindow) []Window {
	if len(active) == 0 {
		return nil
	}
	var out []Window
	for _, ew := range active {
		from := w.From
		excl := w.ExcludeFrom
		if start := maxTime(ew.StartedAt, ew.SampleNotBefore); !start.IsZero() && !start.Before(from) {
			if start.After(from) {
				from = start
			}
			excl = true
		}
		to := w.To
		endExcl := w.EndExclusive
		if !ew.EndedAt.IsZero() && !ew.EndedAt.After(to) {
			if ew.EndedAt.Before(to) {
				to = ew.EndedAt
				endExcl = true
			} else if ew.EndedAt.Equal(to) {
				endExcl = true
			}
		}
		if to.After(from) {
			out = append(out, Window{
				Generation:   w.Generation,
				Address:      w.Address,
				From:         from,
				To:           to,
				ExcludeFrom:  excl,
				EndExclusive: endExcl,
			})
		}
	}
	return out
}

func (h *Historian) othersForAddr(ctx context.Context, ws, addr string, from, to time.Time) ([]infra.Interval, error) {
	if h.Attributor == nil || addr == "" {
		return nil, nil
	}
	b, err := h.Attributor.Resolve(ctx, ws, []infra.Subject{{Key: addr, Address: addr}}, []string{addr}, from, to)
	if err != nil {
		return nil, err
	}
	return b.Get(addr).Others, nil
}

func (h *Historian) resolveWindows(ctx context.Context, ws string, meta historyTargetMeta, effStart, reqEnd time.Time) ([]Window, error) {
	t := meta.target
	if meta.histDevID != "" {
		st := h.store()
		if st == nil {
			return nil, nil
		}
		type addrWin struct {
			addr     string
			from, to time.Time
		}
		var own []addrWin
		othersByAddr := map[string][]infra.Interval{}
		lo, hi := timefmt.Format(effStart), timefmt.Format(reqEnd)
		err := st.Read(ctx, func(tx *sql.Tx) error {
			rows, err := tx.QueryContext(ctx, `SELECT address, valid_from, valid_to FROM management_addresses
				WHERE workspace_id=? AND device_id=? AND valid_from <= ? AND (valid_to IS NULL OR valid_to > ?)
				ORDER BY valid_from LIMIT ?`, ws, meta.histDevID, hi, lo, HistoryWindowBudget+1)
			if err != nil {
				return err
			}
			for rows.Next() {
				var addr, f string
				var ts sql.NullString
				if err := rows.Scan(&addr, &f, &ts); err != nil {
					rows.Close()
					return err
				}
				ft, e1 := timefmt.Parse(f)
				if e1 != nil {
					rows.Close()
					return e1
				}
				var tt time.Time
				if ts.Valid {
					if tt, err = timefmt.Parse(ts.String); err != nil {
						rows.Close()
						return err
					}
				}
				if len(own) >= HistoryWindowBudget {
					rows.Close()
					return ErrHistoryWindowBudget()
				}
				own = append(own, addrWin{addr: addr, from: ft, to: tt})
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}
			seen := map[string]bool{}
			for _, ow := range own {
				if seen[ow.addr] {
					continue
				}
				seen[ow.addr] = true
				oRows, err := tx.QueryContext(ctx, `SELECT workspace_id, device_id, valid_from, valid_to FROM management_addresses
					WHERE address=? AND valid_from <= ? AND (valid_to IS NULL OR valid_to > ?)
					ORDER BY valid_from LIMIT ?`, ow.addr, hi, lo, HistoryWindowBudget+1)
				if err != nil {
					return err
				}
				n := 0
				for oRows.Next() {
					if n++; n > HistoryWindowBudget {
						oRows.Close()
						return ErrHistoryWindowBudget()
					}
					var w, d, f string
					var ts sql.NullString
					if err := oRows.Scan(&w, &d, &f, &ts); err != nil {
						oRows.Close()
						return err
					}
					if w == ws && d == meta.histDevID {
						continue
					}
					ft, e1 := timefmt.Parse(f)
					if e1 != nil {
						oRows.Close()
						return e1
					}
					var tt time.Time
					if ts.Valid {
						if tt, err = timefmt.Parse(ts.String); err != nil {
							oRows.Close()
							return err
						}
					}
					othersByAddr[ow.addr] = append(othersByAddr[ow.addr], infra.Interval{From: ft, To: tt})
				}
				_ = oRows.Close()
				if err := oRows.Err(); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			if isWindowBudget(err) {
				return nil, err
			}
			return nil, apperr.New(apperr.CodeUnavailable, "device history unavailable")
		}
		var out []Window
		for _, ow := range own {
			from := maxTime(effStart, ow.from)
			to := reqEnd
			endExcl := false
			if !ow.to.IsZero() && !ow.to.After(reqEnd) {
				to = ow.to
				endExcl = true
			}
			out = append(out, subtractIntervals(Window{Address: ow.addr, From: from, To: to, EndExclusive: endExcl}, othersByAddr[ow.addr])...)
		}
		if len(out) == 0 {
			return nil, apperr.New(apperr.CodeNotFound, "ping target not found")
		}
		return out, nil
	}

	if t.Origin == OriginCustom || t.CustomID != "" {
		var ews []EndpointWindow
		if h.Custom != nil {
			var err error
			ews, err = h.Custom.EndpointWindows(ctx, ws, t.CustomID, effStart, reqEnd)
			if err != nil {
				return nil, apperr.New(apperr.CodeUnavailable, "resolution history unavailable")
			}
		}
		if h.Custom == nil && h.Windows == nil {
			others, err := h.othersForAddr(ctx, ws, t.Address, effStart, reqEnd)
			if err != nil {
				return nil, apperr.New(apperr.CodeUnavailable, "attribution unavailable")
			}
			return subtractIntervals(Window{Address: t.Address, From: effStart, To: reqEnd}, others), nil
		}
		var out []Window
		if meta.reqGen == 0 && len(ews) > 0 {
			for _, ew := range ews {
				if ew.Kind != KindIPv4 || (meta.reqRev > 0 && ew.EndpointRevision != meta.reqRev) {
					continue
				}
				from := maxTime(effStart, ew.StartedAt, ew.SampleNotBefore)
				to := reqEnd
				endExcl := false
				if !ew.EndedAt.IsZero() && !ew.EndedAt.After(reqEnd) {
					if ew.EndedAt.Before(reqEnd) {
						to = ew.EndedAt
					}
					endExcl = true
				}
				if !to.After(from) {
					continue
				}
				exclFrom := !ew.SampleNotBefore.IsZero() && !from.After(ew.SampleNotBefore)
				w := Window{Generation: ew.EndpointRevision, Address: ew.Address, From: from, To: to, ExcludeFrom: exclFrom, EndExclusive: endExcl}
				others, err := h.othersForAddr(ctx, ws, ew.Address, from, to)
				if err != nil {
					return nil, apperr.New(apperr.CodeUnavailable, "attribution unavailable")
				}
				out = append(out, subtractIntervals(w, others)...)
			}
		}
		if meta.reqRev == 0 && h.Windows != nil {
			segs, err := h.Windows.Windows(ctx, ws, t.CustomID, effStart, reqEnd)
			if err != nil {
				return nil, apperr.New(apperr.CodeUnavailable, "resolution history unavailable")
			}
			var dnsEWs []EndpointWindow
			for _, ew := range ews {
				if ew.Kind == KindDNS {
					dnsEWs = append(dnsEWs, ew)
				}
			}
			for _, sg := range segs {
				_, sEnd := sg.Bounds()
				from := maxTime(effStart, sg.SampleStart())
				to := reqEnd
				endExcl := false
				if !sEnd.IsZero() && !sEnd.After(reqEnd) {
					if sEnd.Before(reqEnd) {
						to = sEnd
					}
					endExcl = true
				}
				if !to.After(from) {
					continue
				}
				w := Window{Generation: sg.Generation, Address: sg.IP, From: from, To: to, ExcludeFrom: !from.After(sg.SampleStart()), EndExclusive: endExcl}
				subWins := []Window{w}
				if h.Custom != nil && len(ews) > 0 {
					subWins = intersectWindows(w, dnsEWs)
				}
				others, err := h.othersForAddr(ctx, ws, sg.IP, from, to)
				if err != nil {
					return nil, apperr.New(apperr.CodeUnavailable, "attribution unavailable")
				}
				for _, sw := range subWins {
					out = append(out, subtractIntervals(sw, others)...)
				}
			}
		}
		sort.Slice(out, func(i, j int) bool {
			if !out[i].From.Equal(out[j].From) {
				return out[i].From.Before(out[j].From)
			}
			return out[i].Generation < out[j].Generation
		})
		if meta.deleted && len(out) == 0 {
			return nil, apperr.New(apperr.CodeNotFound, "ping target not found")
		}
		return out, nil
	}

	// Non-custom live target (<job>|<addr>): enforce claims & B0 attribution over [effStart, reqEnd].
	if h.Claims != nil {
		claims := h.Claims()
		for other := range claims[t.Address] {
			if other != ws {
				return nil, apperr.New(apperr.CodeConflict, "target is not attributable to this workspace")
			}
		}
	}
	// Persisted authorization (B3-R2-3): seat bindings for a player target,
	// configured target windows otherwise; other Workspaces' windows on the
	// same address are subtracted. Without a store (unit tests only) the
	// legacy whole-range behaviour applies.
	st := h.store()
	var authOwn, authOthers []infra.Interval
	if st != nil {
		var err error
		if authOwn, authOthers, err = authWindows(ctx, st, ws, t, effStart, reqEnd); err != nil {
			if isWindowBudget(err) {
				return nil, err
			}
			return nil, apperr.New(apperr.CodeUnavailable, "attribution unavailable")
		}
	}
	if h.Attributor != nil {
		b, err := h.Attributor.Resolve(ctx, ws, []infra.Subject{{Key: t.Key, Address: t.Address}}, []string{t.Address}, effStart, reqEnd)
		if err != nil {
			return nil, apperr.New(apperr.CodeUnavailable, "attribution unavailable")
		}
		if !b.Active {
			return nil, apperr.New(apperr.CodeConflict, "workspace is inactive")
		}
		bd := b.Get(t.Key)
		others := append(append([]infra.Interval(nil), bd.Others...), authOthers...)
		if mayBindB0Device(t.Category) {
			if bd.State == infra.BindingBound {
				var out []Window
				for _, sg := range bd.Segments {
					if t.DeviceID != "" && sg.DeviceID != t.DeviceID {
						continue
					}
					from := maxTime(effStart, sg.From)
					to := reqEnd
					endExcl := false
					if !sg.To.IsZero() && !sg.To.After(reqEnd) {
						to = sg.To
						endExcl = true
					}
					out = append(out, subtractIntervals(Window{Address: t.Address, From: from, To: to, EndExclusive: endExcl}, others)...)
				}
				return out, nil
			}
			if requiresB0Device(t.Category) {
				return nil, apperr.New(apperr.CodeConflict, "target is not attributable to this workspace")
			}
			if bd.State != infra.BindingUnbound {
				return nil, apperr.New(apperr.CodeConflict, "target is not attributable to this workspace")
			}
		}
		holders, queried := b.HoldersOf(t.Address)
		if !queried {
			return nil, apperr.New(apperr.CodeConflict, "target holder unverified")
		}
		if st != nil {
			return intervalWindows(t.Address, authOwn, others, effStart, reqEnd), nil
		}
		wins := subtractIntervals(Window{Address: t.Address, From: effStart, To: reqEnd}, bd.Others)
		if len(wins) == 0 && postOtherHeld(ws, holders) {
			return nil, apperr.New(apperr.CodeConflict, "target is not attributable to this workspace")
		}
		return wins, nil
	}
	if st != nil {
		return intervalWindows(t.Address, authOwn, authOthers, effStart, reqEnd), nil
	}
	return []Window{{Address: t.Address, From: effStart, To: reqEnd}}, nil
}

func queryErr(err error, ctx context.Context) error {
	var qe *prom.QueryError
	if errors.As(err, &qe) {
		if qe.Kind == "too_large" || qe.Kind == "too_many_series" {
			return apperr.New(apperr.CodeBadRequest, "history too large: shorten the range")
		}
		return apperr.New(apperr.CodeUnavailable, "history source "+qe.Kind)
	}
	if ctx.Err() != nil {
		return apperr.New(apperr.CodeUnavailable, "history source timeout")
	}
	return apperr.New(apperr.CodeUnavailable, "history source unavailable")
}

func (h *Historian) segment(ctx context.Context, t Target, w Window, interval time.Duration) (HistorySegment, error) {
	seg := HistorySegment{Generation: w.Generation, Address: w.Address, From: timefmt.Format(w.From), To: timefmt.Format(w.To)}
	m, err := matcher(t, w.Address)
	if err != nil {
		return seg, apperr.New(apperr.CodeBadRequest, "invalid target")
	}
	span := w.To.Sub(w.From)
	if interval <= 0 {
		interval = time.Second
	}
	if span <= MaxRawSpan {
		if int(span/interval)*3 > maxRawSamples*3 {
			return seg, apperr.New(apperr.CodeBadRequest, "history too large: shorten the range")
		}
		secs := int(math.Ceil(span.Seconds()))
		if !w.ExcludeFrom {
			secs++
		}
		if secs < 1 {
			secs = 1
		}
		q := `{__name__=~"up|probe_success|probe_icmp_duration_seconds",` + m + `,phase=~"rtt|"}[` + strconv.Itoa(secs) + `s]`
		raw, err := h.Reader.QueryRawSamples(ctx, q, w.To)
		if err != nil {
			return seg, queryErr(err, ctx)
		}
		if hasAmbiguousSeries(raw) {
			return seg, apperr.New(apperr.CodeConflict, "ambiguous series for target")
		}
		seg.Mode = "raw"
		seg.Points, seg.Stats = rawStatsBounded(raw, w.From, w.To, w.ExcludeFrom, w.EndExclusive)
		return seg, nil
	}
	step := time.Duration(math.Ceil(span.Seconds()/HistoryBuckets)) * time.Second
	if step < time.Second {
		step = time.Second
	}
	seg.Mode, seg.StepSecond = "aggregate", int(step/time.Second)
	b, err := h.aggregateRaw(ctx, m, w, step, interval)
	if err != nil {
		return seg, err
	}
	seg.Buckets, seg.Stats = b, bucketStats(b)
	return seg, nil
}

func hasAmbiguousSeries(raw []prom.RawSeries) bool {
	counts := map[string]int{}
	for _, s := range raw {
		name := s.Labels["__name__"]
		if name == "probe_icmp_duration_seconds" && s.Labels["phase"] != "rtt" {
			continue
		}
		counts[name]++
		if counts[name] > 1 {
			return true
		}
	}
	return false
}

func inWindow(at, from, to time.Time, excludeFrom, endExclusive bool) bool {
	if excludeFrom {
		if !at.After(from) {
			return false
		}
	} else {
		if at.Before(from) {
			return false
		}
	}
	if endExclusive {
		if !at.Before(to) {
			return false
		}
	} else {
		if at.After(to) {
			return false
		}
	}
	return true
}

func rawStats(raw []prom.RawSeries, from, to time.Time) ([]RawPoint, Stats) {
	return rawStatsBounded(raw, from, to, true, false)
}

// rawStatsBounded aligns up / probe_success / rtt per scrape using exact
// boundary inclusivity and identical probe/RTT rules to aggregateRaw.
func rawStatsBounded(raw []prom.RawSeries, from, to time.Time, excludeFrom, endExclusive bool) ([]RawPoint, Stats) {
	type acc struct {
		up, ok, rtt       float64
		hasUp, hasP, hasR bool
	}
	byT := map[int64]*acc{}
	get := func(ms int64) *acc {
		a := byT[ms]
		if a == nil {
			a = &acc{}
			byT[ms] = a
		}
		return a
	}
	for _, s := range raw {
		name := s.Labels["__name__"]
		if name == "probe_icmp_duration_seconds" && s.Labels["phase"] != "rtt" {
			continue
		}
		for _, p := range s.Samples {
			ms := int64(math.Round(p.T * 1000))
			at := time.UnixMilli(ms).UTC()
			if !inWindow(at, from, to, excludeFrom, endExclusive) {
				continue
			}
			a := get(ms)
			switch name {
			case "up":
				a.up, a.hasUp = p.V, true
			case "probe_success":
				a.ok, a.hasP = p.V, true
			case "probe_icmp_duration_seconds":
				a.rtt, a.hasR = p.V, true
			}
		}
	}
	keys := make([]int64, 0, len(byT))
	for k := range byT {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	var st Stats
	var rtts []float64
	pts := make([]RawPoint, 0, len(keys))
	for _, k := range keys {
		a := byT[k]
		p := RawPoint{At: timefmt.Format(time.UnixMilli(k).UTC())}
		if a.hasUp && a.up == 1 && a.hasP && (a.ok == 0 || a.ok == 1) {
			p.Valid, p.OK = true, a.ok == 1
			st.Probes++
			if !p.OK {
				st.Failures++
			} else if a.hasR && a.rtt >= 0 && !math.IsInf(a.rtt, 0) && !math.IsNaN(a.rtt) {
				ms := a.rtt * 1000
				p.RTTms = &ms
				rtts = append(rtts, ms)
			}
		} else {
			st.ScrapeFailures++
		}
		pts = append(pts, p)
	}
	finishStats(&st, rtts)
	return pts, st
}

func fptr(v float64) *float64 { return &v }

func percentile(sorted []float64, q float64) float64 {
	// nearest-rank on raw samples
	i := int(math.Ceil(q*float64(len(sorted)))) - 1
	if i < 0 {
		i = 0
	}
	return sorted[i]
}

func finishStats(st *Stats, rtts []float64) {
	if st.Probes > 0 {
		st.Loss = fptr(float64(st.Failures) / float64(st.Probes))
	}
	st.RTTSamples = len(rtts)
	st.PercentileSource = "raw"
	if len(rtts) == 0 {
		return
	}
	sort.Float64s(rtts)
	sum := 0.0
	for _, v := range rtts {
		sum += v
	}
	st.RTTMinMs, st.RTTMaxMs, st.RTTAvgMs = fptr(rtts[0]), fptr(rtts[len(rtts)-1]), fptr(sum/float64(len(rtts)))
	st.RTTP50Ms = fptr(percentile(rtts, 0.5))
	if len(rtts) >= 20 {
		st.RTTP95Ms = fptr(percentile(rtts, 0.95))
	}
	if len(rtts) >= 100 {
		st.RTTP99Ms = fptr(percentile(rtts, 0.99))
	}
}

type bucketRange struct {
	from, to     time.Time
	fromMs, toMs int64
}

func buildBuckets(from, to time.Time, step time.Duration) []bucketRange {
	span := to.Sub(from)
	nFull := int(span / step)
	firstEnd := to.Add(-time.Duration(nFull) * step)
	var out []bucketRange
	if firstEnd.After(from) {
		out = append(out, bucketRange{from: from, to: firstEnd, fromMs: from.UnixMilli(), toMs: firstEnd.UnixMilli()})
	}
	for bFrom := firstEnd; bFrom.Before(to); bFrom = bFrom.Add(step) {
		bTo := bFrom.Add(step)
		if bTo.After(to) {
			bTo = to
		}
		out = append(out, bucketRange{from: bFrom, to: bTo, fromMs: bFrom.UnixMilli(), toMs: bTo.UnixMilli()})
	}
	return out
}

// aggregateRaw computes downsampled buckets via bounded batched QueryRawSamples
// chunks and deterministic Go aggregation matching rawStatsBounded 100% across
// Prometheus 2.x and 3.x (preserving rtt=0, up==1 && probe_success in {0,1},
// no out-of-bucket lookback, and half-open intervals).
func (h *Historian) aggregateRaw(ctx context.Context, m string, w Window, step, interval time.Duration) ([]Bucket, error) {
	span := w.To.Sub(w.From)
	if interval <= 0 {
		interval = time.Second
	}
	if int(span/interval) > maxAggTotalProbes {
		return nil, apperr.New(apperr.CodeBadRequest, "history too large: shorten the range")
	}
	ranges := buildBuckets(w.From, w.To, step)
	out := make([]Bucket, len(ranges))
	minRTT := make([]float64, len(ranges))
	maxRTT := make([]float64, len(ranges))
	for i, rg := range ranges {
		out[i] = Bucket{From: timefmt.Format(rg.from), To: timefmt.Format(rg.to)}
		minRTT[i] = math.Inf(1)
		maxRTT[i] = math.Inf(-1)
	}
	chunkDur := time.Duration(maxAggChunkProbes) * interval
	if chunkDur < time.Minute {
		chunkDur = time.Minute
	}
	if chunkDur > 8*time.Hour {
		chunkDur = 8 * time.Hour
	}

	type acc struct {
		up, ok, rtt       float64
		hasUp, hasP, hasR bool
	}

	for cStart, chunkIdx := w.From, 0; cStart.Before(w.To); chunkIdx++ {
		cEnd := cStart.Add(chunkDur)
		if cEnd.After(w.To) {
			cEnd = w.To
		}
		// Add 1s selector margin so Prometheus 3.x left-open ranges and ms offsets never clip boundaries.
		secs := int(math.Ceil(cEnd.Sub(cStart).Seconds())) + 1
		if secs < 2 {
			secs = 2
		}
		q := `{__name__=~"up|probe_success|probe_icmp_duration_seconds",` + m + `,phase=~"rtt|"}[` + strconv.Itoa(secs) + `s]`
		raw, err := h.Reader.QueryRawSamples(ctx, q, cEnd)
		if err != nil {
			return nil, queryErr(err, ctx)
		}
		if hasAmbiguousSeries(raw) {
			return nil, apperr.New(apperr.CodeConflict, "ambiguous series for target")
		}

		cExclFrom := chunkIdx > 0 || w.ExcludeFrom
		cExclEnd := !cEnd.Before(w.To) && w.EndExclusive

		byT := map[int64]*acc{}
		get := func(ms int64) *acc {
			a := byT[ms]
			if a == nil {
				a = &acc{}
				byT[ms] = a
			}
			return a
		}
		for _, s := range raw {
			name := s.Labels["__name__"]
			if name == "probe_icmp_duration_seconds" && s.Labels["phase"] != "rtt" {
				continue
			}
			for _, p := range s.Samples {
				ms := int64(math.Round(p.T * 1000))
				at := time.UnixMilli(ms).UTC()
				if !inWindow(at, cStart, cEnd, cExclFrom, cExclEnd) {
					continue
				}
				a := get(ms)
				switch name {
				case "up":
					a.up, a.hasUp = p.V, true
				case "probe_success":
					a.ok, a.hasP = p.V, true
				case "probe_icmp_duration_seconds":
					a.rtt, a.hasR = p.V, true
				}
			}
		}

		for ms, a := range byT {
			at := time.UnixMilli(ms).UTC()
			bi := sort.Search(len(ranges), func(i int) bool {
				return ranges[i].toMs >= ms
			})
			if bi >= len(ranges) {
				if !w.EndExclusive && ms == ranges[len(ranges)-1].toMs {
					bi = len(ranges) - 1
				} else {
					continue
				}
			}
			if bi > 0 && ms <= ranges[bi].fromMs {
				// Boundary timestamp belongs to (ranges[bi-1].from, ranges[bi-1].to]
				bi--
			}
			_ = at
			b := &out[bi]
			if a.hasUp && a.up == 1 && a.hasP && (a.ok == 0 || a.ok == 1) {
				b.Probes++
				if a.ok == 0 {
					b.Failures++
				} else if a.hasR && a.rtt >= 0 && !math.IsInf(a.rtt, 0) && !math.IsNaN(a.rtt) {
					r := a.rtt * 1000
					b.RTTSamples++
					b.rttSum += r
					if r < minRTT[bi] {
						minRTT[bi] = r
					}
					if r > maxRTT[bi] {
						maxRTT[bi] = r
					}
				}
			} else {
				b.ScrapeFailures++
			}
		}
		cStart = cEnd
	}

	for i := range out {
		b := &out[i]
		if b.RTTSamples > 0 {
			b.RTTMinMs = fptr(minRTT[i])
			b.RTTMaxMs = fptr(maxRTT[i])
			b.RTTAvgMs = fptr(b.rttSum / float64(b.RTTSamples))
		}
	}
	return out, nil
}

func bucketStats(bs []Bucket) Stats {
	st := Stats{PercentileSource: "unavailable"}
	sum := 0.0
	for _, b := range bs {
		st.Probes += b.Probes
		st.Failures += b.Failures
		st.ScrapeFailures += b.ScrapeFailures
		if b.RTTSamples > 0 {
			st.RTTSamples += b.RTTSamples
			sum += b.rttSum
			if b.RTTMinMs != nil && (st.RTTMinMs == nil || *b.RTTMinMs < *st.RTTMinMs) {
				st.RTTMinMs = fptr(*b.RTTMinMs)
			}
			if b.RTTMaxMs != nil && (st.RTTMaxMs == nil || *b.RTTMaxMs > *st.RTTMaxMs) {
				st.RTTMaxMs = fptr(*b.RTTMaxMs)
			}
		}
	}
	if st.Probes > 0 {
		st.Loss = fptr(float64(st.Failures) / float64(st.Probes))
	}
	if st.RTTSamples > 0 {
		st.RTTAvgMs = fptr(sum / float64(st.RTTSamples))
	}
	return st
}

// csvSafe neutralises spreadsheet formulas (CSV injection).
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func num(p *float64) string {
	if p == nil {
		return ""
	}
	return strconv.FormatFloat(*p, 'f', 3, 64)
}

// WriteCSV streams the result, one row per raw point or bucket.
func WriteCSV(w io.Writer, r HistoryResult) error {
	cw := csv.NewWriter(w)
	if err := cw.Write([]string{"target_key", "name", "job", "generation", "address", "mode", "from", "to", "valid", "ok",
		"probes", "failures", "scrape_failures", "rtt_samples", "rtt_min_ms", "rtt_avg_ms", "rtt_max_ms"}); err != nil {
		return err
	}
	for _, s := range r.Series {
		for _, g := range s.Segments {
			base := []string{csvSafe(s.Key), csvSafe(s.Name), s.Job, strconv.FormatInt(g.Generation, 10), csvSafe(g.Address), g.Mode}
			for _, p := range g.Points {
				row := append(append([]string{}, base...), p.At, p.At, strconv.FormatBool(p.Valid), strconv.FormatBool(p.OK), "", "", "", "", num(p.RTTms), num(p.RTTms), num(p.RTTms))
				if err := cw.Write(row); err != nil {
					return err
				}
			}
			for _, b := range g.Buckets {
				row := append(append([]string{}, base...), b.From, b.To, "", "", strconv.Itoa(b.Probes), strconv.Itoa(b.Failures),
					strconv.Itoa(b.ScrapeFailures), strconv.Itoa(b.RTTSamples), num(b.RTTMinMs), num(b.RTTAvgMs), num(b.RTTMaxMs))
				if err := cw.Write(row); err != nil {
					return err
				}
			}
			cw.Flush()
			if err := cw.Error(); err != nil {
				return err
			}
		}
		// Ranges whose ownership is not proven: listed, never filled.
		for _, u := range s.Unattributed {
			row := []string{csvSafe(s.Key), csvSafe(s.Name), s.Job, "", "", "unattributed", u.From, u.To, "false", "", "", "", "", "", "", "", ""}
			if err := cw.Write(row); err != nil {
				return err
			}
		}
	}
	cw.Flush()
	return cw.Error()
}
