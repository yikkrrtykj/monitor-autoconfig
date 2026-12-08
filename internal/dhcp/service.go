package dhcp

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Timing contract (V1 dhcp_runtime.py + V2.0-D D-R07): a device session at
// most once every MinIntervalSeconds (30 s floor, even forced or across
// Dashboard/Leases/Test/HostKeyProbe/Workspaces), with cache reuse on normal
// reads for refresh-5 s (at least 10 s).
const (
	MinIntervalSeconds    = 30
	DefaultRefreshSeconds = 60
	DefaultStepTimeout    = 8 * time.Second
	DefaultTotalTimeout   = 45 * time.Second
	DefaultValidityFactor = 3
	minimumCacheSeconds   = 10
	cacheMarginSeconds    = 5

	maxTrackedEntries = 4096
	unresolvedCisco   = "cisco:__unresolved__"
	unresolvedKea     = "kea:__unresolved__"
)

// Provider returns the active DHCP configuration of a Workspace with its
// secrets opened and a fingerprint that changes with lifecycle generation and
// configuration revision. Kind "" means DHCP monitoring is not configured.
type Provider func(ctx context.Context, ws string) (cfg Config, fingerprint string, err error)

// HostKeyProbeRequest supplies target parameters for probing an SSH host key
// before or after saving/applying Workspace configuration.
type HostKeyProbeRequest struct {
	Address             string `json:"address"`
	Port                int    `json:"port,omitempty"`
	SSHLegacyAlgorithms bool   `json:"ssh_legacy_algorithms,omitempty"`
}

// Service runs DHCP reads for every Workspace while enforcing a non-blocking
// single-flight and 30 s per-device rate-limit guard across all callers.
type Service struct {
	Provider    Provider
	Dial        Dialer
	Now         func() time.Time
	Step        time.Duration
	Total       time.Duration
	MinInterval time.Duration // floor is always MinIntervalSeconds (30 s)

	mu      sync.Mutex
	state   map[string]*wsState
	devices map[string]*deviceGuard
}

type wsState struct {
	mu           sync.Mutex
	epoch        uint64
	fingerprint  string
	last         *Dashboard
	lastAt       time.Time // last successful Dashboard read
	lastDur      time.Duration
	lastErr      string
	lastErrAt    time.Time
	attemptAt    time.Time // last Dashboard attempt (success or failure)
	lastLeases   *LeaseView
	lastLeasesAt time.Time
	inflight     bool
}

type deviceGuard struct {
	mu          sync.Mutex
	inFlight    bool
	lastAttempt time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) minInterval() time.Duration {
	floor := MinIntervalSeconds * time.Second
	if s.MinInterval > floor {
		return s.MinInterval
	}
	return floor
}

func canonicalHost(raw string) string {
	h := strings.TrimSpace(raw)
	if h == "" {
		return ""
	}
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") && len(h) >= 2 {
		h = h[1 : len(h)-1]
	}
	if a, err := netip.ParseAddr(h); err == nil && a.IsValid() {
		return strings.ToLower(a.Unmap().String())
	}
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	return h
}

// DeviceKey normalizes a DHCP target into its cross-Workspace and
// cross-protocol device guard key. Cisco SSH and Telnet targeting the same
// management host intentionally share one cisco:<host> key.
func DeviceKey(cfg Config) (string, bool) {
	switch cfg.Kind {
	case KindCiscoSSH, KindCiscoTelnet:
		h := canonicalHost(cfg.Address)
		if h == "" {
			return unresolvedCisco, false
		}
		return "cisco:" + h, true
	case KindKea:
		u, err := url.Parse(strings.TrimSpace(cfg.URL))
		if err != nil || u.Host == "" {
			return unresolvedKea, false
		}
		rawHost := u.Host
		host, port, splitErr := net.SplitHostPort(rawHost)
		if splitErr != nil {
			host = rawHost
			port = ""
		}
		ch := canonicalHost(host)
		if ch == "" {
			return unresolvedKea, false
		}
		if port == "" {
			if strings.EqualFold(u.Scheme, "https") {
				port = "443"
			} else {
				port = "80"
			}
		}
		return "kea:" + ch + ":" + port, true
	default:
		return "", false
	}
}

func (s *Service) ws(ws string) *wsState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == nil {
		s.state = map[string]*wsState{}
	}
	st, ok := s.state[ws]
	if !ok {
		if len(s.state) >= maxTrackedEntries {
			s.evictIdleWorkspaceLocked(ws)
		}
		st = &wsState{}
		s.state[ws] = st
	}
	return st
}

func (s *Service) evictIdleWorkspaceLocked(keep string) {
	var oldestKey string
	var oldestTime time.Time
	for k, st := range s.state {
		if k == keep {
			continue
		}
		st.mu.Lock()
		busy := st.inflight
		t := st.attemptAt
		st.mu.Unlock()
		if busy {
			continue
		}
		if oldestKey == "" || t.Before(oldestTime) {
			oldestKey = k
			oldestTime = t
		}
	}
	if oldestKey != "" {
		delete(s.state, oldestKey)
	}
}

func (s *Service) device(key string, now time.Time) *deviceGuard {
	if key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.devices == nil {
		s.devices = map[string]*deviceGuard{}
	}
	dev, ok := s.devices[key]
	if !ok {
		if len(s.devices) >= maxTrackedEntries {
			s.evictIdleDeviceLocked(now)
		}
		dev = &deviceGuard{}
		s.devices[key] = dev
	}
	return dev
}

func (s *Service) evictIdleDeviceLocked(now time.Time) {
	minInt := s.minInterval()
	var oldestKey string
	var oldestTime time.Time
	for k, g := range s.devices {
		g.mu.Lock()
		busy := g.inFlight
		last := g.lastAttempt
		g.mu.Unlock()
		if busy {
			continue
		}
		if last.IsZero() || now.Sub(last) >= minInt {
			delete(s.devices, k)
			return
		}
		if oldestKey == "" || last.Before(oldestTime) {
			oldestKey = k
			oldestTime = last
		}
	}
	if oldestKey != "" {
		delete(s.devices, oldestKey)
	}
}

func ceilRetrySeconds(rem time.Duration) int {
	if rem <= 0 {
		return 0
	}
	sec := int((rem + time.Second - 1) / time.Second)
	if sec < 1 {
		sec = 1
	}
	return sec
}

func rateLimitError(sec int) error {
	if sec < 1 {
		sec = 1
	}
	return &Error{
		Code:              ErrRateLimited,
		Detail:            "device session rate limit active",
		RetryAfterSeconds: sec,
		Params:            map[string]any{"retry_after_seconds": sec},
	}
}

func (s *Service) tryAcquireDevice(dev *deviceGuard, now time.Time) (busy bool, retryAfter int, ok bool) {
	if dev == nil {
		return false, 0, true
	}
	dev.mu.Lock()
	defer dev.mu.Unlock()
	if dev.inFlight {
		return true, 0, false
	}
	if !dev.lastAttempt.IsZero() {
		elapsed := now.Sub(dev.lastAttempt)
		minInt := s.minInterval()
		if elapsed < minInt {
			return false, ceilRetrySeconds(minInt - elapsed), false
		}
	}
	dev.inFlight = true
	return false, 0, true
}

func (s *Service) releaseDevice(dev *deviceGuard, end time.Time) {
	if dev == nil {
		return
	}
	dev.mu.Lock()
	dev.inFlight = false
	dev.lastAttempt = end
	dev.mu.Unlock()
}

func (s *Service) abortDevice(dev *deviceGuard) {
	if dev == nil {
		return
	}
	dev.mu.Lock()
	dev.inFlight = false
	dev.mu.Unlock()
}

// Invalidate drops all cached DHCP views and advances the Workspace epoch so
// any in-flight device session finishes fenced and cannot commit stale data.
func (s *Service) Invalidate(ws string) {
	st := s.ws(ws)
	st.mu.Lock()
	resetWSStateLocked(st, "")
	st.mu.Unlock()
}

func resetWSStateLocked(st *wsState, fp string) {
	st.epoch++
	st.fingerprint = fp
	st.last = nil
	st.lastAt = time.Time{}
	st.lastDur = 0
	st.lastErr = ""
	st.lastErrAt = time.Time{}
	st.attemptAt = time.Time{}
	st.lastLeases = nil
	st.lastLeasesAt = time.Time{}
}

// View is the published dashboard of one read with its freshness and host key status.
type View struct {
	Configured            bool       `json:"configured"`
	Kind                  string     `json:"kind,omitempty"`
	State                 string     `json:"state"` // valid, stale, error, unknown, unconfigured
	Dashboard             *Dashboard `json:"dashboard"`
	CapturedAt            string     `json:"captured_at,omitempty"`
	ValidUntil            string     `json:"valid_until,omitempty"`
	CacheAgeSeconds       float64    `json:"cache_age_seconds"`
	CollectionMs          int64      `json:"collection_ms"`
	Cached                bool       `json:"cached"`
	Refreshing            bool       `json:"refreshing"`
	RateLimited           bool       `json:"rate_limited,omitempty"`
	RetryAfterSeconds     int        `json:"retry_after_seconds,omitempty"`
	RefreshSeconds        int        `json:"refresh_seconds"`
	SSHHostKeyStatus      string     `json:"ssh_host_key_status,omitempty"`
	SSHHostKeyFingerprint string     `json:"ssh_host_key_fingerprint,omitempty"`
	Error                 string     `json:"error,omitempty"`
	ErrorAt               string     `json:"error_at,omitempty"`
}

func refreshOf(cfg Config) int {
	if cfg.RefreshSeconds >= MinIntervalSeconds {
		return cfg.RefreshSeconds
	}
	return DefaultRefreshSeconds
}

func populateSSHHostKeyView(v *View, cfg Config, lastErr string) {
	if cfg.Kind != KindCiscoSSH {
		return
	}
	if !ValidateSSHHostKey(cfg.SSHHostKey) {
		v.SSHHostKeyStatus = "untrusted"
		return
	}
	v.SSHHostKeyFingerprint = CanonicalHostKeyFingerprint(cfg.SSHHostKey)
	if lastErr == ErrHostKeyMismatch {
		v.SSHHostKeyStatus = "mismatch"
		return
	}
	v.SSHHostKeyStatus = "trusted"
}

func (s *Service) view(cfg Config, st *wsState, now time.Time, cached, refreshing bool) View {
	refresh := refreshOf(cfg)
	v := View{Configured: true, Kind: cfg.Kind, RefreshSeconds: refresh, Cached: cached, Refreshing: refreshing}
	populateSSHHostKeyView(&v, cfg, st.lastErr)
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

func validatePreDial(cfg Config) error {
	switch cfg.Kind {
	case KindCiscoSSH:
		if strings.TrimSpace(cfg.Credentials.Username) == "" || !ValidCredential(cfg.Credentials.Username) {
			return fail(ErrNoUsername, "")
		}
		if strings.TrimSpace(cfg.SSHHostKey) == "" {
			return fail(ErrHostKeyUntrusted, "")
		}
		if !ValidateSSHHostKey(cfg.SSHHostKey) {
			return fail(ErrHostKeyUntrusted, "invalid host key")
		}
		if cfg.Credentials.Password == "" {
			return fail(ErrNoPassword, "")
		}
		if !ValidCredential(cfg.Credentials.Password) || !ValidCredential(cfg.Credentials.EnablePassword) {
			return fail(ErrLoginRejected, "invalid credentials")
		}
	case KindCiscoTelnet:
		if cfg.Credentials.Password == "" {
			return fail(ErrNoPassword, "")
		}
		if !ValidCredential(cfg.Credentials.Username) || !ValidCredential(cfg.Credentials.Password) || !ValidCredential(cfg.Credentials.EnablePassword) {
			return fail(ErrLoginRejected, "invalid credentials")
		}
	}
	return nil
}

func (s *Service) verifyScopeAfterDevice(ctx context.Context, ws string, st *wsState, startEpoch uint64, fp, devKey string) error {
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	curCfg, curFP, perr := s.Provider(checkCtx, ws)
	if perr != nil {
		return perr
	}
	curKey, _ := DeviceKey(curCfg)
	st.mu.Lock()
	changed := st.epoch != startEpoch || st.fingerprint != curFP || curFP != fp || curKey != devKey
	st.mu.Unlock()
	if changed {
		return fail(ErrScopeChanged, "configuration or scope changed during read")
	}
	return nil
}

// Dashboard returns the pool view of ws, reading the device when the cache
// is older than the refresh budget (force: older than the 30 s device floor).
func (s *Service) Dashboard(ctx context.Context, ws string, force bool) (View, error) {
	cfg, fp, err := s.Provider(ctx, ws)
	if err != nil {
		return View{}, err
	}
	st := s.ws(ws)
	if cfg.Kind == "" {
		st.mu.Lock()
		if st.fingerprint != "" || st.last != nil || st.lastLeases != nil || st.lastErr != "" {
			resetWSStateLocked(st, "")
		}
		st.mu.Unlock()
		return View{Configured: false, State: "unconfigured"}, nil
	}

	now := s.now()
	minInt := s.minInterval()
	refresh := refreshOf(cfg)
	cacheFor := time.Duration(refresh-cacheMarginSeconds) * time.Second
	if cacheFor < minimumCacheSeconds*time.Second {
		cacheFor = minimumCacheSeconds * time.Second
	}

	preErr := validatePreDial(cfg)

	st.mu.Lock()
	if st.fingerprint != fp {
		resetWSStateLocked(st, fp)
	}
	if preErr != nil {
		st.last = nil
		st.lastErr = CodeOf(preErr)
		st.lastErrAt = now
		v := s.view(cfg, st, now, false, false)
		st.mu.Unlock()
		return v, nil
	}
	if !st.attemptAt.IsZero() {
		age := now.Sub(st.attemptAt)
		if !force && st.lastErr == "" && st.last != nil && age < cacheFor {
			v := s.view(cfg, st, now, true, st.inflight)
			st.mu.Unlock()
			return v, nil
		}
		if age < minInt {
			v := s.view(cfg, st, now, true, st.inflight)
			if !st.inflight && (force || st.lastErr != "") {
				v.RateLimited = true
				v.RetryAfterSeconds = ceilRetrySeconds(minInt - age)
			}
			st.mu.Unlock()
			return v, nil
		}
	}
	st.mu.Unlock()

	devKey, _ := DeviceKey(cfg)
	dev := s.device(devKey, now)
	busy, retryAfter, acquired := s.tryAcquireDevice(dev, now)
	if !acquired {
		st.mu.Lock()
		defer st.mu.Unlock()
		if busy {
			if st.fingerprint == fp && st.last != nil {
				return s.view(cfg, st, now, true, st.inflight), nil
			}
			return View{}, fail(ErrBusy, "")
		}
		if st.fingerprint == fp && (st.last != nil || st.lastErr != "") {
			v := s.view(cfg, st, now, true, st.inflight)
			v.RateLimited = true
			v.RetryAfterSeconds = retryAfter
			return v, nil
		}
		return View{}, rateLimitError(retryAfter)
	}

	st.mu.Lock()
	if st.fingerprint != fp {
		st.mu.Unlock()
		s.abortDevice(dev)
		// Recompute cleanly if fingerprint changed between initial check and acquire.
		return View{}, fail(ErrScopeChanged, "configuration changed before read")
	}
	startEpoch := st.epoch
	st.attemptAt = now
	st.inflight = true
	st.mu.Unlock()

	d, dur, rerr := s.read(ctx, cfg, func(r Reader, c context.Context) (any, error) { return r.Dashboard(c) })
	end := s.now()
	s.releaseDevice(dev, end)

	st.mu.Lock()
	st.inflight = false
	st.mu.Unlock()

	if scopeErr := s.verifyScopeAfterDevice(ctx, ws, st, startEpoch, fp, devKey); scopeErr != nil {
		return View{}, scopeErr
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.epoch != startEpoch || st.fingerprint != fp {
		return View{}, fail(ErrScopeChanged, "configuration or scope changed during read")
	}
	st.attemptAt = end
	if rerr != nil {
		st.lastErr, st.lastErrAt = CodeOf(rerr), end
		return s.view(cfg, st, end, false, false), nil
	}
	dash := d.(Dashboard)
	st.last, st.lastAt, st.lastDur, st.lastErr = &dash, end, dur, ""
	return s.view(cfg, st, end, false, false), nil
}

func (s *Service) read(ctx context.Context, cfg Config, fn func(Reader, context.Context) (any, error)) (any, time.Duration, error) {
	step, total := s.stepTimeout(), s.totalTimeout()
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

func (s *Service) stepTimeout() time.Duration {
	if s.Step > 0 {
		return s.Step
	}
	return DefaultStepTimeout
}

func (s *Service) totalTimeout() time.Duration {
	if s.Total > 0 {
		return s.Total
	}
	return DefaultTotalTimeout
}

// LeaseView is the lease read of an operator request.
type LeaseView struct {
	Leases
	CapturedAt        string `json:"captured_at"`
	Cached            bool   `json:"cached,omitempty"`
	RateLimited       bool   `json:"rate_limited,omitempty"`
	RetryAfterSeconds int    `json:"retry_after_seconds,omitempty"`
}

// Leases reads the leases and neighbours on an operator request, sharing the
// unified non-blocking 30 s per-device guard and reusing valid Workspace lease
// cache when inside the rate-limit window.
func (s *Service) Leases(ctx context.Context, ws string) (LeaseView, error) {
	cfg, fp, err := s.Provider(ctx, ws)
	if err != nil {
		return LeaseView{}, err
	}
	st := s.ws(ws)
	if cfg.Kind == "" {
		st.mu.Lock()
		if st.fingerprint != "" || st.last != nil || st.lastLeases != nil || st.lastErr != "" {
			resetWSStateLocked(st, "")
		}
		st.mu.Unlock()
		return LeaseView{}, fail(ErrNotConfigured, "")
	}
	if preErr := validatePreDial(cfg); preErr != nil {
		return LeaseView{}, preErr
	}

	now := s.now()
	validity := time.Duration(DefaultValidityFactor*refreshOf(cfg)) * time.Second
	devKey, _ := DeviceKey(cfg)

	st.mu.Lock()
	if st.fingerprint != fp {
		resetWSStateLocked(st, fp)
	}
	var cachedLeases *LeaseView
	if st.lastLeases != nil && now.Sub(st.lastLeasesAt) < validity {
		cp := *st.lastLeases
		cachedLeases = &cp
	}
	st.mu.Unlock()

	dev := s.device(devKey, now)
	busy, retryAfter, acquired := s.tryAcquireDevice(dev, now)
	if !acquired {
		if busy {
			if cachedLeases != nil {
				cachedLeases.Cached = true
				return *cachedLeases, nil
			}
			return LeaseView{}, fail(ErrBusy, "")
		}
		if cachedLeases != nil {
			cachedLeases.Cached = true
			cachedLeases.RateLimited = true
			cachedLeases.RetryAfterSeconds = retryAfter
			return *cachedLeases, nil
		}
		return LeaseView{}, rateLimitError(retryAfter)
	}

	st.mu.Lock()
	if st.fingerprint != fp {
		st.mu.Unlock()
		s.abortDevice(dev)
		return LeaseView{}, fail(ErrScopeChanged, "configuration changed before read")
	}
	startEpoch := st.epoch
	st.mu.Unlock()

	out, _, rerr := s.read(ctx, cfg, func(r Reader, c context.Context) (any, error) {
		l, err := r.Leases(c)
		return LeaseView{Leases: l, CapturedAt: timefmt.Format(s.now())}, err
	})
	end := s.now()
	s.releaseDevice(dev, end)

	if scopeErr := s.verifyScopeAfterDevice(ctx, ws, st, startEpoch, fp, devKey); scopeErr != nil {
		return LeaseView{}, scopeErr
	}
	if rerr != nil {
		return LeaseView{}, rerr
	}
	lv := out.(LeaseView)
	st.mu.Lock()
	if st.epoch != startEpoch || st.fingerprint != fp {
		st.mu.Unlock()
		return LeaseView{}, fail(ErrScopeChanged, "configuration or scope changed during read")
	}
	cp := lv
	st.lastLeases = &cp
	st.lastLeasesAt = end
	st.mu.Unlock()
	return lv, nil
}

// Test checks the configured login without collecting pool/lease data. Test
// always exercises a live connection (never cached) and respects the 30 s
// per-device guard; invalid/missing SSH host keys fail fast without dialing.
func (s *Service) Test(ctx context.Context, ws string) (TestResult, error) {
	cfg, fp, err := s.Provider(ctx, ws)
	if err != nil {
		return TestResult{}, err
	}
	st := s.ws(ws)
	if cfg.Kind == "" {
		st.mu.Lock()
		if st.fingerprint != "" || st.last != nil || st.lastLeases != nil || st.lastErr != "" {
			resetWSStateLocked(st, "")
		}
		st.mu.Unlock()
		return TestResult{}, fail(ErrNotConfigured, "")
	}
	if preErr := validatePreDial(cfg); preErr != nil {
		return TestResult{}, preErr
	}

	now := s.now()
	devKey, _ := DeviceKey(cfg)

	st.mu.Lock()
	if st.fingerprint != fp {
		resetWSStateLocked(st, fp)
	}
	st.mu.Unlock()

	dev := s.device(devKey, now)
	busy, retryAfter, acquired := s.tryAcquireDevice(dev, now)
	if !acquired {
		if busy {
			return TestResult{}, fail(ErrBusy, "")
		}
		return TestResult{}, rateLimitError(retryAfter)
	}

	st.mu.Lock()
	if st.fingerprint != fp {
		st.mu.Unlock()
		s.abortDevice(dev)
		return TestResult{}, fail(ErrScopeChanged, "configuration changed before test")
	}
	startEpoch := st.epoch
	st.mu.Unlock()

	out, _, rerr := s.read(ctx, cfg, func(r Reader, c context.Context) (any, error) { return r.Test(c) })
	end := s.now()
	s.releaseDevice(dev, end)

	if scopeErr := s.verifyScopeAfterDevice(ctx, ws, st, startEpoch, fp, devKey); scopeErr != nil {
		return TestResult{}, scopeErr
	}
	if rerr != nil {
		return TestResult{}, rerr
	}
	return out.(TestResult), nil
}

// ProbeHostKey performs a KEX-only SSH host-key probe (no credentials or CLI
// commands sent) guarded by the unified per-device single-flight and 30 s
// cooldown budget.
func (s *Service) ProbeHostKey(ctx context.Context, ws string, req *HostKeyProbeRequest) (HostKeyProbeResult, error) {
	savedCfg, fp, err := s.Provider(ctx, ws)
	if err != nil {
		return HostKeyProbeResult{}, err
	}
	st := s.ws(ws)

	probeCfg := Config{Kind: KindCiscoSSH}
	usingSaved := false
	if req != nil && strings.TrimSpace(req.Address) != "" {
		probeCfg.Address = strings.TrimSpace(req.Address)
		probeCfg.Port = req.Port
		probeCfg.SSHLegacyAlgorithms = req.SSHLegacyAlgorithms
		if !isValidCiscoHost(probeCfg.Address) {
			return HostKeyProbeResult{}, fail("dhcp_address_invalid", "")
		}
		if probeCfg.Port != 0 && (probeCfg.Port < 1 || probeCfg.Port > 65535) {
			return HostKeyProbeResult{}, fail("dhcp_port_invalid", "")
		}
		if savedCfg.Kind == KindCiscoSSH {
			kSaved, _ := DeviceKey(savedCfg)
			kProbe, _ := DeviceKey(probeCfg)
			if kSaved == kProbe {
				probeCfg.SSHHostKey = savedCfg.SSHHostKey
			}
		}
	} else {
		if savedCfg.Kind != KindCiscoSSH {
			return HostKeyProbeResult{}, fail(ErrNotConfigured, "")
		}
		if !isValidCiscoHost(savedCfg.Address) {
			return HostKeyProbeResult{}, fail("dhcp_address_invalid", "")
		}
		if savedCfg.Port != 0 && (savedCfg.Port < 1 || savedCfg.Port > 65535) {
			return HostKeyProbeResult{}, fail("dhcp_port_invalid", "")
		}
		probeCfg = savedCfg
		usingSaved = true
	}

	now := s.now()
	devKey, _ := DeviceKey(probeCfg)
	dev := s.device(devKey, now)
	busy, retryAfter, acquired := s.tryAcquireDevice(dev, now)
	if !acquired {
		if busy {
			return HostKeyProbeResult{}, fail(ErrBusy, "")
		}
		return HostKeyProbeResult{}, rateLimitError(retryAfter)
	}

	st.mu.Lock()
	startEpoch := st.epoch
	st.mu.Unlock()

	cctx, cancel := context.WithTimeout(ctx, s.totalTimeout())
	res, perr := ProbeHostKey(cctx, s.Dial, probeCfg, s.stepTimeout())
	cancel()
	end := s.now()
	s.releaseDevice(dev, end)

	checkCtx, checkCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	curCfg, curFP, serr := s.Provider(checkCtx, ws)
	checkCancel()
	if serr != nil {
		return HostKeyProbeResult{}, serr
	}
	if usingSaved {
		curKey, _ := DeviceKey(curCfg)
		st.mu.Lock()
		changed := st.epoch != startEpoch || curFP != fp || curKey != devKey
		st.mu.Unlock()
		if changed {
			return HostKeyProbeResult{}, fail(ErrScopeChanged, "configuration or scope changed during probe")
		}
	}
	if perr != nil {
		return HostKeyProbeResult{}, perr
	}
	return res, nil
}
