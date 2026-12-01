package prom

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

var ctx = context.Background()

// T0 is the fixture clock.
var T0 = time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)

// fakeSeries is one stored series of the fake Prometheus.
type fakeSeries struct {
	labels  map[string]string
	samples map[int64]string // unix seconds -> value text
}

// fakeProm answers query_range by exact label match on the selector the
// service generated (functions such as rate() are not evaluated: the fake
// returns the stored samples of the selected series, which is what the
// isolation and plumbing tests need; real PromQL semantics are verified
// against a real Prometheus in TestRealPrometheus).
type fakeProm struct {
	mu       sync.Mutex
	series   []fakeSeries
	queries  []string
	delay    time.Duration
	respond  func(w http.ResponseWriter, query string) bool // override; true when handled
	inflight atomic.Int64
	peak     atomic.Int64
	gate     chan struct{}
}

var selectorRe = regexp.MustCompile(`([a-zA-Z_:][a-zA-Z0-9_:]*)\{([^}]*)\}`)
var matcherRe = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)"`)

func (f *fakeProm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := f.inflight.Add(1)
	defer f.inflight.Add(-1)
	for {
		p := f.peak.Load()
		if n <= p || f.peak.CompareAndSwap(p, n) {
			break
		}
	}
	if err := r.ParseForm(); err != nil || r.URL.Path != "/api/v1/query_range" || r.Method != http.MethodPost {
		http.Error(w, "bad", 400)
		return
	}
	query := r.PostForm.Get("query")
	f.mu.Lock()
	f.queries = append(f.queries, query)
	respond, delay, gate := f.respond, f.delay, f.gate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	if respond != nil && respond(w, query) {
		return
	}
	start, _ := strconv.ParseInt(r.PostForm.Get("start"), 10, 64)
	end, _ := strconv.ParseInt(r.PostForm.Get("end"), 10, 64)
	m := selectorRe.FindStringSubmatch(query)
	want := map[string]string{"__name__": m[1]}
	for _, mm := range matcherRe.FindAllStringSubmatch(m[2], -1) {
		want[mm[1]] = mm[2]
	}
	type result struct {
		Metric map[string]string `json:"metric"`
		Values [][2]any          `json:"values"`
	}
	out := []result{}
	f.mu.Lock()
	for _, s := range f.series {
		match := true
		for k, v := range want {
			if s.labels[k] != v {
				match = false
			}
		}
		if !match {
			continue
		}
		res := result{Metric: s.labels, Values: [][2]any{}}
		for t := start; t <= end; t++ {
			if v, ok := s.samples[t]; ok {
				res.Values = append(res.Values, [2]any{float64(t), v})
			}
		}
		if len(res.Values) > 0 {
			out = append(out, res)
		}
	}
	f.mu.Unlock()
	json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": out}})
}

func (f *fakeProm) add(labels map[string]string, from, to time.Time, step time.Duration, value func(time.Time) string) {
	s := fakeSeries{labels: labels, samples: map[int64]string{}}
	for t := from; !t.After(to); t = t.Add(step) {
		s.samples[t.Unix()] = value(t)
	}
	f.mu.Lock()
	f.series = append(f.series, s)
	f.mu.Unlock()
}

func (f *fakeProm) queryCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.queries)
}

type testEnv struct {
	store *storage.Store
	auth  *auth.Service
	fake  *fakeProm
	svc   *Service
	now   time.Time
}

func newTestEnv(t *testing.T, limits Limits) *testEnv {
	t.Helper()
	s := testutil.Store(t)
	for _, ws := range []string{"ws-old", "ws-new", "ws-x"} {
		testutil.Workspace(t, s, ws)
	}
	a, err := auth.NewService(s, auth.Options{IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour, KioskMaxTTL: time.Hour,
		KioskSessionTTL: time.Minute, MaxFailures: 5, Lockout: time.Minute, PasswordIterations: 1000})
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeProm{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	client, err := NewClient(srv.URL, limits)
	if err != nil {
		t.Fatal(err)
	}
	e := &testEnv{store: s, auth: a, fake: fake, now: T0.Add(4 * time.Hour)}
	e.svc, err = New(client, s, a, Options{Limits: limits, Labels: LabelContract{Target: "instance", IfIndex: "ifIndex"},
		CacheTTL: time.Minute, CacheBytes: 1 << 20, Now: func() time.Time { return e.now }})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func testLimits() Limits {
	l := DefaultLimits()
	l.Timeout = 500 * time.Millisecond
	return l
}

func (e *testEnv) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if err := e.store.Write(ctx, func(tx *sql.Tx) error { _, err := tx.Exec(query, args...); return err }); err != nil {
		t.Fatal(err)
	}
}

// device inserts a device with one address window and (optionally) one
// port with ifIndex windows.
func (e *testEnv) device(t *testing.T, ws, id, address string, from time.Time, to *time.Time) {
	t.Helper()
	e.exec(t, `INSERT INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at)
		VALUES (?, ?, 'switch', 'access', 'verified', 'active', ?, ?, ?)`, ws, id, id, timefmt.Format(from), timefmt.Format(from))
	var end any
	if to != nil {
		end = timefmt.Format(*to)
	}
	e.exec(t, `INSERT INTO management_addresses (workspace_id, device_id, address, source, valid_from, valid_to) VALUES (?, ?, ?, 'test', ?, ?)`,
		ws, id, address, timefmt.Format(from), end)
}

func (e *testEnv) port(t *testing.T, ws, device, id string, windows ...any) {
	t.Helper()
	e.exec(t, `INSERT INTO ports (workspace_id, device_id, id, name_key, display_name, kind, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 'physical', 'present', 'x', 'x')`, ws, device, id, id, id)
	for i := 0; i+2 < len(windows)+1; i += 3 {
		var to any
		if windows[i+2] != nil {
			to = timefmt.Format(windows[i+2].(time.Time))
		}
		e.exec(t, `INSERT INTO port_index_map (workspace_id, device_id, port_id, if_index, boot_epoch, valid_from, valid_to) VALUES (?, ?, ?, ?, 'b', ?, ?)`,
			ws, device, id, windows[i], timefmt.Format(windows[i+1].(time.Time)), to)
	}
}

func (e *testEnv) user(t *testing.T, name string, role auth.Role, ws string) auth.Principal {
	t.Helper()
	id, err := e.auth.CreateUser(ctx, "test", name, "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.auth.Grant(ctx, "test", id, role, ws); err != nil {
		t.Fatal(err)
	}
	var version int64
	if err := e.store.Reader().QueryRow(`SELECT authz_version FROM principals WHERE id=?`, id).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return auth.Principal{ID: id, Kind: "user", Username: name, Bindings: []auth.Binding{{Role: role, Workspace: ws}}, AuthzVersion: version}
}

func wantCode(t *testing.T, err error, code apperr.Code) {
	t.Helper()
	if err == nil || apperr.As(err).Code != code {
		t.Fatalf("got %v, want %s", err, code)
	}
}

func ptr(t time.Time) *time.Time { return &t }

func TestTemplatesAndSelectorsAreServerDefined(t *testing.T) {
	if err := validateTemplates(); err != nil {
		t.Fatal(err)
	}
	labels := LabelContract{Target: "instance", IfIndex: "ifIndex"}
	got := promQL(Templates["interface_traffic"], Templates["interface_traffic"].Expressions[0], labels, Segment{Target: "192.0.2.10", IfIndex: 7})
	if got != `rate(ifHCInOctets{ifIndex="7",instance="192.0.2.10"}[300s]) * 8` {
		t.Fatalf("generated PromQL: %s", got)
	}
	if got := promQL(Templates["device_scrape_up"], Templates["device_scrape_up"].Expressions[0], labels, Segment{Target: "192.0.2.10"}); got != `up{instance="192.0.2.10",job="snmp"}` {
		t.Fatalf("generated PromQL: %s", got)
	}
	// Defence in depth: a hostile value cannot leave its string literal.
	if v := escapeLabelValue(`x"} or vector(1) # \`); v != `"x\"} or vector(1) # \\"` {
		t.Fatalf("escaped value: %s", v)
	}
	for _, name := range TemplateNames() {
		for _, e := range Templates[name].Expressions {
			if !AllowedMetrics[e.Metric] {
				t.Fatalf("%s reads %s outside the allowlist", name, e.Metric)
			}
		}
	}
}

func TestRequestLimits(t *testing.T) {
	e := newTestEnv(t, testLimits())
	e.device(t, "ws-new", "d1", "192.0.2.80", T0, nil)
	e.port(t, "ws-new", "d1", "p1", 5, T0, nil)
	op := e.user(t, "op-new", auth.RoleOperator, "ws-new")
	ok := Request{Template: "interface_traffic", PortID: "p1", Start: T0, End: T0.Add(time.Hour), Step: time.Minute}
	cases := map[string]func(r *Request){
		"unknown template":       func(r *Request) { r.Template = "arbitrary_promql" },
		"step below minimum":     func(r *Request) { r.Step = time.Second },
		"fractional step":        func(r *Request) { r.Step = 15*time.Second + time.Millisecond },
		"range above maximum":    func(r *Request) { r.Start = r.End.Add(-8 * 24 * time.Hour) },
		"too many points":        func(r *Request) { r.Step = 15 * time.Second; r.Start = r.End.Add(-7 * time.Hour) },
		"future":                 func(r *Request) { r.End = e.now.Add(time.Hour) },
		"inverted":               func(r *Request) { r.Start, r.End = r.End, r.Start },
		"port template, no port": func(r *Request) { r.PortID = ""; r.DeviceID = "d1" },
		"port of another ws":     func(r *Request) { r.PortID = "p-unknown" },
	}
	for name, mutate := range cases {
		r := ok
		mutate(&r)
		if _, err := e.svc.Query(ctx, op, "ws-new", r); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if e.fake.queryCount() != 0 {
		t.Fatal("a refused request reached Prometheus")
	}
	kiosk := auth.Principal{ID: "kpr_x", Kind: "kiosk", Bindings: []auth.Binding{{Role: auth.RoleKiosk, Workspace: "ws-new"}}}
	_, err := e.svc.Query(ctx, kiosk, "ws-new", ok)
	wantCode(t, err, apperr.CodeForbidden)
	other := e.user(t, "op-x", auth.RoleOperator, "ws-x")
	_, err = e.svc.Query(ctx, other, "ws-new", ok)
	wantCode(t, err, apperr.CodeForbidden)
	// Through its own Workspace the port does not exist.
	_, err = e.svc.Query(ctx, other, "ws-x", ok)
	wantCode(t, err, apperr.CodeNotFound)
}

// A management address reused by a later event (another Workspace) never
// exposes the earlier event's samples, and vice versa; concurrent use of
// one address by two Workspaces is refused outright.
func TestReusedAddressIsIsolatedByBindingWindows(t *testing.T) {
	e := newTestEnv(t, testLimits())
	reuse := T0.Add(2 * time.Hour)
	e.device(t, "ws-old", "old", "192.0.2.80", T0, ptr(reuse))
	e.device(t, "ws-new", "new", "192.0.2.80", reuse, nil)
	e.fake.add(map[string]string{"__name__": "up", "instance": "192.0.2.80", "job": "snmp"}, T0, e.now, time.Minute, func(at time.Time) string {
		if at.Before(reuse) {
			return "0" // the old event's device was down: a real zero
		}
		return "1"
	})
	viewNew := e.user(t, "viewer-new", auth.RoleViewer, "ws-new")
	viewOld := e.user(t, "viewer-old", auth.RoleViewer, "ws-old")
	req := Request{Template: "device_scrape_up", DeviceID: "new", Start: T0, End: e.now, Step: time.Minute}
	r, err := e.svc.Query(ctx, viewNew, "ws-new", req)
	if err != nil || r.Status != "ok" || len(r.Segments) != 1 {
		t.Fatalf("new event: %+v %v", r, err)
	}
	for _, p := range r.Series[0].Points {
		if at, _ := timefmt.Parse(p.T); at.Before(reuse) || p.V != 1 {
			t.Fatalf("new event received an old event sample %+v", p)
		}
	}
	req.DeviceID = "old"
	r, err = e.svc.Query(ctx, viewOld, "ws-old", req)
	if err != nil || r.Status != "ok" {
		t.Fatalf("old event: %+v %v", r, err)
	}
	zeros := 0
	for _, p := range r.Series[0].Points {
		if at, _ := timefmt.Parse(p.T); at.After(reuse) || p.V != 0 {
			t.Fatalf("old event received a new event sample %+v", p)
		}
		zeros++
	}
	if zeros == 0 {
		t.Fatal("real zero values must be returned as values")
	}
	// A third Workspace claiming the same address at the same time.
	e.device(t, "ws-x", "x", "192.0.2.80", reuse.Add(time.Hour), nil)
	req.DeviceID = "new"
	_, err = e.svc.Query(ctx, viewNew, "ws-new", req)
	wantCode(t, err, apperr.CodeConflict)
}

func TestIfIndexHistorySegments(t *testing.T) {
	e := newTestEnv(t, testLimits())
	change := T0.Add(time.Hour)
	e.device(t, "ws-new", "d", "192.0.2.81", T0, nil)
	e.port(t, "ws-new", "d", "p", 5, T0, change, 105, change, nil)
	for _, ix := range []struct {
		idx      string
		from, to time.Time
	}{{"5", T0, change}, {"105", change, e.now}, {"7", T0, e.now}} {
		e.fake.add(map[string]string{"__name__": "ifHCInOctets", "instance": "192.0.2.81", "ifIndex": ix.idx}, ix.from, ix.to, time.Minute, func(time.Time) string { return ix.idx })
		e.fake.add(map[string]string{"__name__": "ifHCOutOctets", "instance": "192.0.2.81", "ifIndex": ix.idx}, ix.from, ix.to, time.Minute, func(time.Time) string { return ix.idx })
	}
	op := e.user(t, "op-new", auth.RoleOperator, "ws-new")
	r, err := e.svc.Query(ctx, op, "ws-new", Request{Template: "interface_traffic", PortID: "p", Start: T0, End: T0.Add(2 * time.Hour), Step: time.Minute})
	if err != nil || r.Status != "ok" || len(r.Segments) != 2 || r.Segments[0].IfIndex != 5 || r.Segments[1].IfIndex != 105 {
		t.Fatalf("segments: %+v %v", r, err)
	}
	for _, p := range r.Series[0].Points {
		at, _ := timefmt.Parse(p.T)
		if (at.Before(change) && p.V != 5) || (at.After(change) && p.V != 105) || p.V == 7 {
			t.Fatalf("sample from the wrong ifIndex window: %+v", p)
		}
	}
}

func TestErrorsMissingStaleAndZeroAreDistinct(t *testing.T) {
	e := newTestEnv(t, testLimits())
	e.device(t, "ws-new", "d", "192.0.2.82", T0, nil)
	op := e.user(t, "op-new", auth.RoleOperator, "ws-new")
	req := Request{Template: "device_scrape_up", DeviceID: "d", Start: T0, End: T0.Add(time.Hour), Step: time.Minute}
	// No data at all: Unknown, never zero.
	r, err := e.svc.Query(ctx, op, "ws-new", req)
	if err != nil || r.Status != "no_data" || r.Series[0].Quality != "no_data" || len(r.Series[0].Points) != 0 {
		t.Fatalf("no data: %+v %v", r, err)
	}
	// Data that stops early: stale.
	e.fake.add(map[string]string{"__name__": "up", "instance": "192.0.2.82", "job": "snmp"}, T0, T0.Add(10*time.Minute), time.Minute, func(time.Time) string { return "1" })
	req.End = T0.Add(time.Hour + time.Minute) // new key
	if r, err = e.svc.Query(ctx, op, "ws-new", req); err != nil || r.Series[0].Quality != "stale" || r.Series[0].LatestAt == "" {
		t.Fatalf("stale: %+v %v", r, err)
	}
	// NaN samples are dropped and counted, not shown as numbers.
	e.fake.respond = func(w http.ResponseWriter, _ string) bool {
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[%d,"NaN"],[%d,"0"]]}]}}`, T0.Unix(), T0.Unix()+60)
		return true
	}
	req.End = T0.Add(time.Hour + 2*time.Minute)
	if r, err = e.svc.Query(ctx, op, "ws-new", req); err != nil || r.Series[0].InvalidSamples != 1 || len(r.Series[0].Points) != 1 || r.Series[0].Points[0].V != 0 {
		t.Fatalf("NaN: %+v %v", r, err)
	}
	failures := map[string]func(w http.ResponseWriter, _ string) bool{
		"rejected": func(w http.ResponseWriter, _ string) bool {
			w.WriteHeader(422)
			fmt.Fprint(w, `{"status":"error","errorType":"bad_data","error":"parse error"}`)
			return true
		},
		"unavailable": func(w http.ResponseWriter, _ string) bool { w.WriteHeader(503); fmt.Fprint(w, "down"); return true },
		"too_large": func(w http.ResponseWriter, _ string) bool {
			w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[` + strings.Repeat(" ", 9<<20) + `]}}`))
			return true
		},
		"too_many_series": func(w http.ResponseWriter, _ string) bool {
			parts := make([]string, 9)
			for i := range parts {
				parts[i] = fmt.Sprintf(`{"metric":{"x":"%d"},"values":[[%d,"1"]]}`, i, T0.Unix())
			}
			fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[%s]}}`, strings.Join(parts, ","))
			return true
		},
		"ambiguous": func(w http.ResponseWriter, _ string) bool {
			fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"job":"a"},"values":[[%d,"1"]]},{"metric":{"job":"b"},"values":[[%d,"0"]]}]}}`, T0.Unix(), T0.Unix())
			return true
		},
	}
	i := 3
	for kind, fn := range failures {
		e.fake.respond = fn
		i++
		req.End = T0.Add(time.Hour + time.Duration(i)*time.Minute)
		r, err := e.svc.Query(ctx, op, "ws-new", req)
		if err != nil || r.Status != "error" || r.Series[0].Quality != "error" || len(r.Errors) != 1 || !strings.Contains(r.Errors[0], kind) {
			t.Fatalf("%s: %+v %v", kind, r, err)
		}
		// Failures are not cached.
		before := e.fake.queryCount()
		e.svc.Query(ctx, op, "ws-new", req)
		if e.fake.queryCount() == before {
			t.Fatalf("%s: a failed result was served from cache", kind)
		}
	}
	// Timeout.
	e.fake.respond = nil
	e.fake.delay = time.Second
	req.End = T0.Add(2 * time.Hour)
	started := time.Now()
	r, err = e.svc.Query(ctx, op, "ws-new", req)
	if err != nil || r.Status != "error" || !strings.Contains(r.Errors[0], "timeout") || time.Since(started) > 1500*time.Millisecond {
		t.Fatalf("timeout: %+v %v (%v)", r, err, time.Since(started))
	}
}

func TestMergingCachingAndGlobalBudget(t *testing.T) {
	limits := testLimits()
	limits.MaxConcurrency = 2
	limits.Timeout = 2 * time.Second
	e := newTestEnv(t, limits)
	e.device(t, "ws-new", "d", "192.0.2.83", T0, nil)
	e.port(t, "ws-new", "d", "p", 9, T0, nil)
	e.fake.add(map[string]string{"__name__": "ifHCInOctets", "instance": "192.0.2.83", "ifIndex": "9"}, T0, e.now, time.Minute, func(time.Time) string { return "3" })
	e.fake.add(map[string]string{"__name__": "ifHCOutOctets", "instance": "192.0.2.83", "ifIndex": "9"}, T0, e.now, time.Minute, func(time.Time) string { return "4" })
	e.fake.delay = 200 * time.Millisecond
	users := []auth.Principal{e.user(t, "viewer-1", auth.RoleViewer, "ws-new"), e.user(t, "viewer-2", auth.RoleViewer, "ws-new"), e.user(t, "oper-1", auth.RoleOperator, "ws-new")}
	req := Request{Template: "interface_traffic", PortID: "p", Start: T0, End: T0.Add(time.Hour), Step: time.Minute}
	var wg sync.WaitGroup
	results := make([]*Result, 30)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, err := e.svc.Query(ctx, users[i%3], "ws-new", req)
			if err != nil {
				t.Error(err)
				return
			}
			results[i] = r
		}(i)
	}
	wg.Wait()
	if n := e.fake.queryCount(); n != 2 {
		t.Fatalf("30 identical queries sent %d Prometheus requests, want 2 (one per expression)", n)
	}
	shared := 0
	for _, r := range results {
		if r.Shared {
			shared++
		}
		if r.Status != "ok" || len(r.Series[0].Points) != len(results[0].Series[0].Points) {
			t.Fatalf("merged results differ: %+v", r)
		}
	}
	if shared == 0 {
		t.Fatal("no caller joined the flight")
	}
	// Cached afterwards; a binding change is a different key.
	r, _ := e.svc.Query(ctx, users[0], "ws-new", req)
	if !r.Cached || e.fake.queryCount() != 2 {
		t.Fatal("repeat was not served from cache")
	}
	e.exec(t, `UPDATE port_index_map SET valid_to=? WHERE port_id='p'`, timefmt.Format(T0.Add(30*time.Minute)))
	e.exec(t, `INSERT INTO port_index_map (workspace_id, device_id, port_id, if_index, boot_epoch, valid_from) VALUES ('ws-new', 'd', 'p', 99, 'b2', ?)`, timefmt.Format(T0.Add(30*time.Minute)))
	if r, _ = e.svc.Query(ctx, users[0], "ws-new", req); r.Cached || len(r.Segments) != 2 {
		t.Fatalf("binding change must not hit the old cache entry: %+v", r)
	}
	// TTL.
	before := e.fake.queryCount()
	e.now = e.now.Add(2 * time.Minute)
	if r, _ = e.svc.Query(ctx, users[0], "ws-new", req); r.Cached || e.fake.queryCount() == before {
		t.Fatal("expired entry served")
	}
	// Global budget: distinct queries in parallel never exceed 2 in flight.
	e.fake.peak.Store(0)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := req
			r.End = T0.Add(time.Hour + time.Duration(i+10)*time.Minute)
			e.svc.Query(ctx, users[0], "ws-new", r)
		}(i)
	}
	wg.Wait()
	if p := e.fake.peak.Load(); p > 2 || p == 0 {
		t.Fatalf("peak concurrent Prometheus requests %d, budget 2", p)
	}
}

// B0-5: rights revoked while a query is in flight. The revoked caller gets
// nothing; a still-authorised caller sharing the same flight gets the
// result; the revoked principal's sessions are gone.
func TestRevocationDuringASharedQuery(t *testing.T) {
	limits := testLimits()
	limits.Timeout = 5 * time.Second
	e := newTestEnv(t, limits)
	e.device(t, "ws-new", "d", "192.0.2.84", T0, nil)
	e.fake.add(map[string]string{"__name__": "up", "instance": "192.0.2.84", "job": "snmp"}, T0, e.now, time.Minute, func(time.Time) string { return "1" })
	revoked := e.user(t, "leaving", auth.RoleOperator, "ws-new")
	staying := e.user(t, "staying", auth.RoleViewer, "ws-new")
	gate := make(chan struct{})
	e.fake.gate = gate
	req := Request{Template: "device_scrape_up", DeviceID: "d", Start: T0, End: T0.Add(time.Hour), Step: time.Minute}
	type out struct {
		r   *Result
		err error
	}
	first, second := make(chan out, 1), make(chan out, 1)
	go func() { r, err := e.svc.Query(ctx, revoked, "ws-new", req); first <- out{r, err} }()
	for e.fake.queryCount() == 0 {
		time.Sleep(time.Millisecond)
	}
	go func() { r, err := e.svc.Query(ctx, staying, "ws-new", req); second <- out{r, err} }()
	time.Sleep(20 * time.Millisecond)
	if err := e.auth.Revoke(ctx, "test", revoked.ID, auth.RoleOperator, "ws-new"); err != nil {
		t.Fatal(err)
	}
	close(gate)
	a, b := <-first, <-second
	wantCode(t, a.err, apperr.CodeForbidden)
	if b.err != nil || b.r.Status != "ok" || e.fake.queryCount() != 1 {
		t.Fatalf("still-authorised caller: %+v %v (requests %d)", b.r, b.err, e.fake.queryCount())
	}
	// The cached result is not reachable for the revoked principal either.
	_, err := e.svc.Query(ctx, revoked, "ws-new", req)
	if err == nil {
		t.Fatal("revoked principal read the cached result")
	}
	// A caller that gives up does not cancel the shared work.
	e.fake.gate = make(chan struct{})
	req.End = T0.Add(2 * time.Hour)
	cctx, cancel := context.WithCancel(ctx)
	gone := make(chan error, 1)
	go func() { _, err := e.svc.Query(cctx, staying, "ws-new", req); gone <- err }()
	for e.fake.queryCount() < 2 {
		time.Sleep(time.Millisecond)
	}
	third := make(chan out, 1)
	go func() { r, err := e.svc.Query(ctx, staying, "ws-new", req); third <- out{r, err} }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-gone; err == nil {
		t.Fatal("cancelled caller got a result")
	}
	close(e.fake.gate)
	if c := <-third; c.err != nil || c.r.Status != "ok" {
		t.Fatalf("remaining caller: %+v %v", c.r, c.err)
	}
}

// Recording rules follow the naming contract and back every recorded
// template; promtool validates the file in tools/v2/prometheus_isolated.sh.
func TestRecordingRuleNamingContract(t *testing.T) {
	raw, err := os.ReadFile("../../../deploy/v2/prometheus/monitor-v2.rules.yml")
	if err != nil {
		t.Fatal(err)
	}
	name := regexp.MustCompile(`^monitor_v2:[a-z0-9_]+:[a-z0-9_]+$`)
	recorded := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "- record: "); ok {
			if !name.MatchString(v) || !AllowedMetrics[v] {
				t.Fatalf("rule %q breaks the naming contract or is not allowlisted", v)
			}
			recorded[v] = true
		}
	}
	for _, tpl := range Templates {
		if !tpl.Recorded {
			continue
		}
		for _, e := range tpl.Expressions {
			if !recorded[e.Metric] {
				t.Fatalf("template %s reads %s, which no rule records", tpl.Name, e.Metric)
			}
		}
	}
	if len(recorded) == 0 {
		t.Fatal("no rules parsed")
	}
}
