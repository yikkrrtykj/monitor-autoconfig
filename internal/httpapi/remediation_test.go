package httpapi_test

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
)

// raw issues a request and returns status and body without schema checks.
func (c *client) raw(method, path string, headers ...string) (int, []byte) {
	c.env.t.Helper()
	req, _ := http.NewRequest(method, c.env.server.URL+path, nil)
	if c.cookie != nil {
		req.AddCookie(c.cookie)
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := c.env.server.Client().Do(req)
	if err != nil {
		c.env.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

func (e *env) seedDevices(ws string, n int) {
	e.t.Helper()
	base := time.Now().Add(-time.Minute)
	for i := 0; i < n; i++ {
		obs := identity.Observation{ObservedAt: base, Source: "test", ManagementAddress: fmt.Sprintf("198.51.%d.%d", 100+i/250, 1+i%250),
			Hostname: fmt.Sprintf("sw-%04d", i), Vendor: "cisco", Serial: fmt.Sprintf("PGSERIAL%05d", i), BootEpoch: "b1", Kind: "switch", Role: "access"}
		if _, err := e.inv.Ingest(ctx, ws, obs); err != nil {
			e.t.Fatal(err)
		}
	}
}

func meta(m map[string]any) map[string]any { return m["meta"].(map[string]any) }

// F-07: bounded pages, stable traversal, signed cursors bound to the
// Workspace, list and filter.
func TestPaginationIsBoundedStableAndCursorsAreBound(t *testing.T) {
	e := setup(t)
	e.seedDevices("demo", 257)
	op := e.login("oper")
	seen := map[string]bool{}
	path := "/api/v2/workspaces/demo/devices?limit=100"
	pages := 0
	for {
		body := op.do("GET", path, nil, 200)
		items := list(body)
		if len(items) > 100 {
			t.Fatalf("page larger than limit: %d", len(items))
		}
		for _, it := range items {
			id := it.(map[string]any)["id"].(string)
			if seen[id] {
				t.Fatalf("device %s returned twice", id)
			}
			seen[id] = true
		}
		pages++
		next, _ := meta(body)["next_cursor"].(string)
		if next == "" {
			break
		}
		path = "/api/v2/workspaces/demo/devices?limit=100&cursor=" + url.QueryEscape(next)
	}
	if len(seen) != 263 || pages != 3 {
		t.Fatalf("traversal: %d devices in %d pages", len(seen), pages)
	}
	// Default and maximum page size.
	if n := len(list(op.do("GET", "/api/v2/workspaces/demo/devices", nil, 200))); n != 100 {
		t.Fatalf("default page size %d", n)
	}
	op.do("GET", "/api/v2/workspaces/demo/devices?limit=501", nil, 400)
	op.do("GET", "/api/v2/workspaces/demo/devices?limit=-1", nil, 400)

	first := op.do("GET", "/api/v2/workspaces/demo/devices?limit=10", nil, 200)
	cursor := meta(first)["next_cursor"].(string)
	// Tampering with either half is rejected.
	body, sig, _ := strings.Cut(cursor, ".")
	flipped := []byte(body)
	flipped[len(flipped)-2] ^= 1
	for _, bad := range []string{string(flipped) + "." + sig, body + ".AAAAAAAAAAAAAAAAAAAAAA", "garbage", strings.Repeat("a", 2000)} {
		op.do("GET", "/api/v2/workspaces/demo/devices?cursor="+url.QueryEscape(bad), nil, 400)
	}
	// A cursor is bound to its list, filter and Workspace.
	op.do("GET", "/api/v2/workspaces/demo/ports?cursor="+url.QueryEscape(cursor), nil, 400)
	admin := e.login("root")
	admin.do("GET", "/api/v2/workspaces/other/devices?cursor="+url.QueryEscape(cursor), nil, 400)
	linkPage := op.do("GET", "/api/v2/workspaces/demo/events?limit=1", nil, 200)
	eventCursor := meta(linkPage)["next_cursor"].(string)
	op.do("GET", "/api/v2/workspaces/demo/events?limit=1&cursor="+url.QueryEscape(eventCursor), nil, 200)
	op.do("GET", "/api/v2/workspaces/demo/devices?cursor="+url.QueryEscape(eventCursor), nil, 400)
	reviews := op.do("GET", "/api/v2/workspaces/demo/identity-reviews?state=pending&limit=1", nil, 200)
	if c, _ := meta(reviews)["next_cursor"].(string); c != "" {
		op.do("GET", "/api/v2/workspaces/demo/identity-reviews?state=resolved&cursor="+url.QueryEscape(c), nil, 400)
	}
	op.do("GET", "/api/v2/workspaces/demo/identity-reviews?state=bogus", nil, 400)
	// Port filter is part of the binding.
	devices := list(op.do("GET", "/api/v2/workspaces/demo/devices?limit=500", nil, 200))
	var core string
	for _, d := range devices {
		if d.(map[string]any)["display_name"] == "core-1" {
			core = d.(map[string]any)["id"].(string)
		}
	}
	portPage := op.do("GET", "/api/v2/workspaces/demo/ports?limit=1&device_id="+core, nil, 200)
	portCursor := meta(portPage)["next_cursor"].(string)
	op.do("GET", "/api/v2/workspaces/demo/ports?limit=1&device_id="+core+"&cursor="+url.QueryEscape(portCursor), nil, 200)
	op.do("GET", "/api/v2/workspaces/demo/ports?limit=1&cursor="+url.QueryEscape(portCursor), nil, 400)
	// Audit is paged too.
	audit := admin.do("GET", "/api/v2/system/audit?limit=1", nil, 200)
	if len(list(audit)) != 1 || meta(audit)["next_cursor"] == nil {
		t.Fatalf("audit paging: %v", meta(audit))
	}
}

// sensitiveValues are identity values present in the demo data and seeded
// below; none may appear in any response to a principal without
// inventory.identity_values.
var sensitiveValues = []string{"FOCDEMO", "HSDEMO", "UBDEMO", "02:00:5e:00:00", "PGSERIAL", "1.3.6.1.4.1.9.1.2066"}

// F-10: every GET route × every principal kind. Principals without
// inventory.identity_values never receive an identity value in any field,
// including event details; no principal ever receives review observations.
func TestFieldProjectionAcrossAllRoutesAndRoles(t *testing.T) {
	e := setup(t)
	e.seedDevices("demo", 3)
	// An identity evidence change creates an event carrying identity values
	// (an unverified chassis id observed twice with different values).
	for i, chassis := range []string{"02:00:5e:00:00:46", "02:00:5e:00:00:47"} {
		if _, err := e.inv.Ingest(ctx, "demo", identity.Observation{ObservedAt: time.Now().Add(time.Duration(i) * time.Second), Source: "test",
			ManagementAddress: "192.0.2.46", Hostname: "stage-b", Vendor: "cisco", Serial: "FOCDEMO0046", ChassisID: chassis,
			BootEpoch: "demo-boot-1", Kind: "switch", Role: "stage"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.hub.Refresh(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	op := e.login("oper")
	devices := list(op.do("GET", "/api/v2/workspaces/demo/devices?limit=500", nil, 200))
	deviceID := devices[0].(map[string]any)["id"].(string)
	cred := data(op.do("POST", "/api/v2/workspaces/demo/kiosk-credentials", map[string]int{"ttl_seconds": 600}, 201, "X-CSRF-Token", op.csrf))
	kiosk := &client{env: e}
	kiosk.do("POST", "/api/v2/auth/kiosk", map[string]string{"token": cred["token"].(string)}, 200)

	principals := []struct {
		name           string
		c              *client
		identityValues bool
	}{
		{"admin", e.login("root"), true},
		{"operator", op, true},
		{"viewer", e.login("viewer"), false},
		{"stranger", e.login("stranger"), false},
		{"kiosk", kiosk, false},
		{"anonymous", &client{env: e}, false},
	}
	checked := 0
	sawIdentityEvent := false
	for _, route := range e.routes {
		if route.Method != "GET" {
			continue
		}
		path := strings.NewReplacer("{ws}", "demo", "{device}", deviceID, "{id}", "none").Replace(route.Path)
		for _, p := range principals {
			status, body := p.c.raw("GET", path)
			checked++
			text := string(body)
			if strings.Contains(text, `"observation"`) || strings.Contains(text, `"evidence_key"`) {
				t.Errorf("%s %s: review internals exposed", p.name, path)
			}
			if status != 200 {
				continue
			}
			if strings.HasSuffix(path, "/events") && p.identityValues && strings.Contains(text, `"identity":{`) {
				sawIdentityEvent = true
			}
			if p.identityValues {
				continue
			}
			for _, v := range sensitiveValues {
				if strings.Contains(text, v) {
					t.Errorf("%s GET %s leaks identity value %q", p.name, path, v)
				}
			}
			var decoded map[string]any
			if err := json.Unmarshal(body, &decoded); err != nil {
				t.Fatalf("%s %s: %v", p.name, path, err)
			}
		}
	}
	if checked < 6*10 {
		t.Fatalf("matrix too small: %d", checked)
	}
	if !sawIdentityEvent {
		t.Fatal("positive control: operator must see the identity block of evidence-change events")
	}
	// Positive control: the same data is present for privileged roles.
	_, body := principals[1].c.raw("GET", "/api/v2/workspaces/demo/devices?limit=500")
	for _, v := range []string{"FOCDEMO", "PGSERIAL"} {
		if !strings.Contains(string(body), v) {
			t.Fatalf("operator must see %s", v)
		}
	}
	// Viewer receives the redaction marker instead of identity values.
	_, body = principals[2].c.raw("GET", "/api/v2/workspaces/demo/events?limit=500")
	if !strings.Contains(string(body), `"identity_redacted":true`) {
		t.Fatalf("viewer events must carry the redaction marker: %s", body)
	}
}

func TestHostAllowlistAndSnapshotNotReady(t *testing.T) {
	e := setup(t)
	viewer := e.login("viewer")
	// A Workspace without a published snapshot returns 503, never computes.
	admin := e.login("root")
	status, body := admin.raw("GET", "/api/v2/workspaces/other/snapshot")
	if status != http.StatusServiceUnavailable || !strings.Contains(string(body), "unavailable") {
		t.Fatalf("unpublished snapshot: %d %s", status, body)
	}
	viewer.do("GET", "/api/v2/workspaces/demo/snapshot", nil, 200)

	srv := httptest.NewServer(httpapi.New(httpapi.Deps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		AllowedHosts: []string{"monitor.local"}}).Handler())
	defer srv.Close()
	for host, want := range map[string]int{"monitor.local": 200, "MONITOR.local:8080": 200, "attacker.example": 400, "127.0.0.1": 400} {
		req, _ := http.NewRequest("GET", srv.URL+"/healthz", nil)
		req.Host = host
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("host %q: %d want %d", host, resp.StatusCode, want)
		}
	}
}

// R-04: the read path of snapshot and bigscreen, broken down by component.
// Snapshot content comes from the hub's memory (no snapshot query, no
// snapshot write, no new version); each request still authenticates
// (session + principal, so revocation is immediate) and checks the
// Workspace once; session activity is written at most once a minute;
// nothing is audited for successful reads.
func TestSnapshotReadPathQueriesAndWritesByComponent(t *testing.T) {
	e := setup(t)
	viewer := e.login("viewer")
	op := e.login("oper")
	cred := data(op.do("POST", "/api/v2/workspaces/demo/kiosk-credentials", map[string]int{"ttl_seconds": 600}, 201, "X-CSRF-Token", op.csrf))
	tv := &client{env: e}
	tv.do("POST", "/api/v2/auth/kiosk", map[string]string{"token": cred["token"].(string)}, 200)
	viewer.do("GET", "/api/v2/workspaces/demo/snapshot", nil, 200) // first touch settles session activity

	auditRows := func() (n int) {
		e.store.Reader().QueryRow(`SELECT count(*) FROM audit_log`).Scan(&n)
		return n
	}
	snapshotRows := func() (n int) {
		e.store.Reader().QueryRow(`SELECT count(*) FROM snapshots`).Scan(&n)
		return n
	}
	before, writesBefore := e.store.OpCounts(), func() int64 { c, _ := e.store.WriteCounts(); return c }()
	audit0, snaps0 := auditRows(), snapshotRows()
	const n = 50
	for i := 0; i < n; i++ {
		viewer.do("GET", "/api/v2/workspaces/demo/snapshot", nil, 200)
		tv.do("GET", "/api/v2/workspaces/demo/projections/bigscreen", nil, 200)
	}
	after := e.store.OpCounts()
	delta := func(k string) int64 { return after[k] - before[k] }
	writesAfter, _ := e.store.WriteCounts()
	report := map[string]int64{
		"snapshot.compute_read": delta("snapshot.compute_read"), "snapshot.persist_write": delta("snapshot.persist_write"),
		"auth.session_read": delta("auth.session_read"), "auth.session_touch_write": delta("auth.session_touch_write"),
		"workspace.read": delta("workspace.read"), "write_tx": writesAfter - writesBefore,
		"audit_rows": int64(auditRows() - audit0), "snapshot_rows": int64(snapshotRows() - snaps0),
	}
	t.Logf("%d snapshot + %d bigscreen GETs: %v", n, n, report)
	if report["snapshot.compute_read"] != 0 || report["snapshot.persist_write"] != 0 || report["snapshot_rows"] != 0 {
		t.Fatalf("GET must not compute or persist snapshots: %v", report)
	}
	if report["auth.session_read"] != 2*n || report["workspace.read"] != 2*n {
		t.Fatalf("exactly one session read and one Workspace check per request expected: %v", report)
	}
	if report["auth.session_touch_write"] > 2 || report["write_tx"] != report["auth.session_touch_write"] || report["audit_rows"] != 0 {
		t.Fatalf("the only writes allowed are bounded session activity updates: %v", report)
	}
}
