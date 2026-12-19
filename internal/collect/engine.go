package collect

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect/sched"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/intake"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
)

// Task classes (fixed, bounded label set).
const (
	ClassInventory = "inventory" // identity, interfaces, LAG, components, neighbours
	ClassFDB       = "fdb"       // forwarding table into the bounded cache
	ClassARP       = "arp"       // IPv4 ARP table into the bounded cache
	ClassSeatFDB   = "seat_fdb"  // seat lane: FDB + seat ports' ifOperStatus (Issue #227)
	ClassSeatARP   = "seat_arp"  // seat lane: ARP while the Workspace has seat ports
)

// Source names.
const SourceSNMP = "snmp"

// CollectorID is the intake collector name of this runtime.
const CollectorID = "v2-snmp"

// WorkspaceChecker reports whether a Workspace may be collected for.
type WorkspaceChecker func(ctx context.Context, ws string) (bool, error)

// Deps are the engine's collaborators.
type Deps struct {
	Scheduler *sched.Scheduler
	Intake    *intake.Service
	Inventory *inventory.Repository
	Active    WorkspaceChecker
	Limits    snmp.Limits
	// MaxFDBRows bounds one forwarding-table read; MaxNeighbors bounds
	// LLDP/CDP rows per run; MaxARPRows bounds one ARP table walk.
	MaxFDBRows   int
	MaxNeighbors int
	MaxARPRows   int
	FDB          *snmp.FDBCache
	ARP          *snmp.ARPCache
	Epochs       *snmp.EpochTracker
	// SubmitTimeout bounds the intake write after the network work.
	SubmitTimeout time.Duration
	// UnchangedRefresh is how long an observation whose content (all but
	// observed_at) and quality are unchanged is recorded through the
	// low-write refresh path instead of a full intake observation (B1-R03).
	// Any change (boot epoch, interfaces, identity, components, quality),
	// any refused refresh and the end of this interval submit the full
	// observation. Default 15m (unchanged from B1).
	UnchangedRefresh time.Duration
	// WAN receives the WAN discovery evidence of targets with the wan
	// capability (B2-1); nil disables it.
	WAN WANSink
}

// WANSink is the infra runtime's discovery intake.
type WANSink interface {
	WantsWAN(ws, target string) bool
	SubmitWAN(ws string, rep infra.WANReport) bool
}

// Engine runs the collection plan.
type Engine struct {
	d Deps

	// credKey keys the credential digest in task versions: a rotated
	// community under the same name changes the version, while the digest
	// (never logged or served) cannot be checked offline without the key,
	// which never leaves the process.
	credKey []byte

	mu           sync.Mutex
	active       map[string]Workspace  // applied Workspaces
	sources      map[netip.Addr]string // planned address -> workspace ("" when ambiguous)
	plan         PlanStatus
	submitted    map[string]obsMemo         // ws|address -> last full observation
	linkMemo     map[string]linkMemo        // ws|device|local port -> last submitted neighbour
	seatPorts    map[string]seatDevicePorts // ws|address -> discovered ifAlias seat ports
	stacks       map[string]StackStatus     // ws|address -> latest StackWise read
	optics       map[string]OpticsStatus    // ws|address -> latest optical power read
	fdbLast      map[string]*fdbPorts       // ws|address -> last forwarding table (MAC flaps)
	fdbStreaks   map[string]*fdbStreak      // ws|address|mac|fdb -> consecutive moves
	ifNames      map[string]map[int]string  // ws|address -> ifIndex -> ifName
	macFlap      MACFlapSink
	counters     map[string]int64 // fixed counter names
	gaps         map[string]int64 // evidence gaps by fixed reason
	verdicts     map[string]int64 // boot epoch verdicts
	qualities    map[string]int64 // intake qualities submitted
	dispositions map[string]int64
	staleReasons map[string]int64 // refused refreshes by fixed reason
}

// obsMemo is the last full observation of a target: its content
// fingerprint, the device and observation row it produced, and when.
// device is empty for an isolated observation (never refreshed: it
// confirms nothing).
type obsMemo struct {
	fingerprint string
	sent        time.Time
	device      string
	seq         int64
	// review and isolation are set for an isolated observation: the
	// suppression holds only while inventory.IsolationState is unchanged.
	review    string
	isolation string
}

// PlanStatus reports the applied collection plan (B1-R04). A rejected or
// failed plan never applies in part: the previous plan stays in force and
// State says so.
type PlanStatus struct {
	Generation  int64  `json:"generation"`
	AppliedAt   string `json:"applied_at,omitempty"`
	State       string `json:"state"` // none, applied, previous_kept
	LastError   string `json:"last_error,omitempty"`
	LastErrorAt string `json:"last_error_at,omitempty"`
}

type linkMemo struct {
	remote string
	sent   time.Time
}

// maxLinkMemo bounds the neighbour memo (per local port).
const maxLinkMemo = 100000

// NewEngine returns an engine.
func NewEngine(d Deps) *Engine {
	if d.SubmitTimeout <= 0 {
		d.SubmitTimeout = 10 * time.Second
	}
	if d.UnchangedRefresh <= 0 {
		d.UnchangedRefresh = 15 * time.Minute
	}
	if d.ARP == nil {
		d.ARP = snmp.NewARPCache(snmp.DefaultARPLimits(), 15*time.Minute)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(err) // crypto/rand failure is unrecoverable
	}
	return &Engine{d: d, credKey: key, active: map[string]Workspace{}, plan: PlanStatus{State: "none"}, submitted: map[string]obsMemo{},
		linkMemo: map[string]linkMemo{}, seatPorts: map[string]seatDevicePorts{}, stacks: map[string]StackStatus{}, optics: map[string]OpticsStatus{},
		fdbLast: map[string]*fdbPorts{}, fdbStreaks: map[string]*fdbStreak{}, ifNames: map[string]map[int]string{}, counters: map[string]int64{}, gaps: map[string]int64{},
		verdicts: map[string]int64{}, qualities: map[string]int64{}, dispositions: map[string]int64{}}
}

func (e *Engine) count(m map[string]int64, k string, n int64) {
	e.mu.Lock()
	m[k] += n
	e.mu.Unlock()
}

// Apply installs a plan atomically (B1-R04). Every Workspace's activity
// is checked and every task list built first; then the scheduler swaps the
// whole plan in one step (ReplaceAll), which returns only after no
// occurrence of a removed or changed task is committing. Only then are the
// removed targets' caches dropped: when Apply returns, nothing of the old
// plan can publish again. Any error keeps the previous plan entirely and
// is reported in Status (no part-old, part-new plan).
func (e *Engine) Apply(ctx context.Context, plan Plan) error {
	if err := plan.Validate(); err != nil {
		return e.planFailed(fmt.Errorf("plan rejected: %w", err))
	}
	want := map[string]Workspace{}
	tasks := map[string][]sched.Task{}
	for _, w := range plan.Workspaces {
		ok, err := e.d.Active(ctx, w.ID)
		if err != nil {
			return e.planFailed(fmt.Errorf("workspace %s: activity check failed", w.ID))
		}
		if ok {
			want[w.ID] = w
			tasks[w.ID] = e.tasks(w)
		}
	}
	if err := e.d.Scheduler.ReplaceAll(tasks); err != nil {
		return e.planFailed(fmt.Errorf("plan rejected by the scheduler: %w", err))
	}
	e.mu.Lock()
	var dropWS []string
	for id, old := range e.active {
		w, ok := want[id]
		if !ok {
			dropWS = append(dropWS, id)
			for _, t := range old.Targets {
				e.forgetTargetLocked(id, t.Address.String())
			}
			continue
		}
		kept := map[netip.Addr]Target{}
		for _, t := range w.Targets {
			kept[t.Address] = t
		}
		for _, t := range old.Targets {
			nt, ok := kept[t.Address]
			if !ok {
				e.forgetTargetLocked(id, t.Address.String())
				continue
			}
			e.forgetLostCapsLocked(id, t, nt)
		}
	}
	e.active = want
	e.sources = sourceIndex(want)
	e.plan.Generation++
	e.plan.AppliedAt, e.plan.State = time.Now().UTC().Format(time.RFC3339Nano), "applied"
	e.plan.LastError, e.plan.LastErrorAt = "", ""
	e.mu.Unlock()
	for _, id := range dropWS {
		e.d.FDB.ForgetWorkspace(id)
		e.d.ARP.ForgetWorkspace(id)
	}
	return nil
}

// sourceIndex maps every planned device address to its workspace. An
// address planned in two workspaces maps to "" so a syslog datagram from it
// is attributed to neither: guessing would raise one site's alert on another.
func sourceIndex(active map[string]Workspace) map[netip.Addr]string {
	out := map[netip.Addr]string{}
	for id, w := range active {
		for _, t := range w.Targets {
			a := t.Address.Unmap()
			if prev, ok := out[a]; ok && prev != id {
				out[a] = ""
				continue
			}
			out[a] = id
		}
	}
	return out
}

// SourceWorkspace reports which active workspace plans the device at addr.
// Only applied plans count, so a device leaves with its workspace.
func (e *Engine) SourceWorkspace(addr netip.Addr) (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ws, ok := e.sources[addr.Unmap()]
	return ws, ok && ws != ""
}

// PlanRejected records a collection file that could not be read or parsed
// (the previous plan stays in force). category is a fixed word.
func (e *Engine) PlanRejected(category string) { _ = e.planFailed(errors.New(category)) }

func (e *Engine) planFailed(err error) error {
	e.mu.Lock()
	if e.plan.Generation > 0 {
		e.plan.State = "previous_kept"
	}
	e.plan.LastError, e.plan.LastErrorAt = err.Error(), time.Now().UTC().Format(time.RFC3339Nano)
	e.mu.Unlock()
	return err
}

func (e *Engine) forgetTargetLocked(ws, address string) {
	key := ws + "|" + address
	delete(e.submitted, key)
	delete(e.seatPorts, key)
	delete(e.stacks, key)
	delete(e.optics, key)
	e.d.Epochs.Forget(key)
	e.d.FDB.Forget(ws, address)
	e.d.ARP.Forget(ws, address)
	e.forgetFDBMovesLocked(key)
}

// forgetLostCapsLocked drops what a kept target cached through a
// capability it no longer has: its seat ports (ifmib), FDB and ARP rows
// would otherwise be served as current data forever.
func (e *Engine) forgetLostCapsLocked(ws string, old, cur Target) {
	lost := func(c string) bool { return old.Capabilities[c] && !cur.Capabilities[c] }
	addr := old.Address.String()
	if lost(snmp.CapIfMIB) {
		delete(e.seatPorts, ws+"|"+addr)
	}
	if lost(snmp.CapStackWise) {
		delete(e.stacks, ws+"|"+addr)
	}
	if lost(snmp.CapOptics) {
		delete(e.optics, ws+"|"+addr)
	}
	if lost(snmp.CapFDB) {
		e.d.FDB.Forget(ws, addr)
		e.forgetFDBMovesLocked(ws + "|" + addr)
	}
	if lost(snmp.CapARP) {
		e.d.ARP.Forget(ws, addr)
	}
}

// version fingerprints the parts of a target that change a task,
// including the credential content (keyed digest, B1-R04): a community
// rotated under the same name replaces the task.
func (e *Engine) version(t Target, class string) string {
	caps := make([]string, 0, len(t.Capabilities))
	for c := range t.Capabilities {
		caps = append(caps, c)
	}
	sort.Strings(caps)
	mac := hmac.New(sha256.New, e.credKey)
	fmt.Fprintf(mac, "%s\x00%s", t.Credential.Version, t.Credential.Community)
	return fmt.Sprintf("%s|%d|%s|%s|%s|%s|%v|%s|%s|%s|%v|%v", class, t.Port, t.Kind, t.Role, t.CredentialName, hex.EncodeToString(mac.Sum(nil)),
		caps, t.InventoryPeriod, t.FDBPeriod, t.ARPPeriod, t.SeatFDB, t.SeatARP)
}

func timeoutFor(period time.Duration) time.Duration { return min(period/2, 2*time.Minute) }

func (e *Engine) tasks(w Workspace) []sched.Task {
	var out []sched.Task
	for _, t := range w.Targets {
		t := t
		inv := map[string]bool{}
		for c := range t.Capabilities {
			if c != snmp.CapFDB && c != snmp.CapARP {
				inv[c] = true
			}
		}
		out = append(out, sched.Task{Key: sched.Key{Workspace: w.ID, Source: SourceSNMP, Target: t.Address.String(), Class: ClassInventory},
			Period: t.InventoryPeriod, Timeout: timeoutFor(t.InventoryPeriod), Version: e.version(t, ClassInventory),
			Run: func(ctx context.Context, info sched.RunInfo) sched.Outcome {
				return e.runInventory(ctx, info, w.ID, t, inv)
			}})
		if t.Capabilities[snmp.CapFDB] {
			out = append(out, sched.Task{Key: sched.Key{Workspace: w.ID, Source: SourceSNMP, Target: t.Address.String(), Class: ClassFDB},
				Period: t.FDBPeriod, Timeout: timeoutFor(t.FDBPeriod), Version: e.version(t, ClassFDB),
				Run: func(ctx context.Context, info sched.RunInfo) sched.Outcome { return e.runFDB(ctx, info, w.ID, t) }})
		}
		if t.Capabilities[snmp.CapARP] {
			arpP := t.ARPPeriod
			if arpP <= 0 {
				arpP = DefaultARPPeriod
			}
			out = append(out, sched.Task{Key: sched.Key{Workspace: w.ID, Source: SourceSNMP, Target: t.Address.String(), Class: ClassARP},
				Period: arpP, Timeout: timeoutFor(arpP), Version: e.version(t, ClassARP),
				Run: func(ctx context.Context, info sched.RunInfo) sched.Outcome { return e.runARP(ctx, info, w.ID, t) }})
		}
		if t.SeatFDB {
			out = append(out, sched.Task{Key: sched.Key{Workspace: w.ID, Source: SourceSNMP, Target: t.Address.String(), Class: ClassSeatFDB},
				Period: SeatFDBPeriod, Timeout: timeoutFor(SeatFDBPeriod), Version: e.version(t, ClassSeatFDB),
				Run: func(ctx context.Context, info sched.RunInfo) sched.Outcome { return e.runSeatFDB(ctx, info, w.ID, t) }})
		}
		if t.SeatARP {
			out = append(out, sched.Task{Key: sched.Key{Workspace: w.ID, Source: SourceSNMP, Target: t.Address.String(), Class: ClassSeatARP},
				Period: SeatARPPeriod, Timeout: timeoutFor(SeatARPPeriod), Version: e.version(t, ClassSeatARP),
				Run: func(ctx context.Context, info sched.RunInfo) sched.Outcome { return e.runSeatARP(ctx, info, w.ID, t) }})
		}
	}
	return out
}

func (e *Engine) session(ctx context.Context, t Target) (*snmp.Session, error) {
	return snmp.Dial(ctx, netip.AddrPortFrom(t.Address, t.Port), t.Credential, e.d.Limits)
}

func outcomeOf(r snmp.Report) sched.Outcome {
	out := sched.Outcome{Requests: r.Usage.Requests, Bytes: r.Usage.BytesReceived}
	for _, s := range r.Sections {
		out.ParseErrors += int64(s.ParseErrors)
	}
	if !r.SystemOK {
		out.Status, out.ErrorCategory = sched.StatusError, r.Error
		if r.Error == snmp.ErrTimeout {
			out.Status = sched.StatusTimeout
		}
		if r.Error == snmp.ErrCanceled {
			out.Status = sched.StatusCanceled
		}
		return out
	}
	// The identity GET alone is not a successful run: when every data
	// section that was asked for failed without a single row, the run
	// failed and must back off and age out like any other failure.
	requested, gotData := 0, false
	for _, s := range r.Sections {
		if s.Status == snmp.SectionNotRequested || s.Status == snmp.SectionUnsupported {
			continue
		}
		requested++
		if s.Usable() || s.Rows > 0 {
			gotData = true
		}
	}
	if requested > 0 && !gotData {
		out.Status = sched.StatusError
		for _, s := range r.Sections {
			if s.Status == snmp.SectionTimeout {
				out.Status = sched.StatusTimeout
			}
			if s.Error != "" {
				out.ErrorCategory = s.Error
			}
		}
		if out.ErrorCategory == "" {
			out.ErrorCategory = "no_section_data"
		}
		return out
	}
	out.DataTime = r.Finished
	switch r.Quality() {
	case intake.QualityComplete:
		out.Status = sched.StatusOK
	default:
		out.Status = sched.StatusPartial
		for _, s := range r.Sections {
			if s.Error != "" {
				out.ErrorCategory = s.Error
			}
		}
		if out.ErrorCategory == "" {
			out.ErrorCategory = "partial"
		}
	}
	return out
}

// commit opens the run's commit window (B1-R04) and returns a bounded
// context for its writes, independent of the run's network deadline. ok
// is false when the run was removed, replaced, shed or the scheduler is
// stopping: the run publishes nothing. hook, when set (tests), runs at the
// control points of a commit.
func (e *Engine) commit(ctx context.Context, info sched.RunInfo) (context.Context, func(), bool) {
	e.hook("before_commit")
	if !info.BeginCommit() {
		e.count(e.counters, "commits_refused", 1)
		return nil, nil, false
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.d.SubmitTimeout)
	e.hook("commit_open")
	return c, func() { cancel(); e.hook("before_end_commit"); info.EndCommit() }, true
}

// testHook is called at commit control points (deterministic concurrency
// tests); nil in production.
var testHook atomic.Pointer[func(point string)]

func (e *Engine) hook(point string) {
	if h := testHook.Load(); h != nil {
		(*h)(point)
	}
}

func (e *Engine) seedEpoch(ctx context.Context, ws, address string) {
	key := ws + "|" + address
	if e.d.Epochs.Known(key) {
		return
	}
	epoch, at, ok, err := e.d.Inventory.LatestEpoch(ctx, ws, snmp.ObservationSource, address)
	if err != nil {
		e.count(e.counters, "epoch_seed_errors", 1)
		return
	}
	if ok {
		e.d.Epochs.Seed(key, snmp.EpochSeed{Epoch: epoch, ObservedAt: at})
	}
}

func (e *Engine) runInventory(ctx context.Context, info sched.RunInfo, ws string, t Target, caps map[string]bool) sched.Outcome {
	s, err := e.session(ctx, t)
	if err != nil {
		return sched.Outcome{Status: sched.StatusError, ErrorCategory: snmp.Category(err)}
	}
	r := snmp.Collector{MaxNeighbors: e.d.MaxNeighbors}.Collect(ctx, s, caps)
	_ = s.Close()
	e.hook("network_done")
	out := outcomeOf(r)
	if !r.SystemOK {
		return out
	}
	sub, end, ok := e.commit(ctx, info)
	if !ok {
		out.Status, out.ErrorCategory = sched.StatusCanceled, "commit_refused"
		return out
	}
	defer end()
	address := t.Address.String()
	e.recordStack(ws, address, r)
	e.rememberIfNames(ws, address, r)
	e.recordOptics(ws, address, r)
	e.seedEpoch(sub, ws, address)
	// B2-R03: the WAN evidence is handed over only after this run's
	// identity intake decided (accepted, isolated, late or failed), so a
	// first discovery is attributed to the identity it just created and a
	// run whose identity was not accepted never becomes trusted WAN
	// evidence.
	wan := func(accepted bool, reason string) { e.publishWAN(sub, ws, address, caps, r, accepted, reason) }
	conv := snmp.Convert(ws, CollectorID, snmp.TargetMeta{Address: address, Kind: t.Kind, Role: t.Role}, r, e.d.Epochs)
	for k, n := range conv.Gaps {
		e.count(e.gaps, k, int64(n))
	}
	e.count(e.verdicts, conv.Verdict, 1)
	key := ws + "|" + address
	fp := contentFingerprint(conv.Envelope)
	now := time.Now()
	e.mu.Lock()
	memo, seen := e.submitted[key]
	refresh := e.d.UnchangedRefresh
	e.mu.Unlock()
	unchanged := seen && fp != "" && memo.fingerprint == fp && now.Sub(memo.sent) < refresh
	switch {
	case unchanged && memo.device != "":
		// B1-R03: same content as the last full observation: the low-write
		// path re-verifies identity, address and base in one transaction
		// and moves only the last-success time.
		e.hook("before_refresh")
		rr, err := e.d.Inventory.RefreshObservation(sub, ws, inventory.RefreshRequest{Source: snmp.ObservationSource, Address: address,
			DeviceID: memo.device, BaseSeq: memo.seq, ContentFingerprint: fp, BootEpoch: conv.Epoch, Quality: conv.Envelope.Quality,
			ObservedAt: conv.Envelope.Observation.ObservedAt})
		if err != nil {
			e.count(e.counters, "refresh_errors", 1)
			out.Status, out.ErrorCategory = sched.StatusError, "intake"
			wan(false, "intake_error")
			return out
		}
		switch rr.Status {
		case inventory.RefreshApplied:
			e.count(e.counters, "observations_refreshed", 1)
			wan(true, "")
			if caps[snmp.CapIfMIB] {
				e.updateSeatPorts(sub, ws, address, r)
			}
			e.submitNeighbors(sub, ws, memo.device, t, r)
			return out
		case inventory.RefreshLate:
			e.count(e.counters, "refresh_late", 1)
			wan(false, "identity_late")
			return out
		}
		e.count(e.refreshStale(), rr.Reason, 1)
		e.mu.Lock()
		delete(e.submitted, key)
		e.mu.Unlock()
	case unchanged:
		// An isolated observation confirms nothing; it is resubmitted
		// (review evidence refreshed) once per refresh interval, and at
		// once when its review, the address holder or a candidate changed
		// (a human decision, a conflict mark, a retirement): one read.
		state, err := e.d.Inventory.IsolationState(sub, ws, memo.review, address)
		if err == nil && state == memo.isolation {
			e.count(e.counters, "intake_unchanged_suppressed", 1)
			wan(false, "identity_isolated")
			return out
		}
		if err != nil {
			e.count(e.counters, "isolation_check_errors", 1)
		} else {
			e.count(e.counters, "isolation_changed", 1)
		}
		e.mu.Lock()
		delete(e.submitted, key)
		e.mu.Unlock()
	}
	e.hook("before_submit")
	res, err := e.d.Intake.Submit(sub, conv.Envelope)
	e.hook("after_submit")
	if err != nil {
		e.count(e.counters, "intake_errors", 1)
		out.Status, out.ErrorCategory = sched.StatusError, "intake"
		wan(false, "intake_error")
		return out
	}
	e.count(e.qualities, conv.Envelope.Quality, 1)
	e.count(e.dispositions, res.Ingest.Disposition, 1)
	device := res.Ingest.Decision.DeviceID
	e.mu.Lock()
	switch res.Ingest.Disposition {
	case inventory.DispositionCreated, inventory.DispositionAttached, inventory.DispositionRefreshed:
		e.submitted[key] = obsMemo{fingerprint: fp, sent: now, device: device, seq: res.Ingest.ObservationSeq}
	case inventory.DispositionIsolated:
		e.submitted[key] = obsMemo{fingerprint: fp, sent: now, review: res.Ingest.ReviewID, isolation: res.Ingest.IsolationState}
	default:
		// Late or duplicate: nothing to build on.
		delete(e.submitted, key)
	}
	e.mu.Unlock()
	switch res.Ingest.Disposition {
	case inventory.DispositionCreated, inventory.DispositionAttached, inventory.DispositionRefreshed:
		wan(device != "", "identity_unresolved")
	case inventory.DispositionIsolated:
		e.clearSeatPorts(ws, address)
		wan(false, "identity_isolated")
	case inventory.DispositionLate:
		wan(false, "identity_late")
	default:
		wan(false, "identity_not_accepted")
	}
	if device == "" || res.Ingest.Disposition == inventory.DispositionLate || res.Ingest.Disposition == inventory.DispositionIsolated {
		// Review, rejected or late: the device's current state is not this
		// observation, so neither are its neighbours.
		e.count(e.gaps, "device_unresolved", 1)
		return out
	}
	if caps[snmp.CapIfMIB] {
		e.updateSeatPorts(sub, ws, address, r)
	}
	e.submitNeighbors(sub, ws, device, t, r)
	return out
}

// refreshStale returns the counter map for refused refreshes (reasons are
// the repository's fixed vocabulary).
func (e *Engine) refreshStale() map[string]int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.staleReasons == nil {
		e.staleReasons = map[string]int64{}
	}
	return e.staleReasons
}

// contentFingerprint identifies an envelope's content without its
// observation time; empty when it cannot be computed (always submit).
func contentFingerprint(env intake.Envelope) string { return intake.ContentFingerprint(env) }

// submitNeighbors hands resolvable LLDP neighbours to the B0 link intake,
// which resolves the remote end by verified chassis evidence only. A
// neighbour is re-submitted when it changes or when half its hold time
// passed (never every poll: link evidence rows are durable).
func (e *Engine) submitNeighbors(ctx context.Context, ws, device string, t Target, r snmp.Report) {
	hold := min(3*t.InventoryPeriod, 24*time.Hour)
	for _, n := range snmp.Neighbors(r) {
		if n.State != snmp.NeighborResolvable {
			e.count(e.gaps, "neighbor_"+n.State, 1)
			continue
		}
		key := ws + "|" + device + "|" + n.LocalPort
		remote := n.RemoteChassisMAC + "|" + n.RemotePort
		e.mu.Lock()
		memo, seen := e.linkMemo[key]
		due := !seen || memo.remote != remote || r.Finished.Sub(memo.sent) >= hold/2
		e.mu.Unlock()
		if !due {
			e.count(e.counters, "links_unchanged", 1)
			continue
		}
		res, err := e.d.Inventory.IngestLink(ctx, ws, inventory.LinkObservation{ObservedAt: r.Finished.UTC(), Source: n.Source,
			LocalDeviceID: device, LocalPort: n.LocalPort, RemoteChassisID: n.RemoteChassisMAC, RemotePort: n.RemotePort, HoldTime: hold,
			RequireActive: true})
		if err != nil {
			e.count(e.counters, "link_errors", 1)
			continue
		}
		switch {
		case res.LinkID != "":
			e.count(e.counters, "links_resolved", 1)
		case res.ReviewID != "":
			e.count(e.counters, "links_review", 1)
		default:
			e.count(e.counters, "links_late", 1)
		}
		if res.LinkID == "" {
			// Review or late: retried on the next poll (reviews are
			// deduplicated by B0), never memoised as submitted.
			continue
		}
		e.mu.Lock()
		if _, exists := e.linkMemo[key]; exists || len(e.linkMemo) < maxLinkMemo {
			e.linkMemo[key] = linkMemo{remote: remote, sent: r.Finished}
		}
		e.mu.Unlock()
	}
}

func (e *Engine) runFDB(ctx context.Context, info sched.RunInfo, ws string, t Target) sched.Outcome {
	s, err := e.session(ctx, t)
	if err != nil {
		return sched.Outcome{Status: sched.StatusError, ErrorCategory: snmp.Category(err)}
	}
	r := snmp.Collector{MaxFDBRows: e.d.MaxFDBRows}.Collect(ctx, s, map[string]bool{snmp.CapSystem: true, snmp.CapFDB: true})
	_ = s.Close()
	e.hook("network_done")
	out := outcomeOf(r)
	if !r.SystemOK {
		return out
	}
	out, _, _ = e.publishFDB(ctx, info, ws, t, r, out)
	return out
}

// publishFDB publishes a read FDB table (runFDB, runSeatFDB). published
// reports that the table was handed to the cache for an active Workspace,
// attr the run's attribution.
func (e *Engine) publishFDB(ctx context.Context, info sched.RunInfo, ws string, t Target, r snmp.Report, out sched.Outcome) (sched.Outcome, snmp.FDBAttribution, bool) {
	sec := r.Sections[snmp.CapFDB]
	if sec.Status == snmp.SectionUnsupported || sec.Status == snmp.SectionNotRequested {
		return out, snmp.FDBAttribution{}, false
	}
	sub, end, ok := e.commit(ctx, info)
	if !ok {
		out.Status, out.ErrorCategory = sched.StatusCanceled, "commit_refused"
		return out, snmp.FDBAttribution{}, false
	}
	defer end()
	e.count(e.gaps, "fdb_status_missing", int64(r.FDBStatusMissing))
	e.count(e.gaps, "fdb_not_learned", int64(r.FDBNotLearned))
	address := t.Address.String()
	attr, err := e.attribute(sub, ws, address, r)
	if err != nil {
		e.count(e.counters, "fdb_attribution_errors", 1)
		out.Status, out.ErrorCategory = sched.StatusError, "attribution"
		return out, snmp.FDBAttribution{}, false
	}
	if !attr.Confirmed {
		e.count(e.gaps, "fdb_unconfirmed_attribution", 1)
	}
	e.hook("before_fdb_publish")
	// The FDB is memory only, so the Workspace's activity cannot be checked
	// in the same transaction as the publish (Inventory and neighbours use
	// RequireActive). Linearisation: a deactivation committed before the
	// check below is never published; one committed after it but before
	// the re-check withdraws what was just published; one committed after
	// the re-check is ordered after this publish, and LookupFDB, which
	// reads the Workspace state in its own transaction, then serves
	// nothing for the Workspace.
	if !e.workspaceActive(sub, ws) {
		e.count(e.counters, "fdb_publish_refused_inactive", 1)
		e.d.FDB.ForgetWorkspace(ws)
		out.Status, out.ErrorCategory = sched.StatusCanceled, "workspace_inactive"
		return out, attr, false
	}
	// Only a fully read table may remove entries; anything less adds, and
	// only within one confirmed device and boot epoch.
	res := e.d.FDB.Update(ws, address, attr, r.Finished, r.FDB, sec.Usable())
	e.hook("after_fdb_publish")
	if !e.workspaceActive(sub, ws) {
		e.count(e.counters, "fdb_publish_withdrawn_inactive", 1)
		e.d.FDB.ForgetWorkspace(ws)
		out.Status, out.ErrorCategory = sched.StatusCanceled, "workspace_inactive"
		return out, attr, false
	}
	// Every accepted read is compared; only a whole table (complete or
	// truly empty) replaces what was seen before.
	if !res.Rejected && !res.Late && (sec.Usable() || len(r.FDB) > 0) {
		period := t.FDBPeriod
		if t.SeatFDB {
			period = SeatFDBPeriod
		}
		e.trackFDBMoves(ws, address, attr, r.Finished, r.FDB, sec.Usable(), period)
	}
	switch {
	case res.Rejected:
		e.count(e.counters, "fdb_devices_rejected", 1)
	case res.Late:
		e.count(e.counters, "fdb_late", 1)
	}
	if res.Truncated {
		e.count(e.gaps, "fdb_truncated", 1)
	}
	return out, attr, !res.Rejected
}

// SetWANSink installs the infra runtime's WAN intake (before Apply).
func (e *Engine) SetWANSink(s WANSink) { e.d.WAN = s }

// publishWAN hands the run's WAN evidence to the infra runtime inside the
// commit window, after the run's identity intake, only for an active
// Workspace. The report is confirmed only when the intake accepted this
// run's identity (accepted) and the database then shows a verified, not
// retired holder continuing this boot (B1-R02); only then does it carry a
// device and ports. Otherwise it is unconfirmed with the reason: its lines
// are kept apart and never counted. A run without complete IF-MIB and WAN
// tables is reported as incomplete: the last complete discovery stays in
// force.
func (e *Engine) publishWAN(ctx context.Context, ws, address string, caps map[string]bool, r snmp.Report, accepted bool, reason string) {
	if e.d.WAN == nil || !caps[snmp.CapWAN] || !e.d.WAN.WantsWAN(ws, address) {
		return
	}
	if !e.workspaceActive(ctx, ws) {
		e.count(e.counters, "wan_refused_inactive", 1)
		return
	}
	rep := infra.WANReport{Target: address, At: r.Finished, Interfaces: r.Interfaces}
	switch {
	case r.WAN == nil:
		rep.Error = "wan_not_collected"
	case !r.Sections[snmp.CapIfMIB].Usable():
		rep.Error = "ifmib_incomplete"
	case !r.WAN.Complete():
		rep.Error = "wan_tables_incomplete"
	default:
		rep.Complete, rep.Evidence = true, *r.WAN
	}
	rep.Reason = reason
	if accepted {
		attr, err := e.attribute(ctx, ws, address, r)
		switch {
		case err != nil:
			e.count(e.counters, "wan_attribution_errors", 1)
			rep.Reason = "attribution_read_failed"
		case attr.Confirmed:
			rep.DeviceID, rep.Ports, rep.Confirmed, rep.Reason = attr.DeviceID, attr.Ports, true, ""
		default:
			rep.Reason = "identity_not_confirmed"
		}
	}
	if !rep.Confirmed {
		e.count(e.counters, "wan_reports_unconfirmed", 1)
	}
	if e.d.WAN.SubmitWAN(ws, rep) {
		e.count(e.counters, "wan_reports", 1)
	} else {
		e.count(e.counters, "wan_reports_dropped", 1)
	}
}

// attribute decides whether an FDB read continues the device the database
// shows at the address (B1-R02): the holder must be a verified, not
// retired device whose live observation is this source's observation of
// this address, and the read must continue its boot epoch with the same
// sysObjectID and sysName. Anything else is an unconfirmed, independent
// observation: no device, no port.
func (e *Engine) attribute(ctx context.Context, ws, address string, r snmp.Report) (snmp.FDBAttribution, error) {
	a, err := e.d.Inventory.TargetAttribution(ctx, ws, snmp.ObservationSource, address)
	if err != nil {
		return snmp.FDBAttribution{}, err
	}
	confirmed := a.DeviceID != "" && a.IdentityState == "verified" && a.Lifecycle != "retired" && a.BootEpoch != "" &&
		a.SysObjectID == r.System.SysObjectID && a.Hostname == r.System.SysName &&
		snmp.SameBoot(a.BootEpoch, a.LastSuccess, r.UptimeAt(), r.System.UptimeTicks)
	if !confirmed {
		return snmp.FDBAttribution{}, nil
	}
	return snmp.FDBAttribution{DeviceID: a.DeviceID, Epoch: a.BootEpoch, Confirmed: true, Ports: a.Ports}, nil
}

// workspaceActive reports whether ws is active; an error counts as not
// active (nothing is published on a failed check).
func (e *Engine) workspaceActive(ctx context.Context, ws string) bool {
	ok, err := e.d.Active(ctx, ws)
	if err != nil {
		e.count(e.counters, "workspace_check_errors", 1)
	}
	return err == nil && ok
}

// LookupFDB returns where mac was learned in ws, checked against the
// database at lookup time. The cache holds what each read proved; this
// re-checks, in one read transaction, that the Workspace is active and that
// every confirmed attribution is still current (same holder, verified, not
// retired, same live boot epoch, ifIndex still mapped to the same stable
// port). An inactive Workspace serves nothing (and its entries are
// dropped). A confirmed location whose identity changed is served as
// unconfirmed, one whose port mapping changed without a port; in both the
// earlier attribution is kept under Historical only.
func (e *Engine) LookupFDB(ctx context.Context, ws, mac string, now time.Time) ([]snmp.FDBLocation, error) {
	locs := e.d.FDB.Lookup(ws, mac, now)
	var claims []inventory.FDBClaim
	var index []int
	for i, l := range locs {
		if l.Attribution == snmp.FDBConfirmed {
			claims = append(claims, inventory.FDBClaim{Address: l.Address, DeviceID: l.DeviceID, Epoch: l.BootEpoch, IfIndex: l.IfIndex, PortID: l.PortID})
			index = append(index, i)
		}
	}
	active, verdicts, err := e.d.Inventory.VerifyFDBClaims(ctx, ws, snmp.ObservationSource, claims)
	if err != nil {
		return nil, err
	}
	if !active {
		e.d.FDB.ForgetWorkspace(ws)
		e.count(e.counters, "fdb_lookup_inactive", 1)
		return nil, nil
	}
	for n, verdict := range verdicts {
		if verdict == inventory.FDBClaimCurrent {
			continue
		}
		l := &locs[index[n]]
		l.Historical = &snmp.FDBHistory{Reason: verdict, DeviceID: l.DeviceID, BootEpoch: l.BootEpoch, PortID: l.PortID}
		l.PortID, l.PortMapped = "", false
		if verdict == inventory.FDBClaimIdentityChanged {
			l.Attribution, l.Evidence, l.DeviceID, l.BootEpoch = snmp.FDBUnconfirmed, "", "", ""
		}
		e.count(e.counters, "fdb_lookup_"+verdict, 1)
	}
	return locs, nil
}

// ExpireLinks expires links whose evidence ran out, for every applied
// Workspace (missing evidence never extends a link).
func (e *Engine) ExpireLinks(ctx context.Context, now time.Time) {
	e.mu.Lock()
	ids := make([]string, 0, len(e.active))
	for id := range e.active {
		ids = append(ids, id)
	}
	e.mu.Unlock()
	e.d.FDB.Expire(now)
	e.d.ARP.Expire(now)
	for _, id := range ids {
		if n, err := e.d.Inventory.ExpireLinks(ctx, id, now); err != nil {
			e.count(e.counters, "link_expiry_errors", 1)
		} else if n > 0 {
			e.count(e.counters, "links_expired", int64(n))
		}
	}
}

// StoreChecker reports a Workspace as collectable while it is active.
func StoreChecker(reader interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}) WorkspaceChecker {
	return func(ctx context.Context, ws string) (bool, error) {
		var status string
		err := reader.QueryRowContext(ctx, `SELECT status FROM workspaces WHERE id=?`, ws).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil && status == "active", err
	}
}

// Status is the runtime's self-monitoring view (B1-7).
type Status struct {
	Enabled      bool             `json:"enabled"`
	Workspaces   []string         `json:"workspaces"`
	Targets      int              `json:"targets"`
	Scheduler    sched.Snapshot   `json:"scheduler"`
	Counters     map[string]int64 `json:"counters"`
	Gaps         map[string]int64 `json:"evidence_gaps"`
	EpochVerdict map[string]int64 `json:"boot_epoch_verdicts"`
	Qualities    map[string]int64 `json:"intake_qualities"`
	Dispositions map[string]int64 `json:"intake_dispositions"`
	// RefreshStale counts refused low-write refreshes by reason (B1-R03).
	RefreshStale map[string]int64 `json:"refresh_stale"`
	FDB          snmp.FDBStats    `json:"fdb_cache"`
	ARP          snmp.ARPStats    `json:"arp_cache"`
	Plan         PlanStatus       `json:"plan"`
}

func copyMap(m map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Status returns the self-monitoring view.
func (e *Engine) Status() Status {
	// The scheduler and the FDB/ARP caches have locks of their own and their
	// stats walk every device: read them before e.mu, so a status request
	// does not hold up collection writes for the length of those walks.
	snap := e.d.Scheduler.Snapshot()
	fdb, arp := e.d.FDB.Stats(), e.d.ARP.Stats()
	e.mu.Lock()
	defer e.mu.Unlock()
	st := Status{Enabled: true, Scheduler: snap, Counters: copyMap(e.counters), Gaps: copyMap(e.gaps),
		EpochVerdict: copyMap(e.verdicts), Qualities: copyMap(e.qualities), Dispositions: copyMap(e.dispositions),
		FDB: fdb, ARP: arp, RefreshStale: copyMap(e.staleReasons), Plan: e.plan}
	for id, w := range e.active {
		st.Workspaces = append(st.Workspaces, id)
		st.Targets += len(w.Targets)
	}
	sort.Strings(st.Workspaces)
	return st
}

// Targets returns the per-task status of one Workspace.
func (e *Engine) Targets(ws string) []sched.TargetStatus { return e.d.Scheduler.Targets(ws) }

// PortStates reads the operational status of every port of the planned
// device at addr in ws, by interface name (switch-log recovery check). The
// device must be in the applied plan: nothing else is ever polled.
func (e *Engine) PortStates(ctx context.Context, ws string, addr netip.Addr) (map[string]int, error) {
	e.mu.Lock()
	var target *Target
	for _, t := range e.active[ws].Targets {
		if t.Address.Unmap() == addr.Unmap() {
			t := t
			target = &t
			break
		}
	}
	e.mu.Unlock()
	if target == nil {
		return nil, errors.New("device is not in the applied collection plan")
	}
	s, err := e.session(ctx, *target)
	if err != nil {
		return nil, err
	}
	defer func() { _ = s.Close() }()
	return snmp.PortOperStates(ctx, s)
}
