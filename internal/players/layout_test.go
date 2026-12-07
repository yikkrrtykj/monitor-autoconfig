package players

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// The layouts and team-order rules match V1 pages.js executed by node
// (tools/v2/gen_b3_layout_golden.js), except the Owner's V2 changes
// (layout.go): tournament-6 has 3 players per team and every layout's
// team order can be set. The golden stays V1's; the deltas are applied
// here explicitly and tested in TestV2TeamOrderOnEveryLayout.
func TestLayoutsMatchV1Golden(t *testing.T) {
	raw, err := os.ReadFile("../../fixtures/v2/b3-players/layout-golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Configurable []string `json:"configurable"`
		Layouts      []struct {
			ID       string  `json:"id"`
			Kind     string  `json:"kind"`
			TeamSize int     `json:"team_size"`
			Teams    []int   `json:"teams"`
			Template [][]int `json:"template"`
			Cases    []struct {
				Name   string  `json:"name"`
				Input  []any   `json:"input"`
				Order  []int   `json:"order"`
				Groups [][]int `json:"groups"`
			} `json:"cases"`
		} `json:"layouts"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Layouts) != len(layouts) {
		t.Fatalf("layouts: %d, V1 %d", len(layouts), len(g.Layouts))
	}
	conf := map[string]bool{}
	for _, id := range g.Configurable {
		conf[id] = true
	}
	v1Configurable := map[string]bool{}
	for id := range conf {
		v1Configurable[id] = true
	}
	// V2 deltas (Owner 2026-12).
	v2TeamSize := map[string]int{"tournament-6": 3}
	for _, gl := range g.Layouts {
		conf[gl.ID] = true
	}
	n := 0
	for _, gl := range g.Layouts {
		l, ok := LayoutByID(gl.ID)
		size := gl.TeamSize
		if v, ok := v2TeamSize[gl.ID]; ok {
			size = v
		}
		if !ok || l.Kind != gl.Kind || l.TeamSize != size || !reflect.DeepEqual(l.Teams, gl.Teams) || !reflect.DeepEqual(l.Groups, gl.Template) || l.Configurable != conf[gl.ID] {
			t.Fatalf("layout %s differs from V1: %+v", gl.ID, l)
		}
		if !v1Configurable[gl.ID] {
			// V1 ignored any order here; V2 accepts a valid permutation
			// (TestV2TeamOrderOnEveryLayout). Invalid inputs still fall back.
			continue
		}
		for _, c := range gl.Cases {
			n++
			if got := l.TeamOrder(c.Input); !reflect.DeepEqual(got, c.Order) {
				t.Errorf("%s/%s order %v, V1 %v", gl.ID, c.Name, got, c.Order)
			}
			if got := l.Rows(c.Input); !reflect.DeepEqual(got, c.Groups) {
				t.Errorf("%s/%s rows %v, V1 %v", gl.ID, c.Name, got, c.Groups)
			}
		}
	}
	if n < 20 {
		t.Fatalf("only %d golden cases", n)
	}
	// Copies: a caller cannot change the catalogue.
	l, _ := LayoutByID("tournament-64-233")
	l.Groups[0][0] = 99
	if l2, _ := LayoutByID("tournament-64-233"); l2.Groups[0][0] != 11 {
		t.Fatal("layout catalogue mutated through a copy")
	}
}

// Owner 2026-12: the order of the teams on the stage is decided on site,
// on every layout; invalid orders keep V1's fallback to the physical order.
func TestV2TeamOrderOnEveryLayout(t *testing.T) {
	cases := []struct {
		layout string
		input  []any
		order  []int
		rows   [][]int
	}{
		{"match-5v5", []any{2.0, 1.0}, []int{2, 1}, [][]int{{2, 1}}},
		{"match-5v5", []any{"2", "1"}, []int{2, 1}, [][]int{{2, 1}}},
		{"match-5v5", []any{2.0}, []int{1, 2}, [][]int{{1, 2}}},
		{"match-5v5", []any{2.0, 2.0}, []int{1, 2}, [][]int{{1, 2}}},
		{"tournament-6", []any{4.0, 5.0, 6.0, 1.0, 2.0, 3.0}, []int{4, 5, 6, 1, 2, 3}, [][]int{{4, 5, 6}, {1, 2, 3}}},
		{"tournament-6", []any{1.0, 2.0, 3.0, 4.0, 5.0, 7.0}, []int{1, 2, 3, 4, 5, 6}, [][]int{{1, 2, 3}, {4, 5, 6}}},
		{"tournament-6", []any{1.5, 2.0, 3.0, 4.0, 5.0, 6.0}, []int{1, 2, 3, 4, 5, 6}, [][]int{{1, 2, 3}, {4, 5, 6}}},
		{"tournament-6", nil, []int{1, 2, 3, 4, 5, 6}, [][]int{{1, 2, 3}, {4, 5, 6}}},
	}
	for _, c := range cases {
		l, ok := LayoutByID(c.layout)
		if !ok {
			t.Fatal(c.layout)
		}
		if got := l.TeamOrder(c.input); !reflect.DeepEqual(got, c.order) {
			t.Errorf("%s %v: order %v, want %v", c.layout, c.input, got, c.order)
		}
		if got := l.Rows(c.input); !reflect.DeepEqual(got, c.rows) {
			t.Errorf("%s %v: rows %v, want %v", c.layout, c.input, got, c.rows)
		}
	}
	if l, _ := LayoutByID("tournament-6"); l.TeamSize != 3 {
		t.Fatalf("tournament-6 team size %d, want 3", l.TeamSize)
	}
}

// V1 import decodes with UseNumber: json.Number team numbers are V1's
// Number(team) like any other numeric value.
func TestTeamOrderAcceptsJSONNumber(t *testing.T) {
	l, _ := LayoutByID("tournament-6")
	got := l.TeamOrder([]any{json.Number("6"), json.Number("5"), json.Number("4"), json.Number("3"), json.Number("2"), json.Number("1")})
	if !reflect.DeepEqual(got, []int{6, 5, 4, 3, 2, 1}) {
		t.Fatalf("json.Number order ignored: %v", got)
	}
}

func TestCheckRows(t *testing.T) {
	l, _ := LayoutByID("tournament-64-233")
	ok := [][]int{{16, 15, 14, 13, 12, 11}, {5, 6, 7, 8, 9, 10}, {4, 3, 2, 1}}
	if err := l.CheckRows(ok); err != nil {
		t.Fatalf("valid permutation refused: %v", err)
	}
	for name, rows := range map[string][][]int{
		"row count":   {{11, 12, 13, 14, 15, 16}, {1, 2, 3, 4, 5, 6, 7, 8, 9, 10}},
		"row size":    {{11, 12, 13, 14, 15}, {16, 5, 6, 7, 8, 9, 10}, {1, 2, 3, 4}},
		"duplicate":   {{11, 12, 13, 14, 15, 15}, {5, 6, 7, 8, 9, 10}, {1, 2, 3, 4}},
		"stranger":    {{11, 12, 13, 14, 15, 17}, {5, 6, 7, 8, 9, 10}, {1, 2, 3, 4}},
		"other stage": {{9, 10, 11, 12, 13, 14, 15, 16}, {1, 2, 3, 4, 5, 6, 7, 8}},
	} {
		if err := l.CheckRows(rows); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
