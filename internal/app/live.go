package app

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/live"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// versionCache serialises a domain's view once per version (a compose tick
// never re-marshals an unchanged view).
type versionCache struct {
	mu sync.Mutex
	m  map[string]live.State
}

func (c *versionCache) get(ws string, version, gen int64, build func() (live.State, bool)) (live.State, bool) {
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]live.State{}
	}
	if st, ok := c.m[ws]; ok && st.Version == version && st.ConfigGeneration == gen {
		c.mu.Unlock()
		return st, true
	}
	c.mu.Unlock()
	st, ok := build()
	if ok {
		c.mu.Lock()
		c.m[ws] = st
		c.mu.Unlock()
	}
	return st, ok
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
	var invC, infraC versionCache
	src[live.DomainInventory] = func(ws string) (live.State, bool) {
		snap, err := a.Snapshots.Get(ws)
		if err != nil {
			return live.State{}, false
		}
		return invC.get(ws, int64(snap.Version), snap.StateRevision, func() (live.State, bool) {
			b, err := json.Marshal(snap)
			if err != nil {
				return live.State{}, false
			}
			// The inventory snapshot is already the snapshot.read view.
			return live.State{Version: int64(snap.Version), ConfigGeneration: snap.StateRevision, ComputedAt: snap.GeneratedAt,
				ValidUntil: parseStamp(snap.ExpiresAt), Full: b, Redacted: b}, true
		})
	}
	if a.Infra != nil {
		src[live.DomainInfra] = func(ws string) (live.State, bool) {
			full, ok := a.Infra.Get(ws, true)
			if !ok {
				return live.State{}, false
			}
			s := full.Snapshot
			return infraC.get(ws, s.Sequence, s.ConfigGeneration, func() (live.State, bool) {
				red, ok := a.Infra.Get(ws, false)
				if !ok {
					return live.State{}, false
				}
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
	if a.Ping != nil {
		src[live.DomainPing] = func(ws string) (live.State, bool) {
			v, ok := a.Ping.Get(ws)
			if !ok {
				return live.State{}, false
			}
			return live.State{Version: v.Version, ConfigGeneration: v.ConfigGeneration, ComputedAt: v.ComputedAt, ValidUntil: v.ValidUntilTime(),
				Full: v.Body(true), Redacted: v.Body(false)}, true
		}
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
		src[live.DomainTopology] = func(ws string) (live.State, bool) {
			p, ok := a.Topology.Get(ws)
			if !ok {
				return live.State{}, false
			}
			return live.State{Version: p.Version, ConfigGeneration: p.ConfigGeneration, ComputedAt: p.ComputedAt, ValidUntil: p.ValidUntilTime(),
				Full: p.Body(true), Redacted: p.Body(false)}, true
		}
	}
	src[live.DomainHealth] = a.health.source(a)
	return src
}

// healthState is the System Health domain (B3-9): recomputed at most every
// HealthInterval from in-memory component state (SQLite file statistics
// excepted), each recomputation a new version.
type healthState struct {
	mu   sync.Mutex
	ver  int64
	last map[string]time.Time
	cur  map[string]live.State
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
	Notes        []string           `json:"notes"`
}

func f(v float64) *float64 { return &v }

func (h *healthState) source(a *App) live.Source {
	return func(ws string) (live.State, bool) {
		now := time.Now()
		h.mu.Lock()
		if h.last == nil {
			h.last, h.cur = map[string]time.Time{}, map[string]live.State{}
		}
		if st, ok := h.cur[ws]; ok && now.Sub(h.last[ws]) < HealthInterval {
			h.mu.Unlock()
			return st, true
		}
		h.mu.Unlock()
		body := a.computeHealth(ws, now)
		b, err := json.Marshal(body)
		if err != nil {
			return live.State{}, false
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		h.ver++
		st := live.State{Version: h.ver, ComputedAt: body.ComputedAt, ValidUntil: now.Add(3 * HealthInterval), Full: b, Redacted: b}
		h.cur[ws], h.last[ws] = st, now
		return st, true
	}
}

func (a *App) computeHealth(ws string, now time.Time) healthBody {
	hb := healthBody{ComputedAt: timefmt.Format(now), Domains: map[string]latency{}, Components: map[string]any{}, Capabilities: map[string]any{},
		Notes: []string{"latencies are separate measurements and are never added together", "null means not measured or not applicable, never zero"}}
	age := func(computed string) *float64 {
		if t := parseStamp(computed); !t.IsZero() {
			return f(float64(now.Sub(t).Microseconds()) / 1000)
		}
		return nil
	}
	if snap, err := a.Snapshots.Get(ws); err == nil {
		hb.Domains[live.DomainInventory] = latency{Available: true, PublicationAgeMs: age(snap.GeneratedAt), Expired: !now.Before(parseStamp(snap.ExpiresAt))}
	} else {
		hb.Domains[live.DomainInventory] = latency{}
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
		if p, ok := a.Players.Get(ws); ok {
			hb.Domains[live.DomainPlayers] = latency{Available: true, ComputeMs: f(p.ComputeMs), PublicationAgeMs: age(p.ComputedAt), Expired: p.Expired(now)}
		} else {
			hb.Domains[live.DomainPlayers] = latency{}
		}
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
		hb.Components["snmp_collection"] = map[string]any{"targets": st.Targets, "scheduler": st.Scheduler, "fdb_cache": st.FDB}
	}
	if a.Live != nil {
		hb.Components["composer"] = a.Live.Stats()
	}
	if a.API != nil {
		st := a.API.SSEStats()
		hb.Delivery = &st
	}
	if st, err := a.Store.Stats(context.Background()); err == nil {
		hb.Components["sqlite"] = st
	} else {
		hb.Components["sqlite"] = map[string]string{"error": "stats_unavailable"}
	}
	// Capabilities: what this process actually runs, nothing aspirational.
	hb.Capabilities["ping"] = a.Ping != nil
	hb.Capabilities["custom_ping_dns"] = a.Custom != nil
	hb.Capabilities["custom_ping_publication"] = a.Ping != nil && a.Config.MonitorCustomTargetDir != ""
	hb.Capabilities["player_discovery"] = "static_only"
	hb.Capabilities["arp_source"] = false
	hb.Capabilities["fdb_evidence"] = a.Collection != nil
	hb.Capabilities["topology"] = a.Topology != nil
	hb.Capabilities["infra"] = a.Infra != nil
	hb.Capabilities["ap_target_publication_v2"] = false
	hb.Capabilities["sse"] = a.Live != nil
	return hb
}
