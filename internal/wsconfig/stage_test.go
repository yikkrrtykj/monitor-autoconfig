package wsconfig_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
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

	// D-R03: with player monitoring on, the seat runtime must use the
	// event's stage. A different layout or team order fails pre-flight (so
	// Apply is refused); an unset order on either side is the layout's
	// physical default; an unset event layout is a warning (the screens
	// show "not configured").
	players := func(bsLayout string, bsGroups [][]int, layout string, order []int) json.RawMessage {
		return body(t, func(m map[string]any) {
			bsm := map[string]any{"layout": bsLayout, "language": "zh-CN"}
			if bsGroups != nil {
				bsm["stage_groups"] = bsGroups
			}
			m["bigscreen"] = bsm
			pl := map[string]any{"enabled": true, "layout": layout}
			if order != nil {
				pl["team_order"] = order
			}
			mon := map[string]any{"targets": []any{map[string]any{"job": "infra-core-ping", "address": "192.0.2.1", "name": "core"}}, "custom": map[string]any{},
				"players": pl}
			raw, _ := json.Marshal(mon)
			m["monitor"] = json.RawMessage(raw)
		})
	}
	custom := [][]int{{6, 5, 4}, {3, 2, 1}}
	for name, b := range map[string]json.RawMessage{
		"same order":         players("tournament-6", custom, "tournament-6", []int{6, 5, 4, 3, 2, 1}),
		"both default":       players("tournament-6", nil, "tournament-6", nil),
		"explicit default":   players("tournament-6", [][]int{{1, 2, 3}, {4, 5, 6}}, "tournament-6", nil),
		"default vs written": players("tournament-6", nil, "tournament-6", []int{1, 2, 3, 4, 5, 6}),
	} {
		_, pf := f.draftAndPreflight(t, b)
		if c, found := check(pf, "monitor.players.layout"); found {
			t.Errorf("%s: matching stage flagged: %+v", name, c)
		}
	}
	for name, b := range map[string]json.RawMessage{
		"other layout":            players("tournament-6", custom, "tournament-64-2layer", nil),
		"other order":             players("tournament-6", custom, "tournament-6", []int{1, 2, 3, 4, 5, 6}),
		"default screen, custom":  players("tournament-6", nil, "tournament-6", []int{6, 5, 4, 3, 2, 1}),
		"custom screen, default ": players("tournament-6", custom, "tournament-6", nil),
	} {
		id, pf := f.draftAndPreflight(t, b)
		c, found := check(pf, "monitor.players.layout")
		if !found || c.Status != wsconfig.CheckFail || c.Reason != "players_stage_mismatch" || pf.OK {
			t.Errorf("%s: want players_stage_mismatch failure, got ok=%v %+v", name, pf.OK, pf.Checks)
		}
		// Apply is refused with the failed pre-flight; nothing changes.
		if _, _, err := f.svc.Apply(context.Background(), f.g(), "ev", wsconfig.ApplyRequest{DraftID: id.ID, PreflightID: pf.ID, ExpectedRevision: 1, RequestKey: "req-dr03-" + strings.ReplaceAll(name, " ", "-")}); apperr.ReasonOf(err) != wsconfig.ReasonPreflightFailed {
			t.Errorf("%s: apply not refused: %v", name, err)
		}
	}
	_, unset := f.draftAndPreflight(t, players("", nil, "tournament-6", nil))
	if c, found := check(unset, "monitor.players.layout"); !found || c.Status != wsconfig.CheckWarn || c.Reason != "players_stage_unset" {
		t.Errorf("unset event layout: want players_stage_unset warning, got %+v", unset.Checks)
	}
}
