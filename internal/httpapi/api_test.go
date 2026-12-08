package httpapi_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/app"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/snapshot"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/v1import"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

var ctx = context.Background()

// --- minimal OpenAPI schema validator (subset used by the contract) ---

type spec struct {
	Paths      map[string]map[string]operation `json:"paths"`
	Components struct {
		Schemas map[string]map[string]any `json:"schemas"`
	} `json:"components"`
}

type operation struct {
	Action    string                     `json:"x-monitor-action"`
	Security  []map[string][]string      `json:"security"`
	Responses map[string]json.RawMessage `json:"responses"`
}

func loadSpec(t *testing.T) spec {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "api", "openapi", "monitor-v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	var s spec
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s spec) resolve(schema map[string]any) map[string]any {
	if ref, ok := schema["$ref"].(string); ok {
		return s.Components.Schemas[strings.TrimPrefix(ref, "#/components/schemas/")]
	}
	return schema
}

func jsonType(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case float64:
		if t == float64(int64(t)) {
			return "integer"
		}
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return "unknown"
}

func (s spec) validate(path string, schema map[string]any, v any) error {
	schema = s.resolve(schema)
	if schema == nil {
		return fmt.Errorf("%s: unresolved schema", path)
	}
	if want, ok := schema["type"]; ok {
		got := jsonType(v)
		allowed := map[string]bool{}
		switch w := want.(type) {
		case string:
			allowed[w] = true
		case []any:
			for _, x := range w {
				allowed[x.(string)] = true
			}
		}
		if !allowed[got] && !(got == "integer" && allowed["number"]) {
			return fmt.Errorf("%s: type %s, want %v", path, got, want)
		}
	}
	if enum, ok := schema["enum"].([]any); ok {
		found := false
		for _, e := range enum {
			found = found || e == v
		}
		if !found {
			return fmt.Errorf("%s: %v not in enum %v", path, v, enum)
		}
	}
	switch value := v.(type) {
	case map[string]any:
		props, _ := schema["properties"].(map[string]any)
		for _, r := range asList(schema["required"]) {
			if _, ok := value[r]; !ok {
				return fmt.Errorf("%s: missing required %q", path, r)
			}
		}
		for key, child := range value {
			sub, ok := props[key].(map[string]any)
			if !ok {
				if ap, ok := schema["additionalProperties"]; ok && ap == false {
					return fmt.Errorf("%s: undocumented property %q", path, key)
				}
				if apSchema, ok := schema["additionalProperties"].(map[string]any); ok {
					if err := s.validate(path+"."+key, apSchema, child); err != nil {
						return err
					}
				}
				continue
			}
			if err := s.validate(path+"."+key, sub, child); err != nil {
				return err
			}
		}
	case []any:
		if items, ok := schema["items"].(map[string]any); ok {
			for i, item := range value {
				if err := s.validate(fmt.Sprintf("%s[%d]", path, i), items, item); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func asList(v any) []string {
	var out []string
	for _, x := range asAny(v) {
		out = append(out, x.(string))
	}
	return out
}

func asAny(v any) []any { l, _ := v.([]any); return l }

func (s spec) responseSchema(t *testing.T, method, pattern string, status int) map[string]any {
	t.Helper()
	op, ok := s.Paths[pattern][strings.ToLower(method)]
	if !ok {
		t.Fatalf("no OpenAPI operation for %s %s", method, pattern)
	}
	raw, ok := op.Responses[fmt.Sprint(status)]
	if !ok {
		t.Fatalf("%s %s: status %d not documented", method, pattern, status)
	}
	var r map[string]any
	json.Unmarshal(raw, &r)
	if ref, ok := r["$ref"].(string); ok && strings.HasSuffix(ref, "/Error") {
		return map[string]any{"$ref": "#/components/schemas/Error"}
	}
	content, ok := r["content"].(map[string]any)
	if !ok {
		return nil
	}
	return content["application/json"].(map[string]any)["schema"].(map[string]any)
}

func TestRoutesMatchOpenAPI(t *testing.T) {
	s := loadSpec(t)
	srv := httpapi.New(httpapi.Deps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	documented := map[string]operation{}
	for path, ops := range s.Paths {
		for method, op := range ops {
			documented[strings.ToUpper(method)+" "+path] = op
		}
	}
	var implemented []string
	for _, r := range srv.Routes() {
		key := r.Method + " " + r.Path
		implemented = append(implemented, key)
		op, ok := documented[key]
		if !ok {
			t.Errorf("route %s is not in OpenAPI", key)
			continue
		}
		if op.Action != string(r.Action) {
			t.Errorf("%s: OpenAPI action %q, route action %q", key, op.Action, r.Action)
		}
		if public := len(op.Security) == 0; public != (r.Scope == httpapi.ScopePublic) {
			t.Errorf("%s: OpenAPI security and route scope disagree", key)
		}
		delete(documented, key)
	}
	for key := range documented {
		t.Errorf("OpenAPI operation %s has no route", key)
	}
	sort.Strings(implemented)
	if len(implemented) < 20 {
		t.Fatalf("too few routes: %v", implemented)
	}
}

// --- end-to-end API behaviour on the synthetic demo fixture ---

type env struct {
	t      *testing.T
	spec   spec
	server *httptest.Server
	auth   *auth.Service
	routes []httpapi.Route
	inv    *inventory.Repository
	hub    *snapshot.Hub
	store  *storage.Store
	exec   *wsconfig.Executor
}

// testSealer derives per-Workspace secret keys from a fixed test secret.
type testSealer struct{}

func (testSealer) KeyID() string { return "k-test" }
func (testSealer) Key(_, ws string) ([]byte, error) {
	sum := sha256.Sum256([]byte("httpapi-test|" + ws))
	return sum[:], nil
}

type client struct {
	env    *env
	cookie *http.Cookie
	csrf   string
	bearer string
}

func setup(t *testing.T) *env { t.Helper(); return setupWith(t, nil) }

// setupWith is setup with a hook that adjusts the API dependencies.
func setupWith(t *testing.T, adjust func(*httpapi.Deps)) *env {
	t.Helper()
	store := testutil.Store(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	authService, err := auth.NewService(store, auth.Options{IdleTimeout: time.Hour, AbsoluteTimeout: 12 * time.Hour,
		KioskMaxTTL: 24 * time.Hour, KioskSessionTTL: time.Hour, MaxFailures: 5, Lockout: time.Minute, PasswordIterations: 1000})
	if err != nil {
		t.Fatal(err)
	}
	ws := workspace.New(store)
	a := &app.App{Store: store, Auth: authService, Workspaces: ws, Inventory: inventory.New(store),
		Snapshots: snapshot.NewHub(snapshot.NewBuilder(store, 2*time.Minute, nil), store, 30*time.Second, nil)}
	fixture, err := os.ReadFile(filepath.Join("..", "..", "fixtures", "v2", "demo", "workspace.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.LoadFixture(ctx, fixture, time.Now()); err != nil {
		t.Fatal(err)
	}
	testutil.Workspace(t, store, "other")
	exec := &wsconfig.Executor{Store: store, Audit: authService.SystemAudit, Drivers: map[string]wsconfig.Driver{}}
	cfgSvc := &wsconfig.Service{Store: store, Sealer: testSealer{}, Env: collect.Env{Getenv: func(string) string { return "" },
		ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist }, Stat: func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }}}
	ws.OnLifecycleTx(func(ctx context.Context, tx *sql.Tx, id, _, to string, _ int64, _ time.Time) error {
		return v1import.EnableGateTx(ctx, tx, id, to)
	})
	ws.OnLifecycleTx(func(ctx context.Context, tx *sql.Tx, id, _, _ string, _ int64, now time.Time) error {
		return wsconfig.CancelInFlightTx(ctx, tx, id, now)
	})
	deps := httpapi.Deps{Store: store, Auth: authService, Workspaces: ws, Inventory: a.Inventory, Config: cfgSvc,
		Snapshots: a.Snapshots, Logger: logger, Ready: func(context.Context) map[string]string { return map[string]string{"storage": "ok"} }}
	if adjust != nil {
		adjust(&deps)
	}
	api := httpapi.New(deps)
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	e := &env{t: t, spec: loadSpec(t), server: srv, auth: authService, routes: api.Routes(), inv: a.Inventory, hub: a.Snapshots, store: store, exec: exec}
	for _, u := range []struct {
		name string
		role auth.Role
		ws   string
	}{{"root", auth.RoleAdmin, ""}, {"oper", auth.RoleOperator, "demo"}, {"viewer", auth.RoleViewer, "demo"}, {"stranger", auth.RoleViewer, "other"}} {
		id, err := authService.CreateUser(ctx, "test", u.name, "correct horse battery")
		if err != nil {
			t.Fatal(err)
		}
		if err := authService.Grant(ctx, "test", id, u.role, u.ws); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e *env) pattern(method, path string) string {
	for _, r := range e.routes {
		if r.Method != method {
			continue
		}
		parts, want := strings.Split(r.Path, "/"), strings.Split(path, "/")
		if len(parts) != len(want) {
			continue
		}
		match := true
		for i := range parts {
			if !strings.HasPrefix(parts[i], "{") && parts[i] != want[i] {
				match = false
			}
		}
		if match {
			return r.Path
		}
	}
	return ""
}

// do sends a request, checks the status and validates the body against the
// OpenAPI schema for that operation and status.
func (c *client) do(method, path string, body any, wantStatus int, headers ...string) map[string]any {
	e := c.env
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, e.server.URL+path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.cookie != nil {
		req.AddCookie(c.cookie)
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := e.server.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		e.t.Fatalf("%s %s: status %d want %d: %s", method, path, resp.StatusCode, wantStatus, raw)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("Cache-Control") != "no-store" {
		e.t.Fatalf("%s %s: security headers missing", method, path)
	}
	for _, cookie := range resp.Cookies() {
		if cookie.Name == httpapi.SessionCookie && cookie.Value != "" {
			if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
				e.t.Fatal("session cookie must be HttpOnly and SameSite=Strict")
			}
			c.cookie = cookie
		}
	}
	pattern := e.pattern(method, strings.SplitN(path, "?", 2)[0])
	if pattern == "" {
		return nil // unknown route: 404 handler, nothing to validate
	}
	schema := e.spec.responseSchema(e.t, method, pattern, resp.StatusCode)
	if schema == nil {
		if len(raw) != 0 {
			e.t.Fatalf("%s %s: undocumented body %s", method, path, raw)
		}
		return nil
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		e.t.Fatalf("%s %s: invalid JSON %s", method, path, raw)
	}
	if err := e.spec.validate(method+" "+path, schema, decoded); err != nil {
		e.t.Fatalf("response does not match OpenAPI: %v\n%s", err, raw)
	}
	m, _ := decoded.(map[string]any)
	return m
}

func (e *env) login(name string) *client {
	c := &client{env: e}
	body := c.do("POST", "/api/v2/auth/login", map[string]string{"username": name, "password": "correct horse battery"}, 200)
	c.csrf = body["data"].(map[string]any)["csrf_token"].(string)
	return c
}

func data(m map[string]any) map[string]any { return m["data"].(map[string]any) }
func list(m map[string]any) []any          { return m["data"].([]any) }

func TestUnauthenticatedAndURLCredentialsAreRejected(t *testing.T) {
	e := setup(t)
	anon := &client{env: e}
	anon.do("GET", "/healthz", nil, 200)
	anon.do("GET", "/readyz", nil, 200)
	for _, path := range []string{"/api/v2/workspaces", "/api/v2/workspaces/demo/devices", "/api/v2/workspaces/demo/projections/bigscreen", "/api/v2/system/audit"} {
		anon.do("GET", path, nil, 401)
	}
	anon.do("GET", "/api/v2/workspaces/demo/devices?token=abc", nil, 400)
	viewer := e.login("viewer")
	viewer.do("GET", "/api/v2/workspaces/demo/devices?session=x", nil, 400)
	anon.do("POST", "/api/v2/auth/login", map[string]string{"username": "viewer", "password": "wrong password value"}, 401)
	anon.do("POST", "/api/v2/auth/login", map[string]any{"username": "viewer", "password": "x", "extra": 1}, 400)
	anon.bearer = "not-a-session"
	anon.do("GET", "/api/v2/workspaces", nil, 401)
}

func TestViewerScopeAndFieldLevelAuthorisation(t *testing.T) {
	e := setup(t)
	viewer := e.login("viewer")
	workspaces := list(viewer.do("GET", "/api/v2/workspaces", nil, 200))
	if len(workspaces) != 1 || workspaces[0].(map[string]any)["id"] != "demo" {
		t.Fatalf("viewer sees workspaces %v", workspaces)
	}
	detail := data(viewer.do("GET", "/api/v2/workspaces/demo", nil, 200))
	modules := detail["modules"].(map[string]any)
	if modules["remote_ob"].(map[string]any)["status"] != "configured" || modules["business_vlan"].(map[string]any)["status"] != "unconfigured" {
		t.Fatalf("module states: %v", modules)
	}
	devices := list(viewer.do("GET", "/api/v2/workspaces/demo/devices", nil, 200))
	if len(devices) != 6 {
		t.Fatalf("devices: %d", len(devices))
	}
	for _, d := range devices {
		for _, ev := range d.(map[string]any)["evidence"].([]any) {
			e := ev.(map[string]any)
			if _, has := e["value"]; has && e["kind"] != "hostname" {
				t.Fatalf("viewer can see identity value: %v", e)
			}
		}
	}
	viewer.do("GET", "/api/v2/workspaces/demo/identity-reviews", nil, 403)
	viewer.do("GET", "/api/v2/system/audit", nil, 403)
	viewer.do("POST", "/api/v2/workspaces/demo/kiosk-credentials", map[string]int{"ttl_seconds": 60}, 403, "X-CSRF-Token", viewer.csrf)
	// Other workspaces look absent.
	viewer.do("GET", "/api/v2/workspaces/other", nil, 404)
	viewer.do("GET", "/api/v2/workspaces/other/devices", nil, 404)
	stranger := e.login("stranger")
	stranger.do("GET", "/api/v2/workspaces/demo/snapshot", nil, 404)
	deviceID := devices[0].(map[string]any)["id"].(string)
	stranger.do("GET", "/api/v2/workspaces/other/devices/"+deviceID, nil, 404)
	viewer.do("GET", "/api/v2/workspaces/demo/devices/"+deviceID, nil, 200)

	snap := data(viewer.do("GET", "/api/v2/workspaces/demo/snapshot", nil, 200))
	if snap["network_health"] != "degraded" || snap["coverage"].(map[string]any)["state"] != "partial" {
		t.Fatalf("demo snapshot: %v %v", snap["network_health"], snap["coverage"])
	}
	players := snap["players"].(map[string]any)
	aps := snap["access_points"].(map[string]any)
	if players["online"].(map[string]any)["value"] != float64(1) || aps["controller_online"].(map[string]any)["status"] != "unknown" ||
		aps["icmp_up"].(map[string]any)["value"] != float64(1) {
		t.Fatalf("separate counts: players=%v aps=%v", players, aps)
	}
	infra := snap["infra"].(map[string]any)
	if infra["total"] != float64(5) || infra["down"] != float64(1) || infra["unknown"] != float64(1) {
		t.Fatalf("infra must exclude AP and players: %v", infra)
	}
	ports := list(viewer.do("GET", "/api/v2/workspaces/demo/ports", nil, 200))
	links := list(viewer.do("GET", "/api/v2/workspaces/demo/links", nil, 200))
	if len(ports) != 6 || len(links) != 1 {
		t.Fatalf("ports=%d links=%d", len(ports), len(links))
	}
	viewer.do("GET", "/api/v2/workspaces/demo/links?include_expired=maybe", nil, 400)
	viewer.do("GET", "/api/v2/workspaces/demo/events?limit=0", nil, 400)
	if events := list(viewer.do("GET", "/api/v2/workspaces/demo/events?limit=5", nil, 200)); len(events) != 5 {
		t.Fatalf("events limit: %d", len(events))
	}
	viewer.do("GET", "/api/v2/workspaces/demo/bindings", nil, 200)
}

func TestOperatorKioskAndCSRF(t *testing.T) {
	e := setup(t)
	op := e.login("oper")
	devices := list(op.do("GET", "/api/v2/workspaces/demo/devices", nil, 200))
	seenSerial := false
	for _, d := range devices {
		for _, ev := range d.(map[string]any)["evidence"].([]any) {
			if ev.(map[string]any)["kind"] == "serial" && ev.(map[string]any)["value"] != nil {
				seenSerial = true
			}
		}
	}
	if !seenSerial {
		t.Fatal("operator must see identity values")
	}
	reviews := list(op.do("GET", "/api/v2/workspaces/demo/identity-reviews", nil, 200))
	if len(reviews) != 1 || reviews[0].(map[string]any)["reason"] != "only weak evidence (address or hostname) matches existing devices" {
		t.Fatalf("reviews: %v", reviews)
	}
	op.do("GET", "/api/v2/workspaces/other", nil, 404)
	// Cookie writes need the CSRF token and a same-origin Origin.
	op.do("POST", "/api/v2/workspaces/demo/kiosk-credentials", map[string]int{"ttl_seconds": 3600}, 403)
	op.do("POST", "/api/v2/workspaces/demo/kiosk-credentials", map[string]int{"ttl_seconds": 3600}, 403, "X-CSRF-Token", "forged")
	op.do("POST", "/api/v2/workspaces/demo/kiosk-credentials", map[string]int{"ttl_seconds": 3600}, 403,
		"X-CSRF-Token", op.csrf, "Origin", "https://evil.example")
	cred := data(op.do("POST", "/api/v2/workspaces/demo/kiosk-credentials", map[string]int{"ttl_seconds": 3600}, 201, "X-CSRF-Token", op.csrf))
	token := cred["token"].(string)

	tv := &client{env: e}
	tv.do("POST", "/api/v2/auth/kiosk", map[string]string{"token": token}, 200)
	screen := data(tv.do("GET", "/api/v2/workspaces/demo/projections/bigscreen", nil, 200))
	raw, _ := json.Marshal(screen)
	for _, forbidden := range []string{"192.0.2.", "FOCDEMO", "core-1", "stage-b", "02:00:5e"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("bigscreen projection leaks %q: %s", forbidden, raw)
		}
	}
	if screen["network_health"] != "degraded" || screen["stage_layout"] != "tournament-64-233" {
		t.Fatalf("bigscreen: %s", raw)
	}
	tv.do("GET", "/api/v2/workspaces/demo/devices", nil, 403)
	tv.do("GET", "/api/v2/workspaces/demo/snapshot", nil, 403)
	tv.do("GET", "/api/v2/workspaces", nil, 403)
	tv.do("GET", "/api/v2/workspaces/other/projections/bigscreen", nil, 404)
	// The kiosk credential itself is not a bearer session.
	(&client{env: e, bearer: token}).do("GET", "/api/v2/workspaces/demo/projections/bigscreen", nil, 401)
	// Revocation ends the TV session.
	op.do("DELETE", "/api/v2/workspaces/demo/kiosk-credentials/"+cred["id"].(string), nil, 204, "X-CSRF-Token", op.csrf)
	tv.do("GET", "/api/v2/workspaces/demo/projections/bigscreen", nil, 401)

	// Bearer sessions carry no ambient credential, so no CSRF token is needed.
	session, err := e.auth.Login(ctx, "oper", "correct horse battery", "test")
	if err != nil {
		t.Fatal(err)
	}
	(&client{env: e, bearer: session.Token}).do("POST", "/api/v2/workspaces/demo/kiosk-credentials", map[string]int{"ttl_seconds": 60}, 201)
	// Logout revokes.
	op.do("POST", "/api/v2/auth/logout", nil, 204, "X-CSRF-Token", op.csrf)
	op.do("GET", "/api/v2/auth/session", nil, 401)
}

func TestAdminInstanceRoutesAndDenialAudit(t *testing.T) {
	e := setup(t)
	viewer := e.login("viewer")
	viewer.do("GET", "/api/v2/workspaces/other/devices", nil, 404)
	viewer.do("GET", "/api/v2/workspaces/demo/identity-reviews", nil, 403)
	admin := e.login("root")
	if len(list(admin.do("GET", "/api/v2/workspaces", nil, 200))) != 2 {
		t.Fatal("admin must see every workspace")
	}
	admin.do("GET", "/api/v2/workspaces/other/devices", nil, 200)
	entries := list(admin.do("GET", "/api/v2/system/audit", nil, 200))
	denied := 0
	for _, entry := range entries {
		if entry.(map[string]any)["result"] == "denied" {
			denied++
		}
	}
	if denied < 2 {
		t.Fatalf("denied requests must be audited, got %d", denied)
	}
	stats := data(admin.do("GET", "/api/v2/system/storage", nil, 200))
	if stats["schema_version"] != stats["latest_schema_version"] {
		t.Fatalf("storage stats: %v", stats)
	}
	if n, err := e.auth.VerifyAuditChain(ctx); err != nil || n == 0 {
		t.Fatalf("audit chain: %d %v", n, err)
	}
}
