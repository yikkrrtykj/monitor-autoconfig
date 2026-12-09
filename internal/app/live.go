package app

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/live"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

const maxVersionCache = 1024

// versionCache serialises a domain's view once per version (a compose tick
// never re-marshals an unchanged view) while rejecting regressions and
// bounding stored workspaces.
type versionCache struct {
	mu sync.Mutex
	m  map[string]live.State
}

func (c *versionCache) get(ws string, version, gen int64, build func() (live.State, bool)) (live.State, bool) {
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]live.State{}
	}
	if cur, ok := c.m[ws]; ok {
		if gen < cur.ConfigGeneration || (gen == cur.ConfigGeneration && version <= cur.Version) {
			c.mu.Unlock()
			return cur, true
		}
	}
	c.mu.Unlock()

	st, ok := build()
	if !ok {
		return live.State{}, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]live.State{}
	}
	if cur, exists := c.m[ws]; exists {
		if st.ConfigGeneration < cur.ConfigGeneration || (st.ConfigGeneration == cur.ConfigGeneration && st.Version <= cur.Version) {
			return cur, true
		}
	} else if len(c.m) >= maxVersionCache {
		var victim string
		var earliest time.Time
		for k, v := range c.m {
			if victim == "" || v.ValidUntil.Before(earliest) || (v.ValidUntil.Equal(earliest) && k < victim) {
				victim = k
				earliest = v.ValidUntil
			}
		}
		if victim != "" {
			delete(c.m, victim)
		}
	}
	c.m[ws] = st
	return st, true
}

// Prune removes cached entries for workspaces not in active.
func (c *versionCache) Prune(active map[string]bool) {
	c.mu.Lock()
	for k := range c.m {
		if !active[k] {
			delete(c.m, k)
		}
	}
	c.mu.Unlock()
}

func parseStamp(s string) time.Time {
	t, err := timefmt.Parse(s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// liveSources adapts each enabled domain to the composer. Every adapter
// only reads published pointers (no I/O); validity is the domain's own.
func (a *App) liveSources() map[string]live.Source {
	src := map[string]live.Source{}
	if a.Snapshots != nil {
		src[live.DomainInventory] = func(ws string) (live.State, bool) {
			snap, err := a.Snapshots.Get(ws)
			if err != nil {
				return live.State{}, false
			}
			return a.invCache.get(ws, int64(snap.Version), snap.StateRevision, func() (live.State, bool) {
				b, err := json.Marshal(snap)
				if err != nil {
					return live.State{}, false
				}
				// The inventory snapshot is already the snapshot.read view.
				return live.State{Version: int64(snap.Version), ConfigGeneration: snap.StateRevision, ComputedAt: snap.GeneratedAt,
					ValidUntil: parseStamp(snap.ExpiresAt), Full: b, Redacted: b}, true
			})
		}
	}
	if a.Infra != nil {
		src[live.DomainInfra] = func(ws string) (live.State, bool) {
			full, red, ok := a.Infra.GetPair(ws)
			if !ok {
				return live.State{}, false
			}
			s := full.Snapshot
			return a.infraCache.get(ws, s.Sequence, s.ConfigGeneration, func() (live.State, bool) {
				// Validity: the earliest domain verdict expiry.
				var until time.Time
				for _, d := range s.Summary.Domains {
					if t := parseStamp(d.ValidUntil); !t.IsZero() && (until.IsZero() || t.Before(until)) {
						until = t
					}
				}
				f, err1 := json.Marshal(full)
				r, err2 := json.Marshal(red)
				if err1 != nil || err2 != nil {
					return live.State{}, false
				}
				return live.State{Version: s.Sequence, ConfigGeneration: s.ConfigGeneration, ComputedAt: s.BuiltAt, ValidUntil: until, Full: f, Redacted: r}, true
			})
		}
	}
	if a.Infra != nil {
		src[live.DomainEventWAN] = func(ws string) (live.State, bool) {
			full, _, ok := a.Infra.GetPair(ws)
			if !ok || full.Snapshot == nil {
				return live.State{}, false
			}
			return a.eventWANCache.get(ws, full.Snapshot.Sequence, full.Snapshot.ConfigGeneration, func() (live.State, bool) {
				body, ver, gen, built, until, ok := a.Infra.KioskWANBody(ws)
				if !ok {
					return live.State{}, false
				}
				return live.State{Version: ver, ConfigGeneration: gen, ComputedAt: timefmt.Format(built), ValidUntil: until, Full: body, Redacted: body}, true
			})
		}
	}
	if a.Ping != nil {
		src[live.DomainPing] = func(ws string) (live.State, bool) {
			v, ok := a.Ping.Get(ws)
			if !ok {
				return live.State{}, false
			}
			return live.State{Version: v.Version, ConfigGeneration: v.ConfigGeneration, ComputedAt: v.ComputedAt, ValidUntil: v.ValidUntilTime(),
				Full: v.Body(true), Redacted: v.Body(false)}, true
		}
	}
	if a.Players != nil {
		src[live.DomainPlayers] = func(ws string) (live.State, bool) {
			p, ok := a.Players.Get(ws)
			if !ok {
				return live.State{}, false
			}
			return live.State{Version: p.Version, ConfigGeneration: p.ConfigGeneration, ComputedAt: p.ComputedAt, ValidUntil: p.ValidUntilTime(),
				Full: p.Body(true), Redacted: p.Body(false)}, true
		}
		src[live.DomainTournament] = func(ws string) (live.State, bool) {
			p, ok := a.Players.Get(ws)
			if !ok {
				return live.State{}, false
			}
			return live.State{Version: p.Version, ConfigGeneration: p.ConfigGeneration, ComputedAt: p.ComputedAt, ValidUntil: p.ValidUntilTime(),
				Full: p.KioskBody(), Redacted: p.KioskBody()}, true
		}
	}
	if a.Topology != nil {
		src[live.DomainTopology] = func(ws string) (live.State, bool) {
			p, ok := a.Topology.Get(ws)
			if !ok {
				return live.State{}, false
			}
			return live.State{Version: p.Version, ConfigGeneration: p.ConfigGeneration, ComputedAt: p.ComputedAt, ValidUntil: p.ValidUntilTime(),
				Full: p.Body(true), Redacted: p.Body(false)}, true
		}
	}
	src[live.DomainHealth] = a.health.source()
	return src
}

// healthState holds cached System Health publications refreshed asynchronously
// by RefreshHealth so Composer.Compose() never performs DB/disk I/O.
type healthState struct {
	cpuMu      sync.Mutex
	cpu        cpuSample // previous CPU sample (guarded by cpuMu)
	mu         sync.Mutex
	ver        int64
	workspaces []string
	cur        map[string]live.State
}

// HealthInterval is the System Health recomputation period.
const HealthInterval = 10 * time.Second

// Latency kinds are reported separately and never summed: source lag
// (data age when computed), compute time (refresh wall time), publication
// age (compose time - computed_at) and delivery (SSE event -> write).
type latency struct {
	SourceLagMs      *float64 `json:"source_lag_ms"`
	ComputeMs        *float64 `json:"compute_ms"`
	PublicationAgeMs *float64 `json:"publication_age_ms"`
	Expired          bool     `json:"expired"`
	Available        bool     `json:"available"`
}

type healthBody struct {
	ComputedAt   string             `json:"computed_at"`
	Domains      map[string]latency `json:"domains"`
	Delivery     *httpapi.SSEStats  `json:"delivery"`
	Components   map[string]any     `json:"components"`
	Capabilities map[string]any     `json:"capabilities"`
	// ComponentStates says per component whether it is ok, stale,
	// unknown (enabled without a health signal yet) or disabled: an
	// enabled component is never reported healthy for being enabled.
	ComponentStates map[string]componentState `json:"component_states"`
	Process         processStats              `json:"process"`
	Notes           []string                  `json:"notes"`
}

type componentState struct {
	State  string `json:"state"` // ok, degraded, stale, unknown, disabled
	Reason string `json:"reason,omitempty"`
}

// sharedHealth is sampled once per refresh for every Workspace.
type sharedHealth struct {
	sqlite  map[string]any
	walOK   string // WAL level: ok, blocked, failing, critical, or "" unknown
	process processStats
}

func f(v float64) *float64 { return &v }

// SetWorkspaces updates the tracked active workspace IDs and prunes removed workspaces.
func (h *healthState) SetWorkspaces(ids []string) {
	seen := make(map[string]bool, len(ids))
	clean := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			clean = append(clean, id)
		}
	}
	sort.Strings(clean)
	h.mu.Lock()
	h.workspaces = clean
	for ws := range h.cur {
		if !seen[ws] {
			delete(h.cur, ws)
		}
	}
	h.mu.Unlock()
}

// Workspaces returns a snapshot copy of tracked workspace IDs.
func (h *healthState) Workspaces() []string {
	h.mu.Lock()
	out := append([]string(nil), h.workspaces...)
	h.mu.Unlock()
	return out
}

// source returns the latest cached health view from memory (zero I/O).
func (h *healthState) source() live.Source {
	return func(ws string) (live.State, bool) {
		h.mu.Lock()
		st, ok := h.cur[ws]
		h.mu.Unlock()
		return st, ok
	}
}

func (a *App) signalHealth() {
	if a.healthWake != nil {
		select {
		case a.healthWake <- struct{}{}:
		default:
		}
	}
}

// runHealth periodically refreshes System Health in the background.
func (a *App) runHealth(ctx context.Context) {
	a.RefreshHealth(ctx)
	t := time.NewTicker(HealthInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.RefreshHealth(ctx)
		case <-a.healthWake:
			a.RefreshHealth(ctx)
		}
	}
}

// RefreshHealth computes System Health asynchronously for all active workspaces,
// sharing a single bounded 2s Store.Stats query per refresh cycle.
func (a *App) RefreshHealth(ctx context.Context) {
	ids := a.health.Workspaces()
	if len(ids) == 0 {
		return
	}
	now0 := time.Now().UTC()
	a.health.cpuMu.Lock()
	proc := readProcess(&a.health.cpu, now0)
	a.health.cpuMu.Unlock()
	sh := sharedHealth{sqlite: map[string]any{}, process: proc}
	if a.Store != nil {
		qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if st, err := a.Store.Stats(qctx); err == nil {
			sh.sqlite["file"] = st
		} else {
			sh.sqlite["file"] = map[string]string{"error": "stats_unavailable"}
		}
		if w, err := a.Store.WALStatus(qctx); err == nil {
			sh.sqlite["wal"] = w
			sh.walOK = w.Level
		} else {
			sh.sqlite["wal"] = map[string]string{"error": "wal_status_unavailable"}
		}
		cancel()
		committed, failed := a.Store.WriteCounts()
		sh.sqlite["writes"] = map[string]int64{"committed": committed, "failed": failed}
	}
	if ctx.Err() != nil {
		return
	}
	now := time.Now().UTC()
	next := make(map[string]live.State, len(ids))
	for _, ws := range ids {
		body := a.computeHealth(ws, now, sh)
		b, err := json.Marshal(body)
		if err != nil {
			continue
		}
		next[ws] = live.State{ComputedAt: body.ComputedAt, ValidUntil: now.Add(3 * HealthInterval), Full: b, Redacted: b}
	}
	a.health.mu.Lock()
	if a.health.cur == nil {
		a.health.cur = map[string]live.State{}
	}
	active := make(map[string]bool, len(a.health.workspaces))
	for _, id := range a.health.workspaces {
		active[id] = true
	}
	for _, ws := range ids {
		st, ok := next[ws]
		if ok && active[ws] {
			a.health.ver++
			st.Version = a.health.ver
			a.health.cur[ws] = st
		}
	}
	a.health.mu.Unlock()
}

func (a *App) computeHealth(ws string, now time.Time, sh sharedHealth) healthBody {
	hb := healthBody{ComputedAt: timefmt.Format(now), Domains: map[string]latency{}, Components: map[string]any{}, Capabilities: map[string]any{},
		ComponentStates: map[string]componentState{}, Process: sh.process,
		Notes: []string{"latencies are separate measurements and are never added together", "null means not measured or not applicable, never zero"}}
	age := func(computed string) *float64 {
		if t := parseStamp(computed); !t.IsZero() {
			return f(float64(now.Sub(t).Microseconds()) / 1000)
		}
		return nil
	}
	if a.Snapshots != nil {
		if snap, err := a.Snapshots.Get(ws); err == nil {
			hb.Domains[live.DomainInventory] = latency{Available: true, PublicationAgeMs: age(snap.GeneratedAt), Expired: !now.Before(parseStamp(snap.ExpiresAt))}
		} else {
			hb.Domains[live.DomainInventory] = latency{}
		}
	}
	if a.Infra != nil {
		if v, ok := a.Infra.Get(ws, true); ok {
			s := v.Snapshot
			l := latency{Available: true, ComputeMs: f(s.BuildMillis), PublicationAgeMs: age(s.BuiltAt), Expired: v.Freshness == "stale"}
			if b, src := parseStamp(s.BuiltAt), parseStamp(s.SourceAt); !b.IsZero() && !src.IsZero() {
				l.SourceLagMs = f(float64(b.Sub(src).Microseconds()) / 1000)
			}
			hb.Domains[live.DomainInfra] = l
		} else {
			hb.Domains[live.DomainInfra] = latency{}
		}
		refreshes, failures := a.Infra.Counters()
		hb.Components["infra_runtime"] = map[string]int64{"refreshes": refreshes, "failures": failures}
	}
	if a.Ping != nil {
		if v, ok := a.Ping.Get(ws); ok {
			l := latency{Available: true, ComputeMs: f(v.ComputeMs), PublicationAgeMs: age(v.ComputedAt), Expired: v.Expired(now)}
			// Source lag: computation time minus the newest probe sample.
			var newest time.Time
			for _, t := range v.Targets {
				if t.SampleAt != nil {
					if s := parseStamp(*t.SampleAt); s.After(newest) {
						newest = s
					}
				}
			}
			if c := parseStamp(v.ComputedAt); !newest.IsZero() && !c.IsZero() {
				l.SourceLagMs = f(float64(c.Sub(newest).Microseconds()) / 1000)
			}
			hb.Domains[live.DomainPing] = l
			hb.Components["prometheus_ping_sources"] = v.SourceErrors
		} else {
			hb.Domains[live.DomainPing] = latency{}
		}
		hb.Components["ping_runtime"] = a.Ping.Stats()
	}
	if a.Players != nil {
		if p, ok := a.Players.Get(ws); ok {
			hb.Domains[live.DomainPlayers] = latency{Available: true, ComputeMs: f(p.ComputeMs), PublicationAgeMs: age(p.ComputedAt), Expired: p.Expired(now)}
		} else {
			hb.Domains[live.DomainPlayers] = latency{}
		}
		hb.Components["player_publication"] = a.Players.PublicationStatuses()
		// Failed removals of player target files, retried every refresh.
		hb.Components["player_pending_revokes"] = a.Players.PendingRevokes()
		hb.Components["player_window_sync_pending"] = a.Players.WindowSyncPending()
	}
	if a.Topology != nil {
		if p, ok := a.Topology.Get(ws); ok {
			hb.Domains[live.DomainTopology] = latency{Available: true, ComputeMs: f(p.ComputeMs), PublicationAgeMs: age(p.ComputedAt), Expired: p.Expired(now)}
		} else {
			hb.Domains[live.DomainTopology] = latency{}
		}
		if e := a.Topology.LastError(ws); e != "" {
			hb.Components["topology_last_error"] = e
		}
	}
	if a.Collection != nil {
		st := a.Collection.Status()
		hb.Components["snmp_collection"] = map[string]any{"targets": st.Targets, "scheduler": st.Scheduler, "fdb_cache": st.FDB, "arp_cache": st.ARP}
	}
	if a.Live != nil {
		hb.Components["composer"] = a.Live.Stats()
	}
	if a.API != nil {
		st := a.API.SSEStats()
		hb.Delivery = &st
		hb.Components["http_api"] = a.API.HTTPStats()
	}
	hb.Components["sqlite"] = sh.sqlite
	if a.Metrics != nil {
		hb.Components["prometheus_query"] = a.Metrics.Counters()
	}
	if a.History != nil {
		hb.Components["ping_history"] = a.History.Stats()
	}
	hb.ComponentStates = componentStates(hb.Domains, map[string]bool{
		live.DomainInventory: a.Snapshots != nil, live.DomainInfra: a.Infra != nil, live.DomainPing: a.Ping != nil,
		live.DomainPlayers: a.Players != nil, live.DomainTopology: a.Topology != nil,
	}, a.Store != nil, sh.walOK)
	if a.Topology != nil && a.Topology.LastError(ws) != "" {
		hb.ComponentStates[live.DomainTopology] = componentState{State: "degraded", Reason: "last_refresh_failed"}
	}

	// Capabilities: what this process actually runs, nothing aspirational.
	playerDiscovery := "static_only"
	if a.Collection != nil {
		playerDiscovery = "arp_fdb"
	}
	hb.Capabilities["ping"] = a.Ping != nil
	hb.Capabilities["custom_ping_dns"] = a.Custom != nil
	hb.Capabilities["custom_ping_publication"] = a.Ping != nil && a.Config.MonitorCustomTargetDir != ""
	hb.Capabilities["player_discovery"] = playerDiscovery
	hb.Capabilities["player_target_publication"] = a.Players != nil && a.Config.MonitorPlayerTargetDir != ""
	hb.Capabilities["arp_source"] = a.Collection != nil
	hb.Capabilities["fdb_evidence"] = a.Collection != nil
	hb.Capabilities["topology"] = a.Topology != nil
	hb.Capabilities["infra"] = a.Infra != nil
	hb.Capabilities["deploy_mode"] = a.Config.EffectiveDeployMode()
	hb.Capabilities["notifications_enabled"] = a.Config.NotificationsEnabled
	hb.Capabilities["standalone_target_publication"] = (a.infraPingDir != nil || a.snmpTargetDir != nil)
	hb.Capabilities["ap_target_publication_v2"] = false
	hb.Capabilities["sse"] = a.Live != nil
	return hb
}

// componentStates derives each component's state from its own signal: a
// published, unexpired domain is ok; expired is stale; enabled without a
// publication is unknown; off is disabled. SQLite follows the WAL level.
func componentStates(domains map[string]latency, enabled map[string]bool, store bool, wal string) map[string]componentState {
	out := map[string]componentState{}
	for d, on := range enabled {
		l, has := domains[d]
		switch {
		case !on:
			out[d] = componentState{State: "disabled"}
		case !has || !l.Available:
			out[d] = componentState{State: "unknown", Reason: "not_yet_published"}
		case l.Expired:
			out[d] = componentState{State: "stale", Reason: "publication_expired"}
		default:
			out[d] = componentState{State: "ok"}
		}
	}
	switch {
	case !store:
		out["sqlite"] = componentState{State: "disabled"}
	case wal == "":
		out["sqlite"] = componentState{State: "unknown", Reason: "wal_status_unavailable"}
	case wal == "ok":
		out["sqlite"] = componentState{State: "ok"}
	default:
		out["sqlite"] = componentState{State: "degraded", Reason: "wal_" + wal}
	}
	return out
}
