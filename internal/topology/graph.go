// Package topology is the backbone topology domain (B3-6): stable nodes
// (devices) and edges (links) with evidence validity, a change log with
// periodic checkpoints for replay, and the Inspector. AP devices are never
// nodes (V2.0: no AP positioning, no wireless topology).
package topology

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Bounds of one Workspace graph.
const (
	MaxNodes = 5000
	MaxEdges = 20000
)

// ErrTooLarge: the graph exceeds the bounds (nothing is recorded).
var ErrTooLarge = errors.New("topology_too_large")

// Node is one backbone device. Only structural facts: live status is an
// overlay of the published view, never logged.
type Node struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	Role          string `json:"role"`
	Name          string `json:"name"`
	IdentityState string `json:"identity_state"`
	Lifecycle     string `json:"lifecycle"`
}

// End is one end of an edge (stable device and port IDs).
type End struct {
	Device   string `json:"device_id"`
	Port     string `json:"port_id"`
	PortName string `json:"port_name"`
	// LAG is the stable port ID of the aggregate the port belongs to.
	LAG string `json:"lag_port_id,omitempty"`
}

// Edge validity: valid while at least one neighbour evidence (LLDP, CDP,
// manual) and the link itself are unexpired; expired evidence keeps the
// edge visible as expired until the link is retired, never as valid.
const (
	EvidenceValid   = "valid"
	EvidenceExpired = "expired"
)

// Edge is one backbone link.
type Edge struct {
	ID       string   `json:"id"`
	A        End      `json:"a"`
	B        End      `json:"b"`
	Sources  []string `json:"sources"`
	Validity string   `json:"validity"`
}

// Graph is the structural topology of a Workspace.
type Graph struct {
	Nodes map[string]Node `json:"nodes"`
	Edges map[string]Edge `json:"edges"`
}

// NewGraph returns an empty graph.
func NewGraph() Graph { return Graph{Nodes: map[string]Node{}, Edges: map[string]Edge{}} }

// Clone copies the graph.
func (g Graph) Clone() Graph {
	c := NewGraph()
	for k, v := range g.Nodes {
		c.Nodes[k] = v
	}
	for k, v := range g.Edges {
		v.Sources = append([]string(nil), v.Sources...)
		c.Edges[k] = v
	}
	return c
}

type canonical struct {
	Nodes []Node `json:"nodes"`
	Edges []Edge `json:"edges"`
}

func (g Graph) canonical() canonical {
	c := canonical{Nodes: make([]Node, 0, len(g.Nodes)), Edges: make([]Edge, 0, len(g.Edges))}
	for _, n := range g.Nodes {
		c.Nodes = append(c.Nodes, n)
	}
	for _, e := range g.Edges {
		c.Edges = append(c.Edges, e)
	}
	sort.Slice(c.Nodes, func(i, j int) bool { return c.Nodes[i].ID < c.Nodes[j].ID })
	sort.Slice(c.Edges, func(i, j int) bool { return c.Edges[i].ID < c.Edges[j].ID })
	return c
}

// Encode is the canonical body (sorted) and its SHA-256.
func (g Graph) Encode() ([]byte, string, error) {
	b, err := json.Marshal(g.canonical())
	if err != nil {
		return nil, "", err
	}
	s := sha256.Sum256(b)
	return b, hex.EncodeToString(s[:]), nil
}

func decode(body []byte) (Graph, error) {
	var c canonical
	if err := json.Unmarshal(body, &c); err != nil {
		return Graph{}, err
	}
	g := NewGraph()
	for _, n := range c.Nodes {
		g.Nodes[n.ID] = n
	}
	for _, e := range c.Edges {
		g.Edges[e.ID] = e
	}
	return g, nil
}

// Load reads the backbone graph of ws as of now in one read transaction:
// non-retired devices other than APs, active links between them with the
// validity of their evidence, and LAG membership of their ports.
func Load(ctx context.Context, tx *sql.Tx, ws string, now time.Time) (Graph, error) {
	g := NewGraph()
	rows, err := tx.QueryContext(ctx, `SELECT id, kind, role, display_name, identity_state, lifecycle FROM devices
		WHERE workspace_id=? AND lifecycle <> 'retired' AND kind <> 'ap' AND role <> 'ap' ORDER BY id LIMIT ?`, ws, MaxNodes+1)
	if err != nil {
		return g, err
	}
	for rows.Next() {
		var n Node
		if err := rows.Scan(&n.ID, &n.Kind, &n.Role, &n.Name, &n.IdentityState, &n.Lifecycle); err != nil {
			rows.Close()
			return g, err
		}
		g.Nodes[n.ID] = n
	}
	if err := rows.Close(); err != nil {
		return g, err
	}
	if len(g.Nodes) > MaxNodes {
		return g, ErrTooLarge
	}
	lags := map[string]string{}
	lr, err := tx.QueryContext(ctx, `SELECT member_port_id, lag_port_id FROM lag_members WHERE workspace_id=? AND valid_to IS NULL`, ws)
	if err != nil {
		return g, err
	}
	for lr.Next() {
		var m, l string
		if err := lr.Scan(&m, &l); err != nil {
			lr.Close()
			return g, err
		}
		lags[m] = l
	}
	if err := lr.Close(); err != nil {
		return g, err
	}
	ts := timefmt.Format(now)
	er, err := tx.QueryContext(ctx, `SELECT l.id, l.a_device_id, l.a_port_id, pa.display_name, l.b_device_id, l.b_port_id, pb.display_name, l.expires_at,
			(SELECT group_concat(DISTINCT source) FROM link_evidence e WHERE e.workspace_id=l.workspace_id AND e.link_id=l.id AND e.expires_at > ?),
			(SELECT group_concat(DISTINCT source) FROM link_evidence e WHERE e.workspace_id=l.workspace_id AND e.link_id=l.id)
		FROM links l
		JOIN ports pa ON pa.workspace_id=l.workspace_id AND pa.device_id=l.a_device_id AND pa.id=l.a_port_id AND pa.state='present'
		JOIN ports pb ON pb.workspace_id=l.workspace_id AND pb.device_id=l.b_device_id AND pb.id=l.b_port_id AND pb.state='present'
		WHERE l.workspace_id=? AND l.state='active' ORDER BY l.id LIMIT ?`, ts, ws, MaxEdges+1)
	if err != nil {
		return g, err
	}
	defer er.Close()
	n := 0
	for er.Next() {
		var e Edge
		var exp string
		var valid, all sql.NullString
		if err := er.Scan(&e.ID, &e.A.Device, &e.A.Port, &e.A.PortName, &e.B.Device, &e.B.Port, &e.B.PortName, &exp, &valid, &all); err != nil {
			return g, err
		}
		if n++; n > MaxEdges {
			return g, ErrTooLarge
		}
		if _, ok := g.Nodes[e.A.Device]; !ok {
			continue // an AP or retired end: not a backbone edge
		}
		if _, ok := g.Nodes[e.B.Device]; !ok {
			continue
		}
		e.A.LAG, e.B.LAG = lags[e.A.Port], lags[e.B.Port]
		e.Validity = EvidenceExpired
		e.Sources = splitSorted(all.String)
		if valid.Valid && valid.String != "" && exp > ts {
			e.Validity = EvidenceValid
			e.Sources = splitSorted(valid.String)
		}
		g.Edges[e.ID] = e
	}
	return g, er.Err()
}

func splitSorted(s string) []string {
	out := []string{}
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == ',' {
			if i > start {
				out = append(out, s[start:i])
			}
			start = i + 1
		}
	}
	sort.Strings(out)
	return out
}
