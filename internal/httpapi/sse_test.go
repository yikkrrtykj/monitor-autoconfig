package httpapi_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/live"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

type sseDomains struct {
	mu  sync.Mutex
	v   map[string]int64
	pad int
}

func (f *sseDomains) bump(d string) {
	f.mu.Lock()
	f.v[d]++
	f.mu.Unlock()
}

func (f *sseDomains) sources() map[string]live.Source {
	out := map[string]live.Source{}
	for _, d := range live.AllDomains {
		d := d
		out[d] = func(string) (live.State, bool) {
			f.mu.Lock()
			defer f.mu.Unlock()
			v, ok := f.v[d]
			if !ok {
				return live.State{}, false
			}
			fullMap := map[string]any{"domain": d, "v": v, "address": "192.0.2.7"}
			redMap := map[string]any{"domain": d, "v": v, "address": "ip-token"}
			if d == live.DomainPing && f.pad > 0 {
				p := strings.Repeat("a", f.pad)
				fullMap["pad"] = p
				redMap["pad"] = p
			}
			full, _ := json.Marshal(fullMap)
			red, _ := json.Marshal(redMap)
			return live.State{Version: v, ConfigGeneration: 1, ComputedAt: "2026-12-06T00:00:00Z", ValidUntil: time.Now().Add(time.Hour), Full: full, Redacted: red}, true
		}
	}
	return out
}

type sseEvent struct{ id, event, data string }

// stream opens an SSE request and returns a channel of parsed events.
func stream(t *testing.T, url string, c *client, headers ...string) (*http.Response, <-chan sseEvent, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	if c.cookie != nil {
		req.AddCookie(c.cookie)
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	// A failing assertion must not leave the stream open: the server's
	// cleanup would wait for it forever.
	t.Cleanup(func() { cancel(); resp.Body.Close() })
	ch := make(chan sseEvent, 64)
	if resp.StatusCode != 200 {
		close(ch)
		return resp, ch, func() { cancel(); resp.Body.Close() }
	}
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		var ev sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if ev.event != "" || ev.data != "" {
					ch <- ev
				}
				ev = sseEvent{}
			case strings.HasPrefix(line, "id: "):
				ev.id = line[4:]
			case strings.HasPrefix(line, "event: "):
				ev.event = line[7:]
			case strings.HasPrefix(line, "data: "):
				ev.data = line[6:]
			}
		}
	}()
	return resp, ch, func() { cancel(); resp.Body.Close() }
}

func next(t *testing.T, ch <-chan sseEvent, want string) sseEvent {
	t.Helper()
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				t.Fatalf("stream closed waiting for %s", want)
			}
			if e.event == want {
				return e
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timeout waiting for %s", want)
		}
	}
}

// B3-7/B3-8 over HTTP: unified snapshot, SSE ids, replay, resync,
// per-reader domains and redaction, limits, revalidation and revocation.
func TestB3LiveSnapshotAndSSE(t *testing.T) {
	e := setup(t)
	f := &sseDomains{v: map[string]int64{live.DomainPing: 1, live.DomainTournament: 1, live.DomainHealth: 1, live.DomainPlayers: 1}}
	comp := live.NewComposer(f.sources(), nil)
	comp.SetWorkspaces([]string{"demo"})
	comp.ComposeOne("demo")
	api := httpapi.New(httpapi.Deps{Store: e.store, Auth: e.auth, Workspaces: workspace.New(e.store), Inventory: e.inv, Snapshots: e.hub,
		Live: comp, SSE: httpapi.SSEOptions{MaxPerPrincipal: 2, Revalidate: 100 * time.Millisecond, Heartbeat: time.Hour, QueueSize: 2},
		RequestTimeout: 200 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Ready: func(context.Context) map[string]string { return map[string]string{"storage": "ok"} }})
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	e2 := *e
	e2.server = srv
	oper, viewer := e2.login("oper"), e2.login("viewer")
	url := srv.URL + "/api/v2/workspaces/demo/stream"

	// Unified GET: per-domain refs; viewer redacted.
	u := data(viewer.do("GET", "/api/v2/workspaces/demo/live", nil, 200))
	raw, _ := json.Marshal(u)
	if strings.Contains(string(raw), "192.0.2.7") || u["domains"].(map[string]any)["ping"].(map[string]any)["version"].(float64) != 1 {
		t.Fatalf("viewer live: %s", raw)
	}
	if raw, _ := json.Marshal(oper.do("GET", "/api/v2/workspaces/demo/live", nil, 200)); !strings.Contains(string(raw), "192.0.2.7") {
		t.Fatal("operator live lacks identity values")
	}

	// No credentials or parameters in the URL.
	if resp, _, done := stream(t, url+"?token=x", oper); resp.StatusCode != 400 {
		t.Fatalf("token in URL: %d", resp.StatusCode)
	} else {
		done()
	}
	if resp, _, done := stream(t, url+"?x=1", oper); resp.StatusCode != 400 {
		t.Fatalf("query: %d", resp.StatusCode)
	} else {
		done()
	}
	if resp, _, done := stream(t, url, &client{env: &e2}); resp.StatusCode != 401 {
		t.Fatalf("anonymous: %d", resp.StatusCode)
	} else {
		done()
	}

	// Stream: snapshot first, then domain events with monotonic ids, the
	// stream outliving RequestTimeout (200 ms).
	resp, ch, done := stream(t, url, viewer)
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream: %d", resp.StatusCode)
	}
	snap := next(t, ch, "snapshot")
	if strings.Contains(snap.data, "192.0.2.7") || !strings.Contains(snap.data, `"tournament"`) {
		t.Fatalf("snapshot: %s", snap.data)
	}
	time.Sleep(300 * time.Millisecond)
	f.bump(live.DomainPing)
	comp.ComposeOne("demo")
	ev := next(t, ch, "domain")
	if n1, _ := comp.ParseWorkspaceID("demo", snap.id); !strings.Contains(ev.data, `"domain":"ping"`) || func() bool { n2, _ := comp.ParseWorkspaceID("demo", ev.id); return n2 <= n1 }() {
		t.Fatalf("event %+v after %s", ev, snap.id)
	}
	done()

	// Replay from Last-Event-ID: coalesced changes since, no snapshot.
	f.bump(live.DomainPing)
	f.bump(live.DomainHealth)
	comp.ComposeOne("demo")
	_, ch, done = stream(t, url, viewer, "Last-Event-ID", ev.id)
	r1, r2 := next(t, ch, "domain"), next(t, ch, "domain")
	if !strings.Contains(r1.data+r2.data, `"ping"`) || !strings.Contains(r1.data+r2.data, `"system_health"`) {
		t.Fatalf("replay: %v %v", r1, r2)
	}
	done()
	// Unknown / foreign id: resync then a full snapshot.
	_, ch, done = stream(t, url, viewer, "Last-Event-ID", "ffff-1")
	next(t, ch, "resync")
	next(t, ch, "snapshot")
	done()

	// Kiosk: only the tournament domain and the event-screen WAN panel
	// (D-F01; its own Kiosk-safe projection, never the infra domain).
	cred := data(oper.do("POST", "/api/v2/workspaces/demo/kiosk-credentials", map[string]int{"ttl_seconds": 3600}, 201, "X-CSRF-Token", oper.csrf))
	tv := &client{env: &e2}
	tv.do("POST", "/api/v2/auth/kiosk", map[string]string{"token": cred["token"].(string)}, 200)
	_, ch, done = stream(t, url, tv)
	ks := next(t, ch, "snapshot")
	var kv struct {
		Domains map[string]json.RawMessage `json:"domains"`
	}
	if err := json.Unmarshal([]byte(ks.data), &kv); err != nil || len(kv.Domains) != 2 || kv.Domains["tournament"] == nil || kv.Domains["event_wan"] == nil || strings.Contains(ks.data, "192.0.2.7") {
		t.Fatalf("kiosk snapshot (tournament and event WAN only, no addresses): %s", ks.data)
	}
	f.bump(live.DomainPing)
	f.bump(live.DomainTournament)
	comp.ComposeOne("demo")
	if ke := next(t, ch, "domain"); !strings.Contains(ke.data, `"domain":"tournament"`) {
		t.Fatalf("kiosk event: %s", ke.data)
	}
	done()

	// Per-principal limit (2): the third concurrent stream is refused.
	_, c1, d1 := stream(t, url, oper)
	next(t, c1, "snapshot")
	_, c2, d2 := stream(t, url, oper)
	next(t, c2, "snapshot")
	if resp, _, d3 := stream(t, url, oper); resp.StatusCode != 429 {
		t.Fatalf("limit: %d", resp.StatusCode)
	} else {
		d3()
	}
	d2()
	// Slow client: queue of 2 overflows -> resync + snapshot, never a
	// blocked composer.
	for i := 0; i < 500; i++ {
		f.bump(live.DomainPing)
		comp.ComposeOne("demo")
	}
	next(t, c1, "resync")
	next(t, c1, "snapshot")
	// Revocation: logout ends the stream within the revalidation interval.
	oper.do("POST", "/api/v2/auth/logout", nil, 204, "X-CSRF-Token", oper.csrf)
	next(t, c1, "revoked")
	d1()
	// Shutdown: Close ends open streams.
	_, ch, done = stream(t, url, viewer)
	next(t, ch, "snapshot")
	comp.Close()
	next(t, ch, "close")
	done()
	st := api.SSEStats()
	if st.Rejected < 1 || st.Revoked < 1 || st.Resyncs < 2 || st.Opened < 6 || st.MaxDeliveryMs == nil {
		t.Fatalf("sse stats %+v", st)
	}
}

func TestB3R05SSERevocationIsolationLimitsAndSize(t *testing.T) {
	e := setup(t)
	f := &sseDomains{v: map[string]int64{live.DomainPing: 1, live.DomainPlayers: 1}}
	comp := live.NewComposer(f.sources(), nil)
	comp.SetWorkspaces([]string{"demo", "other"})
	comp.ComposeOne("demo")
	comp.ComposeOne("other")

	api := httpapi.New(httpapi.Deps{
		Store: e.store, Auth: e.auth, Workspaces: workspace.New(e.store), Inventory: e.inv, Snapshots: e.hub,
		Live: comp,
		SSE: httpapi.SSEOptions{
			MaxPerPrincipal: 5, MaxPerWorkspace: 2, MaxEventBytes: 4096,
			Revalidate: time.Hour, Heartbeat: time.Hour, QueueSize: 8,
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Ready:  func(context.Context) map[string]string { return map[string]string{"storage": "ok"} },
	})
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	defer comp.Close()
	e2 := *e
	e2.server = srv
	root, oper, viewer, stranger := e2.login("root"), e2.login("oper"), e2.login("viewer"), e2.login("stranger")

	// 1. Cross-workspace EventID and re-activated workspace EventID must resync, never replay.
	demoU, _ := comp.Get("demo")
	_, otherCh, otherDone := stream(t, srv.URL+"/api/v2/workspaces/other/stream", stranger, "Last-Event-ID", demoU.EventID)
	next(t, otherCh, "resync")
	next(t, otherCh, "snapshot")
	otherDone()

	comp.SetWorkspaces([]string{"other"})
	comp.SetWorkspaces([]string{"demo", "other"})
	comp.ComposeOne("demo")
	_, demoCh, demoDone := stream(t, srv.URL+"/api/v2/workspaces/demo/stream", viewer, "Last-Event-ID", demoU.EventID)
	next(t, demoCh, "resync")
	next(t, demoCh, "snapshot")
	demoDone()

	// 2. Domain disappearance emits explicit available=false domain event.
	_, ch, done := stream(t, srv.URL+"/api/v2/workspaces/demo/stream", oper)
	next(t, ch, "snapshot")
	f.mu.Lock()
	delete(f.v, live.DomainPlayers)
	f.mu.Unlock()
	comp.ComposeOne("demo")
	dis := next(t, ch, "domain")
	if !strings.Contains(dis.data, `"domain":"players"`) || !strings.Contains(dis.data, `"available":false`) {
		t.Fatalf("expected players disappearance event, got %s", dis.data)
	}

	// 3. Per-send revocation with Revalidate=1h: revoking oper's role stops the very next frame immediately.
	var uid string
	if err := e.store.Reader().QueryRow(`SELECT id FROM principals WHERE username='oper'`).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	if err := e.auth.Revoke(ctx, "test", uid, "operator", "demo"); err != nil {
		t.Fatal(err)
	}
	f.bump(live.DomainPing)
	comp.ComposeOne("demo")
	revTimer := time.NewTimer(5 * time.Second)
	defer revTimer.Stop()
	for revDone := false; !revDone; {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("stream closed waiting for revoked")
			}
			if ev.event == "domain" {
				t.Fatalf("delivered domain event after role revocation: %s", ev.data)
			}
			if ev.event == "revoked" {
				done()
				revDone = true
			}
		case <-revTimer.C:
			t.Fatal("timeout waiting for revoked after role revocation")
		}
	}

	// 4. MaxPerWorkspace=2 blocks a 3rd distinct principal on "demo".
	_, vc1, vd1 := stream(t, srv.URL+"/api/v2/workspaces/demo/stream", root)
	next(t, vc1, "snapshot")
	_, vc2, vd2 := stream(t, srv.URL+"/api/v2/workspaces/demo/stream", viewer)
	next(t, vc2, "snapshot")
	// Use a second viewer session: MaxPerPrincipal=5 allows it, so total=3 hits MaxPerWorkspace=2.
	viewer2 := e2.login("viewer")
	if resp, _, vd3 := stream(t, srv.URL+"/api/v2/workspaces/demo/stream", viewer2); resp.StatusCode != 429 {
		t.Fatalf("expected 429 on workspace SSE cap=2, got %d", resp.StatusCode)
	} else {
		vd3()
	}
	vd1()
	vd2()

	// 5. MaxEventBytes triggers clean resync (event_too_large) instead of sending oversized frames.
	_, liveCh, liveDone := stream(t, srv.URL+"/api/v2/workspaces/demo/stream", viewer)
	next(t, liveCh, "snapshot")
	f.mu.Lock()
	f.pad = 6000
	f.v[live.DomainPing]++
	f.mu.Unlock()
	comp.ComposeOne("demo")
	liveResEv := next(t, liveCh, "resync")
	if !strings.Contains(liveResEv.data, "event_too_large") {
		t.Fatalf("expected event_too_large resync on live domain event, got %s", liveResEv.data)
	}
	liveDone()

	_, szCh, szDone := stream(t, srv.URL+"/api/v2/workspaces/demo/stream", viewer)
	resEv := next(t, szCh, "resync")
	if !strings.Contains(resEv.data, "event_too_large") {
		t.Fatalf("expected event_too_large resync on snapshot, got %s", resEv.data)
	}
	szDone()
	if api.SSEStats().OversizedResyncs < 2 {
		t.Fatalf("expected OversizedResyncs >= 2, got %+v", api.SSEStats())
	}
}
