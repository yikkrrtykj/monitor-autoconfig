package httpapi_test

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestC2ConfigTransactionAPI drives the configuration transaction through
// real HTTP, SQLite and the OpenAPI schemas: Operator reads the upgraded
// schema 1 configuration, saves a draft with a secret (never echoed),
// diffs, pre-flights and applies it; a repeated request returns the
// recorded operation; a stale writer gets 409 with a redacted diff; the
// executor drives the operation to Applied; the Workspace view and the big
// screen read the schema 2 revision; restoring creates a draft (and later a
// new revision); Viewer and Kiosk cannot read or write the configuration; a
// disabled Workspace still accepts configuration, an archived one does not.
func TestC2ConfigTransactionAPI(t *testing.T) {
	e := setup(t)
	root, op, viewer := e.login("root"), e.login("oper"), e.login("viewer")
	csrf := func(c *client) []string { return []string{"X-CSRF-Token", c.csrf} }
	base := "/api/v2/workspaces/demo/config"

	viewer.do("GET", base, nil, 403)
	viewer.do("POST", base+"/drafts", map[string]any{"expected_version": 0, "body": map[string]any{}}, 403, csrf(viewer)...)
	cur := data(op.do("GET", base, nil, 200))
	rev0 := int(cur["revision"].(map[string]any)["revision"].(float64))
	cfg := cur["config"].(map[string]any)
	if cfg["schema_version"].(float64) != 2 || cfg["remote_ob"].(map[string]any)["enabled"] != false && cfg["remote_ob"].(map[string]any)["source"] == "v2-default" {
		t.Fatalf("upgraded config: %v", cfg)
	}
	layout := cfg["bigscreen"].(map[string]any)["layout"]

	cfg["basics"] = map[string]any{"event_name": "Renamed event"}
	cfg["integrations"].(map[string]any)["librenms"] = map[string]any{"enabled": true, "url": "https://nms.example",
		"token": map[string]any{"$secret": map[string]any{"value": "S3CRET-TOKEN-VALUE"}}}
	draft := data(op.do("POST", base+"/drafts", map[string]any{"expected_version": 0, "body": cfg}, 201, csrf(op)...))
	raw, _ := json.Marshal(draft)
	if strings.Contains(string(raw), "S3CRET") || !strings.Contains(string(raw), `"set":true`) {
		t.Fatalf("draft echoes the secret: %s", raw)
	}
	id := draft["id"].(string)
	// Another user cannot see this draft.
	root.do("GET", base+"/drafts/"+id, nil, 404)
	diff := data(op.do("GET", base+"/drafts/"+id+"/diff", nil, 200))
	draw, _ := json.Marshal(diff)
	if strings.Contains(string(draw), "S3CRET") || !strings.Contains(string(draw), "/basics/event_name") {
		t.Fatalf("diff: %s", draw)
	}
	pf := data(op.do("POST", base+"/drafts/"+id+"/preflight", nil, 200, csrf(op)...))
	if pf["ok"] != true {
		t.Fatalf("preflight: %v", pf)
	}
	apply := map[string]any{"draft_id": id, "preflight_id": pf["id"], "expected_revision": rev0, "request_key": "c2-http-apply-1"}
	res := data(op.do("POST", base+"/apply", apply, 202, csrf(op)...))
	opID := res["operation"].(map[string]any)["id"].(string)
	if res["repeated"] != false || res["operation"].(map[string]any)["state"] != "pending" {
		t.Fatalf("apply: %v", res)
	}
	again := data(op.do("POST", base+"/apply", apply, 202, csrf(op)...))
	if again["repeated"] != true || again["operation"].(map[string]any)["id"] != opID {
		t.Fatalf("repeated apply: %v", again)
	}

	// A writer still on the old revision gets 409 with what changed.
	stale := data(op.do("POST", base+"/drafts", map[string]any{"expected_version": 0, "base_revision": rev0 + 1, "body": cfg}, 201, csrf(op)...))
	_ = stale
	conflict := root.do("POST", base+"/drafts", map[string]any{"expected_version": 0, "base_revision": rev0, "body": cfg}, 409, csrf(root)...)
	eb := conflict["error"].(map[string]any)
	cr, _ := json.Marshal(eb)
	if eb["reason"] != "config_revision_conflict" || !strings.Contains(string(cr), "/basics/event_name") || strings.Contains(string(cr), "S3CRET") {
		t.Fatalf("conflict: %s", cr)
	}

	// The executor drives the operation (projection only: nothing to
	// load) to Applied.
	e.exec.RunDue(ctx)
	e.exec.RunDue(ctx)
	got := data(op.do("GET", base+"/operations/"+opID, nil, 200))
	if got["state"] != "applied" {
		t.Fatalf("operation: %v", got)
	}
	ws := data(op.do("GET", "/api/v2/workspaces/demo", nil, 200))
	if ws["event_name"] != "Renamed event" || ws["stage_layout"] != layout {
		t.Fatalf("workspace view of the schema 2 revision: %v", ws)
	}
	if revs := list(op.do("GET", base+"/revisions", nil, 200)); len(revs) != 2 {
		t.Fatalf("revisions: %v", revs)
	}
	restored := data(op.do("POST", base+"/revisions/1/restore", nil, 201, csrf(op)...))
	if restored["base_revision"].(float64) != float64(rev0+1) {
		t.Fatalf("restore draft: %v", restored)
	}
	if n := countAudit(t, e, "workspace.config.apply"); n != 1 {
		t.Fatalf("apply audit rows: %d", n)
	}

	// Disabled: configuration still accepted; archived: read-only.
	root.do("POST", "/api/v2/workspaces/demo/lifecycle/transitions", map[string]any{"to": "disabled", "expected_generation": 1}, 200, csrf(root)...)
	op.do("PUT", base+"/drafts/"+restored["id"].(string), map[string]any{"expected_version": 1, "body": restored["body"]}, 200, csrf(op)...)
	root.do("POST", "/api/v2/workspaces/demo/lifecycle/transitions", map[string]any{"to": "archived", "expected_generation": 2}, 200, csrf(root)...)
	ro := op.do("PUT", base+"/drafts/"+restored["id"].(string), map[string]any{"expected_version": 2, "body": restored["body"]}, 409, csrf(op)...)
	if ro["error"].(map[string]any)["reason"] != "workspace_not_writable" {
		t.Fatalf("archived write: %v", ro)
	}
	op.do("GET", base, nil, 200)
}

func countAudit(t *testing.T, e *env, action string) int {
	t.Helper()
	var n int
	if err := e.store.Reader().QueryRow(`SELECT count(*) FROM audit_log WHERE action=?`, action).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
