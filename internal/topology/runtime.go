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
	"net/url"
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
	Workspace        string `json:"workspace_id"`
	Version          int64  `json:"version"`
	ConfigGeneration int64  `json:"config_generation"`
	Seq              int64  `json:"seq"`
	ComputedAt       string `json:"computed_at"`
	ValidUntil       string `json:"valid_until"`
	// StatusValidUntil: node statuses from Ping are current trusted health
	// only until this time (B3-R2-4); later they are stale.
	StatusValidUntil *string    `json:"status_valid_until,omitempty"`
	Nodes            []NodeView `json:"nodes"`
	Edges            []Edge     `json:"edges"`
	PingVersion      int64      `json:"ping_version"`
	// ComputeMs: load, record and build wall time.
	ComputeMs float64 `json:"compute_ms"`

	validUntil     time.Time
	statusUntil    time.Time
	byNode         map[string]int
	pingTargets    map[string][]ping.Result
	meta           map[string]nodeMeta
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
//
// The node statuses taken from Ping expire at StatusValidUntil (B3-R2-4),
// possibly before the structure: the view as a whole is then expired.
func (p *Published) Expired(now time.Time) bool { return !now.Before(p.ValidUntilTime()) }

// ValidUntilTime is the fixed validity.
func (p *Published) ValidUntilTime() time.Time {
	if !p.statusUntil.IsZero() && p.statusUntil.Before(p.validUntil) {
		return p.statusUntil
	}
	return p.validUntil
}

// RedactKey is the token key of the view.
func (p *Published) RedactKey() []byte { return p.redactKey }

// InspectorPort is one present port on an inspected device.
type InspectorPort struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	State string `json:"state"`
	LAG   string `json:"lag_port_id,omitempty"`
	// B3-R06 detail (loaded at refresh; see inspector.go).
	Members     []string        `json:"lag_members,omitempty"`
	Index       *IndexWindow    `json:"if_index"`
	Component   *PortComponent  `json:"component,omitempty"`
	Bindings    []PortBinding   `json:"bindings,omitempty"`
	Operational PortOperational `json:"operational"`
	// Live are the current counter values (C9): rates, error and discard
	// rates with explicit validity; null when the port was not measured.
	Live    *infra.PortMetrics `json:"live"`
	History []HistoryLink      `json:"history,omitempty"`
}

type nodeMeta struct {
	ManagementAddresses []string
	Serial              string
	ChassisID           string
	SysObjectID         string
	Ports               []InspectorPort
	Components          []DeviceComponent
	Freshness           *Freshness
	Infra               *InfraExcerpt
}

// Inspector is the unified Inspector body of one node: the node, its
// edges with both ports, preloaded read-only metadata, and its Ping targets.
type Inspector struct {
	Node                NodeView        `json:"node"`
	Edges               []Edge          `json:"edges"`
	Neighbours          []Node          `json:"neighbours"`
	Ping                []ping.Result   `json:"ping"`
	ManagementAddresses []string        `json:"management_addresses,omitempty"`
	Serial              string          `json:"serial,omitempty"`
	ChassisID           string          `json:"chassis_id,omitempty"`
	SysObjectID         string          `json:"sys_object_id,omitempty"`
	Ports               []InspectorPort `json:"ports,omitempty"`
	// Components are the active stack members / modules (serials only
	// with identity values); Freshness the latest accepted collection;
	// Infra the device's part of the B2 snapshot; History the read-only
	// history queries of the device.
	Components []DeviceComponent `json:"components"`
	Freshness  *Freshness        `json:"freshness"`
	Infra      *InfraExcerpt     `json:"infra"`
	History    []HistoryLink     `json:"history"`
	Seq        int64             `json:"seq"`
	Version    int64             `json:"version"`
	ComputedAt string            `json:"computed_at"`
	ValidUntil string            `json:"valid_until"`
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
	if m, ok := p.meta[id]; ok {
		if len(m.ManagementAddresses) > 0 {
			in.ManagementAddresses = append([]string(nil), m.ManagementAddresses...)
		}
		in.SysObjectID = m.SysObjectID
		if len(m.Ports) > 0 {
			in.Ports = append([]InspectorPort(nil), m.Ports...)
		}
		if identityValues {
			in.Serial = m.Serial
			in.ChassisID = m.ChassisID
		}
		for _, c := range m.Components {
			if !identityValues {
				c.Serial = ""
			}
			in.Components = append(in.Components, c)
		}
		in.Freshness, in.Infra = m.Freshness, m.Infra
	}
	if in.Components == nil {
		in.Components = []DeviceComponent{}
	}
	in.History = []HistoryLink{{Template: "device_scrape_up", Path: metricPath("device_scrape_up", p.Workspace, id, "")}}
	for _, t := range in.Ping {
		in.History = append(in.History, HistoryLink{Template: "ping_history",
			Path: "/api/v2/workspaces/" + url.PathEscape(p.Workspace) + "/ping/history?" + url.Values{"target": {t.Key}, "range": {"1h"}}.Encode()})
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
	ARP      ARPLookup
	FDB      FDBLookup
	// Infra is the B2 snapshot the Inspector excerpts (optional).
	Infra InfraSource
	// PortMetrics reads the port counters at each refresh (optional, C9).
	PortMetrics PortMetricsSource
	Now         func() time.Time
	Logger      *slog.Logger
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
		if !now.Before(st.next) || r.statusDue(ws, st, now) {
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

// statusLead is how long before the node statuses expire a newer Ping
// view triggers a refresh.
const statusLead = 3 * time.Second

// statusDue reports whether the published node statuses (from Ping, valid
// for about one Ping freshness age) expire before the next structural
// refresh while Ping has published newer results: the view is rebuilt
// then, so it does not lapse into expired between structural refreshes
// (V2.0-D). r.mu is held.
func (r *Runtime) statusDue(ws string, st *wsState, now time.Time) bool {
	if r.Ping == nil || st.cur == nil || st.cur.statusUntil.IsZero() || now.Before(st.cur.statusUntil.Add(-statusLead)) || !st.cur.statusUntil.Before(st.next) {
		return false
	}
	pv, ok := r.Ping.Get(ws)
	return ok && pv.Version > st.cur.PingVersion
}

func loadNodeMeta(ctx context.Context, tx *sql.Tx, ws string, g Graph, lags map[string]string) (map[string]nodeMeta, error) {
	out := make(map[string]nodeMeta, len(g.Nodes))
	mr, err := tx.QueryContext(ctx, `SELECT device_id, address FROM management_addresses WHERE workspace_id=? AND valid_to IS NULL ORDER BY address`, ws)
	if err != nil {
		return nil, err
	}
	for mr.Next() {
		var devID, addr string
		if err := mr.Scan(&devID, &addr); err != nil {
			mr.Close()
			return nil, err
		}
		if _, ok := g.Nodes[devID]; !ok {
			continue
		}
		m := out[devID]
		m.ManagementAddresses = append(m.ManagementAddresses, addr)
		out[devID] = m
	}
	if err := mr.Close(); err != nil {
		return nil, err
	}

	evr, err := tx.QueryContext(ctx, `SELECT device_id, kind, value FROM device_evidence
		WHERE workspace_id=? AND valid_to IS NULL AND kind IN ('serial', 'chassis_id', 'sys_object_id')
		ORDER BY CASE WHEN confidence='strong' THEN 0 ELSE 1 END, valid_from DESC`, ws)
	if err != nil {
		return nil, err
	}
	for evr.Next() {
		var devID, kind, val string
		if err := evr.Scan(&devID, &kind, &val); err != nil {
			evr.Close()
			return nil, err
		}
		if _, ok := g.Nodes[devID]; !ok {
			continue
		}
		m := out[devID]
		switch kind {
		case "serial":
			if m.Serial == "" {
				m.Serial = val
			}
		case "chassis_id":
			if m.ChassisID == "" {
				m.ChassisID = val
			}
		case "sys_object_id":
			if m.SysObjectID == "" {
				m.SysObjectID = val
			}
		}
		out[devID] = m
	}
	if err := evr.Close(); err != nil {
		return nil, err
	}

	pr, err := tx.QueryContext(ctx, `SELECT device_id, id, display_name, kind, state FROM ports
		WHERE workspace_id=? AND state='present' ORDER BY name_key, id`, ws)
	if err != nil {
		return nil, err
	}
	defer pr.Close()
	for pr.Next() {
		var devID string
		var p InspectorPort
		if err := pr.Scan(&devID, &p.ID, &p.Name, &p.Kind, &p.State); err != nil {
			return nil, err
		}
		if _, ok := g.Nodes[devID]; !ok {
			continue
		}
		p.LAG = lags[p.ID]
		m := out[devID]
		m.Ports = append(m.Ports, p)
		out[devID] = m
	}
	return out, pr.Err()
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
	var meta map[string]nodeMeta
	var serverAddrs map[string][]string
	var swPorts map[string]SwitchPortRef
	err := r.Store.Read(ctx, func(tx *sql.Tx) error {
		var err error
		g, err = Load(ctx, tx, ws, now)
		if err != nil {
			return err
		}
		lags := map[string]string{}
		lr, err := tx.QueryContext(ctx, `SELECT member_port_id, lag_port_id FROM lag_members WHERE workspace_id=? AND valid_to IS NULL`, ws)
		if err != nil {
			return err
		}
		for lr.Next() {
			var m, l string
			if err := lr.Scan(&m, &l); err != nil {
				lr.Close()
				return err
			}
			lags[m] = l
		}
		if err := lr.Close(); err != nil {
			return err
		}
		if meta, err = loadNodeMeta(ctx, tx, ws, g, lags); err != nil {
			return err
		}
		if err = loadInspectorDetail(ctx, tx, ws, g, meta, lags); err != nil {
			return err
		}
		serverAddrs, swPorts, err = loadAttachIndex(ctx, tx, ws, g, lags)
		return err
	})
	if err == nil {
		var snap *infra.Snapshot
		if r.Infra != nil {
			snap, _ = r.Infra(ws)
		}
		applyInfra(ws, meta, snap)
		if r.PortMetrics != nil {
			if perr := applyPortMetrics(ctx, ws, r.PortMetrics, meta, now); perr != nil && r.Logger != nil {
				r.Logger.Warn("topology port metrics unavailable", "workspace", ws, "error", perr.Error())
			}
		}
	}
	if err == nil && r.ARP != nil && r.FDB != nil && len(serverAddrs) > 0 {
		if aerr := AttachServers(ctx, ws, g, serverAddrs, swPorts, r.ARP, r.FDB, now); aerr != nil && r.Logger != nil {
			r.Logger.Warn("topology server attach failed", "workspace", ws, "error", aerr.Error())
		}
	}
	fence := func() bool {
		r.mu.Lock()
		cur := r.ws[ws]
		ok := cur != nil && cur.gen == gen
		r.mu.Unlock()
		return ok
	}
	var res Result
	if err == nil {
		res, err = r.Recorder.RecordFenced(ctx, ws, g, now, fence)
	}
	if errors.Is(err, ErrFenced) {
		return nil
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
		pingTargets: map[string][]ping.Result{}, meta: meta, Edges: []Edge{}, Nodes: []NodeView{}}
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
			// Results past their validity are not current health
			// (B3-R2-4); node status validity is the earliest
			// validity of the results still current.
			var statusVU time.Time
			for _, t := range ping.ExpireResults(pv.Targets, pv.ValidUntilTime(), now) {
				if t.DeviceID != "" && t.State != ping.StateExpired && t.ValidUntil != nil {
					if vu, err := timefmt.Parse(*t.ValidUntil); err == nil && (statusVU.IsZero() || vu.Before(statusVU)) {
						statusVU = vu
					}
				}
				if t.State == ping.StateExpired {
					t.State, t.Reason = "stale", "ping_expired"
				}
				if t.DeviceID != "" {
					p.pingTargets[t.DeviceID] = append(p.pingTargets[t.DeviceID], t)
				}
			}
			if !statusVU.IsZero() {
				p.statusUntil = statusVU
				vs := timefmt.Format(statusVU)
				p.StatusValidUntil = &vs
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
