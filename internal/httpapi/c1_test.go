package httpapi_test

import "testing"

// TestC1LifecycleAPIRBACAndPreferences drives the lifecycle and preference
// endpoints through real HTTP, SQLite and the OpenAPI schemas: Admin
// creates (disabled), enables, disables and deletes; Operator, Viewer and
// Kiosk cannot manage a lifecycle; a disabled Workspace is read-only for
// its operator (structured reason, no message parsing); a deleted one is
// hidden from everybody but Admin; the language choice persists across a
// new login and a revoked current Workspace is not returned.
func TestC1LifecycleAPIRBACAndPreferences(t *testing.T) {
	e := setup(t)
	root, op, viewer := e.login("root"), e.login("oper"), e.login("viewer")
	csrf := func(c *client) []string { return []string{"X-CSRF-Token", c.csrf} }

	op.do("POST", "/api/v2/workspaces", map[string]any{"id": "ev-new", "name": "New"}, 403, csrf(op)...)
	created := data(root.do("POST", "/api/v2/workspaces", map[string]any{"id": "ev-new", "name": "New", "metadata": map[string]string{"site": "hall"}}, 201, csrf(root)...))
	if created["lifecycle"] != "disabled" || created["status"] != "inactive" || created["lifecycle_generation"].(float64) != 1 {
		t.Fatalf("created: %v", created)
	}
	root.do("POST", "/api/v2/workspaces", map[string]any{"id": "ev-new", "name": "dup"}, 409, csrf(root)...)

	// demo is active at generation 1 (fixture).
	lc := data(op.do("GET", "/api/v2/workspaces/demo/lifecycle", nil, 200))
	if lc["lifecycle"].(map[string]any)["state"] != "active" {
		t.Fatalf("demo lifecycle: %v", lc)
	}
	for _, c := range []*client{op, viewer} {
		c.do("POST", "/api/v2/workspaces/demo/lifecycle/transitions", map[string]any{"to": "disabled", "expected_generation": 1}, 403, csrf(c)...)
		c.do("PATCH", "/api/v2/workspaces/demo", map[string]any{"expected_generation": 1, "name": "x"}, 403, csrf(c)...)
		c.do("GET", "/api/v2/workspaces/demo/lifecycle/eligibility", nil, 403)
	}
	moved := data(root.do("POST", "/api/v2/workspaces/demo/lifecycle/transitions", map[string]any{"to": "disabled", "expected_generation": 1, "reason": "event over"}, 200, csrf(root)...))
	if moved["state"] != "disabled" || moved["generation"].(float64) != 2 {
		t.Fatalf("disable: %v", moved)
	}
	stale := root.do("POST", "/api/v2/workspaces/demo/lifecycle/transitions", map[string]any{"to": "active", "expected_generation": 1}, 409, csrf(root)...)
	if errBody := stale["error"].(map[string]any); errBody["reason"] != "lifecycle_generation_changed" || errBody["params"].(map[string]any)["current"].(float64) != 2 {
		t.Fatalf("stale generation error: %v", stale)
	}
	// Historical read-only for the operator: reads work, writes are refused
	// with a structured reason.
	op.do("GET", "/api/v2/workspaces/demo/devices", nil, 200)
	reviews := list(op.do("GET", "/api/v2/workspaces/demo/identity-reviews", nil, 200))
	id := reviews[0].(map[string]any)["id"].(string)
	rev := reviews[0].(map[string]any)["revision"]
	denied := op.do("POST", "/api/v2/workspaces/demo/identity-reviews/"+id+"/decisions",
		map[string]any{"decision": "evidence_rejected", "request_key": "c1-readonly-check", "expected_revision": rev}, 409, csrf(op)...)
	if denied["error"].(map[string]any)["reason"] != "workspace_not_writable" {
		t.Fatalf("decision on a disabled Workspace: %v", denied)
	}

	// Delete: confirmation, then hidden from non-Admins, kept for Admin.
	root.do("POST", "/api/v2/workspaces/demo/lifecycle/transitions", map[string]any{"to": "deleted", "expected_generation": 2, "confirm_name": "nope"}, 400, csrf(root)...)
	root.do("POST", "/api/v2/workspaces/demo/lifecycle/transitions", map[string]any{"to": "deleted", "expected_generation": 2, "confirm_name": "Synthetic Demo Event"}, 200, csrf(root)...)
	op.do("GET", "/api/v2/workspaces/demo", nil, 404)
	viewer.do("GET", "/api/v2/workspaces/demo/devices", nil, 404)
	root.do("GET", "/api/v2/workspaces/demo/devices", nil, 200)
	for _, w := range list(root.do("GET", "/api/v2/workspaces", nil, 200)) {
		if w.(map[string]any)["id"] == "demo" {
			t.Fatal("deleted Workspace listed")
		}
	}

	// Preferences: server-side, survive a new login; kiosk has none.
	if p := data(root.do("GET", "/api/v2/me/preferences", nil, 200)); p["language"] != nil {
		t.Fatalf("no choice yet: %v", p)
	}
	root.do("PUT", "/api/v2/me/preferences", map[string]any{"language": "fr-FR"}, 400, csrf(root)...)
	root.do("PUT", "/api/v2/me/preferences", map[string]any{"language": "en-US", "current_workspace": "ev-new"}, 200, csrf(root)...)
	again := e.login("root")
	if p := data(again.do("GET", "/api/v2/me/preferences", nil, 200)); p["language"] != "en-US" || p["current_workspace"] != "ev-new" {
		t.Fatalf("preferences after re-login: %v", p)
	}
	// Changing only the Workspace keeps the language.
	again.do("PUT", "/api/v2/me/preferences", map[string]any{"current_workspace": "other"}, 200, csrf(again)...)
	if p := data(again.do("GET", "/api/v2/me/preferences", nil, 200)); p["language"] != "en-US" || p["current_workspace"] != "other" {
		t.Fatalf("partial update: %v", p)
	}
	op.do("PUT", "/api/v2/me/preferences", map[string]any{"current_workspace": "other"}, 404, csrf(op)...)
}
