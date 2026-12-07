package wsconfig_test

import (
	"encoding/json"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// V2.0-D (Owner 2026-12): the event layout and the order of the teams on
// the stage are decided on site, on every layout (5v5 and 6 teams too).
func TestPreflightStageLayoutAndTeamOrder(t *testing.T) {
	f := newFx(t)
	check := func(pf wsconfig.PreflightRecord, id string) (wsconfig.Check, bool) {
		for _, c := range pf.Checks {
			if c.ID == id {
				return c, true
			}
		}
		return wsconfig.Check{}, false
	}
	stage := func(layout string, groups any) json.RawMessage {
		return body(t, func(m map[string]any) {
			m["bigscreen"] = map[string]any{"layout": layout, "stage_groups": groups, "language": "zh-CN"}
		})
	}
	for _, c := range []struct {
		name   string
		layout string
		groups any
		ok     bool
		reason string
	}{
		{"5v5 default", "match-5v5", [][]int{}, true, ""},
		{"5v5 swapped", "match-5v5", [][]int{{2, 1}}, true, ""},
		{"6 teams reordered", "tournament-6", [][]int{{6, 5, 4}, {3, 2, 1}}, true, ""},
		{"233 reordered", "tournament-64-233", [][]int{{16, 15, 14, 13, 12, 11}, {10, 9, 8, 7, 6, 5}, {4, 3, 2, 1}}, true, ""},
		{"rows of another stage", "tournament-64-233", [][]int{{9, 10, 11, 12, 13, 14, 15, 16}, {1, 2, 3, 4, 5, 6, 7, 8}}, false, "stage_groups_layout_mismatch"},
		{"missing team", "tournament-6", [][]int{{1, 2, 3}, {4, 5, 7}}, false, "stage_groups_layout_mismatch"},
		{"unknown layout", "tournament-99", [][]int{}, false, "stage_layout_unknown"},
	} {
		_, pf := f.draftAndPreflight(t, stage(c.layout, c.groups))
		if c.ok {
			if bc, found := check(pf, "bigscreen"); !found || bc.Status != wsconfig.CheckPass {
				t.Errorf("%s: refused %+v", c.name, pf.Checks)
			}
			continue
		}
		failed := false
		for _, ch := range pf.Checks {
			if ch.Status == wsconfig.CheckFail && ch.Reason == c.reason {
				failed = true
			}
		}
		if !failed || pf.OK {
			t.Errorf("%s: want %s, got ok=%v %+v", c.name, c.reason, pf.OK, pf.Checks)
		}
	}

	// The seat runtime must use the same stage: a different layout or team
	// order is a warning (the screen still renders), not silently ignored.
	players := func(layout string, order []int) json.RawMessage {
		return body(t, func(m map[string]any) {
			m["bigscreen"] = map[string]any{"layout": "tournament-6", "stage_groups": [][]int{{6, 5, 4}, {3, 2, 1}}, "language": "zh-CN"}
			mon := map[string]any{"targets": []any{map[string]any{"job": "infra-core-ping", "address": "192.0.2.1", "name": "core"}}, "custom": map[string]any{},
				"players": map[string]any{"enabled": true, "layout": layout, "team_order": order}}
			raw, _ := json.Marshal(mon)
			m["monitor"] = json.RawMessage(raw)
		})
	}
	_, same := f.draftAndPreflight(t, players("tournament-6", []int{6, 5, 4, 3, 2, 1}))
	if c, found := check(same, "monitor.players.layout"); found {
		t.Fatalf("matching stage warned: %+v", c)
	}
	for name, b := range map[string]json.RawMessage{
		"other layout": players("tournament-64-2layer", nil),
		"other order":  players("tournament-6", []int{1, 2, 3, 4, 5, 6}),
	} {
		_, pf := f.draftAndPreflight(t, b)
		c, found := check(pf, "monitor.players.layout")
		if !found || c.Status != wsconfig.CheckWarn || c.Reason != "players_stage_mismatch" {
			t.Errorf("%s: want players_stage_mismatch warning, got %+v", name, pf.Checks)
		}
	}
}
