package httpapi_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// TestC7V1ImportCandidate: Admin plans a V1 import (no side effects),
// creates an isolated candidate Workspace (disabled: nothing runs or
// publishes), compares it with the running Workspace through the redacted
// configuration diff, and the V1 input file is never modified. Operators
// cannot import or compare across Workspaces.
func TestC7V1ImportCandidate(t *testing.T) {
	e := setup(t)
	root, op := e.login("root"), e.login("oper")
	csrf := func(c *client) []string { return []string{"X-CSRF-Token", c.csrf} }
	path := filepath.Join("..", "..", "fixtures", "v2", "v1-import", "event-config-bc.yml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	req := map[string]any{"workspace_id": "v1-candidate", "name": "V1 candidate", "event_config": string(raw)}

	op.do("POST", "/api/v2/imports/v1/plan", req, 403, csrf(op)...)
	var before int
	e.store.Reader().QueryRow(`SELECT count(*) FROM workspaces`).Scan(&before)
	plan := data(root.do("POST", "/api/v2/imports/v1/plan", req, 200, csrf(root)...))
	if plan["mapping"] == nil || plan["settings"] == nil {
		t.Fatalf("plan: %v", plan)
	}
	var after int
	e.store.Reader().QueryRow(`SELECT count(*) FROM workspaces`).Scan(&after)
	if after != before {
		t.Fatal("planning an import created a Workspace")
	}
	root.do("POST", "/api/v2/imports/v1", map[string]any{"workspace_id": "bad", "event_config": "::: not yaml [", "name": "x"}, 400, csrf(root)...)

	op.do("POST", "/api/v2/imports/v1", req, 403, csrf(op)...)
	created := data(root.do("POST", "/api/v2/imports/v1", req, 201, csrf(root)...))
	ws := created["workspace"].(map[string]any)
	if ws["lifecycle"] != "disabled" || ws["status"] != "inactive" || created["import_run"] == "" {
		t.Fatalf("candidate: %v", created)
	}
	root.do("POST", "/api/v2/imports/v1", req, 409, csrf(root)...)
	// C-R04: the response carries the conversion matrix and the Admin's
	// import draft; with critical rows the candidate cannot be enabled
	// before a reviewed revision is applied.
	conv := created["conversion"].(map[string]any)
	draft, _ := created["draft"].(map[string]any)
	if conv["blocking"].(float64) < 1 || len(conv["fields"].([]any)) == 0 || draft == nil || draft["id"] == "" {
		t.Fatalf("conversion/draft: %v %v", conv["blocking"], created["draft_error"])
	}
	refused := root.do("POST", "/api/v2/workspaces/v1-candidate/lifecycle/transitions", map[string]any{"to": "active", "expected_generation": 1}, 409, csrf(root)...)
	if refused["error"].(map[string]any)["reason"] != "import_review_required" {
		t.Fatalf("enable before review: %v", refused)
	}
	// Recovery path: the import draft is recreated from the stored plan
	// (Admin only); the newest draft replaces the earlier one as the review.
	// An operator without a grant on the candidate does not see it.
	op.do("POST", "/api/v2/workspaces/v1-candidate/imports/v1/draft", nil, 404, csrf(op)...)
	op.do("POST", "/api/v2/workspaces/demo/imports/v1/draft", nil, 403, csrf(op)...)
	again := data(root.do("POST", "/api/v2/workspaces/v1-candidate/imports/v1/draft", nil, 201, csrf(root)...))
	if again["id"] == "" || again["id"] == draft["id"] {
		t.Fatalf("recreated draft: %v", again)
	}
	refused = root.do("POST", "/api/v2/workspaces/v1-candidate/lifecycle/transitions", map[string]any{"to": "active", "expected_generation": 1}, 409, csrf(root)...)
	if p := refused["error"].(map[string]any)["params"]; p == nil || p.(map[string]any)["review"] != "not_applied" {
		t.Fatalf("gate after recreation: %v", refused)
	}
	root.do("POST", "/api/v2/workspaces/demo/imports/v1/draft", nil, 404, csrf(root)...)

	cmp := data(root.do("GET", "/api/v2/workspaces/demo/config/compare?with=v1-candidate", nil, 200))
	if cmp["candidate"].(map[string]any)["workspace_id"] != "v1-candidate" || cmp["diff"].(map[string]any)["total"].(float64) == 0 {
		t.Fatalf("compare: %v", cmp)
	}
	op.do("GET", "/api/v2/workspaces/demo/config/compare?with=v1-candidate", nil, 403)
	root.do("GET", "/api/v2/workspaces/demo/config/compare?with=demo", nil, 400)

	// The candidate is reviewed and configured through the transaction while
	// disabled; the V1 input is untouched.
	root.do("GET", "/api/v2/workspaces/v1-candidate/config", nil, 200)
	raw2, _ := os.ReadFile(path)
	if s2 := sha256.Sum256(raw2); hex.EncodeToString(s2[:]) != hex.EncodeToString(sum[:]) {
		t.Fatal("V1 input modified")
	}
}
