package infra

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
)

// WANReport is the WAN evidence of one B1 collector run (wan capability).
// Complete is true only when IF-MIB and every WAN table were fully read.
// Confirmed is true only when this run's identity was accepted by the
// identity intake (created, attached, refreshed, or a low-write refresh
// applied); DeviceID / Ports are then the accepted device and its stable
// ports in the current boot epoch. An isolated, late or failed identity
// is reported unconfirmed with Reason (B2-R03).
type WANReport struct {
	Target     string
	At         time.Time
	Complete   bool
	Error      string
	Interfaces []snmp.IfRow
	Evidence   snmp.WANEvidence
	DeviceID   string
	Ports      map[int]string
	Confirmed  bool
	Reason     string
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
	// History is the range access of WAN history reads (nil disables
	// them; V2.0-D F01).
	History RangeReader
	Store   InventoryPersistence
	// Attributor resolves the B0 bindings of device metrics; nil binds
	// nothing (no device metric is attributed).
	Attributor Attributor
	// TargetDir is the controlled AP target directory; nil: AP targets
	// are computed but never written.
	TargetDir *TargetDir
	// Interval is the scheduler tick (default 5 s); every domain is
	// refreshed at its own cadence (Cadence), never faster than a tick.
	Interval time.Duration
	// RequestTimeout bounds one Prometheus request (default 5 s);
	// RefreshTimeout one whole refresh (default 20 s).
	RequestTimeout time.Duration
	RefreshTimeout time.Duration
	// MaxConcurrent bounds parallel requests of one Workspace's refresh
	// (default 4); MaxGlobalConcurrent of every Workspace together
	// (default 8): the infra client's total use is bounded whatever the
	// number of Workspaces.
	MaxConcurrent       int
	MaxGlobalConcurrent int
	// MaxRetainedSamples bounds the raw samples one Workspace keeps
	// between refreshes (default 1,000,000); MaxGlobalRetainedSamples
	// bounds total retained samples across the process (default 2,000,000).
	// Beyond either limit the due domains become a budget_exceeded source
	// error and their cache is dropped.
	MaxRetainedSamples       int
	MaxGlobalRetainedSamples int
	// FullRefetch: a long-window domain is re-read in full at least this
	// often (default 5 m); in between only the samples since the last
	// read (plus an overlap) are requested.
	FullRefetch time.Duration
	Now         func() time.Time
	Logger      *slog.Logger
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
//
// Lock order (never invert):
//
//	st.run OR r.applyMu -> st.commit -> r.mu -> st.mu -> r.budgetMu
type Runtime struct {
	o Options

	applyMu sync.Mutex // serialises Apply calls across config generations

	mu  sync.Mutex
	ws  map[string]*wsState
	seq atomic.Int64
	// claims maps a target key (job|address) to the Workspaces that
	// request it (configured and inventory targets): a key claimed by two
	// Workspaces is outside both scopes.
	claims map[string]map[string]bool
	// addrClaims maps a bare target address across all jobs to the
	// Workspaces claiming it (used to reject AP candidates colliding with
	// another Workspace's gateway or ICMP target).
	addrClaims map[string]map[string]bool
	// wirelessClaims maps controller|site to its Workspaces.
	wirelessClaims map[string]map[string]bool

	budgetMu       sync.Mutex // leaf lock: acquires no other locks
	wsRetained     map[*wsState]int
	globalRetained int

	sem chan struct{} // global request slots

	refreshes, failures, skipped atomic.Int64
	redactKey                    []byte
	// histSem bounds concurrent WAN history reads process wide.
	histSem chan struct{}

	commitHook func(stage string) // optional test hook around commit boundaries
}

type wsState struct {
	run sync.Mutex // serialises refreshes of one Workspace
	mu  sync.Mutex // guards cfg, cfgGen, cfgDigest, wirelessConflicted, removed, pending, dropped
	cfg Config
	// cfgGen increases on every configuration change of the Workspace;
	// nothing computed for an older generation is saved or published.
	cfgGen             int64
	cfgDigest          string
	wirelessConflicted bool
	removed            bool
	removedFlag        atomic.Bool
	pending            map[string]WANReport
	dropped            map[string]int64

	running atomic.Bool

	// owned by the refresh (under run)
	inv          Inventory
	loaded       bool
	aps          APTargetSet
	apsLoaded    bool
	apCandidates []string
	prevActive   string
	lastGen      int64
	lastSuccess  map[string]string
	cache        map[string]*domainData
	bindChanges  atomic.Int64

	commit  sync.Mutex // linearises Store.Save, TargetDir.Publish/retire, and current.Store with Apply
	current atomic.Pointer[published]
	lastErr atomic.Pointer[string]
}

// domainData is the cached raw data of one domain.
type domainData struct {
	at      time.Time
	fullAt  time.Time
	key     string // digest of the domain's queries
	series  map[string]*Series
	err     string
	byJob   map[string]string
	samples int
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
		o.Interval = 5 * time.Second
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
	if o.MaxGlobalConcurrent <= 0 {
		o.MaxGlobalConcurrent = 8
	}
	switch {
	case o.MaxRetainedSamples <= 0 && o.MaxGlobalRetainedSamples <= 0:
		o.MaxRetainedSamples = 1_000_000
		o.MaxGlobalRetainedSamples = 2_000_000
	case o.MaxRetainedSamples <= 0:
		o.MaxRetainedSamples = o.MaxGlobalRetainedSamples
	case o.MaxGlobalRetainedSamples <= 0:
		o.MaxGlobalRetainedSamples = 2_000_000
		if o.MaxRetainedSamples > o.MaxGlobalRetainedSamples {
			o.MaxGlobalRetainedSamples = o.MaxRetainedSamples
		}
	}
	if o.FullRefetch <= 0 {
		o.FullRefetch = 5 * time.Minute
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
	return &Runtime{
		o:              o,
		ws:             map[string]*wsState{},
		redactKey:      key,
		histSem:        make(chan struct{}, WANHistoryMaxInFlight),
		claims:         map[string]map[string]bool{},
		addrClaims:     map[string]map[string]bool{},
		wirelessClaims: map[string]map[string]bool{},
		wsRetained:     map[*wsState]int{},
		sem:            make(chan struct{}, o.MaxGlobalConcurrent),
	}
}

func configDigest(c Config) string {
	b, _ := json.Marshal(c)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// RetainedSamples returns the total raw samples currently retained across all Workspaces.
func (r *Runtime) RetainedSamples() int {
	r.budgetMu.Lock()
	defer r.budgetMu.Unlock()
	return r.globalRetained
}

func (r *Runtime) setBudget(st *wsState, n int) {
	r.budgetMu.Lock()
	defer r.budgetMu.Unlock()
	prev := r.wsRetained[st]
	r.globalRetained += n - prev
	if n == 0 {
		delete(r.wsRetained, st)
	} else {
		r.wsRetained[st] = n
	}
}

func (r *Runtime) dropBudget(st *wsState) {
	r.setBudget(st, 0)
}

func (r *Runtime) commitBudget(st *wsState, nextTotal int) bool {
	if nextTotal > r.o.MaxRetainedSamples {
		return false
	}
	r.budgetMu.Lock()
	defer r.budgetMu.Unlock()
	if st.removedFlag.Load() {
		if prev, ok := r.wsRetained[st]; ok {
			r.globalRetained -= prev
			delete(r.wsRetained, st)
		}
		return false
	}
	prev := r.wsRetained[st]
	nextGlobal := r.globalRetained - prev + nextTotal
	if nextGlobal > r.o.MaxGlobalRetainedSamples {
		return false
	}
	r.globalRetained = nextGlobal
	if nextTotal == 0 {
		delete(r.wsRetained, st)
	} else {
		r.wsRetained[st] = nextTotal
	}
	return true
}

// Apply installs a validated plan: new Workspaces start empty, a changed
// configuration starts a new generation (a refresh of the old one
// commits nothing), removed ones stop being served immediately (their
// published snapshot is cleared and their AP target file emptied).
func (r *Runtime) Apply(p Plan) {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	r.mu.Lock()
	existingNames := make([]string, 0, len(r.ws))
	for ws := range r.ws {
		existingNames = append(existingNames, ws)
	}
	sort.Strings(existingNames)
	locked := make(map[string]*wsState, len(existingNames))
	for _, ws := range existingNames {
		locked[ws] = r.ws[ws]
	}
	r.mu.Unlock()

	for _, ws := range existingNames {
		st := locked[ws]
		st.commit.Lock()
		defer st.commit.Unlock()
	}

	newWireless := map[string]map[string]bool{}
	for _, c := range p.Workspaces {
		if c.Wireless.Enabled {
			for _, site := range c.Wireless.Sites {
				k := c.Wireless.Controller + "|" + site
				if newWireless[k] == nil {
					newWireless[k] = map[string]bool{}
				}
				newWireless[k][c.WorkspaceID] = true
			}
		}
	}
	hasWirelessConflict := func(c Config) bool {
		if !c.Wireless.Enabled {
			return false
		}
		for _, site := range c.Wireless.Sites {
			if len(newWireless[c.Wireless.Controller+"|"+site]) > 1 {
				return true
			}
		}
		return false
	}

	r.mu.Lock()
	keep := map[string]bool{}
	type retired struct {
		ws     string
		st     *wsState
		state  string
		locked bool
	}
	var retire []retired
	r.wirelessClaims = newWireless
	for _, c := range p.Workspaces {
		keep[c.WorkspaceID] = true
		st := r.ws[c.WorkspaceID]
		if st == nil {
			st = &wsState{pending: map[string]WANReport{}, lastSuccess: map[string]string{}, dropped: map[string]int64{}, cache: map[string]*domainData{}}
			r.ws[c.WorkspaceID] = st
		}
		d := configDigest(c)
		wlConflict := hasWirelessConflict(c)
		st.mu.Lock()
		wasPublishing := st.cfg.Wireless.CanPublish()
		configChanged := st.cfgDigest == "" || d != st.cfgDigest || wlConflict != st.wirelessConflicted
		if configChanged {
			st.cfg, st.cfgDigest, st.wirelessConflicted = c, d, wlConflict
			st.cfgGen++
			st.current.Store(nil)
		}
		st.mu.Unlock()
		if configChanged {
			keepKeys := map[string]bool{}
			for _, g := range c.Gateways {
				k := g.Job + "|" + g.Address
				keepKeys[k] = true
				r.claimLocked(c.WorkspaceID, k)
			}
			r.unclaimLocked(c.WorkspaceID, keepKeys)
		} else {
			for _, g := range c.Gateways {
				r.claimLocked(c.WorkspaceID, g.Job+"|"+g.Address)
			}
		}
		if (!c.Wireless.CanPublish() || wlConflict) && (wasPublishing || wlConflict || (r.o.TargetDir != nil && r.o.TargetDir.Exists(c.WorkspaceID))) {
			state := "retired"
			if wlConflict {
				state = "scope_conflict"
			}
			retire = append(retire, retired{ws: c.WorkspaceID, st: st, state: state, locked: locked[c.WorkspaceID] != nil})
		}
	}
	for ws, st := range r.ws {
		if !keep[ws] {
			st.mu.Lock()
			wasPublishing := st.cfg.Wireless.CanPublish()
			st.removed = true
			st.removedFlag.Store(true)
			st.cfgGen++
			st.current.Store(nil)
			st.mu.Unlock()
			delete(r.ws, ws)
			r.unclaimLocked(ws, nil)
			r.dropBudget(st)
			if wasPublishing || (r.o.TargetDir != nil && r.o.TargetDir.Exists(ws)) {
				retire = append(retire, retired{ws: ws, st: st, state: "retired", locked: true})
			}
		}
	}
	r.mu.Unlock()

	for _, x := range retire {
		if !x.locked {
			x.st.commit.Lock()
		}
		r.retireTargetsLocked(x.ws, x.state)
		if !x.locked {
			x.st.commit.Unlock()
		}
	}
}

// retireTargetsLocked empties the AP target file of a Workspace that was
// removed, deactivated, conflicted, or whose wireless publication is disabled.
// Caller must hold st.commit.
func (r *Runtime) retireTargetsLocked(ws, state string) {
	if r.o.TargetDir == nil {
		return
	}
	if state == "" {
		state = "retired"
	}
	empty := APTargetSet{State: state, Targets: []APTarget{}, Excluded: map[string]int{}}
	if _, err := r.o.TargetDir.Publish(ws, empty); err != nil {
		r.o.Logger.Warn("infra AP target retirement failed", "workspace", ws, "error", "publish_failed")
	}
}

func (r *Runtime) claimLocked(ws, key string) {
	if r.claims[key] == nil {
		r.claims[key] = map[string]bool{}
	}
	r.claims[key][ws] = true
	_, addr := splitKey(key)
	if addr != "" {
		if r.addrClaims[addr] == nil {
			r.addrClaims[addr] = map[string]bool{}
		}
		r.addrClaims[addr][ws] = true
	}
}

// unclaimLocked removes ws's claims except keep.
func (r *Runtime) unclaimLocked(ws string, keep map[string]bool) {
	for k, set := range r.claims {
		if set[ws] && !keep[k] {
			delete(set, ws)
			if len(set) == 0 {
				delete(r.claims, k)
			}
		}
	}
	keepAddrs := map[string]bool{}
	for k := range keep {
		if r.claims[k][ws] {
			if _, addr := splitKey(k); addr != "" {
				keepAddrs[addr] = true
			}
		}
	}
	for addr, set := range r.addrClaims {
		if set[ws] && !keepAddrs[addr] {
			delete(set, ws)
			if len(set) == 0 {
				delete(r.addrClaims, addr)
			}
		}
	}
}

func (r *Runtime) otherWorkspaceClaimsAddrLocked(ws, addr string) bool {
	for w := range r.addrClaims[addr] {
		if w != ws {
			return true
		}
	}
	return false
}

func (r *Runtime) otherWorkspaceClaimsAddr(ws, addr string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.otherWorkspaceClaimsAddrLocked(ws, addr)
}

func (r *Runtime) anyTargetClaimedByOther(ws string, targets []APTarget) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range targets {
		if r.otherWorkspaceClaimsAddrLocked(ws, t.IP) {
			return true
		}
	}
	return false
}

// TargetAddrClaims returns a snapshot copy of bare target address claims per
// address (address -> set of claiming Workspaces).
func (r *Runtime) TargetAddrClaims() map[string]map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]map[string]bool, len(r.addrClaims))
	for addr, set := range r.addrClaims {
		cp := make(map[string]bool, len(set))
		for w := range set {
			cp[w] = true
		}
		out[addr] = cp
	}
	return out
}

// scopes records ws's current target keys and returns the scope verdict
// of each: workspace_inactive when inactive in B0, target_scope_conflict when
// another Workspace claims the same job and address (or AP target address),
// holder_unverified when HOLDERS was not queried for the address, and
// held_by_other_workspace when a device of another Workspace holds the address.
func (r *Runtime) scopes(ws string, keys []string, b Bindings) map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !b.Active {
		r.unclaimLocked(ws, nil)
		out := make(map[string]string, len(keys))
		for _, k := range keys {
			out[k] = "workspace_inactive"
		}
		return out
	}
	keep := map[string]bool{}
	for _, k := range keys {
		keep[k] = true
		r.claimLocked(ws, k)
	}
	r.unclaimLocked(ws, keep)
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		job, addr := splitKey(k)
		v := "ok"
		if len(r.claims[k]) > 1 {
			v = "target_scope_conflict"
		} else if job == APPingJob && r.otherWorkspaceClaimsAddrLocked(ws, addr) {
			v = "target_scope_conflict"
		}
		holders, queried := b.HoldersOf(addr)
		if !queried {
			if v == "ok" {
				v = "holder_unverified"
			}
		} else {
			for _, w := range holders {
				if w != ws {
					v = "held_by_other_workspace"
					break
				}
			}
		}
		out[k] = v
	}
	return out
}

func splitKey(k string) (string, string) {
	for i := 0; i < len(k); i++ {
		if k[i] == '|' {
			return k[:i], k[i+1:]
		}
	}
	return k, ""
}

func (r *Runtime) wirelessConflict(w Wireless) bool {
	if !w.Enabled {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, site := range w.Sites {
		if len(r.wirelessClaims[w.Controller+"|"+site]) > 1 {
			return true
		}
	}
	return false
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

func wantsWAN(cfg Config, target string) bool {
	return cfg.ISP.AutoDiscovery && inStrings(cfg.ISP.DiscoveryTargets, target)
}

// WantsWAN reports whether ws auto-discovers WAN lines on target.
func (r *Runtime) WantsWAN(ws, target string) bool {
	st := r.state(ws)
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return !st.removed && wantsWAN(st.cfg, target)
}

// SubmitWAN queues one discovery report; the next refresh folds it in
// after checking it again against the configuration of that moment. A
// report not queued is counted by reason (View.Status.DroppedReports).
// The Workspace state is resolved once, so a concurrent Apply can never
// leave a nil state between the check and the queueing.
func (r *Runtime) SubmitWAN(ws string, rep WANReport) bool {
	st := r.state(ws)
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	switch old, ok := st.pending[rep.Target]; {
	case st.removed || !wantsWAN(st.cfg, rep.Target):
		st.dropped["not_wanted"]++
		return false
	case ok && !rep.At.After(old.At):
		st.dropped["older_than_pending"]++
		return false
	case !ok && len(st.pending) >= maxPendingReports:
		st.dropped["queue_full"]++
		return false
	}
	st.pending[rep.Target] = rep
	return true
}

// View is what a read returns: the published snapshot and the verdict at
// the read, computed without I/O from the domains' validity.
type View struct {
	// Snapshot is the published value (in-process use); Body is what is
	// served: the full or the address-redacted serialisation.
	Snapshot          *Snapshot       `json:"-"`
	Body              json.RawMessage `json:"snapshot"`
	AddressesRedacted bool            `json:"addresses_redacted"`
	AgeSeconds        float64         `json:"age_seconds"`
	// Freshness: fresh, or stale when any key domain's verdict expired.
	Freshness string `json:"freshness"`
	// State / AllGood / Confidence are the read-time verdict (the body
	// carries per-domain verdicts and their validity only, so the two
	// never contradict). LastKnownState is the verdict when the snapshot
	// was built, set when it differs.
	State          string   `json:"state"`
	AllGood        bool     `json:"all_good"`
	Confidence     string   `json:"monitoring_confidence"`
	ExpiredDomains []string `json:"expired_domains"`
	LastKnownState string   `json:"last_known_state,omitempty"`
	LastError      string   `json:"last_refresh_error,omitempty"`
	Status         Status   `json:"runtime"`
}

// Status are the runtime facts of one Workspace.
type Status struct {
	ConfigGeneration int64            `json:"config_generation"`
	DroppedReports   map[string]int64 `json:"dropped_reports"`
	BindingChanges   int64            `json:"binding_changes"`
}

// Get returns the published view of ws; ok is false when ws is not
// configured, was replaced/removed, or nothing was published for the current
// configuration generation yet. identityValues selects full vs redacted body.
// Get never performs I/O and never acquires refresh or commit locks.
func (r *Runtime) Get(ws string, identityValues bool) (View, bool) {
	full, red, ok := r.GetPair(ws)
	if !ok {
		return View{}, false
	}
	if identityValues {
		return full, true
	}
	return red, true
}

// GetPair atomically returns the full and redacted published views of ws from
// a single published snapshot under st.mu without double-reading or I/O.
func (r *Runtime) GetPair(ws string) (full View, redacted View, ok bool) {
	st := r.state(ws)
	if st == nil {
		return View{}, View{}, false
	}
	st.mu.Lock()
	removed := st.removed
	gen := st.cfgGen
	p := st.current.Load()
	dropped := map[string]int64{}
	for k, n := range st.dropped {
		dropped[k] = n
	}
	st.mu.Unlock()
	if removed || p == nil || p.snap.ConfigGeneration != gen {
		return View{}, View{}, false
	}
	s := p.snap
	now := r.o.Now()
	base := View{Snapshot: s, Body: p.full, AgeSeconds: now.Sub(parseStamp(s.BuiltAt)).Seconds(), Freshness: "fresh"}
	if e := st.lastErr.Load(); e != nil {
		base.LastError = *e
	}
	verdict := Evaluate(s.Summary.Domains, now)
	base.State, base.AllGood, base.Confidence, base.ExpiredDomains = verdict.State, verdict.AllGood, verdict.Confidence, verdict.Expired
	if len(verdict.Expired) > 0 {
		base.Freshness = "stale"
	}
	if verdict.State != s.Summary.State {
		base.LastKnownState = s.Summary.State
	}
	base.Status = Status{ConfigGeneration: gen, DroppedReports: dropped, BindingChanges: st.bindChanges.Load()}
	red := base
	red.Body, red.AddressesRedacted = p.redacted, true
	return base, red, true
}

// Counters returns refresh counts.
func (r *Runtime) Counters() (refreshes, failures int64) {
	return r.refreshes.Load(), r.failures.Load()
}

func (r *Runtime) fail(st *wsState, msg string) {
	st.lastErr.Store(&msg)
	r.failures.Add(1)
}

func (r *Runtime) callHook(stage string) {
	if r.commitHook != nil {
		r.commitHook(stage)
	}
}

// currentGen reports whether generation gen of a configured Workspace is
// still the current one.
func (st *wsState) currentGen(gen int64) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return !st.removed && st.cfgGen == gen
}

func (st *wsState) isRemoved() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.removed
}

func (st *wsState) drop(reason string) {
	st.mu.Lock()
	st.dropped[reason]++
	st.mu.Unlock()
}

// Refresh runs one refresh of ws and publishes the result. The domains
// that are due (cadence elapsed, or request set changed) are requested;
// the others keep their cached data and verdict validity. Nothing
// computed for a configuration generation replaced meanwhile is saved,
// written or published.
func (r *Runtime) Refresh(ctx context.Context, ws string) error {
	st := r.state(ws)
	if st == nil {
		return nil
	}
	st.run.Lock()
	defer st.run.Unlock()
	return r.refresh(ctx, ws, st)
}

func (r *Runtime) refresh(ctx context.Context, ws string, st *wsState) error {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, r.o.RefreshTimeout)
	defer cancel()
	st.mu.Lock()
	cfg, gen := st.cfg, st.cfgGen
	removed := st.removed
	pending := st.pending
	st.pending = map[string]WANReport{}
	st.mu.Unlock()
	if removed {
		r.dropBudget(st)
		return nil
	}
	if st.lastGen != 0 && st.lastGen != gen {
		st.prevActive = ""
		st.apCandidates = nil
		st.aps.PublishedAt = ""
		delete(st.cache, "wireless")
		if !cfg.Wireless.Enabled {
			st.aps = APTargetSet{}
		}
	}
	st.lastGen = gen
	requeue := func() {
		st.mu.Lock()
		if !st.removed {
			for k, v := range pending {
				if old, ok := st.pending[k]; !ok || v.At.After(old.At) {
					st.pending[k] = v
				}
			}
		}
		st.mu.Unlock()
	}
	now := r.o.Now()
	if !st.loaded && r.o.Store != nil {
		inv, err := r.o.Store.Load(ctx, ws)
		if err != nil {
			r.fail(st, "inventory_load_failed")
			requeue()
			return err
		}
		st.inv, st.loaded = inv, true
	}
	if !st.apsLoaded {
		st.apsLoaded = true
		if r.o.TargetDir != nil {
			wlConf := cfg.Wireless.Enabled && r.wirelessConflict(cfg.Wireless)
			if cfg.Wireless.CanPublish() && !wlConf {
				if set, ok := r.o.TargetDir.Recover(ws, now); ok {
					if set.State == "expired" && len(set.Targets) > 0 {
						set.Targets = []APTarget{}
						set.Generation++
						st.commit.Lock()
						if st.currentGen(gen) && r.state(ws) == st {
							r.retireTargetsLocked(ws, "expired")
						}
						st.commit.Unlock()
					}
					st.aps = set
				}
			} else if r.o.TargetDir.Exists(ws) {
				state := "retired"
				if wlConf {
					state = "scope_conflict"
				}
				st.commit.Lock()
				if st.currentGen(gen) && r.state(ws) == st {
					r.retireTargetsLocked(ws, state)
				}
				st.commit.Unlock()
			}
		}
	}
	from := now.Add(-TrendWindow - 2*time.Minute)
	resolveAddrs := func(inv Inventory, addrs []string) (Bindings, error) {
		if r.o.Attributor == nil {
			return Bindings{Active: true, By: map[string]Binding{}}, nil
		}
		return r.o.Attributor.Resolve(ctx, ws, Subjects(cfg, inv), addrs, from, now)
	}
	// Inventory: fold reports, bind manual lines, reconcile, save.
	inv := st.inv
	preAddrs := uniqueStrings(append(TargetAddresses(cfg, inv, st.aps), st.apCandidates...))
	pre, err := resolveAddrs(inv, preAddrs)
	if err != nil {
		r.fail(st, "binding_read_failed")
		requeue()
		return err
	}
	targets := make([]string, 0, len(pending))
	for t := range pending {
		targets = append(targets, t)
	}
	sort.Strings(targets)
	for _, t := range targets {
		rep := pending[t]
		if !wantsWAN(cfg, rep.Target) {
			st.drop("not_wanted_at_fold")
			continue
		}
		d := Discovery{Target: rep.Target, At: rep.At, Complete: rep.Complete, Error: rep.Error, DeviceID: rep.DeviceID, Ports: rep.Ports,
			Confirmed: rep.Confirmed && rep.DeviceID != "", Reason: rep.Reason}
		if rep.Complete {
			d.Lines = DiscoverWAN(rep.Interfaces, rep.Evidence, cfg.ISP.WANKeywords, cfg.ISP.Manual(), rep.Target)
		}
		var ok bool
		if inv, ok = ApplyDiscovery(inv, d); !ok {
			st.drop("not_newer_than_last_attempt")
		}
	}
	resolved := map[string]Seg{}
	if pre.Active {
		for _, l := range cfg.ISP.Lines {
			if l.MetricTarget == "" {
				continue
			}
			id := lineID(l.MetricTarget, l.MetricIfIndex)
			if b := pre.Get(id); b.State == BindingBound {
				if seg, ok := b.SegmentAt(now); ok {
					resolved[id] = seg
				}
			}
		}
	}
	inv = ReconcileWith(cfg, inv, resolved, now)
	r.callHook("before_save")
	st.commit.Lock()
	if !st.currentGen(gen) || r.state(ws) != st {
		st.commit.Unlock()
		if st.isRemoved() {
			r.dropBudget(st)
		}
		requeue()
		return nil // replaced while refreshing: nothing is saved
	}
	r.callHook("in_save_commit")
	var saveErr error
	if r.o.Store != nil {
		g, _, err := r.o.Store.Save(ctx, ws, inv, now)
		if err != nil {
			saveErr = err
		} else {
			inv.Generation = g
			st.inv = inv
		}
	} else {
		st.inv = inv
	}
	st.commit.Unlock()
	if saveErr != nil {
		// The stored inventory stays authoritative: keep computing
		// from the previous one, reload and fold the reports again
		// next time.
		r.fail(st, "inventory_save_failed")
		requeue()
		st.loaded = false
		inv = st.inv
	}
	// Bindings of the subjects of this inventory, then target scopes.
	preAddrs = uniqueStrings(append(TargetAddresses(cfg, inv, st.aps), st.apCandidates...))
	if pre, err = resolveAddrs(inv, preAddrs); err != nil {
		r.fail(st, "binding_read_failed")
		return err
	}
	wlConflict := cfg.Wireless.Enabled && r.wirelessConflict(cfg.Wireless)
	buildKeys := func(aps APTargetSet, cands []string, conflict bool) []string {
		var keys []string
		for _, t := range GatewayTargets(cfg.Gateways, inv.Lines) {
			keys = append(keys, t.Job+"|"+t.Address)
		}
		if cfg.Wireless.Enabled && !conflict {
			for _, t := range aps.Targets {
				keys = append(keys, APPingJob+"|"+t.IP)
			}
			for _, ip := range cands {
				keys = append(keys, APPingJob+"|"+ip)
			}
		}
		return keys
	}
	preKeys := buildKeys(st.aps, st.apCandidates, wlConflict)
	preScopes := r.scopes(ws, preKeys, pre)
	queryAPs := st.aps
	if wlConflict {
		queryAPs = APTargetSet{State: "scope_conflict", Targets: []APTarget{}, Excluded: map[string]int{}}
	}
	// Requests of the due domains (no transaction is held meanwhile).
	qs := DomainQueries(cfg, inv, queryAPs, preScopes)
	if wlConflict {
		delete(qs, "wireless")
	}
	fetchStart := time.Now()
	due, requests := r.fetchDue(ctx, st, qs, now)
	fetchDur := time.Since(fetchStart)
	f := r.fetched(st, qs, requests)
	wlConflict = cfg.Wireless.Enabled && r.wirelessConflict(cfg.Wireless)
	if cfg.Wireless.Enabled && !wlConflict {
		if due["wireless"] && f.Errors["wireless"] == "" {
			ups := pick(f.Series["wireless"], map[string]string{"__name__": "up", "job": WirelessJob, "instance": cfg.Wireless.Controller})
			if len(ups) == 1 {
				if u, ok := latest(ups[0].Samples); ok && u.V == 1 && f.at("wireless").Sub(u.At) <= apInfoAge {
					st.apCandidates = CandidateAPAddresses(f.Series["wireless"], cfg.Wireless, f.at("wireless"))
				}
			}
		}
	} else {
		st.apCandidates = nil
	}
	// Re-validate bindings AND target scopes after Prometheus requests:
	// a subject or non-device target whose binding/scope/active-status
	// changed meanwhile is not published as current, and newly seen AP
	// candidates are checked against B0 holders before publication.
	postAddrs := uniqueStrings(append(TargetAddresses(cfg, inv, st.aps), st.apCandidates...))
	post, err := resolveAddrs(inv, postAddrs)
	if err != nil {
		r.fail(st, "binding_read_failed")
		return err
	}
	for k, b := range post.By {
		if old, ok := pre.By[k]; ok && old.Fingerprint != b.Fingerprint {
			b.State = BindingChanged
			post.By[k] = b
			st.bindChanges.Add(1)
		}
	}
	post.Active = post.Active && pre.Active
	postKeys := buildKeys(st.aps, st.apCandidates, wlConflict)
	postScopes := r.scopes(ws, postKeys, post)
	for k, v := range postScopes {
		if old, existed := preScopes[k]; existed && old != "ok" && v == "ok" {
			postScopes[k] = "scope_changed"
		}
	}
	if cfg.Wireless.Enabled {
		r.updateAPs(ws, st, cfg, gen, inv, f, post, postScopes, due["wireless"], wlConflict, now)
	}
	for d, dd := range st.cache {
		if due[d] && dd.err == "" {
			st.lastSuccess[d] = stamp(dd.at)
		}
	}
	snap := Build(BuildInput{Config: cfg, Inventory: inv, Fetched: f, APTargets: st.aps, PreviousActive: st.prevActive,
		LastSuccess: copyMap(st.lastSuccess), Sequence: r.seq.Add(1), Bindings: post, Scopes: postScopes, Generation: gen, WirelessConflict: wlConflict}, r.o.Now())
	snap.FetchMillis = float64(fetchDur.Microseconds()) / 1000
	if snap.HA.Active != "" {
		st.prevActive = snap.HA.Active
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
	r.callHook("before_snapshot_store")
	st.commit.Lock()
	defer st.commit.Unlock()
	if !st.currentGen(gen) || r.state(ws) != st {
		if st.isRemoved() {
			r.dropBudget(st)
		}
		return nil // replaced or removed while refreshing: never publish
	}
	r.callHook("in_snapshot_store")
	st.current.Store(&published{snap: snap, full: full, redacted: red})
	if st.loaded {
		st.lastErr.Store(nil)
	}
	r.refreshes.Add(1)
	return nil
}

// updateAPs derives, validates, and (when configured and contract-verified)
// publishes or revokes the AP targets.
func (r *Runtime) updateAPs(ws string, st *wsState, cfg Config, gen int64, inv Inventory, f Fetched, b Bindings, scopes map[string]string, wirelessDue, wlConflict bool, now time.Time) {
	if wlConflict || !b.Active {
		state := "workspace_inactive"
		if wlConflict {
			state = "scope_conflict"
		}
		needRetire := len(st.aps.Targets) > 0 || (r.o.TargetDir != nil && r.o.TargetDir.Exists(ws))
		next := APTargetSet{
			Generation:  st.aps.Generation,
			Targets:     []APTarget{},
			LastSuccess: st.aps.LastSuccess,
			State:       state,
			Excluded:    map[string]int{},
			SourceError: state,
		}
		if len(st.aps.Targets) > 0 {
			next.Generation = st.aps.Generation + 1
		}
		if needRetire && r.o.TargetDir != nil {
			r.callHook("before_ap_publish")
			st.commit.Lock()
			if !st.currentGen(gen) || r.state(ws) != st {
				st.commit.Unlock()
				return
			}
			r.callHook("in_ap_publish")
			r.retireTargetsLocked(ws, state)
			st.commit.Unlock()
		}
		st.aps = next
		return
	}
	localGateways := map[string]bool{}
	for _, g := range cfg.Gateways {
		if g.Address != "" {
			localGateways[g.Address] = true
		}
	}
	for _, l := range inv.Lines {
		if l.State != LineHistorical && l.Gateway != "" {
			localGateways[l.Gateway] = true
		}
	}
	exclude := func(ip string) string {
		if !b.Active {
			return "workspace_inactive"
		}
		holders, queried := b.HoldersOf(ip)
		if !queried {
			return "holder_unverified"
		}
		for _, w := range holders {
			if w != ws {
				return "held_by_other_workspace"
			}
		}
		v, ok := scopes[APPingJob+"|"+ip]
		if !ok {
			return "scope_unverified"
		}
		if v != "ok" {
			return v
		}
		if r.otherWorkspaceClaimsAddr(ws, ip) {
			return "target_scope_conflict"
		}
		if localGateways[ip] {
			return "is_gateway_target"
		}
		return ""
	}
	var next APTargetSet
	if wirelessDue {
		next = BuildAPTargets(st.aps, f.Series["wireless"], f.Errors["wireless"], cfg.Wireless, exclude, now)
	} else {
		var changed bool
		next, changed = FilterAPTargets(st.aps, cfg.Wireless, exclude)
		if next.Targets == nil {
			next.Targets = []APTarget{}
		}
		if next.Excluded == nil {
			next.Excluded = map[string]int{}
		}
		if next.State == "unverified_candidate" && cfg.Wireless.LabelContractVerified {
			next.State = "current"
			if len(next.Targets) == 0 {
				next.State = "empty"
			}
			if next.SourceError == "label_contract_unverified" {
				next.SourceError = ""
			}
		}
		if last := parseStamp(next.LastSuccess); !last.IsZero() && now.Sub(last) > APTargetMaxStale &&
			(len(next.Targets) > 0 || next.State == "stale" || next.State == "held_mass_drop" || next.State == "current") {
			next.State = "expired"
			if !changed && len(next.Targets) > 0 {
				next.Generation = st.aps.Generation + 1
			}
		}
	}
	if next.State == "expired" && len(next.Targets) > 0 {
		// Expired: the published list is emptied (never current state).
		next.Targets = []APTarget{}
		if next.Generation == st.aps.Generation {
			next.Generation = st.aps.Generation + 1
		}
	}
	if !cfg.Wireless.LabelContractVerified {
		if next.State == "current" {
			next.State = "unverified_candidate"
		}
		if cfg.Wireless.PublishTargets && next.SourceError == "" {
			next.SourceError = "label_contract_unverified"
		}
		next.PublishedAt = ""
		if r.o.TargetDir != nil && r.o.TargetDir.Exists(ws) {
			r.callHook("before_ap_publish")
			st.commit.Lock()
			if !st.currentGen(gen) || r.state(ws) != st {
				st.commit.Unlock()
				return
			}
			r.callHook("in_ap_publish")
			r.retireTargetsLocked(ws, "retired")
			st.commit.Unlock()
		}
		st.aps = next
		return
	}
	if !cfg.Wireless.PublishTargets {
		next.PublishedAt = ""
		if r.o.TargetDir != nil && r.o.TargetDir.Exists(ws) {
			r.callHook("before_ap_publish")
			st.commit.Lock()
			if !st.currentGen(gen) || r.state(ws) != st {
				st.commit.Unlock()
				return
			}
			r.callHook("in_ap_publish")
			r.retireTargetsLocked(ws, "retired")
			st.commit.Unlock()
		}
		st.aps = next
		return
	}
	if r.o.TargetDir != nil && (next.Generation != st.aps.Generation || st.aps.PublishedAt == "" || !r.o.TargetDir.Exists(ws)) {
		r.callHook("before_ap_publish")
		st.commit.Lock()
		if !st.currentGen(gen) || r.state(ws) != st || r.wirelessConflict(cfg.Wireless) || !cfg.Wireless.CanPublish() || r.anyTargetClaimedByOther(ws, next.Targets) {
			st.commit.Unlock()
			return
		}
		r.callHook("in_ap_publish")
		res, _ := r.o.TargetDir.Publish(ws, next)
		st.commit.Unlock()
		switch res {
		case PublishDone:
			next.PublishedAt = stamp(now)
		case PublishUnconfirmed:
			next.PublishedAt = stamp(now)
			next.SourceError = "publish_durability_unconfirmed"
		default:
			prev := st.aps // the previous file is intact: keep its set
			prev.SourceError = "publish_failed"
			st.aps = prev
			return
		}
	}
	st.aps = next
}

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func queriesKey(qs []Query) string {
	h := sha256.New()
	for _, q := range qs {
		h.Write([]byte(q.PromQL + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

var windowSuffix = regexp.MustCompile(`\[([0-9]+)s\]$`)

func queryWindow(q string) time.Duration {
	m := windowSuffix.FindStringSubmatch(q)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return time.Duration(n) * time.Second
}

// incremental domains read their long windows in full only every
// FullRefetch.
var incremental = map[string]bool{"wan": true, DomainRemoteOB: true, DomainBusinessVLAN: true}

// fetchDue requests the domains whose cadence elapsed (or whose request
// set changed) and merges them into the cache. It returns the domains
// requested and the number of requests.
func (r *Runtime) fetchDue(ctx context.Context, st *wsState, qs map[string][]Query, now time.Time) (map[string]bool, int) {
	due := map[string]bool{}
	for d := range st.cache {
		if _, ok := qs[d]; !ok {
			delete(st.cache, d) // no longer configured
		}
	}
	type job struct {
		domain string
		q      Query
	}
	var jobs []job
	for _, d := range Domains {
		list, ok := qs[d]
		if !ok {
			continue
		}
		dd := st.cache[d]
		key := queriesKey(list)
		// A domain is due once its cadence elapsed, less half a refresh
		// tick: tick start times jitter, and a cadence equal to the tick
		// (gateway 5s) must not slip to every other tick, which would let
		// its sample-age validity lapse between refreshes (V2.0-D).
		if dd != nil && dd.key == key && dd.err != "budget_exceeded" && now.Sub(dd.at) < Cadence(d)-r.o.Interval/2 && !dd.at.After(now) {
			continue
		}
		due[d] = true
		full := dd == nil || dd.key != key || dd.err != "" || !incremental[d] || now.Sub(dd.fullAt) >= r.o.FullRefetch || dd.at.After(now)
		var since time.Duration
		if full {
			dd = &domainData{key: key, series: map[string]*Series{}, fullAt: now}
			st.cache[d] = dd
		} else {
			since = now.Sub(dd.at)
		}
		dd.err, dd.byJob = "", map[string]string{}
		for _, q := range list {
			if !full {
				// Only the samples since the last read, with an overlap
				// that covers late-ingested scrapes.
				if inc := since + 2*Cadence(d) + 30*time.Second; inc < queryWindow(q.PromQL) {
					q.PromQL = windowSuffix.ReplaceAllString(q.PromQL, "["+strconv.Itoa(int(inc/time.Second))+"s]")
				}
			}
			jobs = append(jobs, job{domain: d, q: q})
		}
		dd.at = now
	}
	type result struct {
		series []Series
		err    string
	}
	results := make([]result, len(jobs))
	local := make(chan struct{}, r.o.MaxConcurrent)
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func(i int, j job) {
			defer wg.Done()
			select {
			case local <- struct{}{}:
			case <-ctx.Done():
				results[i] = result{err: "timeout"}
				return
			}
			defer func() { <-local }()
			select {
			case r.sem <- struct{}{}:
			case <-ctx.Done():
				results[i] = result{err: "timeout"}
				return
			}
			defer func() { <-r.sem }()
			c, cancel := context.WithTimeout(ctx, r.o.RequestTimeout)
			defer cancel()
			s, e := Fetch(c, r.o.Reader, j.q, now)
			results[i] = result{series: s, err: e}
		}(i, j)
	}
	wg.Wait()
	for i, j := range jobs {
		dd := st.cache[j.domain]
		res := results[i]
		if res.err != "" {
			dd.err = res.err
			if job := jobOf(j.q.PromQL); job != "" {
				dd.byJob[job] = res.err
			}
			continue
		}
		for _, s := range res.series {
			k := seriesKey(s.Labels)
			c := dd.series[k]
			if c == nil {
				c = &Series{Labels: s.Labels}
				dd.series[k] = c
			}
			c.Samples = mergeSamples(c.Samples, s.Samples)
		}
	}
	if st.isRemoved() {
		st.cache = map[string]*domainData{}
		r.dropBudget(st)
		return due, len(jobs)
	}
	// Trim to each domain's window and enforce per-Workspace and process-wide budgets.
	total := 0
	for d, dd := range st.cache {
		var w time.Duration
		for _, q := range qs[d] {
			if x := queryWindow(q.PromQL); x > w {
				w = x
			}
		}
		n := 0
		for k, s := range dd.series {
			i := sort.Search(len(s.Samples), func(i int) bool { return s.Samples[i].At.After(now.Add(-w)) })
			s.Samples = s.Samples[i:]
			if len(s.Samples) == 0 {
				delete(dd.series, k)
				continue
			}
			n += len(s.Samples)
		}
		dd.samples = n
		total += n
	}
	if !r.commitBudget(st, total) {
		rem := 0
		for d, dd := range st.cache {
			if due[d] {
				dd.series, dd.err, dd.samples = map[string]*Series{}, "budget_exceeded", 0
			} else {
				rem += dd.samples
			}
		}
		if !r.commitBudget(st, rem) {
			for _, dd := range st.cache {
				dd.series, dd.err, dd.samples = map[string]*Series{}, "budget_exceeded", 0
			}
			r.setBudget(st, 0)
		}
	}
	return due, len(jobs)
}

// fetched assembles the cached domains into one Fetched.
func (r *Runtime) fetched(st *wsState, qs map[string][]Query, requests int) Fetched {
	f := Fetched{Series: map[string][]Series{}, Errors: map[string]string{}, ByJob: map[string]string{}, Requests: requests, DomainAt: map[string]time.Time{}}
	for d := range qs {
		dd := st.cache[d]
		if dd == nil {
			continue
		}
		f.DomainAt[d] = dd.at
		if dd.at.After(f.At) {
			f.At = dd.at
		}
		keys := make([]string, 0, len(dd.series))
		for k := range dd.series {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		list := make([]Series, 0, len(keys))
		for _, k := range keys {
			s := dd.series[k]
			list = append(list, Series{Labels: s.Labels, Samples: append([]Sample(nil), s.Samples...)})
		}
		f.Series[d] = list
		if dd.err != "" {
			f.Errors[d] = dd.err
		}
		for j, e := range dd.byJob {
			f.ByJob[j] = e
		}
	}
	return f
}

func seriesKey(l map[string]string) string {
	keys := make([]string, 0, len(l))
	for k := range l {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b := make([]byte, 0, 64)
	for _, k := range keys {
		b = append(b, k...)
		b = append(b, 0)
		b = append(b, l[k]...)
		b = append(b, 0)
	}
	return string(b)
}

// mergeSamples merges two time-ordered sample lists of one series; a
// timestamp read twice (the overlap) is one sample, the newer read wins.
func mergeSamples(a, b []Sample) []Sample {
	if len(a) == 0 {
		return append([]Sample(nil), b...)
	}
	out := make([]Sample, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case j >= len(b) || i < len(a) && a[i].At.Before(b[j].At):
			out = append(out, a[i])
			i++
		case i >= len(a) || b[j].At.Before(a[i].At):
			out = append(out, b[j])
			j++
		default:
			out = append(out, b[j])
			i++
			j++
		}
	}
	return out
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

// Run refreshes every Workspace on each tick until ctx ends. Workspaces
// refresh concurrently (their requests share the global bound); a
// Workspace whose previous refresh is still running is skipped for that
// tick, so a slow source delays only its own Workspace.
func (r *Runtime) Run(ctx context.Context) {
	tick := time.NewTicker(r.o.Interval)
	defer tick.Stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		for _, ws := range r.Workspaces() {
			st := r.state(ws)
			if st == nil {
				continue
			}
			if !st.running.CompareAndSwap(false, true) {
				r.skipped.Add(1)
				continue
			}
			wg.Add(1)
			go func(ws string, st *wsState) {
				defer wg.Done()
				defer st.running.Store(false)
				if err := r.Refresh(ctx, ws); err != nil {
					r.o.Logger.Warn("infra refresh failed", "workspace", ws, "error", "refresh_failed")
				}
			}(ws, st)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
