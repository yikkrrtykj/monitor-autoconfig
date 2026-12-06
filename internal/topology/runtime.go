package topology

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Config is the "topology" section of a Workspace in the monitor file.
type Config struct {
	Enabled bool `json:"enabled"`
	// RefreshSeconds: structural refresh period (5-300, default 15).
	RefreshSeconds int `json:"refresh_seconds,omitempty"`
}

// Parse validates a raw "topology" section (empty: disabled).
func Parse(raw json.RawMessage) (Config, error) {
	var c Config
	if t := bytes.TrimSpace(raw); len(t) == 0 || string(t) == "null" {
		return c, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("topology: %w", err)
	}
	if dec.More() {
		return c, errors.New("topology: trailing data")
	}
	if c.RefreshSeconds == 0 {
		c.RefreshSeconds = 15
	}
	if c.RefreshSeconds < 5 || c.RefreshSeconds > 300 {
		return c, errors.New("topology: refresh_seconds out of range [5, 300]")
	}
	return c, nil
}

// PingSource is the published Ping state used as a live overlay.
type PingSource interface {
	Get(ws string) (*ping.View, bool)
}

// NodeView is a node with its live overlay.
type NodeView struct {
	Node
	// Status: worst Ping state of the device's targets (unknown when it
	// has none); never part of the change log.
	Status string `json:"status"`
	Degree int    `json:"degree"`
}

// Published is one immutable topology view.
type Published struct {
	Workspace        string     `json:"workspace_id"`
	Version          int64      `json:"version"`
	ConfigGeneration int64      `json:"config_generation"`
	Seq              int64      `json:"seq"`
	ComputedAt       string     `json:"computed_at"`
	ValidUntil       string     `json:"valid_until"`
	Nodes            []NodeView `json:"nodes"`
	Edges            []Edge     `json:"edges"`
	PingVersion      int64      `json:"ping_version"`
	// ComputeMs: load, record and build wall time.
	ComputeMs float64 `json:"compute_ms"`

	validUntil     time.Time
	byNode         map[string]int
	pingTargets    map[string][]ping.Result
	full, redacted json.RawMessage
	redactKey      []byte
}

// Body returns the serialised view.
func (p *Published) Body(identityValues bool) json.RawMessage {
	if identityValues {
		return p.full
	}
	return p.redacted
}

// Expired compares the fixed validity with now.
func (p *Published) Expired(now time.Time) bool { return !now.Before(p.validUntil) }

// ValidUntilTime is the fixed validity.
func (p *Published) ValidUntilTime() time.Time { return p.validUntil }

// RedactKey is the token key of the view.
func (p *Published) RedactKey() []byte { return p.redactKey }

// Inspector is the unified Inspector body of one node: the node, its
// edges with both ports, and its Ping targets (from the same publication).
type Inspector struct {
	Node       NodeView      `json:"node"`
	Edges      []Edge        `json:"edges"`
	Neighbours []Node        `json:"neighbours"`
	Ping       []ping.Result `json:"ping"`
	Seq        int64         `json:"seq"`
	Version    int64         `json:"version"`
	ComputedAt string        `json:"computed_at"`
	ValidUntil string        `json:"valid_until"`
}

// Inspect returns the Inspector body of a node (no I/O).
func (p *Published) Inspect(id string, identityValues bool) (json.RawMessage, bool) {
	i, ok := p.byNode[id]
	if !ok {
		return nil, false
	}
	in := Inspector{Node: p.Nodes[i], Edges: []Edge{}, Neighbours: []Node{}, Ping: p.pingTargets[id], Seq: p.Seq, Version: p.Version,
		ComputedAt: p.ComputedAt, ValidUntil: p.ValidUntil}
	if in.Ping == nil {
		in.Ping = []ping.Result{}
	}
	seen := map[string]bool{}
	for _, e := range p.Edges {
		if e.A.Device != id && e.B.Device != id {
			continue
		}
		in.Edges = append(in.Edges, e)
		other := e.B.Device
		if other == id {
			other = e.A.Device
		}
		if j, ok := p.byNode[other]; ok && !seen[other] {
			seen[other] = true
			in.Neighbours = append(in.Neighbours, p.Nodes[j].Node)
		}
	}
	body, err := json.Marshal(in)
	if err != nil {
		return nil, false
	}
	if !identityValues {
		if body, err = infra.Redact(body, p.redactKey); err != nil {
			return nil, false
		}
	}
	return body, true
}

type wsState struct {
	cfg  Config
	gen  int64
	cur  *Published
	ver  int64
	next time.Time
	err  string
}

// Runtime refreshes the topology of each enabled Workspace.
type Runtime struct {
	Store    *storage.Store
	Recorder *Recorder
	Ping     PingSource
	Now      func() time.Time
	Logger   *slog.Logger
	// RedactKey tokenises identity values for readers without them.
	RedactKey []byte

	mu  sync.Mutex
	ws  map[string]*wsState
	gen int64
}

func (r *Runtime) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Apply replaces the configurations.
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
			r.Recorder.Forget(ws)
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
		if st.cfg != c {
			st.cfg, st.gen, st.next = c, r.gen, time.Time{}
		}
	}
}

// Get returns the published view (no I/O).
func (r *Runtime) Get(ws string) (*Published, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st := r.ws[ws]; st != nil && st.cur != nil {
		return st.cur, true
	}
	return nil, false
}

// Enabled reports whether topology is configured for ws.
func (r *Runtime) Enabled(ws string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ws[ws] != nil
}

// LastError is the last refresh error of ws ("" when none).
func (r *Runtime) LastError(ws string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st := r.ws[ws]; st != nil {
		return st.err
	}
	return ""
}

// Refresh refreshes every Workspace that is due.
func (r *Runtime) Refresh(ctx context.Context) {
	now := r.now()
	r.mu.Lock()
	var due []string
	for ws, st := range r.ws {
		if !now.Before(st.next) {
			due = append(due, ws)
		}
	}
	r.mu.Unlock()
	sort.Strings(due)
	for _, ws := range due {
		if err := r.RefreshOne(ctx, ws); err != nil && r.Logger != nil {
			r.Logger.Warn("topology refresh failed", "workspace", ws, "error", err.Error())
		}
	}
}

// RefreshOne loads, records and publishes one Workspace.
func (r *Runtime) RefreshOne(ctx context.Context, ws string) error {
	r.mu.Lock()
	st := r.ws[ws]
	if st == nil {
		r.mu.Unlock()
		return nil
	}
	cfg, gen := st.cfg, st.gen
	r.mu.Unlock()
	now := r.now()
	began := time.Now()
	var g Graph
	err := r.Store.Read(ctx, func(tx *sql.Tx) error {
		var err error
		g, err = Load(ctx, tx, ws, now)
		return err
	})
	var res Result
	if err == nil {
		res, err = r.Recorder.Record(ctx, ws, g, now)
	}
	r.mu.Lock()
	if st = r.ws[ws]; st != nil && st.gen == gen {
		st.next = now.Add(time.Duration(cfg.RefreshSeconds) * time.Second)
		st.err = ""
		if err != nil {
			st.err = err.Error()
		}
	}
	r.mu.Unlock()
	if err != nil {
		return err
	}
	p := &Published{Workspace: ws, ConfigGeneration: gen, Seq: res.Seq, ComputedAt: timefmt.Format(now),
		validUntil: now.Add(3 * time.Duration(cfg.RefreshSeconds) * time.Second), byNode: map[string]int{},
		pingTargets: map[string][]ping.Result{}, Edges: []Edge{}, Nodes: []NodeView{}}
	p.ValidUntil = timefmt.Format(p.validUntil)
	c := g.canonical()
	p.Edges = append(p.Edges, c.Edges...)
	degree := map[string]int{}
	for _, e := range c.Edges {
		degree[e.A.Device]++
		degree[e.B.Device]++
	}
	if r.Ping != nil {
		if pv, ok := r.Ping.Get(ws); ok {
			p.PingVersion = pv.Version
			// Same tokens as the Ping view the overlay comes from.
			p.redactKey = pv.RedactKey()
			for _, t := range pv.Targets {
				if t.DeviceID != "" {
					p.pingTargets[t.DeviceID] = append(p.pingTargets[t.DeviceID], t)
				}
			}
		}
	}
	rank := map[string]int{"down": 0, "degraded": 1, "stale": 2, "unknown": 3, "up": 4}
	for i, n := range c.Nodes {
		status := "unknown"
		for j, t := range p.pingTargets[n.ID] {
			if j == 0 || rank[t.State] < rank[status] {
				status = t.State
			}
		}
		p.Nodes = append(p.Nodes, NodeView{Node: n, Status: status, Degree: degree[n.ID]})
		p.byNode[n.ID] = i
	}
	p.ComputeMs = float64(time.Since(began).Microseconds()) / 1000
	r.mu.Lock()
	if st = r.ws[ws]; st == nil || st.gen != gen {
		r.mu.Unlock()
		return nil
	}
	st.ver++
	p.Version = st.ver
	r.mu.Unlock()
	full, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if p.redactKey == nil {
		r.mu.Lock()
		if r.RedactKey == nil {
			r.RedactKey = make([]byte, 32)
			_, _ = rand.Read(r.RedactKey)
		}
		p.redactKey = r.RedactKey
		r.mu.Unlock()
	}
	red, err := infra.Redact(full, p.redactKey)
	if err != nil {
		return err
	}
	p.full, p.redacted = full, red
	r.mu.Lock()
	if st = r.ws[ws]; st != nil && st.gen == gen && (st.cur == nil || st.cur.Version < p.Version) {
		st.cur = p
	}
	r.mu.Unlock()
	return nil
}

// Run refreshes on tick until ctx ends.
func (r *Runtime) Run(ctx context.Context, tick time.Duration) {
	t := time.NewTicker(tick)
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
