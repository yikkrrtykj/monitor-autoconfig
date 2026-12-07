// Package players is the player and tournament domain (B3-5): stage
// layouts, seat targets and seat status. It reads published Ping results
// and classified FDB evidence; it never publishes targets (V1's
// generate-player-targets.py keeps owning player-ping until cut-over) and
// never reads wireless / AP data.
package players

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Layout is one stage layout of the V1 big screen (bigscreen/pages.js).
// Groups are the physical stage rows, front to back as V1 draws them.
type Layout struct {
	ID       string  `json:"id"`
	Kind     string  `json:"kind"`
	TeamSize int     `json:"team_size"`
	Teams    []int   `json:"teams"`
	Groups   [][]int `json:"groups"`
	// Configurable: the team order of this layout can be changed.
	Configurable bool `json:"configurable"`
}

func seq(from, to int) []int {
	out := make([]int, 0, to-from+1)
	for i := from; i <= to; i++ {
		out = append(out, i)
	}
	return out
}

// layouts mirrors pages.js (golden: fixtures/v2/b3-players/layout-golden.json)
// with two Owner decisions (2026-12, V2.0-D, Issue #180):
//   - tournament-6 is the 3-player squad event (Delta Force / Arena
//     Breakout): 6 teams × 3, V1 had 4;
//   - every layout's team order can be set: the stage and the order of the
//     teams on it are only known on site and differ per event (V1 allowed
//     it only on the three 64-player layouts).
var layouts = []Layout{
	{ID: "match-5v5", Kind: "match", TeamSize: 5, Teams: []int{1, 2}, Groups: [][]int{{1, 2}}, Configurable: true},
	{ID: "tournament-6", Kind: "tournament", TeamSize: 3, Teams: seq(1, 6), Groups: [][]int{{1, 2, 3}, {4, 5, 6}}, Configurable: true},
	{ID: "tournament-64-2layer", Kind: "tournament", TeamSize: 4, Teams: seq(1, 16), Groups: [][]int{seq(9, 16), seq(1, 8)}, Configurable: true},
	{ID: "tournament-64-233", Kind: "tournament", TeamSize: 4, Teams: seq(1, 16), Groups: [][]int{seq(11, 16), seq(5, 10), seq(1, 4)}, Configurable: true},
	{ID: "tournament-64-332", Kind: "tournament", TeamSize: 4, Teams: seq(1, 16), Groups: [][]int{seq(13, 16), seq(7, 12), seq(1, 6)}, Configurable: true},
}

// Layouts returns copies of all layouts.
func Layouts() []Layout {
	out := make([]Layout, len(layouts))
	for i, l := range layouts {
		out[i] = l.clone()
	}
	return out
}

// LayoutByID returns a copy of one layout.
func LayoutByID(id string) (Layout, bool) {
	for _, l := range layouts {
		if l.ID == id {
			return l.clone(), true
		}
	}
	return Layout{}, false
}

func (l Layout) clone() Layout {
	c := l
	c.Teams = append([]int(nil), l.Teams...)
	c.Groups = make([][]int, len(l.Groups))
	for i, g := range l.Groups {
		c.Groups[i] = append([]int(nil), g...)
	}
	return c
}

func (l Layout) defaultOrder() []int {
	var out []int
	for _, g := range l.Groups {
		out = append(out, g...)
	}
	return out
}

// jsNumber is V1's Number(team) for the JSON values a team order can hold
// (numbers and numeric strings); ok is false for anything else.
func jsNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case json.Number: // decoded with UseNumber (V1 import keeps integers exact)
		return jsNumber(string(x))
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, true
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil && !math.IsInf(f, 0)
	}
	return 0, false
}

// TeamOrder is V1's teamOrderForPage: a candidate order is used only on a
// configurable layout (all of them in V2) and only when it is a
// permutation of the layout's teams (same length, integers, same set);
// otherwise the default physical order is kept.
func (l Layout) TeamOrder(candidate []any) []int {
	fallback := l.defaultOrder()
	if !l.Configurable || candidate == nil || len(candidate) != len(fallback) {
		return fallback
	}
	norm := make([]int, len(candidate))
	for i, v := range candidate {
		f, ok := jsNumber(v)
		if !ok || f != math.Trunc(f) || math.Abs(f) > 1<<31 {
			return fallback
		}
		norm[i] = int(f)
	}
	a, b := append([]int(nil), norm...), append([]int(nil), fallback...)
	sort.Ints(a)
	sort.Ints(b)
	for i := range a {
		if a[i] != b[i] {
			return fallback
		}
	}
	return norm
}

// CheckRows reports whether rows are this layout's stage rows with the
// teams in another order: same row sizes, every team exactly once.
func (l Layout) CheckRows(rows [][]int) error {
	if len(rows) != len(l.Groups) {
		return fmt.Errorf("%s has %d stage rows, got %d", l.ID, len(l.Groups), len(rows))
	}
	want := map[int]bool{}
	for _, t := range l.Teams {
		want[t] = true
	}
	for i, r := range rows {
		if len(r) != len(l.Groups[i]) {
			return fmt.Errorf("%s row %d has %d teams, got %d", l.ID, i+1, len(l.Groups[i]), len(r))
		}
		for _, t := range r {
			if !want[t] {
				return fmt.Errorf("team %d is not a team of %s or appears twice", t, l.ID)
			}
			delete(want, t)
		}
	}
	return nil
}

// Rows is V1's groupsForPage: the order sliced by the template's row sizes
// (rows keep their physical position; only the teams in them move).
func (l Layout) Rows(candidate []any) [][]int {
	order := l.TeamOrder(candidate)
	out := make([][]int, len(l.Groups))
	off := 0
	for i, g := range l.Groups {
		out[i] = append([]int(nil), order[off:off+len(g)]...)
		off += len(g)
	}
	return out
}
