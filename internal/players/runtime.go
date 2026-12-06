package players

import (
	"context"
	"encoding/json"
	"log/slog"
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

	mu  sync.Mutex
	ws  map[string]*wsState
	gen int64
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
// Workspaces whose players configuration did not change (B3-R06).
func (r *Runtime) Apply(cfgs map[string]Config) {
	r.mu.Lock()
	if r.ws == nil {
		r.ws = map[string]*wsState{}
	}
	r.gen++
	var removed []string
	var active []string
	for ws := range r.ws {
		if c, ok := cfgs[ws]; !ok || !c.Enabled {
			delete(r.ws, ws)
			removed = append(removed, ws)
		}
	}
	for ws, c := range cfgs {
		if !c.Enabled {
			continue
		}
		active = append(active, ws)
		st := r.ws[ws]
		if st != nil && cfgEqual(st.cfg, c) {
			continue
		}
		if st == nil {
			st = &wsState{pubStatus: PublicationStatus{State: ping.PublishDisabled}}
			r.ws[ws] = st
		}
		// Configuration changed: invalidate the previous view and reset targets to static.
		st.cfg, st.gen, st.cur, st.built, st.pingGen = c, r.gen, nil, 0, 0
		st.targets = Targets(c)
		st.pubDigest = ""
	}
	dir := r.TargetDir
	r.mu.Unlock()

	if dir != nil {
		for _, ws := range removed {
			_, _ = dir.Remove(ws)
		}
		_ = dir.RevokeOrphans(active)
	}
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
		nextTargets := TargetsFromEntries(disc.Static, disc.Wired, disc.Wireless)

		// Fence against config updates before applying discovered targets and publishing files.
		r.mu.Lock()
		st := r.ws[j.ws]
		if st == nil || st.gen != j.gen {
			r.mu.Unlock()
			continue
		}
		targetsChanged := !targetsEqual(st.targets, nextTargets)
		if targetsChanged {
			st.targets = nextTargets
		}
		needPublish := r.TargetDir != nil && (targetsChanged || st.pubStatus.State != ping.PublishDone && len(nextTargets) > 0)
		r.mu.Unlock()

		if needPublish && r.TargetDir != nil {
			r.publishTargets(ctx, j.ws, j.gen, nextTargets, now)
		}

		pv, ok := r.Ping.Get(j.ws)
		if !ok {
			continue
		}

		r.mu.Lock()
		st = r.ws[j.ws]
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
		v := BuildWithDiscovery(ctx, j.ws, j.cfg, disc, pv.Targets, r.FDB, now)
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

		if r.Store != nil {
			r.mu.Lock()
			st = r.ws[j.ws]
			okGen := st != nil && st.gen == j.gen
			r.mu.Unlock()
			if !okGen {
				continue
			}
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
	}
}

func (r *Runtime) publishTargets(ctx context.Context, ws string, gen int64, targets []ping.Target, now time.Time) {
	if r.ActiveWorkspace != nil {
		if active, err := r.ActiveWorkspace(ctx, ws); err != nil || !active {
			_, _ = r.TargetDir.Remove(ws)
			return
		}
	}
	r.mu.Lock()
	st := r.ws[ws]
	if st == nil || st.gen != gen {
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()

	outcome, digest, err := r.TargetDir.Publish(ws, targets)
	nowStr := timefmt.Format(now.UTC())
	ps := PublicationStatus{
		State:               outcome,
		FilePublished:       outcome == ping.PublishDone && len(targets) > 0,
		DurabilityConfirmed: outcome == ping.PublishDone || outcome == ping.PublishRevoked,
		TargetsCount:        len(targets),
		LastAttemptAt:       nowStr,
		FileDigest:          digest,
	}
	if err != nil {
		ps.LastError = err.Error()
	} else {
		ps.LastSuccessAt = nowStr
	}

	r.mu.Lock()
	if st = r.ws[ws]; st != nil && st.gen == gen {
		st.pubStatus, st.pubDigest, st.pubAttempt = ps, digest, now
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
