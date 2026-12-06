package prom

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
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
	instants atomic.Int64
	// lookbacks records the lookback_delta parameter of every request.
	lookbacks []string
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
	if err := r.ParseForm(); err != nil || r.Method != http.MethodPost || (r.URL.Path != "/api/v1/query_range" && r.URL.Path != "/api/v1/query") {
		http.Error(w, "bad", 400)
		return
	}
	query := r.PostForm.Get("query")
	f.mu.Lock()
	f.lookbacks = append(f.lookbacks, r.PostForm.Get("lookback_delta"))
	f.mu.Unlock()
	if r.URL.Path == "/api/v1/query" {
		f.instant(w, r, query)
		return
	}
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
	startF, _ := strconv.ParseFloat(r.PostForm.Get("start"), 64)
	endF, _ := strconv.ParseFloat(r.PostForm.Get("end"), 64)
	start, end := int64(math.Ceil(startF)), int64(math.Floor(endF))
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

// instant answers timestamp(metric{...}) at time: the newest sample within
// a 5-minute lookback, per matching series.
func (f *fakeProm) instant(w http.ResponseWriter, r *http.Request, query string) {
	f.instants.Add(1)
	f.mu.Lock()
	delay, gate := f.delay, f.gate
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
	at, _ := strconv.ParseFloat(r.PostForm.Get("time"), 64)
	lookback := 300.0
	if lb, err := time.ParseDuration(r.PostForm.Get("lookback_delta")); err == nil {
		lookback = lb.Seconds()
	}
	m := selectorRe.FindStringSubmatch(query)
	want := map[string]string{"__name__": m[1]}
	for _, mm := range matcherRe.FindAllStringSubmatch(m[2], -1) {
		want[mm[1]] = mm[2]
	}
	type result struct {
		Metric map[string]string `json:"metric"`
		Value  [2]any            `json:"value"`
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
		newest := int64(-1)
		for ts := range s.samples {
			if float64(ts) <= at && float64(ts) > at-lookback && ts > newest {
				newest = ts
			}
		}
		if newest >= 0 {
			out = append(out, result{Metric: map[string]string{}, Value: [2]any{at, strconv.FormatInt(newest, 10)}})
		}
	}
	f.mu.Unlock()
	json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": out}})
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
	if got := promQL(Templates["icmp_ap"], Templates["icmp_ap"].Expressions[0], labels, Segment{Target: "192.0.2.10"}); got != `probe_success{job="infra-ap-ping",target_ip="192.0.2.10"}` {
		t.Fatalf("icmp_ap PromQL: %s", got)
	}
	if got := promQL(Templates["switch_port_health"], Templates["switch_port_health"].Expressions[4], labels, Segment{Target: "192.0.2.10", IfIndex: 7}); got != `ifOperStatus{ifIndex="7",job="infra-switch-ifmib",target_ip="192.0.2.10"}` {
		t.Fatalf("switch_port_health PromQL: %s", got)
	}
	if got := promQL(Templates["firewall_interface_raw"], Templates["firewall_interface_raw"].Expressions[5], labels, Segment{Target: "192.0.2.1", IfIndex: 3}); got != `rate(ifInErrors{ifIndex="3",instance="192.0.2.1",job="firewall-snmp"}[60s])` {
		t.Fatalf("firewall_interface_raw PromQL: %s", got)
	}
	if got := promQL(Templates["firewall_uptime_raw"], Templates["firewall_uptime_raw"].Expressions[0], labels, Segment{Target: "192.0.2.1"}); got != `sysUpTime{job="infra-fw-snmp",target_ip="192.0.2.1"}` {
		t.Fatalf("firewall_uptime_raw PromQL: %s", got)
	}
	if got := promQL(Templates["firewall_unit_uptime_raw"], Templates["firewall_unit_uptime_raw"].Expressions[0], labels, Segment{Target: "192.0.2.2"}); got != `sysUpTime{job="infra-fw-unit-snmp",target_ip="192.0.2.2"}` {
		t.Fatalf("firewall_unit_uptime_raw PromQL: %s", got)
	}
	if _, exists := Templates["icmp_player"]; exists {
		t.Fatalf("icmp_player must not exist in device-scoped prom.Templates")
	}
	// B0-R01 attribution horizons with the default 5-minute lookback.
	for name, want := range map[string]time.Duration{"interface_traffic": 5 * time.Minute, "interface_errors": 5 * time.Minute,
		"device_scrape_up": 5 * time.Minute, "interface_traffic_recorded": 10 * time.Minute,
		"switch_port_health": 5 * time.Minute, "firewall_interface_raw": 5 * time.Minute,
		"firewall_uptime_raw": 5 * time.Minute, "firewall_unit_uptime_raw": 5 * time.Minute} {
		if got := Templates[name].Horizon(5 * time.Minute); got != want {
			t.Fatalf("%s horizon %s, want %s", name, got, want)
		}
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
	// B0-R01: an instant selector looks back 5 minutes: the first
	// attributable point is the binding start plus the lookback, whatever
	// the query range.
	if first, _ := timefmt.Parse(r.Series[0].Points[0].T); !first.Equal(reuse.Add(5 * time.Minute)) {
		t.Fatalf("first point %s, want %s", r.Series[0].Points[0].T, timefmt.Format(reuse.Add(5*time.Minute)))
	}
	late := req
	late.Start = reuse.Add(2*time.Minute + 30*time.Second) // inside the horizon, not step-aligned
	r2, err := e.svc.Query(ctx, viewNew, "ws-new", late)
	if err != nil || r2.Start != timefmt.Format(reuse.Add(3*time.Minute)) || r2.Series[0].Points[0].T != timefmt.Format(reuse.Add(5*time.Minute)) {
		t.Fatalf("query starting after the binding start: %+v %v", r2, err)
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
	if r, err = e.svc.Query(ctx, op, "ws-new", req); err != nil || r.Series[0].Quality != "stale" || r.Series[0].LatestPointAt == "" {
		t.Fatalf("stale: %+v %v", r, err)
	}
	// NaN samples are dropped and counted, not shown as numbers.
	e.fake.respond = func(w http.ResponseWriter, _ string) bool {
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[%d,"NaN"],[%d,"0"]]}]}}`, T0.Unix()+600, T0.Unix()+660)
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
	// B0-R03: flights and cache entries are per principal and version
	// (SECURITY-CONTRACT): ten identical queries of each of three
	// principals make three flights of two range requests each.
	if n := e.fake.queryCount(); n != 6 {
		t.Fatalf("30 queries of 3 principals sent %d range requests, want 6", n)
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
		t.Fatal("no caller joined its principal's flight")
	}
	// Cached afterwards for that principal only; a binding change is a
	// different key.
	before := e.fake.queryCount()
	r, _ := e.svc.Query(ctx, users[0], "ws-new", req)
	if !r.Cached || e.fake.queryCount() != before {
		t.Fatal("repeat was not served from cache")
	}
	e.exec(t, `UPDATE port_index_map SET valid_to=? WHERE port_id='p'`, timefmt.Format(T0.Add(30*time.Minute)))
	e.exec(t, `INSERT INTO port_index_map (workspace_id, device_id, port_id, if_index, boot_epoch, valid_from) VALUES ('ws-new', 'd', 'p', 99, 'b2', ?)`, timefmt.Format(T0.Add(30*time.Minute)))
	if r, _ = e.svc.Query(ctx, users[0], "ws-new", req); r.Cached || len(r.Segments) != 2 {
		t.Fatalf("binding change must not hit the old cache entry: %+v", r)
	}
	// TTL.
	before = e.fake.queryCount()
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

// loginPrincipal returns a session principal (as HTTP requests have).
func (e *testEnv) loginPrincipal(t *testing.T, name string, role auth.Role, ws string) (auth.Principal, string) {
	t.Helper()
	e.user(t, name, role, ws)
	sess, err := e.auth.Login(ctx, name, "correct horse battery staple", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.auth.Authenticate(ctx, sess.Token)
	if err != nil {
		t.Fatal(err)
	}
	return p, sess.Token
}

// B0-R03: rights or the session change while a query is in flight. Each
// case starts queries, blocks Prometheus, applies the change, releases:
// the affected callers (own flight and a joined one) get nothing, an
// unaffected caller gets its result.
func TestRevocationDuringAQuery(t *testing.T) {
	limits := testLimits()
	limits.Timeout = 5 * time.Second
	cases := map[string]func(e *testEnv, p auth.Principal){
		"role revoked":  func(e *testEnv, p auth.Principal) { e.auth.Revoke(ctx, "test", p.ID, auth.RoleViewer, "ws-new") },
		"user disabled": func(e *testEnv, p auth.Principal) { e.auth.DisableUser(ctx, "test", p.ID) },
		"logged out":    func(e *testEnv, p auth.Principal) { e.auth.Logout(ctx, p) },
		"session expired": func(e *testEnv, p auth.Principal) {
			e.exec(t, `UPDATE sessions SET expires_at=? WHERE id_hash=?`, timefmt.Format(time.Now().Add(-time.Minute)), p.SessionID)
		},
		"revoked then granted again": func(e *testEnv, p auth.Principal) {
			e.auth.Revoke(ctx, "test", p.ID, auth.RoleViewer, "ws-new")
			e.auth.Grant(ctx, "test", p.ID, auth.RoleViewer, "ws-new")
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, limits)
			e.device(t, "ws-new", "d", "192.0.2.84", T0, nil)
			e.fake.add(map[string]string{"__name__": "up", "instance": "192.0.2.84", "job": "snmp"}, T0, e.now, time.Minute, func(time.Time) string { return "1" })
			affected, token := e.loginPrincipal(t, "leaving", auth.RoleViewer, "ws-new")
			other, _ := e.loginPrincipal(t, "staying", auth.RoleViewer, "ws-new")
			e.fake.gate = make(chan struct{})
			req := Request{Template: "device_scrape_up", DeviceID: "d", Start: T0, End: T0.Add(time.Hour), Step: time.Minute}
			type out struct {
				r   *Result
				err error
			}
			a, b, c := make(chan out, 1), make(chan out, 1), make(chan out, 1)
			go func() { r, err := e.svc.Query(ctx, affected, "ws-new", req); a <- out{r, err} }()
			go func() { r, err := e.svc.Query(ctx, other, "ws-new", req); b <- out{r, err} }()
			for e.fake.queryCount() < 2 {
				time.Sleep(time.Millisecond)
			}
			go func() { r, err := e.svc.Query(ctx, affected, "ws-new", req); c <- out{r, err} }() // joins the affected flight
			for e.svc.flights.shared.load() < 1 {
				time.Sleep(time.Millisecond)
			}
			change(e, affected)
			close(e.fake.gate)
			ra, rb, rc := <-a, <-b, <-c
			if ra.err == nil || rc.err == nil {
				t.Fatalf("affected caller received a result: %+v %+v", ra.r, rc.r)
			}
			if rb.err != nil || rb.r.Status != "ok" {
				t.Fatalf("unaffected caller: %+v %v", rb.r, rb.err)
			}
			// The cached result is not reachable through the old session.
			if _, err := e.svc.Query(ctx, affected, "ws-new", req); err == nil {
				t.Fatal("old session read the cached result")
			}
			if name != "revoked then granted again" {
				return
			}
			// A new login after the re-grant works; the old session never does.
			if _, err := e.auth.Authenticate(ctx, token); err == nil {
				t.Fatal("revoked session accepted again after a re-grant")
			}
			sess, err := e.auth.Login(ctx, "leaving", "correct horse battery staple", "127.0.0.1")
			if err != nil {
				t.Fatal(err)
			}
			fresh, _ := e.auth.Authenticate(ctx, sess.Token)
			if r, err := e.svc.Query(ctx, fresh, "ws-new", req); err != nil || r.Status != "ok" {
				t.Fatalf("new session after re-grant: %v", err)
			}
		})
	}
}

// B0-R02: the binding changes while Prometheus answers; the result is
// discarded, nothing is cached, and the retry sees the new binding.
func TestBindingChangeDuringAQuery(t *testing.T) {
	limits := testLimits()
	limits.Timeout = 5 * time.Second
	changes := map[string]func(t *testing.T, e *testEnv){
		"another workspace claims the address": func(t *testing.T, e *testEnv) { e.device(t, "ws-x", "x", "192.0.2.87", T0.Add(30*time.Minute), nil) },
		"address moved": func(t *testing.T, e *testEnv) {
			e.exec(t, `UPDATE management_addresses SET valid_to=? WHERE device_id='d'`, timefmt.Format(T0.Add(40*time.Minute)))
		},
		"ifIndex remapped": func(t *testing.T, e *testEnv) {
			e.exec(t, `UPDATE port_index_map SET valid_to=? WHERE port_id='p'`, timefmt.Format(T0.Add(20*time.Minute)))
			e.exec(t, `INSERT INTO port_index_map (workspace_id, device_id, port_id, if_index, boot_epoch, valid_from) VALUES ('ws-new','d','p',77,'b2',?)`, timefmt.Format(T0.Add(20*time.Minute)))
		},
		"history window corrected": func(t *testing.T, e *testEnv) {
			e.exec(t, `UPDATE port_index_map SET valid_from=? WHERE port_id='p'`, timefmt.Format(T0.Add(10*time.Minute)))
		},
	}
	for name, change := range changes {
		for _, cached := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s cached=%t", name, cached), func(t *testing.T) {
				e := newTestEnv(t, limits)
				e.device(t, "ws-new", "d", "192.0.2.87", T0, nil)
				e.port(t, "ws-new", "d", "p", 5, T0, nil)
				for _, m := range []string{"ifHCInOctets", "ifHCOutOctets"} {
					e.fake.add(map[string]string{"__name__": m, "instance": "192.0.2.87", "ifIndex": "5"}, T0, e.now, time.Minute, func(time.Time) string { return "1" })
				}
				v, _ := e.loginPrincipal(t, "viewer-new", auth.RoleViewer, "ws-new")
				req := Request{Template: "interface_traffic", PortID: "p", Start: T0, End: T0.Add(time.Hour), Step: time.Minute}
				if cached {
					if _, err := e.svc.Query(ctx, v, "ws-new", req); err != nil {
						t.Fatal(err)
					}
				}
				once := true
				e.svc.afterExecute = func() {
					if once {
						once = false
						change(t, e)
					}
				}
				_, err := e.svc.Query(ctx, v, "ws-new", req)
				wantCode(t, err, apperr.CodeConflict)
				e.svc.afterExecute = nil
				r, err := e.svc.Query(ctx, v, "ws-new", req)
				if name == "another workspace claims the address" {
					wantCode(t, err, apperr.CodeConflict)
					return
				}
				if err != nil || r.Cached {
					t.Fatalf("retry after the change must be a fresh query on the new binding: %+v %v", r, err)
				}
			})
		}
	}
}

// B0-R05: bounded history reads and bounded flights.
func TestResourceBudgets(t *testing.T) {
	limits := testLimits()
	limits.Timeout = 5 * time.Second
	limits.MaxFlights, limits.MaxWaiters = 3, 4
	e := newTestEnv(t, limits)
	e.device(t, "ws-new", "d", "192.0.2.86", T0, nil)
	e.exec(t, `INSERT INTO ports (workspace_id, device_id, id, name_key, display_name, kind, state, created_at, updated_at) VALUES ('ws-new','d','p','p','p','physical','present','x','x')`)
	for chunk := 0; chunk < 20000; chunk += 2000 {
		if err := e.store.Write(ctx, func(tx *sql.Tx) error {
			for i := chunk; i < chunk+2000; i++ {
				if _, err := tx.Exec(`INSERT INTO port_index_map (workspace_id, device_id, port_id, if_index, boot_epoch, valid_from, valid_to) VALUES ('ws-new','d','p',?, 'b', ?, ?)`,
					i+1, timefmt.Format(T0.Add(time.Duration(i)*time.Millisecond)), timefmt.Format(T0.Add(time.Duration(i+1)*time.Millisecond))); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	v, _ := e.loginPrincipal(t, "viewer-new", auth.RoleViewer, "ws-new")
	rowsBefore := windowRowsRead.load()
	started := time.Now()
	_, err := e.svc.Query(ctx, v, "ws-new", Request{Template: "interface_traffic", PortID: "p", Start: T0, End: T0.Add(time.Hour), Step: time.Minute})
	wantCode(t, err, apperr.CodeBadRequest)
	if d := time.Since(started); d > 2*time.Second || e.fake.queryCount() != 0 {
		t.Fatalf("20000 history windows refused in %v, %d requests", d, e.fake.queryCount())
	}
	if n := windowRowsRead.load() - rowsBefore; n > int64(2*(limits.MaxSegments+1)) {
		t.Fatalf("read %d history rows to refuse a query (bound %d)", n, 2*(limits.MaxSegments+1))
	}
	// The read is an index range scan that stops at the limit, never a
	// sort of the whole history.
	for q, index := range map[string]string{
		`SELECT if_index FROM port_index_map WHERE workspace_id='ws-new' AND port_id='p' AND valid_from <= 'z' AND (valid_to IS NULL OR valid_to >= 'a') ORDER BY valid_from LIMIT 33`:        "port_index_map_port_time",
		`SELECT address FROM management_addresses WHERE workspace_id='ws-new' AND device_id='d' AND valid_from <= 'z' AND (valid_to IS NULL OR valid_to >= 'a') ORDER BY valid_from LIMIT 33`: "management_addresses_device_time",
	} {
		rows, err := e.store.Reader().Query(`EXPLAIN QUERY PLAN ` + q)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			rows.Scan(&id, &parent, &unused, &detail)
			plan = append(plan, detail)
		}
		rows.Close()
		joined := strings.Join(plan, "; ")
		if !strings.Contains(joined, index) || strings.Contains(joined, "TEMP B-TREE") {
			t.Fatalf("history read plan: %s", joined)
		}
	}
	// Flights: 3 distinct queries at most; a fourth distinct one is refused
	// at once; a flight accepts 4 waiters, the fifth is refused.
	e.device(t, "ws-new", "g", "192.0.2.89", T0, nil)
	e.fake.add(map[string]string{"__name__": "up", "instance": "192.0.2.89", "job": "snmp"}, T0, e.now, time.Minute, func(time.Time) string { return "1" })
	e.fake.gate = make(chan struct{})
	base := Request{Template: "device_scrape_up", DeviceID: "g", Start: T0, End: T0.Add(time.Hour), Step: time.Minute}
	errs := make(chan error, 32)
	launch := func(r Request) { go func() { _, err := e.svc.Query(ctx, v, "ws-new", r); errs <- err }() }
	for i := 0; i < 3; i++ {
		r := base
		r.End = T0.Add(time.Hour + time.Duration(i)*time.Minute)
		launch(r)
	}
	for e.svc.flights.active() < 3 {
		time.Sleep(time.Millisecond)
	}
	extra := base
	extra.End = T0.Add(2 * time.Hour)
	_, err = e.svc.Query(ctx, v, "ws-new", extra)
	wantCode(t, err, apperr.CodeUnavailable)
	for i := 0; i < 5; i++ {
		launch(base)
	}
	deadline := time.Now().Add(2 * time.Second)
	for e.svc.flights.rejected.load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(e.fake.gate)
	failed := 0
	for i := 0; i < 8; i++ {
		if err := <-errs; err != nil {
			wantCode(t, err, apperr.CodeUnavailable)
			failed++
		}
	}
	c := e.svc.Counters()
	if failed != 1 || c["peak_flights"] != 3 || c["peak_waiters"] != 4 || c["capacity_rejected"] != 2 || c["active_flights"] != 0 {
		t.Fatalf("flight budget: failed %d, counters %v", failed, c)
	}
	// A caller whose context ends leaves at once; the flight finishes and
	// is released.
	e.fake.gate = make(chan struct{})
	cctx, cancel := context.WithCancel(ctx)
	gone := make(chan error, 1)
	r := base
	r.End = T0.Add(3 * time.Hour)
	go func() { _, err := e.svc.Query(cctx, v, "ws-new", r); gone <- err }()
	for e.svc.flights.active() < 1 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-gone:
		if err == nil {
			t.Fatal("cancelled caller got a result")
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled caller did not leave")
	}
	close(e.fake.gate)
	for e.svc.flights.active() != 0 {
		time.Sleep(time.Millisecond)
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

// B0-R09: another holder inside the full source window of any returned
// point refuses the query, even when the query range itself does not
// overlap that holder; exact boundaries are not overlaps.
func TestSourceWindowAttribution(t *testing.T) {
	e := newTestEnv(t, testLimits())
	e.device(t, "ws-new", "a", "192.0.2.95", T0, nil) // A holds X throughout
	e.port(t, "ws-new", "a", "pa", 5, T0, nil)
	e.device(t, "ws-x", "b", "192.0.2.95", T0.Add(118*time.Minute), ptr(T0.Add(121*time.Minute))) // B: 09:58-10:01
	e.fake.add(map[string]string{"__name__": "up", "instance": "192.0.2.95", "job": "snmp"}, T0, e.now, time.Minute, func(time.Time) string { return "1" })
	for _, m := range []string{"ifHCInOctets", "ifHCOutOctets", "monitor_v2:interface_in_bits:rate5m", "monitor_v2:interface_out_bits:rate5m"} {
		e.fake.add(map[string]string{"__name__": m, "instance": "192.0.2.95", "ifIndex": "5"}, T0, e.now, time.Minute, func(time.Time) string { return "1" })
	}
	v := e.user(t, "viewer-a", auth.RoleViewer, "ws-new")
	q := func(tpl, device, port string, startMin int) (*Result, error) {
		return e.svc.Query(ctx, v, "ws-new", Request{Template: tpl, DeviceID: device, PortID: port, Start: T0.Add(time.Duration(startMin) * time.Minute), End: T0.Add(150 * time.Minute), Step: time.Minute})
	}
	before := e.fake.queryCount()
	for _, c := range []struct {
		tpl, device, port string
		start             int
		refused           bool
	}{
		{"device_scrape_up", "a", "", 122, true},            // 10:02: (09:57, ...] reaches B
		{"device_scrape_up", "a", "", 125, true},            // 10:05: (10:00, ...] reaches B
		{"device_scrape_up", "a", "", 126, false},           // 10:06: (10:01, ...]; B ended at 10:01 (half-open)
		{"interface_traffic", "", "pa", 124, true},          // raw rate, 5-minute window
		{"interface_traffic", "", "pa", 126, false},         //
		{"interface_traffic_recorded", "", "pa", 126, true}, // recorded: lookback + rule window = 10 minutes
		{"interface_traffic_recorded", "", "pa", 131, false},
		{"device_scrape_up", "a", "", 0, true}, // a range spanning B
	} {
		r, err := q(c.tpl, c.device, c.port, c.start)
		if c.refused {
			wantCode(t, err, apperr.CodeConflict)
			continue
		}
		if err != nil || r.Status != "ok" || r.Series[0].Points[0].T != timefmt.Format(T0.Add(time.Duration(c.start)*time.Minute)) {
			t.Fatalf("%s from +%dm: %+v %v", c.tpl, c.start, r, err)
		}
	}
	if e.fake.queryCount()-before != 1+2+2 { // only the three allowed queries
		t.Fatalf("refused queries reached Prometheus: %d range requests", e.fake.queryCount()-before)
	}
	// Freshness probe with a longer lookback reaches B although the points
	// do not: freshness is unknown, not fresh.
	e2 := newTestEnv(t, testLimits())
	e2.svc.opts.LookbackDelta = 10 * time.Minute
	e2.svc.client.lookback = 10 * time.Minute
	e2.device(t, "ws-new", "a", "192.0.2.95", T0, nil)
	e2.port(t, "ws-new", "a", "pa", 5, T0, nil)
	e2.device(t, "ws-x", "b", "192.0.2.95", T0.Add(118*time.Minute), ptr(T0.Add(121*time.Minute)))
	for _, m := range []string{"ifHCInOctets", "ifHCOutOctets"} {
		e2.fake.add(map[string]string{"__name__": m, "instance": "192.0.2.95", "ifIndex": "5"}, T0, e2.now, time.Minute, func(time.Time) string { return "1" })
	}
	v2 := e2.user(t, "viewer-a", auth.RoleViewer, "ws-new")
	r, err := e2.svc.Query(ctx, v2, "ws-new", Request{Template: "interface_traffic", PortID: "pa", Start: T0.Add(126 * time.Minute), End: T0.Add(128 * time.Minute), Step: time.Minute})
	if err != nil || r.Series[0].Freshness != "unknown" || r.Series[0].Quality != "unknown" || len(r.Series[0].Points) == 0 {
		t.Fatalf("freshness probe reaching another holder: %+v %v", r, err)
	}
	// Every request carried the lookback the attribution rules assume.
	for _, lb := range append(append([]string{}, e.fake.lookbacks...), e2.fake.lookbacks...) {
		if lb != "300000ms" && lb != "600000ms" {
			t.Fatalf("request without the configured lookback_delta: %q", lb)
		}
	}
	if len(e2.fake.lookbacks) == 0 || e2.fake.lookbacks[0] != "600000ms" {
		t.Fatalf("lookbacks %v", e2.fake.lookbacks)
	}
}

// B0-R10: an ended binding (released address, ended or frozen ifIndex
// window) keeps its history but is never current health.
func TestEndedBindingIsHistorical(t *testing.T) {
	e := newTestEnv(t, testLimits())
	e.device(t, "ws-new", "gone", "192.0.2.96", T0, ptr(T0.Add(60*time.Minute)))
	e.device(t, "ws-new", "here", "192.0.2.98", T0, nil)
	for _, ip := range []string{"192.0.2.96", "192.0.2.98"} {
		e.fake.add(map[string]string{"__name__": "up", "instance": ip, "job": "snmp"}, T0, e.now, time.Minute, func(time.Time) string { return "1" })
	}
	v := e.user(t, "viewer-a", auth.RoleViewer, "ws-new")
	instants := e.fake.instants.Load()
	r, err := e.svc.Query(ctx, v, "ws-new", Request{Template: "device_scrape_up", DeviceID: "gone", Start: T0, End: T0.Add(3 * time.Hour), Step: time.Minute})
	if n := e.fake.instants.Load() - instants; n != 0 {
		t.Fatalf("an ended binding was probed for freshness (%d instant queries): its freshness is never shown", n)
	}
	if err != nil || r.BindingCurrent || r.Series[0].Quality != "historical" || r.Series[0].Freshness != "ended" || len(r.Series[0].Points) == 0 {
		t.Fatalf("released address: %+v %v", r, err)
	}
	r, err = e.svc.Query(ctx, v, "ws-new", Request{Template: "device_scrape_up", DeviceID: "here", Start: T0, End: T0.Add(3 * time.Hour), Step: time.Minute})
	if err != nil || !r.BindingCurrent || r.Series[0].Quality != "ok" || r.Series[0].Freshness != "fresh" {
		t.Fatalf("held address: %+v %v", r, err)
	}
	// A query ending while the binding still held is current for its end.
	r, err = e.svc.Query(ctx, v, "ws-new", Request{Template: "device_scrape_up", DeviceID: "gone", Start: T0, End: T0.Add(50 * time.Minute), Step: time.Minute})
	if err != nil || !r.BindingCurrent || r.Series[0].Quality != "ok" {
		t.Fatalf("range ending before the release: %+v %v", r, err)
	}
}

// B0-R10: the entry budget is taken before any database read; refused
// requests cost no binding resolution; cache hits and cancellation release
// their slot.
func TestEntryBudget(t *testing.T) {
	limits := testLimits()
	limits.Timeout = 5 * time.Second
	limits.MaxRequests = 2
	e := newTestEnv(t, limits)
	e.device(t, "ws-new", "d", "192.0.2.99", T0, nil)
	e.fake.add(map[string]string{"__name__": "up", "instance": "192.0.2.99", "job": "snmp"}, T0, e.now, time.Minute, func(time.Time) string { return "1" })
	v := e.user(t, "viewer-a", auth.RoleViewer, "ws-new")
	req := func(end int) Request {
		return Request{Template: "device_scrape_up", DeviceID: "d", Start: T0, End: T0.Add(time.Duration(end) * time.Minute), Step: time.Minute}
	}
	if _, err := e.svc.Query(ctx, v, "ws-new", req(60)); err != nil { // warm the cache
		t.Fatal(err)
	}
	e.fake.gate = make(chan struct{})
	errs := make(chan error, 4)
	cctx, cancel := context.WithCancel(ctx)
	go func() { _, err := e.svc.Query(cctx, v, "ws-new", req(61)); errs <- err }()
	go func() { _, err := e.svc.Query(ctx, v, "ws-new", req(62)); errs <- err }()
	for len(e.svc.admit) < 2 {
		time.Sleep(time.Millisecond)
	}
	resolves := e.svc.Counters()["binding_resolves"]
	// Refusal is immediate: a short deadline would turn waiting into a
	// different error.
	rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
	defer rcancel()
	for i := 0; i < 50; i++ {
		_, err := e.svc.Query(rctx, v, "ws-new", req(70+i%5))
		wantCode(t, err, apperr.CodeUnavailable)
	}
	_, err := e.svc.Query(rctx, v, "ws-new", req(60)) // even a cache hit waits for a slot
	wantCode(t, err, apperr.CodeUnavailable)
	if c := e.svc.Counters(); c["binding_resolves"] != resolves || c["admission_rejected"] != 51 || c["peak_admitted"] != 2 {
		t.Fatalf("refused requests read the database or were not counted: %v", c)
	}
	cancel() // a cancelled caller releases its slot at once
	if err := <-errs; err == nil {
		t.Fatal("cancelled caller got a result")
	}
	if r, err := e.svc.Query(ctx, v, "ws-new", req(60)); err != nil || !r.Cached {
		t.Fatalf("cache hit after a slot was released: %+v %v", r, err)
	}
	close(e.fake.gate)
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	for len(e.svc.admit) != 0 {
		time.Sleep(time.Millisecond)
	}
}

// B0-R12: the current binding decides current health. When the binding
// that holds at the end of the range has no attributable data yet (address
// or ifIndex switched, a frozen port resumed, a recording rule still
// waiting for its window), the earlier binding's values stay readable as
// history but its freshness never makes the current metric fresh / ok.
func TestCurrentBindingWithoutAttributableData(t *testing.T) {
	switchAt := T0.Add(120 * time.Minute)
	min := func(m int) time.Time { return switchAt.Add(time.Duration(m) * time.Minute) }
	one := func(time.Time) string { return "1" }
	type env struct {
		*testEnv
		v auth.Principal
	}
	newEnv := func(lookback time.Duration) env {
		e := newTestEnv(t, testLimits())
		if lookback > 0 {
			e.svc.opts.LookbackDelta = lookback
			e.svc.client.lookback = lookback
		}
		return env{e, e.user(t, "viewer-a", auth.RoleViewer, "ws-new")}
	}
	// addressSwitch: device d moves from .101 to .102 at switchAt.
	addressSwitch := func(e env, newHasData bool) {
		e.device(t, "ws-new", "d", "192.0.2.101", T0, ptr(switchAt))
		e.exec(t, `INSERT INTO management_addresses (workspace_id, device_id, address, source, valid_from, valid_to) VALUES ('ws-new', 'd', '192.0.2.102', 'test', ?, NULL)`, timefmt.Format(switchAt))
		addrs := []string{"192.0.2.101"}
		if newHasData {
			addrs = append(addrs, "192.0.2.102")
		}
		for _, ip := range addrs {
			e.fake.add(map[string]string{"__name__": "up", "instance": ip, "job": "snmp"}, T0, e.now, time.Minute, one)
			for _, m := range []string{"ifHCInOctets", "ifHCOutOctets", "monitor_v2:interface_in_bits:rate5m", "monitor_v2:interface_out_bits:rate5m"} {
				e.fake.add(map[string]string{"__name__": m, "instance": ip, "ifIndex": "5"}, T0, e.now, time.Minute, one)
			}
		}
	}
	portData := func(e env, ip string, indexes ...string) {
		e.fake.add(map[string]string{"__name__": "up", "instance": ip, "job": "snmp"}, T0, e.now, time.Minute, one)
		for _, ix := range indexes {
			for _, m := range []string{"ifHCInOctets", "ifHCOutOctets"} {
				e.fake.add(map[string]string{"__name__": m, "instance": ip, "ifIndex": ix}, T0, e.now, time.Minute, one)
			}
		}
	}
	query := func(e env, tpl, device, port string, end time.Time) *Result {
		t.Helper()
		r, err := e.svc.Query(ctx, e.v, "ws-new", Request{Template: tpl, DeviceID: device, PortID: port, Start: T0.Add(60 * time.Minute), End: end, Step: time.Minute})
		if err != nil {
			t.Fatalf("%s to %s: %v", tpl, timefmt.Format(end), err)
		}
		return r
	}
	// pending: only history before switchAt, current not yet attributable.
	pending := func(label string, r *Result, currentFrom time.Time) {
		t.Helper()
		if !r.BindingCurrent || r.CurrentFrom != timefmt.Format(currentFrom) {
			t.Fatalf("%s: binding_current=%t current_from=%q, want true and %s", label, r.BindingCurrent, r.CurrentFrom, timefmt.Format(currentFrom))
		}
		for _, s := range r.Series {
			if s.Quality != "historical" || s.Freshness != "pending" || len(s.Points) == 0 {
				t.Fatalf("%s %s: quality=%s freshness=%s points=%d, want historical/pending with history", label, s.Name, s.Quality, s.Freshness, len(s.Points))
			}
			if s.SourceSampleAt != "" || s.RuleEvaluatedAt != "" {
				t.Fatalf("%s %s: earlier binding's freshness evidence reported: %+v", label, s.Name, s)
			}
			for _, p := range s.Points {
				if at, _ := timefmt.Parse(p.T); !at.Before(switchAt) {
					t.Fatalf("%s %s: point %s after the switch", label, s.Name, p.T)
				}
			}
		}
	}
	current := func(label string, r *Result, firstCurrent time.Time) {
		t.Helper()
		if !r.BindingCurrent || r.CurrentFrom != "" {
			t.Fatalf("%s: binding_current=%t current_from=%q", label, r.BindingCurrent, r.CurrentFrom)
		}
		for _, s := range r.Series {
			if s.Quality != "ok" || s.Freshness != "fresh" {
				t.Fatalf("%s %s: quality=%s freshness=%s, want ok/fresh", label, s.Name, s.Quality, s.Freshness)
			}
			found := false
			for _, p := range s.Points {
				found = found || p.T == timefmt.Format(firstCurrent)
			}
			if !found {
				t.Fatalf("%s %s: no current point at %s", label, s.Name, timefmt.Format(firstCurrent))
			}
		}
	}

	// Address switch, gauge (horizon = lookback 5m).
	e := newEnv(0)
	addressSwitch(e, true)
	pending("address switch gauge", query(e, "device_scrape_up", "d", "", min(2)), min(5))
	current("address switch gauge later", query(e, "device_scrape_up", "d", "", min(10)), min(5))

	// ifIndex switch, raw rate (horizon = 5m).
	e = newEnv(0)
	e.device(t, "ws-new", "d", "192.0.2.103", T0, nil)
	e.port(t, "ws-new", "d", "p", 5, T0, switchAt, 7, switchAt, nil)
	portData(e, "192.0.2.103", "5", "7")
	pending("ifIndex switch", query(e, "interface_traffic", "", "p", min(2)), min(5))
	current("ifIndex switch later", query(e, "interface_traffic", "", "p", min(10)), min(5))

	// Frozen port resumed (window gap 100m..120m, same ifIndex).
	e = newEnv(0)
	e.device(t, "ws-new", "d", "192.0.2.104", T0, nil)
	e.port(t, "ws-new", "d", "p", 5, T0, T0.Add(100*time.Minute), 5, switchAt, nil)
	portData(e, "192.0.2.104", "5")
	pending("frozen then resumed", query(e, "interface_traffic", "", "p", min(2)), min(5))
	current("frozen then resumed later", query(e, "interface_traffic", "", "p", min(10)), min(5))

	// Recording rule waiting window: raw rate would be attributable from
	// +5m, the recorded series only from +10m (lookback + rule window).
	e = newEnv(0)
	addressSwitch(e, true)
	e.port(t, "ws-new", "d", "p", 5, T0, nil)
	pending("recorded waiting", query(e, "interface_traffic_recorded", "", "p", min(8)), min(10))
	current("recorded later", query(e, "interface_traffic_recorded", "", "p", min(15)), min(10))

	// The current holder is attributable but has no data at all: history
	// only, never ok, and the earlier holder's sample is not its freshness.
	e = newEnv(0)
	addressSwitch(e, false)
	r := query(e, "device_scrape_up", "d", "", min(15))
	if !r.BindingCurrent || r.CurrentFrom != "" || r.Series[0].Quality != "historical" || r.Series[0].Freshness != "stale" || len(r.Series[0].Points) == 0 {
		t.Fatalf("silent current holder: %+v", r)
	}
	// The current holder's source is fresh (a sample at +4m30s, inside the
	// probe's lookback) but no evaluation instant of the range has an
	// attributable value yet: history, freshness pending, never fresh.
	e.fake.add(map[string]string{"__name__": "up", "instance": "192.0.2.102", "job": "snmp"}, min(4).Add(30*time.Second), min(4).Add(30*time.Second), time.Minute, one)
	r = query(e, "device_scrape_up", "d", "", min(6))
	if !r.BindingCurrent || r.CurrentFrom != "" || r.Series[0].Quality != "historical" || r.Series[0].Freshness != "pending" || len(r.Series[0].Points) == 0 {
		t.Fatalf("current source fresh without a current value: %+v", r.Series[0])
	}
}

// B0-R12: the freshness of a recorded series also checks the full source
// window of the rule evaluation it reports, (ruleAt - window, ruleAt]:
// another holder there makes freshness unknown, even when the probe's own
// lookback does not reach it.
func TestRecordedFreshnessChecksTheRuleSourceWindow(t *testing.T) {
	e := newTestEnv(t, testLimits())
	ip := "192.0.2.105"
	ref := T0.Add(150 * time.Minute)
	ruleAt := ref.Add(-time.Minute) // within the 5m probe lookback
	one := func(time.Time) string { return "1" }
	e.fake.add(map[string]string{"__name__": "ifHCInOctets", "instance": ip, "ifIndex": "5"}, T0, ref, time.Minute, one)
	e.fake.add(map[string]string{"__name__": "ifHCOutOctets", "instance": ip, "ifIndex": "5"}, T0, ref, time.Minute, one)
	for _, m := range []string{"monitor_v2:interface_in_bits:rate5m", "monitor_v2:interface_out_bits:rate5m"} {
		e.fake.add(map[string]string{"__name__": m, "instance": ip, "ifIndex": "5"}, T0, ruleAt, time.Minute, one)
	}
	tpl := Templates["interface_traffic_recorded"]
	run := func(others []Interval) []SeriesResult {
		seg := Segment{From: T0, To: ref, BindingFrom: T0, Target: ip, IfIndex: 5, Others: others}
		series := []SeriesResult{{Points: []Point{{T: timefmt.Format(ref)}}}, {Points: []Point{{T: timefmt.Format(ref)}}}}
		r := &Result{}
		e.svc.freshness(ctx, tpl, Request{End: ref}, seg, r, series)
		return series
	}
	for _, s := range run(nil) {
		if s.Freshness != "fresh" {
			t.Fatalf("no other holder: %+v", s)
		}
	}
	// Another holder at ref-6m+10s .. ref-5m: inside the rule's source
	// window (ruleAt-5m, ruleAt] = (ref-6m, ref-1m], outside the probe
	// lookback (ref-5m, ref] (holding windows are half-open).
	other := Interval{From: ref.Add(-6*time.Minute + 10*time.Second), To: ref.Add(-5 * time.Minute)}
	if other.overlaps(ref.Add(-5*time.Minute), ref) {
		t.Fatal("test setup: the other holder must lie outside the probe lookback")
	}
	for _, s := range run([]Interval{other}) {
		if s.Freshness != "unknown" {
			t.Fatalf("other holder inside the rule source window: freshness %s", s.Freshness)
		}
	}
}
