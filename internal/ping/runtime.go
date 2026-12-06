package ping

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"net/netip"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// TargetSource adds targets another domain owns (B3-5 players). It is
// called by the refresh, never by a read.
type TargetSource interface {
	PingTargets(ws string) []Target
}

// Options configures the runtime.
type Options struct {
	Reader infra.Reader
	// Custom stores custom targets; nil disables custom Ping.
	Custom *CustomStore
	// NewResolver builds the resolver of a Workspace's nameservers
	// (default WireResolver).
	NewResolver func([]netip.AddrPort) Resolver
	// TargetDir is the controlled custom target directory; nil never
	// writes (production default: V1 owns custom-ping until cut-over).
	TargetDir *TargetDir
	Players   TargetSource
	// Interval is the refresh tick (default 2 s, the V1 infra interval).
	Interval       time.Duration
	RequestTimeout time.Duration // default 5 s
	// ValidFor is how long a published view is current (default
	// 3 x Interval, at least 10 s); it is fixed at publication and never
	// extended by a read.
	ValidFor time.Duration
	Now      func() time.Time
	Logger   *slog.Logger
}

// CustomView is one custom target with its resolution state.
type CustomView struct {
	CustomTarget
	DNSStatus     string   `json:"dns_status,omitempty"`
	DNSError      string   `json:"dns_error,omitempty"`
	ResolvedIPs   []string `json:"resolved_ips,omitempty"`
	ProbeIP       string   `json:"probe_ip,omitempty"`
	Generation    int64    `json:"generation,omitempty"`
	ActivatedAt   *string  `json:"activated_at,omitempty"`
	ExpiresAt     *string  `json:"expires_at,omitempty"`
	NextRefreshAt *string  `json:"next_refresh_at,omitempty"`
	// Key of the probing target in Targets (empty: not probed now).
	Key string `json:"key,omitempty"`
}

// View is one immutable published Ping state of a Workspace.
type View struct {
	Workspace        string            `json:"workspace_id"`
	Version          int64             `json:"version"`
	ConfigGeneration int64             `json:"config_generation"`
	ComputedAt       string            `json:"computed_at"`
	ValidUntil       string            `json:"valid_until"`
	LossPct          float64           `json:"loss_pct"`
	RTTMs            float64           `json:"rtt_ms"`
	ThresholdSource  string            `json:"threshold_source"`
	Groups           []GroupSummary    `json:"groups"`
	Anomalies        []Anomaly         `json:"anomalies"`
	Targets          []Result          `json:"targets"`
	Custom           []CustomView      `json:"custom"`
	CustomEnabled    bool              `json:"custom_enabled"`
	CustomRevision   int64             `json:"custom_revision"`
	Publication      string            `json:"publication"`
	SourceErrors     map[string]string `json:"source_errors"`
	// ComputeMs is the refresh's wall time (Prometheus, DNS and
	// computation), measured on the monotonic clock.
	ComputeMs float64 `json:"compute_ms"`

	validUntil time.Time
	byKey      map[string]int
	// Serialised once at publication: the full body and the body for
	// readers without identity values (addresses replaced by keyed
	// digests, B2-R06), with the redacted target keys.
	full, redacted json.RawMessage
	redKeys        map[string]int
	redactKey      []byte
}

// Body returns the serialised view.
func (v *View) Body(identityValues bool) json.RawMessage {
	if identityValues {
		return v.full
	}
	return v.redacted
}

// ResolveKey maps a key as the reader sees it (redacted for readers
// without identity values) to the target key.
func (v *View) ResolveKey(key string, identityValues bool) (string, bool) {
	i, ok := v.byKey[key]
	if !identityValues {
		i, ok = v.redKeys[key]
	}
	if !ok {
		return "", false
	}
	return v.Targets[i].Key, true
}

// RedactKey is the redaction key of the view (history bodies of readers
// without identity values use the same tokens as the view).
func (v *View) RedactKey() []byte { return v.redactKey }

// TargetBody returns one target with its trend, serialised for the
// reader (a redacted reader addresses it by its redacted key).
func (v *View) TargetBody(key string, identityValues bool) (json.RawMessage, bool) {
	i, ok := v.byKey[key]
	if !identityValues {
		i, ok = v.redKeys[key]
	}
	if !ok {
		return nil, false
	}
	t := v.Targets[i]
	body, err := json.Marshal(struct {
		Result
		Trend      []Point `json:"trend"`
		ComputedAt string  `json:"computed_at"`
		ValidUntil string  `json:"valid_until"`
	}{t, t.Trend, v.ComputedAt, v.ValidUntil})
	if err != nil {
		return nil, false
	}
	if !identityValues {
		if body, err = infra.Redact(body, v.redactKey); err != nil {
			return nil, false
		}
	}
	return body, true
}

// Expired reports whether the view is past its validity at now.
func (v *View) Expired(now time.Time) bool { return !now.Before(v.validUntil) }

// Target returns one target with its trend.
func (v *View) Target(key string) (Result, bool) {
	i, ok := v.byKey[key]
	if !ok {
		return Result{}, false
	}
	return v.Targets[i], true
}

// Runtime refreshes the Ping view of every configured Workspace. Get
// never performs I/O.
type Runtime struct {
	o Options

	applyMu sync.Mutex
	mu      sync.Mutex
	ws      map[string]*wsPing
	// claims: address -> Workspaces whose configured targets probe it.
	claims map[string]map[string]bool

	dnsSem  chan struct{}
	seq     atomic.Int64
	started time.Time

	redactKey []byte

	refreshes, failures atomic.Int64
	resolutions         atomic.Int64
	staleCommits        atomic.Int64
}

type wsPing struct {
	run     sync.Mutex
	mu      sync.Mutex
	cfg     Config
	gen     int64
	removed bool

	// owned by run
	leases       map[string]int64     // custom id -> generation verified by this process
	endpointSeen map[string]time.Time // custom id|endpoint revision -> first seen
	lastPublish  string

	current atomic.Pointer[View]
}

// NewRuntime returns a runtime.
func NewRuntime(o Options) *Runtime {
	if o.Interval <= 0 {
		o.Interval = 2 * time.Second
	}
	if o.RequestTimeout <= 0 {
		o.RequestTimeout = 5 * time.Second
	}
	if o.ValidFor <= 0 {
		o.ValidFor = max(3*o.Interval, 10*time.Second)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.NewResolver == nil {
		o.NewResolver = func(s []netip.AddrPort) Resolver { return WireResolver{Servers: s} }
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return &Runtime{o: o, ws: map[string]*wsPing{}, claims: map[string]map[string]bool{},
		dnsSem: make(chan struct{}, MaxDNSInFlight), started: o.Now().UTC(), redactKey: key}
}

// Apply installs a new set of Workspace configurations. A Workspace whose
// configuration changed gets a new generation: nothing computed for the
// old one is published afterwards.
func (r *Runtime) Apply(cfgs []Config) {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	keep := map[string]bool{}
	for _, c := range cfgs {
		keep[c.WorkspaceID] = true
		st := r.ws[c.WorkspaceID]
		if st == nil {
			st = &wsPing{leases: map[string]int64{}, endpointSeen: map[string]time.Time{}}
			r.ws[c.WorkspaceID] = st
		}
		st.mu.Lock()
		if !sameConfig(st.cfg, c) || st.gen == 0 {
			st.cfg, st.gen = c, r.seq.Add(1)
		}
		st.mu.Unlock()
	}
	for id, st := range r.ws {
		if !keep[id] {
			st.mu.Lock()
			st.removed = true
			st.mu.Unlock()
			st.current.Store(nil)
			delete(r.ws, id)
		}
	}
	r.claims = map[string]map[string]bool{}
	for _, c := range cfgs {
		for _, t := range c.Targets {
			if r.claims[t.Address] == nil {
				r.claims[t.Address] = map[string]bool{}
			}
			r.claims[t.Address][c.WorkspaceID] = true
		}
	}
}

func sameConfig(a, b Config) bool {
	return configDigest(a) == configDigest(b)
}

func configDigest(c Config) string {
	s := c.WorkspaceID + "|" + strconv.FormatFloat(c.LossPct, 'g', -1, 64) + "|" + strconv.FormatFloat(c.RTTMs, 'g', -1, 64) + "|" + c.ThresholdSource
	for _, t := range c.Targets {
		s += "|t:" + t.ID + "," + t.Job + "," + t.Address + "," + t.Name
	}
	for _, t := range c.StageTerms {
		s += "|s:" + t
	}
	keys := make([]string, 0, len(c.Intervals))
	for k := range c.Intervals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s += "|i:" + k + "=" + c.Intervals[k].String()
	}
	s += "|c:" + strconv.FormatBool(c.Custom.Enabled) + strconv.FormatBool(c.Custom.Publish)
	for _, p := range c.Custom.AllowedCIDRs {
		s += ",a" + p.String()
	}
	for _, p := range c.Custom.ReservedCIDRs {
		s += ",r" + p.String()
	}
	for _, n := range c.Custom.Nameservers {
		s += ",n" + n.String()
	}
	return s
}

// Get returns the published view (no I/O).
func (r *Runtime) Get(ws string) (*View, bool) {
	r.mu.Lock()
	st := r.ws[ws]
	r.mu.Unlock()
	if st == nil {
		return nil, false
	}
	v := st.current.Load()
	return v, v != nil
}

// Config returns the current configuration of a Workspace.
func (r *Runtime) Config(ws string) (Config, bool) {
	r.mu.Lock()
	st := r.ws[ws]
	r.mu.Unlock()
	if st == nil {
		return Config{}, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.cfg, true
}

// RuntimeStats are the runtime counters (System Health).
type RuntimeStats struct {
	Workspaces   int   `json:"workspaces"`
	Refreshes    int64 `json:"refreshes"`
	Failures     int64 `json:"failures"`
	Resolutions  int64 `json:"resolutions"`
	StaleCommits int64 `json:"stale_commits"`
	DNSInFlight  int   `json:"dns_in_flight"`
}

// Stats returns the counters.
func (r *Runtime) Stats() RuntimeStats {
	r.mu.Lock()
	n := len(r.ws)
	r.mu.Unlock()
	return RuntimeStats{Workspaces: n, Refreshes: r.refreshes.Load(), Failures: r.failures.Load(), Resolutions: r.resolutions.Load(),
		StaleCommits: r.staleCommits.Load(), DNSInFlight: len(r.dnsSem)}
}

// Run refreshes every Workspace each interval until ctx ends.
func (r *Runtime) Run(ctx context.Context) {
	t := time.NewTicker(r.o.Interval)
	defer t.Stop()
	for {
		r.RefreshAll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// RefreshAll refreshes every Workspace once (Workspaces in parallel).
func (r *Runtime) RefreshAll(ctx context.Context) {
	r.mu.Lock()
	ids := make([]string, 0, len(r.ws))
	for id := range r.ws {
		ids = append(ids, id)
	}
	r.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Refresh(ctx, id)
		}()
	}
	wg.Wait()
}

// Refresh recomputes one Workspace and publishes the result if its
// configuration generation is still current.
func (r *Runtime) Refresh(ctx context.Context, ws string) {
	r.mu.Lock()
	st := r.ws[ws]
	r.mu.Unlock()
	if st == nil {
		return
	}
	if !st.run.TryLock() {
		return // a refresh is running; never queue behind it
	}
	defer st.run.Unlock()
	began := time.Now()
	st.mu.Lock()
	cfg, gen := st.cfg, st.gen
	st.mu.Unlock()
	r.refreshes.Add(1)
	now := r.o.Now().UTC()

	var customs []CustomTarget
	var states map[string]DNSState
	var customRev int64
	srcErr := map[string]string{}
	if cfg.Custom.Enabled && r.o.Custom != nil {
		var err error
		if customs, states, customRev, err = r.o.Custom.Load(ctx, ws); err != nil {
			srcErr["custom-ping"] = "store_unavailable"
			customs = nil
		}
	}
	targets := r.configured(cfg)
	if r.o.Players != nil {
		targets = append(targets, r.o.Players.PingTargets(ws)...)
	}
	// DNS: resolve due targets (bounded), then reload the states.
	if len(customs) > 0 && r.resolveDue(ctx, st, cfg, targets, customs) {
		if c2, s2, rev2, err := r.o.Custom.Load(ctx, ws); err == nil {
			customs, states, customRev = c2, s2, rev2
		}
	}
	cviews, ctargets, publish := r.customTargets(st, customs, states, now)
	targets = append(targets, ctargets...)
	r.scope(ws, targets)

	series := r.fetch(ctx, targets, srcErr, now)
	results := Compute(Input{Targets: targets, Series: series, FetchErr: srcErr, LossPct: cfg.LossPct, RTTMs: cfg.RTTMs, Intervals: cfg.Intervals}, now)
	groups, anomalies := Summarize(results)
	v := &View{Workspace: ws, ConfigGeneration: gen, ComputedAt: timefmt.Format(now), LossPct: cfg.LossPct, RTTMs: cfg.RTTMs,
		ThresholdSource: cfg.ThresholdSource, Groups: groups, Anomalies: anomalies, Targets: results, Custom: cviews,
		CustomEnabled: cfg.Custom.Enabled && r.o.Custom != nil, CustomRevision: customRev, SourceErrors: srcErr,
		validUntil: now.Add(r.o.ValidFor), byKey: map[string]int{}, ComputeMs: float64(time.Since(began).Microseconds()) / 1000}
	if v.Groups == nil {
		v.Groups = []GroupSummary{}
	}
	if v.Anomalies == nil {
		v.Anomalies = []Anomaly{}
	}
	if v.Custom == nil {
		v.Custom = []CustomView{}
	}
	v.ValidUntil = timefmt.Format(v.validUntil)
	for i, t := range results {
		v.byKey[t.Key] = i
	}
	if len(srcErr) > 0 {
		r.failures.Add(1)
	}
	// Generation fence: a configuration applied meanwhile wins.
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.removed || st.gen != gen {
		return
	}
	v.Publication = r.publish(st, cfg, ws, publish)
	v.Version = r.seq.Add(1)
	if err := r.seal(v); err != nil {
		r.failures.Add(1)
		return
	}
	st.current.Store(v)
}

// seal serialises the view once (full and redacted) before publication.
func (r *Runtime) seal(v *View) error {
	full, err := json.Marshal(v)
	if err != nil {
		return err
	}
	red, err := infra.Redact(full, r.redactKey)
	if err != nil {
		return err
	}
	v.full, v.redacted, v.redactKey = full, red, r.redactKey
	v.redKeys = make(map[string]int, len(v.Targets))
	for i, t := range v.Targets {
		k, err := json.Marshal(t.Key)
		if err != nil {
			return err
		}
		rk, err := infra.Redact(k, r.redactKey)
		if err != nil {
			return err
		}
		var s string
		if json.Unmarshal(rk, &s) == nil {
			v.redKeys[s] = i
		}
	}
	return nil
}

func (r *Runtime) configured(cfg Config) []Target {
	out := make([]Target, 0, len(cfg.Targets))
	for _, t := range cfg.Targets {
		j, _ := JobByName(t.Job)
		name := t.Name
		if name == "" {
			name = t.Address
		}
		group := j.Group
		if j.Group == GroupDistribution && IsStage(name, cfg.StageTerms) {
			group = GroupStage
		}
		out = append(out, Target{Key: t.Job + "|" + t.Address, ID: t.ID, Job: t.Job, Category: j.Category, Group: group, Name: name,
			Address: t.Address, Origin: OriginConfigured, Scope: "ok"})
	}
	return out
}

// scope marks targets whose address another Workspace also probes: the
// shared Prometheus series cannot be attributed to one of them.
func (r *Runtime) scope(ws string, ts []Target) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range ts {
		if ts[i].Origin == OriginCustom {
			continue // custom series carry the custom id
		}
		for other := range r.claims[ts[i].Address] {
			if other != ws {
				ts[i].Scope = "held_by_other_workspace"
			}
		}
	}
}

func (r *Runtime) fetch(ctx context.Context, ts []Target, errs map[string]string, now time.Time) []infra.Series {
	byJob := map[string][]string{}
	for _, t := range ts {
		if t.Scope == "ok" {
			byJob[t.Job] = append(byJob[t.Job], t.Address)
		}
	}
	var out []infra.Series
	jobs := make([]string, 0, len(byJob))
	for j := range byJob {
		jobs = append(jobs, j)
	}
	sort.Strings(jobs)
	for _, job := range jobs {
		j, _ := JobByName(job)
		for _, q := range infra.ICMPQueries("ping", job, j.AddrLabel, byJob[job]) {
			qctx, cancel := context.WithTimeout(ctx, r.o.RequestTimeout)
			s, e := infra.Fetch(qctx, r.o.Reader, q, now)
			cancel()
			if e != "" {
				errs[job] = e
				continue
			}
			out = append(out, s...)
		}
	}
	return out
}

// policy builds the address policy of a Workspace: every probed address
// except the custom target's own is taken.
func policy(cfg Config, targets []Target, customs []CustomTarget, states map[string]DNSState, self string) AddressPolicy {
	p := AddressPolicy{Allowed: cfg.Custom.AllowedCIDRs, Reserved: cfg.Custom.ReservedCIDRs, Taken: map[netip.Addr]string{}}
	for _, t := range targets {
		if a, err := netip.ParseAddr(t.Address); err == nil {
			p.Taken[a] = t.Job
		}
	}
	for _, c := range customs {
		if c.ID == self || !c.Enabled {
			continue
		}
		addr := c.Address
		if c.Kind == KindDNS {
			addr = states[c.ID].IP
		}
		if a, err := netip.ParseAddr(addr); err == nil {
			p.Taken[a] = "custom-ping"
		}
	}
	return p
}

// resolveDue resolves the due DNS targets of one Workspace (at most
// MaxDNSInFlight at once, process wide). It reports whether any commit
// was applied.
func (r *Runtime) resolveDue(ctx context.Context, st *wsPing, cfg Config, targets []Target, customs []CustomTarget) bool {
	ws := cfg.WorkspaceID
	now := r.o.Now().UTC()
	tickets, err := r.o.Custom.Due(ctx, ws, now, MaxDNSInFlight*4)
	if err != nil || len(tickets) == 0 {
		return false
	}
	res := r.o.NewResolver(cfg.Custom.Nameservers)
	type done struct {
		tk  Ticket
		ans Answer
	}
	results := make(chan done, len(tickets))
	var wg sync.WaitGroup
	for _, tk := range tickets {
		select {
		case r.dnsSem <- struct{}{}:
		case <-ctx.Done():
			return false
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-r.dnsSem }()
			results <- done{tk, res.ResolveA(ctx, tk.Address)}
		}()
	}
	wg.Wait()
	close(results)
	applied := false
	for d := range results {
		r.resolutions.Add(1)
		_, states, _, err := r.o.Custom.Load(ctx, ws)
		if err != nil {
			continue
		}
		s, outcome, err := r.o.Custom.Commit(ctx, d.tk, d.ans, policy(cfg, targets, customs, states, d.tk.TargetID))
		if err != nil {
			continue
		}
		if outcome != CommitApplied {
			r.staleCommits.Add(1)
			continue
		}
		applied = true
		if s.IP != "" && s.Generation > 0 {
			st.leases[d.tk.TargetID] = s.Generation
		} else {
			delete(st.leases, d.tk.TargetID)
		}
	}
	return applied
}

func stampPtr(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := timefmt.Format(t)
	return &s
}

// customTargets turns stored custom targets into probe targets. A DNS
// target probes only an address this process verified (lease) and only
// while its answer is valid; after a restart it is DNS_STALE
// (restart_pending) until re-resolved.
func (r *Runtime) customTargets(st *wsPing, customs []CustomTarget, states map[string]DNSState, now time.Time) ([]CustomView, []Target, []PublishTarget) {
	var views []CustomView
	var ts []Target
	var pub []PublishTarget
	live := map[string]bool{}
	for _, c := range customs {
		v := CustomView{CustomTarget: c}
		if !c.Enabled {
			views = append(views, v)
			continue
		}
		ip, gen, notBefore := "", int64(0), time.Time{}
		if c.Kind == KindIPv4 {
			k := c.ID + "|" + strconv.FormatInt(c.EndpointRevision, 10)
			live[k] = true
			if _, ok := st.endpointSeen[k]; !ok {
				st.endpointSeen[k] = now
			}
			ip, notBefore = c.Address, st.endpointSeen[k]
		} else {
			s, ok := states[c.ID]
			switch {
			case !ok || s.Address != c.Address || s.EndpointRevision != c.EndpointRevision:
				v.DNSStatus = DNSPending
			default:
				v.DNSStatus, v.DNSError, v.ResolvedIPs, v.Generation = s.Status, s.Error, s.IPs, s.Generation
				v.ActivatedAt, v.ExpiresAt, v.NextRefreshAt = stampPtr(s.ActivatedAt), stampPtr(s.ExpiresAt), stampPtr(s.NextRefreshAt)
				usable := s.IP != "" && (s.Status == DNSOK || s.Status == DNSStale) && s.ExpiresAt.After(now)
				if usable && st.leases[c.ID] != s.Generation {
					v.DNSStatus, v.DNSError, usable = DNSStale, "restart_pending", false
				} else if s.IP != "" && !s.ExpiresAt.After(now) {
					v.DNSStatus, v.DNSError = DNSStale, DNSErrTTLExpired
				}
				if usable {
					ip, gen, notBefore = s.IP, s.Generation, s.ActivatedAt
				}
			}
		}
		if ip != "" {
			key := "custom:" + c.ID + ":" + strconv.FormatInt(gen, 10)
			if c.Kind == KindIPv4 {
				key = "custom:" + c.ID + ":r" + strconv.FormatInt(c.EndpointRevision, 10)
			}
			v.Key, v.ProbeIP = key, ip
			ts = append(ts, Target{Key: key, ID: c.ID, Job: "custom-ping", Category: CategoryCustom, Group: GroupCustom, Name: c.Name,
				Address: ip, Origin: OriginCustom, CustomID: c.ID, CustomGroup: c.Group, Generation: gen, NotBefore: notBefore, Scope: "ok"})
			pub = append(pub, PublishTarget{ID: c.ID, Name: c.Name, Group: c.Group, IP: ip, Revision: c.EndpointRevision, Generation: gen})
		}
		views = append(views, v)
	}
	for k := range st.endpointSeen {
		if !live[k] {
			delete(st.endpointSeen, k)
		}
	}
	return views, ts, pub
}

// publish writes the custom target file when enabled and changed. Called
// under st.mu after the generation check, so a superseded configuration
// never writes.
func (r *Runtime) publish(st *wsPing, cfg Config, ws string, ts []PublishTarget) string {
	if !cfg.Custom.Publish || r.o.TargetDir == nil {
		return PublishDisabled
	}
	body, err := FileSD(ts)
	if err != nil {
		return PublishNotWritten
	}
	if string(body) == st.lastPublish {
		return PublishDone
	}
	out, err := r.o.TargetDir.Publish(ws, ts)
	if err != nil {
		r.o.Logger.Warn("custom ping targets not published", "workspace", ws, "outcome", out)
	}
	if out == PublishDone {
		st.lastPublish = string(body)
	}
	return out
}

// ValidUntilTime is the fixed validity of the view (derived views, such
// as players, inherit it and never extend it).
func (v *View) ValidUntilTime() time.Time { return v.validUntil }
