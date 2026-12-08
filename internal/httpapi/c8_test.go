package httpapi_test

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestC8Templates: Admin saves a Workspace's configuration as a template
// (secrets stripped, never runs, configuration read-only) and creates a
// disabled Workspace from it whose first configured revision is the
// template's; Operators cannot; a template cannot be enabled; a
// non-template cannot be instantiated; archive stays contract-only.
func TestC8Templates(t *testing.T) {
	e := setup(t)
	root, op := e.login("root"), e.login("oper")
	csrf := func(c *client) []string { return []string{"X-CSRF-Token", c.csrf} }
	base := "/api/v2/workspaces/demo/config"

	// Give demo a secret and a recognisable name.
	cfg := data(op.do("GET", base, nil, 200))["config"].(map[string]any)
	cfg["basics"] = map[string]any{"event_name": "Template source"}
	cfg["integrations"].(map[string]any)["unpoller"] = map[string]any{"enabled": true, "url": "https://unpoller.example",
		"username": "ro", "password": map[string]any{"$secret": map[string]any{"value": "PW-NEVER-COPIED"}}}
	d := data(op.do("POST", base+"/drafts", map[string]any{"expected_version": 0, "body": cfg}, 201, csrf(op)...))
	pf := data(op.do("POST", base+"/drafts/"+d["id"].(string)+"/preflight", nil, 200, csrf(op)...))
	op.do("POST", base+"/apply", map[string]any{"draft_id": d["id"], "preflight_id": pf["id"], "expected_revision": 1, "request_key": "c8-template-src"}, 202, csrf(op)...)
	e.exec.RunDue(ctx)
	e.exec.RunDue(ctx)

	req := map[string]any{"source": "demo", "id": "tmpl-cup", "name": "Cup template"}
	op.do("POST", "/api/v2/templates", req, 403, csrf(op)...)
	tmpl := data(root.do("POST", "/api/v2/templates", req, 201, csrf(root)...))
	if tmpl["lifecycle"] != "template" || tmpl["status"] != "inactive" {
		t.Fatalf("template: %v", tmpl)
	}
	tc := data(root.do("GET", "/api/v2/workspaces/tmpl-cup/config", nil, 200))
	raw, _ := json.Marshal(tc)
	if strings.Contains(string(raw), "PW-NEVER") || strings.Contains(string(raw), `"password"`) || !strings.Contains(string(raw), "Template source") {
		t.Fatalf("template config: %s", raw)
	}
	var sealed string
	e.store.Reader().QueryRow(`SELECT body FROM workspace_config WHERE workspace_id='tmpl-cup' ORDER BY revision DESC LIMIT 1`).Scan(&sealed)
	if strings.Contains(sealed, "$secret") {
		t.Fatal("template stores a secret")
	}
	// A template never runs and its configuration is read-only.
	root.do("POST", "/api/v2/workspaces/tmpl-cup/lifecycle/transitions", map[string]any{"to": "active", "expected_generation": 1}, 409, csrf(root)...)
	ro := root.do("POST", "/api/v2/workspaces/tmpl-cup/config/drafts", map[string]any{"expected_version": 0, "body": tc["config"]}, 409, csrf(root)...)
	if ro["error"].(map[string]any)["reason"] != "workspace_not_writable" {
		t.Fatalf("template draft: %v", ro)
	}

	root.do("POST", "/api/v2/workspaces/from-template", map[string]any{"source": "demo", "id": "x-1", "name": "X"}, 409, csrf(root)...)
	ws := data(root.do("POST", "/api/v2/workspaces/from-template", map[string]any{"source": "tmpl-cup", "id": "cup-2027", "name": "Cup 2027"}, 201, csrf(root)...))
	if ws["lifecycle"] != "disabled" || ws["config_revision"].(float64) != 2 {
		t.Fatalf("from template: %v", ws)
	}
	lc := data(root.do("GET", "/api/v2/workspaces/cup-2027/lifecycle", nil, 200))["lifecycle"].(map[string]any)
	if lc["template_of"] != "tmpl-cup" {
		t.Fatalf("template_of: %v", lc)
	}
	nc := data(root.do("GET", "/api/v2/workspaces/cup-2027/config", nil, 200))["config"].(map[string]any)
	if nc["basics"].(map[string]any)["event_name"] != "Template source" || nc["remote_ob"].(map[string]any)["source"] != "template" {
		t.Fatalf("instantiated config: %v", nc)
	}
	// The new Workspace is configured while disabled, independent of the
	// template.
	root.do("POST", "/api/v2/workspaces/cup-2027/config/drafts", map[string]any{"expected_version": 0, "body": nc}, 201, csrf(root)...)
	// Without a verified, drilled archive of the current generation,
	// cleanup of a Workspace with history reports the blocker.
	elig := data(root.do("GET", "/api/v2/workspaces/demo/lifecycle/eligibility", nil, 200))
	eraw, _ := json.Marshal(elig)
	if !strings.Contains(string(eraw), "archive_missing") {
		t.Fatalf("eligibility: %s", eraw)
	}
}
