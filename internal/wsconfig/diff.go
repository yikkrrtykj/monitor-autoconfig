package wsconfig

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
)

// Change is one field-level difference. Secrets never carry a value: only
// whether they were set before and after.
type Change struct {
	Path    string `json:"path"`
	Section string `json:"section"`
	Op      string `json:"op"` // added, removed, changed
	Before  any    `json:"before,omitempty"`
	After   any    `json:"after,omitempty"`
	Secret  bool   `json:"secret,omitempty"`
	// BeforeSet / AfterSet are reported for secrets only.
	BeforeSet *bool `json:"before_set,omitempty"`
	AfterSet  *bool `json:"after_set,omitempty"`
}

// MaxChanges bounds a diff; the truncation is explicit.
const MaxChanges = 2000

// Diff is the field-level diff between two aggregates.
type Diff struct {
	Changes   []Change `json:"changes"`
	Sections  []string `json:"sections"`
	Truncated bool     `json:"truncated"`
	Total     int      `json:"total"`
}

// arrayKeys are the identity keys used to align arrays of objects so that
// inserting one element does not report every later element as changed.
var arrayKeys = []string{"id", "name", "address", "target", "isp", "workspace_id"}

// Compute returns the redacted diff from base to cand.
func Compute(base, cand Aggregate) (Diff, error) {
	bt, err := tree(base)
	if err != nil {
		return Diff{}, err
	}
	ct, err := tree(cand)
	if err != nil {
		return Diff{}, err
	}
	var out []Change
	walkDiff(bt, ct, "", &out)
	d := Diff{Total: len(out)}
	seen := map[string]bool{}
	for i := range out {
		out[i].Section = sectionOf(out[i].Path)
		if !seen[out[i].Section] {
			seen[out[i].Section] = true
		}
	}
	for _, s := range Sections {
		if seen[s] {
			d.Sections = append(d.Sections, s)
		}
	}
	if d.Sections == nil {
		d.Sections = []string{}
	}
	if len(out) > MaxChanges {
		out, d.Truncated = out[:MaxChanges], true
	}
	if out == nil {
		out = []Change{}
	}
	d.Changes = out
	return d, nil
}

func sectionOf(path string) string {
	if len(path) < 2 {
		return ""
	}
	for i := 1; i < len(path); i++ {
		if path[i] == '/' {
			return path[1:i]
		}
	}
	return path[1:]
}

func secretSet(v any) (bool, bool) {
	inner, ok := secretObject(v)
	if !ok {
		return false, false
	}
	var s Sealed
	if json.Unmarshal(inner, &s) == nil && s.Data != "" {
		return true, true
	}
	var r Redacted
	if json.Unmarshal(inner, &r) == nil {
		return r.Set, true
	}
	return false, true
}

func leaf(v any) any {
	if _, ok := secretObject(v); ok {
		return nil
	}
	switch v.(type) {
	case map[string]any, []any:
		return redactTree(v)
	}
	return v
}

// redactTree copies v with every secret replaced by its redacted form.
func redactTree(v any) any {
	raw, _ := json.Marshal(v)
	var c any
	_ = json.Unmarshal(raw, &c)
	out, _ := mapSecrets(c, "", func(_ string, inner json.RawMessage) (any, error) {
		set, _ := secretSet(secretWrap(json.RawMessage(inner)))
		return secretWrap(Redacted{Set: set}), nil
	})
	return out
}

func walkDiff(a, b any, path string, out *[]Change) {
	aSet, aSecret := secretSet(a)
	bSet, bSecret := secretSet(b)
	if aSecret || bSecret {
		if a == nil {
			aSet = false
		}
		if b == nil {
			bSet = false
		}
		if reflect.DeepEqual(a, b) {
			return
		}
		op := "changed"
		if a == nil {
			op = "added"
		} else if b == nil {
			op = "removed"
		}
		x, y := aSet, bSet
		*out = append(*out, Change{Path: path, Op: op, Secret: true, BeforeSet: &x, AfterSet: &y})
		return
	}
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok {
			break
		}
		keys := map[string]bool{}
		for k := range av {
			keys[k] = true
		}
		for k := range bv {
			keys[k] = true
		}
		ks := make([]string, 0, len(keys))
		for k := range keys {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			x, inA := av[k]
			y, inB := bv[k]
			p := path + "/" + escapeSeg(k)
			switch {
			case !inA:
				addLeaf(out, p, "added", nil, y)
			case !inB:
				addLeaf(out, p, "removed", x, nil)
			default:
				walkDiff(x, y, p, out)
			}
		}
		return
	case []any:
		bv, ok := b.([]any)
		if !ok {
			break
		}
		if key := commonKey(av, bv); key != "" {
			am, bm := keyed(av, key), keyed(bv, key)
			ids := map[string]bool{}
			for id := range am {
				ids[id] = true
			}
			for id := range bm {
				ids[id] = true
			}
			list := make([]string, 0, len(ids))
			for id := range ids {
				list = append(list, id)
			}
			sort.Strings(list)
			for _, id := range list {
				p := path + "/[" + key + "=" + escapeSeg(id) + "]"
				x, inA := am[id]
				y, inB := bm[id]
				switch {
				case !inA:
					addLeaf(out, p, "added", nil, y)
				case !inB:
					addLeaf(out, p, "removed", x, nil)
				default:
					walkDiff(x, y, p, out)
				}
			}
			return
		}
		n := len(av)
		if len(bv) > n {
			n = len(bv)
		}
		for i := 0; i < n; i++ {
			p := path + "/" + strconv.Itoa(i)
			switch {
			case i >= len(av):
				addLeaf(out, p, "added", nil, bv[i])
			case i >= len(bv):
				addLeaf(out, p, "removed", av[i], nil)
			default:
				walkDiff(av[i], bv[i], p, out)
			}
		}
		return
	}
	if !reflect.DeepEqual(a, b) {
		addLeaf(out, path, "changed", a, b)
	}
}

func addLeaf(out *[]Change, path, op string, before, after any) {
	if _, ok := secretObject(before); ok {
		walkDiff(before, after, path, out)
		return
	}
	if _, ok := secretObject(after); ok {
		walkDiff(before, after, path, out)
		return
	}
	*out = append(*out, Change{Path: path, Op: op, Before: leaf(before), After: leaf(after)})
}

// commonKey returns an identity key present, unique and scalar in every
// object element of both arrays, or "".
func commonKey(a, b []any) string {
	if len(a) == 0 && len(b) == 0 {
		return ""
	}
	for _, k := range arrayKeys {
		if uniqueKey(a, k) && uniqueKey(b, k) {
			return k
		}
	}
	return ""
}

func uniqueKey(list []any, k string) bool {
	seen := map[string]bool{}
	for _, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			return false
		}
		v, ok := m[k]
		if !ok {
			return false
		}
		s := fmt.Sprint(v)
		if _, scalar := v.(map[string]any); scalar || seen[s] {
			return false
		}
		seen[s] = true
	}
	return true
}

func keyed(list []any, k string) map[string]any {
	out := make(map[string]any, len(list))
	for _, e := range list {
		out[fmt.Sprint(e.(map[string]any)[k])] = e
	}
	return out
}
