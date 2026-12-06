package players

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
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
	cfg Config
	gen int64
	cur *Published
	ver int64
	// built: the ping version the current view was derived from.
	built int64
}

// Runtime derives the players view of each Workspace from its published
// Ping view; it is the Ping runtime's TargetSource for player-ping.
type Runtime struct {
	Ping   PingSource
	FDB    FDBLookup
	Now    func() time.Time
	Logger *slog.Logger

	mu  sync.Mutex
	ws  map[string]*wsState
	gen int64
}

// Apply replaces the configurations (Workspaces without an enabled players
// section are removed).
func (r *Runtime) Apply(cfgs map[string]Config) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ws == nil {
		r.ws = map[string]*wsState{}
	}
	r.gen++
	for ws := range r.ws {
		if c, ok := cfgs[ws]; !ok || !c.Enabled {
			delete(r.ws, ws)
		}
	}
	for ws, c := range cfgs {
		if !c.Enabled {
			continue
		}
		st := r.ws[ws]
		if st == nil {
			st = &wsState{}
			r.ws[ws] = st
		}
		// A new configuration invalidates the previous view at once.
		st.cfg, st.gen, st.cur, st.built = c, r.gen, nil, 0
	}
}

// PingTargets implements ping.TargetSource.
func (r *Runtime) PingTargets(ws string) []ping.Target {
	r.mu.Lock()
	st := r.ws[ws]
	r.mu.Unlock()
	if st == nil {
		return nil
	}
	return Targets(st.cfg)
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

func (r *Runtime) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Refresh rebuilds each Workspace whose Ping view changed.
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
	for _, j := range jobs {
		pv, ok := r.Ping.Get(j.ws)
		if !ok {
			continue
		}
		r.mu.Lock()
		st := r.ws[j.ws]
		fresh := st != nil && st.gen == j.gen && st.built == pv.Version && st.cur != nil
		r.mu.Unlock()
		if fresh {
			continue
		}
		now := r.now()
		began := time.Now()
		v := Build(ctx, j.ws, j.cfg, pv.Targets, r.FDB, now)
		p := &Published{Workspace: j.ws, ConfigGeneration: j.gen, PingVersion: pv.Version, ComputedAt: timefmt.Format(now),
			View: v, validUntil: pv.ValidUntilTime(), ComputeMs: float64(time.Since(began).Microseconds()) / 1000}
		p.ValidUntil = timefmt.Format(p.validUntil)
		r.mu.Lock()
		st = r.ws[j.ws]
		// Generation fence: a configuration applied meanwhile wins.
		if st == nil || st.gen != j.gen {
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
		r.mu.Lock()
		if st = r.ws[j.ws]; st != nil && st.gen == j.gen && (st.cur == nil || st.cur.Version < p.Version) {
			st.cur, st.built = p, pv.Version
		}
		r.mu.Unlock()
	}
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
