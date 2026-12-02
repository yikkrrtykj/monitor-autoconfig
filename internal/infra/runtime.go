package infra

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
)

// WANReport is the WAN evidence of one B1 collector run (wan capability).
// Complete is true only when IF-MIB and every WAN table were fully read.
// DeviceID / Ports come from a confirmed B1 attribution; empty otherwise.
type WANReport struct {
	Target     string
	At         time.Time
	Complete   bool
	Error      string
	Interfaces []snmp.IfRow
	Evidence   snmp.WANEvidence
	DeviceID   string
	Ports      map[int]string
}

// Manual returns the V1 ISP_NAMES / ISP_IPS metadata of the configuration.
func (c ISPConfig) Manual() ManualMetadata {
	var m ManualMetadata
	for _, l := range c.Lines {
		m.Names = append(m.Names, l.Name)
		if l.WANIP != "" {
			m.IPs = append(m.IPs, [2]string{l.Name, l.WANIP})
		}
	}
	return m
}

// Options configures the runtime.
type Options struct {
	Reader Reader
	Store  InventoryPersistence
	// Interval between refreshes of one Workspace (default 30 s).
	Interval time.Duration
	// RequestTimeout bounds one Prometheus request (default 5 s);
	// RefreshTimeout one whole refresh (default 20 s).
	RequestTimeout time.Duration
	RefreshTimeout time.Duration
	// MaxConcurrent bounds parallel requests of one refresh (default 4).
	MaxConcurrent int
	// StaleAfter: a published snapshot older than this is served as
	// stale (default 3 x Interval).
	StaleAfter time.Duration
	Now        func() time.Time
	Logger     *slog.Logger
}

// InventoryPersistence is the persistence the runtime needs
// (InventoryStore in production, a fake in tests).
type InventoryPersistence interface {
	Load(ctx context.Context, ws string) (Inventory, error)
	Save(ctx context.Context, ws string, inv Inventory, now time.Time) (int64, bool, error)
}

// maxPendingReports bounds queued discovery reports per Workspace (the
// newest per target is kept).
const maxPendingReports = 64

// Runtime refreshes and publishes the infra snapshot of every configured
// Workspace. Get never performs I/O.
type Runtime struct {
	o Options

	mu  sync.Mutex
	ws  map[string]*wsState
	seq atomic.Int64

	refreshes, failures atomic.Int64
	redactKey           []byte
}

type wsState struct {
	gen     sync.Mutex // serialises refreshes of one Workspace
	mu      sync.Mutex // guards cfg, pending
	cfg     Config
	pending map[string]WANReport

	// owned by the refresh (under gen)
	inv         Inventory
	loaded      bool
	aps         APTargetSet
	prevActive  string
	lastSuccess map[string]string

	current atomic.Pointer[published]
	lastErr atomic.Pointer[string]
}

// published is one immutable snapshot with its two serialised bodies,
// produced once at publish time.
type published struct {
	snap     *Snapshot
	full     json.RawMessage
	redacted json.RawMessage
}

// NewRuntime returns a runtime.
func NewRuntime(o Options) *Runtime {
	if o.Interval <= 0 {
		o.Interval = 30 * time.Second
	}
	if o.RequestTimeout <= 0 {
		o.RequestTimeout = 5 * time.Second
	}
	if o.RefreshTimeout <= 0 {
		o.RefreshTimeout = 20 * time.Second
	}
	if o.MaxConcurrent <= 0 {
		o.MaxConcurrent = 4
	}
	if o.StaleAfter <= 0 {
		o.StaleAfter = 3 * o.Interval
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(err)
	}
	return &Runtime{o: o, ws: map[string]*wsState{}, redactKey: key}
}

// Apply installs a validated plan: new Workspaces start empty, removed
// ones stop being served (their published snapshot is dropped).
func (r *Runtime) Apply(p Plan) {
	r.mu.Lock()
	defer r.mu.Unlock()
	keep := map[string]bool{}
	for _, c := range p.Workspaces {
		keep[c.WorkspaceID] = true
		st := r.ws[c.WorkspaceID]
		if st == nil {
			st = &wsState{pending: map[string]WANReport{}, lastSuccess: map[string]string{}}
			r.ws[c.WorkspaceID] = st
		}
		st.mu.Lock()
		st.cfg = c
		st.mu.Unlock()
	}
	for ws := range r.ws {
		if !keep[ws] {
			delete(r.ws, ws)
		}
	}
}

func (r *Runtime) state(ws string) *wsState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ws[ws]
}

// Workspaces returns the configured Workspaces.
func (r *Runtime) Workspaces() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.ws))
	for ws := range r.ws {
		out = append(out, ws)
	}
	sort.Strings(out)
	return out
}

// WantsWAN reports whether ws auto-discovers WAN lines on target.
func (r *Runtime) WantsWAN(ws, target string) bool {
	st := r.state(ws)
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.cfg.ISP.AutoDiscovery && inStrings(st.cfg.ISP.DiscoveryTargets, target)
}

// SubmitWAN queues one discovery report; it is folded in by the next
// refresh. Reports for unconfigured targets are ignored.
func (r *Runtime) SubmitWAN(ws string, rep WANReport) bool {
	if !r.WantsWAN(ws, rep.Target) {
		return false
	}
	st := r.state(ws)
	st.mu.Lock()
	defer st.mu.Unlock()
	if old, ok := st.pending[rep.Target]; ok && old.At.After(rep.At) {
		return false
	}
	if _, ok := st.pending[rep.Target]; !ok && len(st.pending) >= maxPendingReports {
		return false
	}
	st.pending[rep.Target] = rep
	return true
}

// View is what a read returns: the published snapshot and its age at the
// read, computed without I/O.
type View struct {
	// Snapshot is the published value (in-process use); Body is what is
	// served: the full or the address-redacted serialisation.
	Snapshot          *Snapshot       `json:"-"`
	Body              json.RawMessage `json:"snapshot"`
	AddressesRedacted bool            `json:"addresses_redacted"`
	AgeSeconds        float64         `json:"age_seconds"`
	// Freshness: fresh, or stale when the snapshot is older than
	// StaleAfter (the summary is then reported stale, its last known
	// state kept in LastKnownState).
	Freshness      string `json:"freshness"`
	State          string `json:"state"`
	LastKnownState string `json:"last_known_state,omitempty"`
	LastError      string `json:"last_refresh_error,omitempty"`
}

// Get returns the published view of ws; ok is false when ws is not
// configured or nothing was published yet. identityValues selects the
// body with management and MAC addresses.
func (r *Runtime) Get(ws string, identityValues bool) (View, bool) {
	st := r.state(ws)
	if st == nil {
		return View{}, false
	}
	p := st.current.Load()
	if p == nil {
		return View{}, false
	}
	s := p.snap
	age := r.o.Now().Sub(parseStamp(s.BuiltAt))
	v := View{Snapshot: s, Body: p.full, AgeSeconds: age.Seconds(), Freshness: "fresh", State: s.Summary.State}
	if !identityValues {
		v.Body, v.AddressesRedacted = p.redacted, true
	}
	if e := st.lastErr.Load(); e != nil {
		v.LastError = *e
	}
	if age > r.o.StaleAfter || age < -time.Minute {
		v.Freshness, v.State, v.LastKnownState = "stale", Stale, s.Summary.State
	}
	return v, true
}

// Counters returns refresh counts.
func (r *Runtime) Counters() (refreshes, failures int64) {
	return r.refreshes.Load(), r.failures.Load()
}

// Refresh runs one refresh of ws and publishes the result.
func (r *Runtime) Refresh(ctx context.Context, ws string) error {
	st := r.state(ws)
	if st == nil {
		return nil
	}
	st.gen.Lock()
	defer st.gen.Unlock()
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, r.o.RefreshTimeout)
	defer cancel()
	st.mu.Lock()
	cfg := st.cfg
	pending := st.pending
	st.pending = map[string]WANReport{}
	st.mu.Unlock()
	now := r.o.Now()
	if !st.loaded && r.o.Store != nil {
		inv, err := r.o.Store.Load(ctx, ws)
		if err != nil {
			msg := "inventory_load_failed"
			st.lastErr.Store(&msg)
			r.failures.Add(1)
			// Requeue: nothing is lost, nothing is published from an
			// empty inventory that is not the stored one.
			st.mu.Lock()
			for k, v := range pending {
				if _, ok := st.pending[k]; !ok {
					st.pending[k] = v
				}
			}
			st.mu.Unlock()
			return err
		}
		st.inv, st.loaded = inv, true
	}
	inv := st.inv
	targets := make([]string, 0, len(pending))
	for t := range pending {
		targets = append(targets, t)
	}
	sort.Strings(targets)
	for _, t := range targets {
		rep := pending[t]
		d := Discovery{Target: rep.Target, At: rep.At, Complete: rep.Complete, Error: rep.Error, DeviceID: rep.DeviceID, Ports: rep.Ports}
		if rep.Complete {
			d.Lines = DiscoverWAN(rep.Interfaces, rep.Evidence, cfg.ISP.WANKeywords, cfg.ISP.Manual(), rep.Target)
		}
		inv = ApplyDiscovery(inv, d)
	}
	inv = Reconcile(cfg, inv, now)
	if r.o.Store != nil {
		gen, _, err := r.o.Store.Save(ctx, ws, inv, now)
		if err != nil {
			// The stored inventory stays authoritative: keep computing
			// from the previous one, reload next time.
			msg := "inventory_save_failed"
			st.lastErr.Store(&msg)
			st.loaded = false
			inv = st.inv
		} else {
			inv.Generation = gen
			st.inv = inv
		}
	} else {
		st.inv = inv
	}
	qs := Queries(cfg, inv, st.aps)
	fetchStart := time.Now()
	f := r.fetch(ctx, qs, now)
	fetchDur := time.Since(fetchStart)
	if cfg.Wireless.Enabled {
		next := BuildAPTargets(st.aps, f.Series["wireless"], f.Errors["wireless"], now)
		if cfg.Wireless.APTargetFile != "" && next.Generation != st.aps.Generation {
			if err := PublishAPTargets(cfg.Wireless.APTargetFile, next); err != nil {
				next = st.aps // not published: keep the published set
				next.SourceError = "publish_failed"
			} else {
				next.PublishedAt = stamp(now)
			}
		}
		st.aps = next
	}
	for d, e := range f.Errors {
		if e == "" {
			st.lastSuccess[d] = stamp(f.At)
		}
	}
	for d := range f.Series {
		if f.Errors[d] == "" {
			st.lastSuccess[d] = stamp(f.At)
		}
	}
	snap := Build(BuildInput{Config: cfg, Inventory: inv, Fetched: f, APTargets: st.aps, PreviousActive: st.prevActive,
		LastSuccess: copyMap(st.lastSuccess), Sequence: r.seq.Add(1)}, r.o.Now())
	snap.FetchMillis = float64(fetchDur.Microseconds()) / 1000
	if snap.HA.Active != "" {
		st.prevActive = snap.HA.Active
	}
	if r.state(ws) != st {
		return nil // removed while refreshing: never publish
	}
	snap.BuildMillis = float64(time.Since(start).Microseconds()) / 1000
	snap.ComputeMillis = snap.BuildMillis - snap.FetchMillis
	full, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	red, err := Redact(full, r.redactKey)
	if err != nil {
		return err
	}
	st.current.Store(&published{snap: snap, full: full, redacted: red})
	if st.loaded {
		st.lastErr.Store(nil)
	}
	r.refreshes.Add(1)
	return nil
}

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// fetch runs the queries with bounded concurrency; every query has its
// own timeout and all are evaluated at the same instant.
func (r *Runtime) fetch(ctx context.Context, qs []Query, at time.Time) Fetched {
	f := Fetched{At: at, Series: map[string][]Series{}, Errors: map[string]string{}, ByJob: map[string]string{}, Requests: len(qs)}
	type result struct {
		q      Query
		series []Series
		err    string
	}
	results := make([]result, len(qs))
	sem := make(chan struct{}, r.o.MaxConcurrent)
	var wg sync.WaitGroup
	for i, q := range qs {
		wg.Add(1)
		go func(i int, q Query) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[i] = result{q: q, err: "timeout"}
				return
			}
			defer func() { <-sem }()
			c, cancel := context.WithTimeout(ctx, r.o.RequestTimeout)
			defer cancel()
			s, e := Fetch(c, r.o.Reader, q, at)
			results[i] = result{q: q, series: s, err: e}
		}(i, q)
	}
	wg.Wait()
	for _, res := range results {
		d := res.q.Domain
		if _, ok := f.Series[d]; !ok {
			f.Series[d] = nil
		}
		if res.err != "" {
			f.Errors[d] = res.err
			if job := jobOf(res.q.PromQL); job != "" {
				f.ByJob[job] = res.err
			}
			continue
		}
		f.Series[d] = append(f.Series[d], res.series...)
	}
	// gateway and resource keep the jobs whose requests worked (ByJob);
	// their domain error marks the source partial.
	return f
}

// jobOf extracts the job matcher of a selector built by selector().
func jobOf(promql string) string {
	const k = `job="`
	for i := 0; i+len(k) < len(promql); i++ {
		if promql[i:i+len(k)] == k {
			rest := promql[i+len(k):]
			for j := 0; j < len(rest); j++ {
				if rest[j] == '"' {
					return rest[:j]
				}
			}
		}
	}
	return ""
}

// Run refreshes every Workspace each Interval until ctx ends.
func (r *Runtime) Run(ctx context.Context) {
	tick := time.NewTicker(r.o.Interval)
	defer tick.Stop()
	for {
		for _, ws := range r.Workspaces() {
			if err := r.Refresh(ctx, ws); err != nil {
				r.o.Logger.Warn("infra refresh failed", "workspace", ws, "error", "refresh_failed")
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
