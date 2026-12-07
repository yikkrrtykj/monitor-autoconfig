package dhcp

import (
	"context"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Timing contract (V1 dhcp_runtime.py): a device session at most every
// MinIntervalSeconds (even a forced refresh), the cache reused for
// refresh-5 s (at least 10 s) on a normal read.
const (
	MinIntervalSeconds    = 30
	DefaultRefreshSeconds = 60
	DefaultStepTimeout    = 8 * time.Second
	DefaultTotalTimeout   = 45 * time.Second
	DefaultValidityFactor = 3
	minimumCacheSeconds   = 10
	cacheMarginSeconds    = 5
)

// Provider returns the active DHCP configuration of a Workspace with its
// secrets opened and a fingerprint that changes with the configuration
// (the config revision). Kind "" means DHCP monitoring is not configured.
type Provider func(ctx context.Context, ws string) (cfg Config, fingerprint string, err error)

// Service runs DHCP reads for every Workspace.
type Service struct {
	Provider Provider
	Dial     Dialer
	Now      func() time.Time
	Step     time.Duration
	Total    time.Duration

	mu    sync.Mutex
	state map[string]*wsState
}

type wsState struct {
	busy sync.Mutex // one device session per Workspace at a time

	mu          sync.Mutex
	fingerprint string
	last        *Dashboard
	lastAt      time.Time // last successful read
	lastDur     time.Duration
	lastErr     string
	lastErrAt   time.Time
	attemptAt   time.Time // last attempt (success or failure)
	inflight    bool
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) ws(ws string) *wsState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == nil {
		s.state = map[string]*wsState{}
	}
	st, ok := s.state[ws]
	if !ok {
		st = &wsState{}
		s.state[ws] = st
	}
	return st
}

// View is the published dashboard of one read with its freshness.
type View struct {
	Configured      bool       `json:"configured"`
	Kind            string     `json:"kind,omitempty"`
	State           string     `json:"state"` // valid, stale, error, unconfigured
	Dashboard       *Dashboard `json:"dashboard"`
	CapturedAt      string     `json:"captured_at,omitempty"`
	ValidUntil      string     `json:"valid_until,omitempty"`
	CacheAgeSeconds float64    `json:"cache_age_seconds"`
	CollectionMs    int64      `json:"collection_ms"`
	Cached          bool       `json:"cached"`
	Refreshing      bool       `json:"refreshing"`
	RefreshSeconds  int        `json:"refresh_seconds"`
	Error           string     `json:"error,omitempty"`
	ErrorAt         string     `json:"error_at,omitempty"`
}

func refreshOf(cfg Config) int {
	if cfg.RefreshSeconds >= MinIntervalSeconds {
		return cfg.RefreshSeconds
	}
	return DefaultRefreshSeconds
}

func (s *Service) view(cfg Config, st *wsState, now time.Time, cached, refreshing bool) View {
	refresh := refreshOf(cfg)
	v := View{Configured: true, Kind: cfg.Kind, RefreshSeconds: refresh, Cached: cached, Refreshing: refreshing}
	if st.lastErr != "" {
		v.Error, v.ErrorAt = st.lastErr, timefmt.Format(st.lastErrAt)
	}
	if st.last == nil {
		v.State = "error"
		if st.lastErr == "" || refreshing {
			v.State = "unknown"
		}
		return v
	}
	v.Dashboard = st.last
	v.CapturedAt = timefmt.Format(st.lastAt)
	until := st.lastAt.Add(time.Duration(DefaultValidityFactor*refresh) * time.Second)
	v.ValidUntil = timefmt.Format(until)
	v.CacheAgeSeconds = float64(now.Sub(st.lastAt).Milliseconds()) / 1000
	v.CollectionMs = st.lastDur.Milliseconds()
	switch {
	case !now.Before(until):
		v.State = "stale"
	case st.lastErr != "" && st.lastErrAt.After(st.lastAt):
		v.State = "stale" // the latest attempt failed: last good value, marked
	default:
		v.State = "valid"
	}
	return v
}

// Dashboard returns the pool view of ws, reading the device when the cache
// is older than the refresh budget (force: older than MinInterval).
func (s *Service) Dashboard(ctx context.Context, ws string, force bool) (View, error) {
	cfg, fp, err := s.Provider(ctx, ws)
	if err != nil {
		return View{}, err
	}
	if cfg.Kind == "" {
		return View{Configured: false, State: "unconfigured"}, nil
	}
	st := s.ws(ws)
	now := s.now()
	refresh := refreshOf(cfg)
	cacheFor := time.Duration(refresh-cacheMarginSeconds) * time.Second
	if cacheFor < minimumCacheSeconds*time.Second {
		cacheFor = minimumCacheSeconds * time.Second
	}
	fresh := func() bool {
		if st.fingerprint != fp || st.attemptAt.IsZero() {
			return false
		}
		// The floor bounds every device session; after a failed attempt
		// only the floor applies (V1 never cached a failure).
		age := now.Sub(st.attemptAt)
		return age < MinIntervalSeconds*time.Second || (!force && st.lastErr == "" && age < cacheFor)
	}
	st.mu.Lock()
	if fresh() {
		v := s.view(cfg, st, now, true, st.inflight)
		st.mu.Unlock()
		return v, nil
	}
	st.mu.Unlock()
	if !st.busy.TryLock() {
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.fingerprint == fp && st.last != nil {
			return s.view(cfg, st, now, true, true), nil
		}
		return View{}, fail(ErrBusy, "")
	}
	defer st.busy.Unlock()
	st.mu.Lock()
	now = s.now()
	if fresh() { // another request just finished
		v := s.view(cfg, st, now, true, false)
		st.mu.Unlock()
		return v, nil
	}
	if st.fingerprint != fp { // configuration changed: never show the old source
		st.fingerprint, st.last, st.lastAt, st.lastErr, st.lastErrAt, st.attemptAt = fp, nil, time.Time{}, "", time.Time{}, time.Time{}
	}
	st.attemptAt, st.inflight = now, true
	st.mu.Unlock()

	d, dur, rerr := s.read(ctx, cfg, func(r Reader, c context.Context) (any, error) { return r.Dashboard(c) })
	st.mu.Lock()
	defer st.mu.Unlock()
	st.inflight = false
	if st.fingerprint != fp {
		return View{}, fail(ErrBusy, "configuration changed")
	}
	end := s.now()
	if rerr != nil {
		st.lastErr, st.lastErrAt = CodeOf(rerr), end
		return s.view(cfg, st, end, false, false), nil
	}
	dash := d.(Dashboard)
	st.last, st.lastAt, st.lastDur, st.lastErr = &dash, end, dur, ""
	return s.view(cfg, st, end, false, false), nil
}

func (s *Service) read(ctx context.Context, cfg Config, fn func(Reader, context.Context) (any, error)) (any, time.Duration, error) {
	step, total := s.Step, s.Total
	if step <= 0 {
		step = DefaultStepTimeout
	}
	if total <= 0 {
		total = DefaultTotalTimeout
	}
	r, err := NewReader(cfg, s.Dial, step)
	if err != nil {
		return nil, 0, err
	}
	c, cancel := context.WithTimeout(ctx, total)
	defer cancel()
	start := time.Now()
	out, err := fn(r, c)
	return out, time.Since(start), err
}

// LeaseView is the lease read of an operator request.
type LeaseView struct {
	Leases
	CapturedAt string `json:"captured_at"`
}

// Leases reads the leases and neighbours on an operator request. It
// shares the Workspace's session lock (never concurrent with a pool read).
func (s *Service) Leases(ctx context.Context, ws string) (LeaseView, error) {
	return withSession(s, ctx, ws, func(r Reader, c context.Context) (LeaseView, error) {
		l, err := r.Leases(c)
		return LeaseView{Leases: l, CapturedAt: timefmt.Format(s.now())}, err
	})
}

// Test checks the configured login without collecting data.
func (s *Service) Test(ctx context.Context, ws string) (TestResult, error) {
	return withSession(s, ctx, ws, func(r Reader, c context.Context) (TestResult, error) { return r.Test(c) })
}

func withSession[T any](s *Service, ctx context.Context, ws string, fn func(Reader, context.Context) (T, error)) (T, error) {
	var zero T
	cfg, _, err := s.Provider(ctx, ws)
	if err != nil {
		return zero, err
	}
	if cfg.Kind == "" {
		return zero, fail(ErrNotConfigured, "")
	}
	st := s.ws(ws)
	if !st.busy.TryLock() {
		return zero, fail(ErrBusy, "")
	}
	defer st.busy.Unlock()
	out, _, err := s.read(ctx, cfg, func(r Reader, c context.Context) (any, error) { return fn(r, c) })
	if err != nil {
		return zero, err
	}
	return out.(T), nil
}
