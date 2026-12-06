package players

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// The layouts and team-order rules match V1 pages.js executed by node
// (tools/v2/gen_b3_layout_golden.js).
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
	n := 0
	for _, gl := range g.Layouts {
		l, ok := LayoutByID(gl.ID)
		if !ok || l.Kind != gl.Kind || l.TeamSize != gl.TeamSize || !reflect.DeepEqual(l.Teams, gl.Teams) || !reflect.DeepEqual(l.Groups, gl.Template) || l.Configurable != conf[gl.ID] {
			t.Fatalf("layout %s differs from V1: %+v", gl.ID, l)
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
	if n < 35 {
		t.Fatalf("only %d golden cases", n)
	}
	// Copies: a caller cannot change the catalogue.
	l, _ := LayoutByID("tournament-64-233")
	l.Groups[0][0] = 99
	if l2, _ := LayoutByID("tournament-64-233"); l2.Groups[0][0] != 11 {
		t.Fatal("layout catalogue mutated through a copy")
	}
}
