package topology

import (
	"encoding/json"
	"reflect"
	"sort"
)

// Change operations.
const (
	OpNodeUpsert = "node_upsert"
	OpNodeRemove = "node_remove"
	OpEdgeUpsert = "edge_upsert"
	OpEdgeRemove = "edge_remove"
)

// Change is one logged structural change.
type Change struct {
	Seq    int64           `json:"seq"`
	At     string          `json:"at"`
	Op     string          `json:"op"`
	Object string          `json:"object_id"`
	Body   json.RawMessage `json:"body"`
}

// Diff returns the changes turning prev into next, in a deterministic
// order: edges removed, nodes removed, nodes upserted, edges upserted (a
// replay never holds an edge whose end node is absent).
func Diff(prev, next Graph) ([]Change, error) {
	var out []Change
	add := func(op, id string, v any) error {
		b := []byte("{}")
		if v != nil {
			var err error
			if b, err = json.Marshal(v); err != nil {
				return err
			}
		}
		out = append(out, Change{Op: op, Object: id, Body: b})
		return nil
	}
	ids := func(m any) []string {
		var ks []string
		for _, k := range reflect.ValueOf(m).MapKeys() {
			ks = append(ks, k.String())
		}
		sort.Strings(ks)
		return ks
	}
	for _, id := range ids(prev.Edges) {
		if _, ok := next.Edges[id]; !ok {
			if err := add(OpEdgeRemove, id, nil); err != nil {
				return nil, err
			}
		}
	}
	for _, id := range ids(prev.Nodes) {
		if _, ok := next.Nodes[id]; !ok {
			if err := add(OpNodeRemove, id, nil); err != nil {
				return nil, err
			}
		}
	}
	for _, id := range ids(next.Nodes) {
		if p, ok := prev.Nodes[id]; !ok || p != next.Nodes[id] {
			if err := add(OpNodeUpsert, id, next.Nodes[id]); err != nil {
				return nil, err
			}
		}
	}
	for _, id := range ids(next.Edges) {
		if p, ok := prev.Edges[id]; !ok || !reflect.DeepEqual(p, next.Edges[id]) {
			if err := add(OpEdgeUpsert, id, next.Edges[id]); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// Apply applies one change to g.
func Apply(g Graph, c Change) error {
	switch c.Op {
	case OpNodeRemove:
		delete(g.Nodes, c.Object)
	case OpEdgeRemove:
		delete(g.Edges, c.Object)
	case OpNodeUpsert:
		var n Node
		if err := json.Unmarshal(c.Body, &n); err != nil {
			return err
		}
		g.Nodes[c.Object] = n
	case OpEdgeUpsert:
		var e Edge
		if err := json.Unmarshal(c.Body, &e); err != nil {
			return err
		}
		g.Edges[c.Object] = e
	}
	return nil
}
