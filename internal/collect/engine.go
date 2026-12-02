package collect

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect/sched"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/intake"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
)

// Task classes (fixed, bounded label set).
const (
	ClassInventory = "inventory" // identity, interfaces, LAG, components, neighbours
	ClassFDB       = "fdb"       // forwarding table into the bounded cache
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
	// LLDP/CDP rows per run.
	MaxFDBRows   int
	MaxNeighbors int
	FDB          *snmp.FDBCache
	Epochs       *snmp.EpochTracker
	// SubmitTimeout bounds the intake write after the network work.
	SubmitTimeout time.Duration
	// UnchangedRefresh is how long an observation whose content (all but
	// observed_at) and quality are unchanged is not resubmitted (B1-7: no
	// SQLite write amplification). Any change (boot epoch, interfaces,
	// identity, components, quality) is submitted at once. Default 15m.
	UnchangedRefresh time.Duration
}

// Engine runs the collection plan.
type Engine struct {
	d Deps

	mu           sync.Mutex
	active       map[string]Workspace // applied Workspaces
	devices      map[string]string    // ws|address -> device ID from the last accepted observation
	submitted    map[string]obsMemo   // ws|address -> last submitted observation content
	linkMemo     map[string]linkMemo  // ws|device|local port -> last submitted neighbour
	counters     map[string]int64     // fixed counter names
	gaps         map[string]int64     // evidence gaps by fixed reason
	verdicts     map[string]int64     // boot epoch verdicts
	qualities    map[string]int64     // intake qualities submitted
	dispositions map[string]int64
}

type obsMemo struct {
	fingerprint string
	sent        time.Time
	device      string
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
	return &Engine{d: d, active: map[string]Workspace{}, devices: map[string]string{}, submitted: map[string]obsMemo{}, linkMemo: map[string]linkMemo{},
		counters: map[string]int64{}, gaps: map[string]int64{}, verdicts: map[string]int64{}, qualities: map[string]int64{},
		dispositions: map[string]int64{}}
}

func (e *Engine) count(m map[string]int64, k string, n int64) {
	e.mu.Lock()
	m[k] += n
	e.mu.Unlock()
}

// Apply installs a plan: Workspaces that are not active (or no longer in
// the plan) lose their tasks and cached state; the others get their task
// lists replaced (unchanged tasks keep their schedule).
func (e *Engine) Apply(ctx context.Context, plan Plan) error {
	want := map[string]Workspace{}
	for _, w := range plan.Workspaces {
		ok, err := e.d.Active(ctx, w.ID)
		if err != nil {
			return fmt.Errorf("workspace %s: %w", w.ID, err)
		}
		if ok {
			want[w.ID] = w
		}
	}
	e.mu.Lock()
	var drop []string
	for id := range e.active {
		if _, ok := want[id]; !ok {
			drop = append(drop, id)
		}
	}
	e.mu.Unlock()
	for _, id := range drop {
		if err := e.d.Scheduler.RemoveWorkspace(id); err != nil {
			return err
		}
		e.forgetWorkspace(id)
	}
	for id, w := range want {
		if err := e.d.Scheduler.Replace(id, e.tasks(w)); err != nil {
			return fmt.Errorf("workspace %s: %w", id, err)
		}
		e.mu.Lock()
		if old, ok := e.active[id]; ok {
			kept := map[netip.Addr]bool{}
			for _, t := range w.Targets {
				kept[t.Address] = true
			}
			for _, t := range old.Targets {
				if !kept[t.Address] {
					e.forgetTargetLocked(id, t.Address.String())
				}
			}
		}
		e.active[id] = w
		e.mu.Unlock()
	}
	return nil
}

func (e *Engine) forgetWorkspace(ws string) {
	e.mu.Lock()
	if w, ok := e.active[ws]; ok {
		for _, t := range w.Targets {
			e.forgetTargetLocked(ws, t.Address.String())
		}
	}
	delete(e.active, ws)
	e.mu.Unlock()
	e.d.FDB.ForgetWorkspace(ws)
}

func (e *Engine) forgetTargetLocked(ws, address string) {
	key := ws + "|" + address
	delete(e.devices, key)
	delete(e.submitted, key)
	e.d.Epochs.Forget(key)
	e.d.FDB.Forget(ws, address)
}

// version fingerprints the parts of a target that change a task.
func version(t Target, class string) string {
	caps := make([]string, 0, len(t.Capabilities))
	for c := range t.Capabilities {
		caps = append(caps, c)
	}
	sort.Strings(caps)
	return fmt.Sprintf("%s|%d|%s|%s|%s|%v|%s|%s", class, t.Port, t.Kind, t.Role, t.CredentialName, caps, t.InventoryPeriod, t.FDBPeriod)
}

func timeoutFor(period time.Duration) time.Duration { return min(period/2, 2*time.Minute) }

func (e *Engine) tasks(w Workspace) []sched.Task {
	var out []sched.Task
	for _, t := range w.Targets {
		t := t
		inv := map[string]bool{}
		for c := range t.Capabilities {
			if c != snmp.CapFDB {
				inv[c] = true
			}
		}
		out = append(out, sched.Task{Key: sched.Key{Workspace: w.ID, Source: SourceSNMP, Target: t.Address.String(), Class: ClassInventory},
			Period: t.InventoryPeriod, Timeout: timeoutFor(t.InventoryPeriod), Version: version(t, ClassInventory),
			Run: func(ctx context.Context, _ sched.RunInfo) sched.Outcome { return e.runInventory(ctx, w.ID, t, inv) }})
		if t.Capabilities[snmp.CapFDB] {
			out = append(out, sched.Task{Key: sched.Key{Workspace: w.ID, Source: SourceSNMP, Target: t.Address.String(), Class: ClassFDB},
				Period: t.FDBPeriod, Timeout: timeoutFor(t.FDBPeriod), Version: version(t, ClassFDB),
				Run: func(ctx context.Context, _ sched.RunInfo) sched.Outcome { return e.runFDB(ctx, w.ID, t) }})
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

// submitContext keeps the intake write bounded but independent of the
// run's network deadline; a cancelled run (removed, replaced, shutdown)
// never submits.
func (e *Engine) submitContext(ctx context.Context) (context.Context, context.CancelFunc, bool) {
	if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
		return nil, nil, false
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.d.SubmitTimeout)
	return c, cancel, true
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

func (e *Engine) runInventory(ctx context.Context, ws string, t Target, caps map[string]bool) sched.Outcome {
	s, err := e.session(ctx, t)
	if err != nil {
		return sched.Outcome{Status: sched.StatusError, ErrorCategory: snmp.Category(err)}
	}
	r := snmp.Collector{MaxNeighbors: e.d.MaxNeighbors}.Collect(ctx, s, caps)
	_ = s.Close()
	out := outcomeOf(r)
	if !r.SystemOK {
		return out
	}
	sub, cancel, ok := e.submitContext(ctx)
	if !ok {
		out.Status = sched.StatusCanceled
		return out
	}
	defer cancel()
	address := t.Address.String()
	e.seedEpoch(sub, ws, address)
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
	if seen && fp != "" && memo.fingerprint == fp && now.Sub(memo.sent) < refresh {
		// Nothing changed since the last accepted submission: the scheduler
		// status shows the run; SQLite is not written again.
		e.count(e.counters, "intake_unchanged_suppressed", 1)
		if memo.device != "" {
			e.submitNeighbors(sub, ws, memo.device, t, r)
		}
		return out
	}
	res, err := e.d.Intake.Submit(sub, conv.Envelope)
	if err != nil {
		e.count(e.counters, "intake_errors", 1)
		out.Status, out.ErrorCategory = sched.StatusError, "intake"
		return out
	}
	e.count(e.qualities, conv.Envelope.Quality, 1)
	e.count(e.dispositions, res.Ingest.Disposition, 1)
	device := res.Ingest.Decision.DeviceID
	if res.Ingest.Disposition != inventory.DispositionLate {
		e.mu.Lock()
		e.submitted[key] = obsMemo{fingerprint: fp, sent: now, device: device}
		e.mu.Unlock()
	}
	if device == "" {
		// Review or rejected: the device is not resolved, so neither are
		// its neighbours.
		e.count(e.gaps, "device_unresolved", 1)
		return out
	}
	e.mu.Lock()
	e.devices[ws+"|"+address] = device
	e.mu.Unlock()
	e.submitNeighbors(sub, ws, device, t, r)
	return out
}

// contentFingerprint identifies an envelope's content without its
// observation time; empty when it cannot be computed (always submit).
func contentFingerprint(env intake.Envelope) string {
	obs := env.Observation
	obs.ObservedAt = time.Time{}
	fp, _, err := intake.Fingerprint(obs)
	if err != nil {
		return ""
	}
	return env.Quality + "|" + fp
}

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
			LocalDeviceID: device, LocalPort: n.LocalPort, RemoteChassisID: n.RemoteChassisMAC, RemotePort: n.RemotePort, HoldTime: hold})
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

func (e *Engine) runFDB(ctx context.Context, ws string, t Target) sched.Outcome {
	s, err := e.session(ctx, t)
	if err != nil {
		return sched.Outcome{Status: sched.StatusError, ErrorCategory: snmp.Category(err)}
	}
	r := snmp.Collector{MaxFDBRows: e.d.MaxFDBRows}.Collect(ctx, s, map[string]bool{snmp.CapSystem: true, snmp.CapFDB: true})
	_ = s.Close()
	out := outcomeOf(r)
	if !r.SystemOK || errors.Is(ctx.Err(), context.Canceled) {
		return out
	}
	sec := r.Sections[snmp.CapFDB]
	if sec.Status == snmp.SectionUnsupported || sec.Status == snmp.SectionNotRequested {
		return out
	}
	address := t.Address.String()
	e.mu.Lock()
	device := e.devices[ws+"|"+address]
	e.mu.Unlock()
	// Only a fully read table may remove entries; anything less adds.
	res := e.d.FDB.Update(ws, address, device, r.Finished, r.FDB, sec.Usable())
	if res.Rejected {
		e.count(e.counters, "fdb_devices_rejected", 1)
	}
	if res.Truncated {
		e.count(e.gaps, "fdb_truncated", 1)
	}
	return out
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
	FDB          snmp.FDBStats    `json:"fdb_cache"`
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
	snap := e.d.Scheduler.Snapshot()
	e.mu.Lock()
	defer e.mu.Unlock()
	st := Status{Enabled: true, Scheduler: snap, Counters: copyMap(e.counters), Gaps: copyMap(e.gaps),
		EpochVerdict: copyMap(e.verdicts), Qualities: copyMap(e.qualities), Dispositions: copyMap(e.dispositions), FDB: e.d.FDB.Stats()}
	for id, w := range e.active {
		st.Workspaces = append(st.Workspaces, id)
		st.Targets += len(w.Targets)
	}
	sort.Strings(st.Workspaces)
	return st
}

// Targets returns the per-task status of one Workspace.
func (e *Engine) Targets(ws string) []sched.TargetStatus { return e.d.Scheduler.Targets(ws) }
