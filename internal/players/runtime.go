package players

import (
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// PingSource is the published Ping state the players domain derives from.
type PingSource interface {
	Get(ws string) (*ping.View, bool)
}

// Published is one immutable players view.
type Published struct {
	Workspace        string `json:"workspace_id"`
	Version          int64  `json:"version"`
	ConfigGeneration int64  `json:"config_generation"`
	PingVersion      int64  `json:"ping_version"`
	ComputedAt       string `json:"computed_at"`
	ValidUntil       string `json:"valid_until"`
	// ComputeMs is the derivation's wall time (FDB evidence included).
	ComputeMs float64 `json:"compute_ms"`
	View

	validUntil            time.Time
	full, redacted, kiosk json.RawMessage
}

// Projection is the Kiosk (big screen) projection: layout and seat status
// only, never addresses, MACs, ports or evidence.
type Projection struct {
	Version    int64            `json:"version"`
	ComputedAt string           `json:"computed_at"`
	ValidUntil string           `json:"valid_until"`
	Layout     string           `json:"layout"`
	TeamSize   int              `json:"team_size"`
	Rows       [][]int          `json:"rows"`
	Teams      []ProjectionTeam `json:"teams"`
	Counts     map[string]int   `json:"counts"`
}

// ProjectionTeam is one team of the projection.
type ProjectionTeam struct {
	Team  int              `json:"team"`
	Seats []ProjectionSeat `json:"seats"`
}

// ProjectionSeat is one seat of the projection.
type ProjectionSeat struct {
	Seat         int      `json:"seat"`
	Status       string   `json:"status"`
	Network      string   `json:"network,omitempty"`
	LatencyLevel string   `json:"latency_level"`
	RTTms        *float64 `json:"rtt_ms"`
}

func (p *Published) projection() Projection {
	out := Projection{Version: p.Version, ComputedAt: p.ComputedAt, ValidUntil: p.ValidUntil, Layout: p.Layout.ID,
		TeamSize: p.Layout.TeamSize, Rows: p.Rows, Counts: p.Counts}
	for _, t := range p.Teams {
		pt := ProjectionTeam{Team: t.Team}
		for _, s := range t.Seats {
			ps := ProjectionSeat{Seat: s.Seat, Status: s.Status, LatencyLevel: "unknown"}
			// The entry that decided the status (V1: one entry per seat).
			for _, e := range s.Entries {
				if e.Status == s.Status {
					ps.Network, ps.LatencyLevel, ps.RTTms = e.Network, e.LatencyLevel, e.RTTms
					break
				}
			}
			pt.Seats = append(pt.Seats, ps)
		}
		out.Teams = append(out.Teams, pt)
	}
	return out
}

// KioskBody is the serialised projection.
func (p *Published) KioskBody() json.RawMessage { return p.kiosk }

// Body returns the serialised view for the reader.
func (p *Published) Body(identityValues bool) json.RawMessage {
	if identityValues {
		return p.full
	}
	return p.redacted
}

// Expired compares the fixed validity with now (a read never extends it).
func (p *Published) Expired(now time.Time) bool { return !now.Before(p.validUntil) }

// ValidUntilTime is the fixed validity.
func (p *Published) ValidUntilTime() time.Time { return p.validUntil }

type wsState struct {
	cfg        Config
	gen        int64
	cur        *Published
	ver        int64
	built      int64 // ping version built from
	pingGen    int64 // ping config generation built from
	targets    []ping.Target
	pubStatus  PublicationStatus
	pubDigest  string
	pubAttempt time.Time
	// pubGen is the generation whose target set the file durably holds
	// (published or revoked); any other value forces a publish.
	pubGen int64
}

// Runtime derives the players view of each Workspace from its published
// Ping view and dynamic discovery sources; it is the Ping runtime's TargetSource for player-ping.
type Runtime struct {
	Ping            PingSource
	FDB             FDBLookup
	ARP             ARPLookup
	SeatPorts       SeatPortLookup
	Store           *storage.Store
	TargetDir       *TargetDir
	ActiveWorkspace func(context.Context, string) (bool, error)
	Now             func() time.Time
	Logger          *slog.Logger
	// Validator checks, before a file is written, that no player target is
	// occupied by another Workspace or another domain (configured or
	// custom targets, B0 device holders); nil: no occupancy check.
	Validator PlayerTargetValidator

	// commit serialises the configuration generation check with every
	// file write and seat binding write (Apply holds it too).
	commit        sync.Mutex
	mu            sync.Mutex
	ws            map[string]*wsState
	gen           int64
	pendingRevoke map[string]string
	orphanErrs    map[string]string
	// winDirty: the probe authorization windows (B3-R3) could not be
	// synchronised; every refresh retries a full synchronisation.
	winDirty bool
}

// windowSyncTimeout bounds one probe window synchronisation.
const windowSyncTimeout = 5 * time.Second

func targetAddrs(ts []ping.Target) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.Address)
	}
	return out
}

// syncWindowsLocked persists the probe authorization windows of the
// offered player targets (B3-R3): ws empty synchronises every Workspace
// (closing those of removed or disabled ones), otherwise only ws, to
// addrs. The window follows the target offered to the Ping runtime,
// independent of the physical seat binding and of any sample. A failure
// leaves winDirty set (System Health: player_window_sync_pending) and the
// next refresh retries; the caller must not offer a target whose window
// was not written. Caller holds r.commit.
//
// Recovery is by re-derivation: the retry state lives in memory, and a
// restarted process re-synchronises every Workspace's windows from the
// targets it offers (none until validated) at its first Apply, closing
// any window a previous process left open.
func (r *Runtime) syncWindowsLocked(ws string, addrs []string) error {
	if r.Store == nil {
		return nil
	}
	want := map[string][]string{}
	var scope map[string]bool
	r.mu.Lock()
	if ws == "" || r.winDirty {
		for id, st := range r.ws {
			want[id] = targetAddrs(st.targets)
		}
		if ws != "" {
			want[ws] = addrs
		}
	} else {
		want[ws] = addrs
		scope = map[string]bool{ws: true}
	}
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), windowSyncTimeout)
	defer cancel()
	err := ping.SyncPlayerWindows(ctx, r.Store, want, scope, r.now())
	r.mu.Lock()
	r.winDirty = err != nil
	r.mu.Unlock()
	if err != nil && r.Logger != nil {
		r.Logger.Warn("player probe window sync failed", "error", err.Error())
	}
	return err
}

// WindowSyncPending reports whether the last probe window synchronisation
// failed (retried on every refresh).
func (r *Runtime) WindowSyncPending() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.winDirty
}

// PlayerTargetValidator returns the targets free to publish and the
// dropped ones with their reason; an error means nothing was verified.
type PlayerTargetValidator interface {
	ValidatePlayerTargets(ctx context.Context, ws string, ts []ping.Target) ([]ping.Target, map[string]string, error)
}

func cfgEqual(a, b Config) bool {
	if a.Enabled != b.Enabled || a.Layout.ID != b.Layout.ID || a.FDBMaxAge != b.FDBMaxAge || a.ARPMaxAge != b.ARPMaxAge {
		return false
	}
	if len(a.Order) != len(b.Order) || len(a.Rows) != len(b.Rows) || len(a.Static) != len(b.Static) ||
		len(a.WiredCIDRs) != len(b.WiredCIDRs) || len(a.WirelessCIDRs) != len(b.WirelessCIDRs) ||
		len(a.MACs) != len(b.MACs) || len(a.SeatPorts) != len(b.SeatPorts) || len(a.FDBIDs) != len(b.FDBIDs) {
		return false
	}
	for i := range a.Order {
		if a.Order[i] != b.Order[i] {
			return false
		}
	}
	for i := range a.Rows {
		if len(a.Rows[i]) != len(b.Rows[i]) {
			return false
		}
		for j := range a.Rows[i] {
			if a.Rows[i][j] != b.Rows[i][j] {
				return false
			}
		}
	}
	for i := range a.Static {
		if a.Static[i] != b.Static[i] {
			return false
		}
	}
	for i := range a.WiredCIDRs {
		if a.WiredCIDRs[i] != b.WiredCIDRs[i] {
			return false
		}
	}
	for i := range a.WirelessCIDRs {
		if a.WirelessCIDRs[i] != b.WirelessCIDRs[i] {
			return false
		}
	}
	for k, v := range a.MACs {
		if b.MACs[k] != v {
			return false
		}
	}
	for k, v := range a.SeatPorts {
		if bv, ok := b.SeatPorts[k]; !ok || bv != v {
			return false
		}
	}
	for k := range a.FDBIDs {
		if !b.FDBIDs[k] {
			return false
		}
	}
	return true
}

func targetsEqual(a, b []ping.Target) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Key != b[i].Key || a[i].Team != b[i].Team || a[i].Seat != b[i].Seat || a[i].Network != b[i].Network {
			return false
		}
	}
	return true
}

// Apply replaces the configurations while preserving published views for
// Workspaces whose players configuration did not change (B3-R06). It runs
// in the commit section: no refresh writes a file or a seat binding of a
// replaced or removed configuration once Apply returns, and removal
// failures are retained and retried (B3-R2-1).
func (r *Runtime) Apply(cfgs map[string]Config) {
	r.commit.Lock()
	defer r.commit.Unlock()
	r.mu.Lock()
	if r.ws == nil {
		r.ws = map[string]*wsState{}
	}
	if r.pendingRevoke == nil {
		r.pendingRevoke = map[string]string{}
	}
	r.gen++
	for ws := range r.ws {
		if c, ok := cfgs[ws]; !ok || !c.Enabled {
			delete(r.ws, ws)
			r.pendingRevoke[ws] = ""
		}
	}
	for ws, c := range cfgs {
		if !c.Enabled {
			continue
		}
		delete(r.pendingRevoke, ws)
		st := r.ws[ws]
		if st != nil && cfgEqual(st.cfg, c) {
			continue
		}
		if st == nil {
			st = &wsState{pubStatus: PublicationStatus{State: ping.PublishDisabled}}
			r.ws[ws] = st
		}
		// Configuration changed: invalidate the previous view and offer
		// no target until the next refresh has validated the new set
		// (C-R02: static targets pass the same occupancy check and window
		// write as discovered ones); the file is republished under the
		// new generation (pubGen differs) even when the set is equal.
		st.cfg, st.gen, st.cur, st.built, st.pingGen = c, r.gen, nil, 0, 0
		st.targets = nil
		st.pubDigest = ""
	}
	r.mu.Unlock()
	r.retryRevokesLocked()
	// Disabled, removed and changed configurations: the probe windows follow
	// the targets offered now.
	r.syncWindowsLocked("", nil)
}

// retryRevokesLocked removes the files of removed Workspaces and orphan
// files; failures stay pending with their error. Caller holds r.commit.
func (r *Runtime) retryRevokesLocked() {
	if r.TargetDir == nil {
		r.mu.Lock()
		r.pendingRevoke = map[string]string{}
		r.mu.Unlock()
		return
	}
	r.mu.Lock()
	var pending, active []string
	for ws := range r.pendingRevoke {
		pending = append(pending, ws)
	}
	for ws := range r.ws {
		active = append(active, ws)
	}
	r.mu.Unlock()
	sort.Strings(pending)
	failed := map[string]string{}
	for _, ws := range pending {
		if outcome, err := r.TargetDir.Remove(ws); err != nil || outcome != ping.PublishRevoked {
			msg := outcome
			if err != nil {
				msg = err.Error()
			}
			failed[ws] = msg
			if r.Logger != nil {
				r.Logger.Warn("revoke player target file failed", "error", msg)
			}
		}
	}
	orphans := map[string]string{}
	failedNames := map[string]bool{}
	for ws := range failed {
		failedNames[filepath.Base(r.TargetDir.Path(ws))] = true
	}
	for name, err := range r.TargetDir.RevokeOrphans(active) {
		if failedNames[name] {
			continue // already pending as the removed Workspace's file
		}
		orphans[name] = err.Error()
		if r.Logger != nil {
			r.Logger.Warn("revoke orphan player target file failed", "file", name, "error", err.Error())
		}
	}
	r.mu.Lock()
	r.pendingRevoke, r.orphanErrs = failed, orphans
	r.mu.Unlock()
}

// PendingRevokes is the number of player target files whose removal failed
// and is retried on every refresh (removed Workspaces and orphans).
func (r *Runtime) PendingRevokes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pendingRevoke) + len(r.orphanErrs)
}

// PingTargets implements ping.TargetSource.
func (r *Runtime) PingTargets(ws string) []ping.Target {
	r.mu.Lock()
	st := r.ws[ws]
	var out []ping.Target
	if st != nil {
		out = append([]ping.Target(nil), st.targets...)
	}
	r.mu.Unlock()
	return out
}

// Get returns the published view (no I/O).
func (r *Runtime) Get(ws string) (*Published, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.ws[ws]
	if st == nil || st.cur == nil {
		return nil, false
	}
	return st.cur, true
}

// Enabled reports whether the Workspace has a players configuration.
func (r *Runtime) Enabled(ws string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ws[ws] != nil
}

// PublicationStatuses returns a snapshot of target file publication states.
func (r *Runtime) PublicationStatuses() map[string]PublicationStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]PublicationStatus, len(r.ws))
	for ws, st := range r.ws {
		out[ws] = st.pubStatus
	}
	return out
}

func (r *Runtime) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Refresh updates discovery targets and rebuilds Workspaces whose Ping view or targets changed.
func (r *Runtime) Refresh(ctx context.Context) {
	r.commit.Lock()
	if r.PendingRevokes() > 0 {
		r.retryRevokesLocked()
	}
	if r.WindowSyncPending() {
		r.syncWindowsLocked("", nil)
	}
	r.commit.Unlock()

	r.mu.Lock()
	type job struct {
		ws  string
		cfg Config
		gen int64
	}
	var jobs []job
	for ws, st := range r.ws {
		jobs = append(jobs, job{ws, st.cfg, st.gen})
	}
	r.mu.Unlock()
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].ws < jobs[j].ws })

	for _, j := range jobs {
		now := r.now()
		began := time.Now()

		// Discover active seat ports and dynamic wired/wireless player candidates.
		disc := Discover(ctx, j.ws, j.cfg, r.ARP, r.SeatPorts, r.FDB, now)
		if r.Store != nil {
			pins, err := loadPins(ctx, r.Store, j.ws)
			if err != nil {
				disc.Warnings = append(disc.Warnings, "seat_binding_lookup_failed")
				disc.PinsUnavailable = true
			}
			disc.Pins = pins
		}
		nextTargets := TargetsFromEntries(disc.Static, disc.Wired, disc.Wireless)

		// Occupancy check of every player target before it is offered to
		// the Ping runtime or written to the file.
		var verr error
		if r.Validator != nil && len(nextTargets) > 0 {
			var dropped map[string]string
			nextTargets, dropped, verr = r.Validator.ValidatePlayerTargets(ctx, j.ws, nextTargets)
			disc.Occupied = dropped
			for _, addr := range sortedKeys(dropped) {
				disc.Warnings = append(disc.Warnings, "player_target_"+dropped[addr]+":"+addr)
			}
		}

		targetsChanged, ok := r.commitTargets(ctx, j.ws, j.gen, nextTargets, verr, now)
		if !ok {
			continue
		}

		pv, ok := r.Ping.Get(j.ws)
		if !ok {
			continue
		}

		r.mu.Lock()
		st := r.ws[j.ws]
		if st == nil || st.gen != j.gen {
			r.mu.Unlock()
			continue
		}
		// Reject stale Ping generations/versions or skip unchanged static-only refreshes.
		if pv.Version < st.built && pv.ConfigGeneration <= st.pingGen || pv.ConfigGeneration < st.pingGen {
			r.mu.Unlock()
			continue
		}
		fresh := st.cur != nil && st.built == pv.Version && st.pingGen == pv.ConfigGeneration && !targetsChanged
		r.mu.Unlock()
		if fresh {
			continue
		}

		// Merge discovered seat ports and seat entries into BuildWithDiscovery.
		v := BuildWithDiscovery(ctx, j.ws, j.cfg, disc, ping.ExpireResults(pv.Targets, pv.ValidUntilTime(), now), r.FDB, now)
		vu := pv.ValidUntilTime()
		if !disc.EarliestExp.IsZero() && disc.EarliestExp.Before(vu) {
			vu = disc.EarliestExp
		}

		p := &Published{
			Workspace: j.ws, ConfigGeneration: j.gen, PingVersion: pv.Version,
			ComputedAt: timefmt.Format(now), View: v, validUntil: vu,
			ComputeMs: float64(time.Since(began).Microseconds()) / 1000,
		}
		p.ValidUntil = timefmt.Format(p.validUntil)

		// Verify workspace activity / generation before persisting bindings or publishing.
		if r.ActiveWorkspace != nil {
			if active, err := r.ActiveWorkspace(ctx, j.ws); err != nil || !active {
				continue
			}
		}

		r.mu.Lock()
		st = r.ws[j.ws]
		if st == nil || st.gen != j.gen {
			r.mu.Unlock()
			continue
		}
		if curPV, ok2 := r.Ping.Get(j.ws); ok2 && (curPV.ConfigGeneration > pv.ConfigGeneration || curPV.Version > pv.Version) {
			r.mu.Unlock()
			continue
		}
		st.ver++
		p.Version = st.ver
		r.mu.Unlock()

		full, err := json.Marshal(p)
		if err != nil {
			continue
		}
		red, err := infra.Redact(full, pv.RedactKey())
		if err != nil {
			continue
		}
		kiosk, err := json.Marshal(p.projection())
		if err != nil {
			continue
		}
		p.full, p.redacted, p.kiosk = full, red, kiosk

		// Seat bindings and the published view commit under the
		// generation fence: a replaced configuration writes neither.
		r.commit.Lock()
		r.mu.Lock()
		st = r.ws[j.ws]
		okGen := st != nil && st.gen == j.gen
		r.mu.Unlock()
		if !okGen {
			r.commit.Unlock()
			continue
		}
		if r.Store != nil && !disc.PinsUnavailable {
			if err := syncSeatBindings(ctx, r.Store, j.ws, v, disc.SeatPorts, disc.SeatPortMeta, now); err != nil {
				if r.Logger != nil {
					r.Logger.Warn("sync player seat bindings failed", "workspace", j.ws, "error", err.Error())
				}
			}
		}
		r.mu.Lock()
		if st = r.ws[j.ws]; st != nil && st.gen == j.gen && (st.cur == nil || st.cur.Version < p.Version) {
			st.cur, st.built, st.pingGen = p, pv.Version, pv.ConfigGeneration
		}
		r.mu.Unlock()
		r.commit.Unlock()
	}
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// commitTargets applies the validated target set and writes the file in one
// commit section with the generation check: a replaced or removed
// configuration never has its targets published after Apply. ok is false
// when the job is fenced or the Workspace is inactive.
func (r *Runtime) commitTargets(ctx context.Context, ws string, gen int64, targets []ping.Target, verr error, now time.Time) (changed, ok bool) {
	r.commit.Lock()
	defer r.commit.Unlock()
	r.mu.Lock()
	st := r.ws[ws]
	if st == nil || st.gen != gen {
		r.mu.Unlock()
		return false, false
	}
	r.mu.Unlock()

	if r.ActiveWorkspace != nil {
		if active, err := r.ActiveWorkspace(ctx, ws); err != nil || !active {
			// Inactive (or unknown): offer no target and revoke the file.
			r.mu.Lock()
			had := r.winDirty
			if st = r.ws[ws]; st != nil && st.gen == gen {
				had = had || len(st.targets) > 0
				st.targets = nil
			}
			r.mu.Unlock()
			if had {
				r.syncWindowsLocked(ws, nil)
			}
			if r.TargetDir != nil {
				r.writeFileLocked(ws, gen, nil, now)
			}
			return false, false
		}
	}
	if verr != nil {
		// Nothing verified: the previously validated set stays; the
		// failure is observable and the next refresh retries.
		r.mu.Lock()
		if st = r.ws[ws]; st != nil && st.gen == gen {
			nowStr := timefmt.Format(now.UTC())
			st.pubStatus.State, st.pubStatus.LastError, st.pubStatus.LastAttemptAt = ping.PublishNotWritten, "target validation: "+verr.Error(), nowStr
			st.pubStatus.FilePublished, st.pubStatus.DurabilityConfirmed = false, false
			st.pubGen = 0
		}
		r.mu.Unlock()
		return false, true
	}

	r.mu.Lock()
	changed = !targetsEqual(st.targets, targets)
	old := append([]ping.Target(nil), st.targets...)
	r.mu.Unlock()
	var werr error
	if changed {
		// Windows first: a target is never offered without its window
		// (a removed one may be pending for one refresh, never read).
		if werr = r.syncWindowsLocked(ws, targetAddrs(targets)); werr != nil {
			// C-R02: no new target enters the offer or the file; only the
			// previous targets that are still validated (their windows
			// were written when they were offered) stay.
			targets = keepAuthorized(old, targets)
			changed = !targetsEqual(old, targets)
		}
	}
	r.mu.Lock()
	if changed {
		st.targets = targets
	}
	need := r.TargetDir != nil && (changed || st.pubGen != gen)
	r.mu.Unlock()
	if need {
		r.writeFileLocked(ws, gen, targets, now)
	}
	if werr != nil {
		r.mu.Lock()
		if st = r.ws[ws]; st != nil && st.gen == gen {
			st.pubStatus.LastError = "window_sync_failed: " + werr.Error()
		}
		r.mu.Unlock()
	}
	return changed, true
}

// keepAuthorized is the part of the previous offer that the new validated
// set still contains (same key, address and seat).
func keepAuthorized(old, next []ping.Target) []ping.Target {
	type id struct {
		key, addr  string
		team, seat int
	}
	in := make(map[id]bool, len(next))
	for _, t := range next {
		in[id{t.Key, t.Address, t.Team, t.Seat}] = true
	}
	var out []ping.Target
	for _, t := range old {
		if in[id{t.Key, t.Address, t.Team, t.Seat}] {
			out = append(out, t)
		}
	}
	return out
}

// writeFileLocked publishes (or, for an empty set, revokes) the file and
// records the outcome. Caller holds r.commit and checked the generation.
func (r *Runtime) writeFileLocked(ws string, gen int64, targets []ping.Target, now time.Time) {
	outcome, digest, err := r.TargetDir.Publish(ws, targets)
	nowStr := timefmt.Format(now.UTC())
	settled := err == nil && (outcome == ping.PublishDone || outcome == ping.PublishRevoked)
	ps := PublicationStatus{
		State:               outcome,
		FilePublished:       outcome == ping.PublishDone && len(targets) > 0,
		DurabilityConfirmed: settled,
		TargetsCount:        len(targets),
		LastAttemptAt:       nowStr,
		FileDigest:          digest,
	}
	if err != nil {
		ps.LastError = err.Error()
		if r.Logger != nil {
			r.Logger.Warn("player target file not settled", "workspace", ws, "state", outcome, "error", err.Error())
		}
	} else {
		ps.LastSuccessAt = nowStr
	}

	r.mu.Lock()
	if st := r.ws[ws]; st != nil && st.gen == gen {
		st.pubStatus, st.pubDigest, st.pubAttempt = ps, digest, now
		st.pubGen = 0
		if settled {
			st.pubGen = gen
		}
	}
	r.mu.Unlock()
}

// Run refreshes every interval until ctx ends.
func (r *Runtime) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		r.Refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
