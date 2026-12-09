package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

var t0 = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

func allOn() Rules {
	return Rules{Sustain: 60 * time.Second, Recover: 60 * time.Second, Withdraw: time.Hour,
		Enabled: map[string]bool{CategoryInfra: true, CategoryPlayerPing: true, CategoryAPICMP: true, CategoryAPController: true}}
}

func sig(key, cat string, st Status) Signal {
	return Signal{Key: key, Category: cat, Subject: key, Status: st}
}

// run feeds one signal per second for d seconds and returns the transitions.
func run(states map[string]State, s Signal, from time.Time, secs int, rules Rules) (map[string]State, []Transition, time.Time) {
	var all []Transition
	at := from
	for i := 0; i < secs; i++ {
		var tr []Transition
		states, tr = Step(states, []Signal{s}, rules, at)
		all = append(all, tr...)
		at = at.Add(time.Second)
	}
	return states, all, at
}

func kinds(tr []Transition) string {
	var out []string
	for _, t := range tr {
		out = append(out, t.Kind)
	}
	return strings.Join(out, ",")
}

func TestStepSustainAndDedup(t *testing.T) {
	r := allOn()
	st, tr, at := run(nil, sig("core", CategoryInfra, StatusProblem), t0, 60, r)
	if len(tr) != 0 || st["core"].Phase != PhasePending {
		t.Fatalf("fired before the sustain period: %v %v", kinds(tr), st["core"].Phase)
	}
	st, tr, at = run(st, sig("core", CategoryInfra, StatusProblem), at, 300, r)
	if kinds(tr) != "firing" {
		t.Fatalf("a long outage must notify exactly once, got %q", kinds(tr))
	}
	// A flap shorter than the recover period is not a recovery and never
	// a second firing.
	st, tr, at = run(st, sig("core", CategoryInfra, StatusOK), at, 30, r)
	st, tr2, at := run(st, sig("core", CategoryInfra, StatusProblem), at, 120, r)
	if len(tr)+len(tr2) != 0 {
		t.Fatalf("flap produced %q / %q", kinds(tr), kinds(tr2))
	}
	_, tr, _ = run(st, sig("core", CategoryInfra, StatusOK), at, 61, r)
	if kinds(tr) != "resolved" {
		t.Fatalf("sustained OK must resolve once, got %q", kinds(tr))
	}
}

func TestStepUnknownNeverRecoversOrFires(t *testing.T) {
	r := allOn()
	// Pending + unknown: the sustain is not proven.
	st, _, at := run(nil, sig("a", CategoryInfra, StatusProblem), t0, 30, r)
	st, tr, at := run(st, sig("a", CategoryInfra, StatusUnknown), at, 120, r)
	if len(tr) != 0 || len(st) != 0 {
		t.Fatalf("unknown completed a sustain: %q %v", kinds(tr), st)
	}
	// Firing + unknown for longer than the recover period: still open.
	st, _, at = run(nil, sig("a", CategoryInfra, StatusProblem), at, 61, r)
	st, tr, at = run(st, sig("a", CategoryInfra, StatusUnknown), at, 600, r)
	if len(tr) != 0 || st["a"].Phase != PhaseFiring {
		t.Fatalf("stale signal recovered an alert: %q %v", kinds(tr), st["a"].Phase)
	}
	// OK interrupted by unknown restarts the recovery clock.
	st, _, at = run(st, sig("a", CategoryInfra, StatusOK), at, 50, r)
	st, _, at = run(st, sig("a", CategoryInfra, StatusUnknown), at, 5, r)
	st, tr, at = run(st, sig("a", CategoryInfra, StatusOK), at, 50, r)
	if len(tr) != 0 {
		t.Fatalf("OK periods across unknown were added up: %q", kinds(tr))
	}
	_, tr, _ = run(st, sig("a", CategoryInfra, StatusOK), at, 15, r)
	if kinds(tr) != "resolved" {
		t.Fatalf("want resolved after a contiguous OK period, got %q", kinds(tr))
	}
}

func TestStepWithdrawIsNotRecovery(t *testing.T) {
	r := allOn()
	st, _, at := run(nil, sig("x", CategoryAPICMP, StatusProblem), t0, 61, r)
	// The target disappears from the configuration.
	var tr []Transition
	for i := 0; i < 3601; i++ {
		var t2 []Transition
		st, t2 = Step(st, nil, r, at)
		tr = append(tr, t2...)
		at = at.Add(time.Second)
	}
	if kinds(tr) != "withdrawn" || len(st) != 0 {
		t.Fatalf("missing key must withdraw (never resolve), got %q", kinds(tr))
	}
}

func TestStepCategoryIsolation(t *testing.T) {
	r := allOn()
	r.Enabled[CategoryPlayerPing] = false
	// Every player is down; AP ICMP is up; the controller is down.
	sigs := []Signal{
		sig("player:1:1", CategoryPlayerPing, StatusProblem),
		sig("ap:1", CategoryAPICMP, StatusOK),
		sig("ap_controller", CategoryAPController, StatusProblem),
	}
	var st map[string]State
	var all []Transition
	for i := 0; i < 120; i++ {
		var tr []Transition
		st, tr = Step(st, sigs, r, t0.Add(time.Duration(i)*time.Second))
		all = append(all, tr...)
	}
	if len(all) != 1 || all[0].State.Category != CategoryAPController {
		t.Fatalf("only the controller may fire (player disabled, AP ICMP up): %+v", all)
	}
	for k, s := range st {
		if s.Category != CategoryAPController {
			t.Fatalf("unexpected state %s %s", k, s.Category)
		}
	}
	// A key never changes category.
	st2, tr := Step(st, []Signal{sig("ap_controller", CategoryInfra, StatusOK)}, r, t0.Add(200*time.Second))
	if len(tr) != 0 || st2["ap_controller"].Category != CategoryAPController {
		t.Fatalf("cross-category signal touched another alert: %+v", tr)
	}
}

func TestParseWebhookSSRF(t *testing.T) {
	good := []string{
		"abcdef12-3456-7890-abcd-ef1234567890",
		"https://open.feishu.cn/open-apis/bot/v2/hook/abcdef12-3456",
		"https://open.larksuite.com/open-apis/bot/v2/hook/abcdef123456",
	}
	for _, g := range good {
		if _, err := ParseWebhook(g); err != nil {
			t.Fatalf("%s: %v", g, err)
		}
	}
	bad := []string{
		"http://open.feishu.cn/open-apis/bot/v2/hook/abcdef123456",
		"https://127.0.0.1/open-apis/bot/v2/hook/abcdef123456",
		"https://open.feishu.cn.evil.example/open-apis/bot/v2/hook/abcdef123456",
		"https://user@open.feishu.cn/open-apis/bot/v2/hook/abcdef123456",
		"https://open.feishu.cn:8443/open-apis/bot/v2/hook/abcdef123456",
		"https://open.feishu.cn/open-apis/bot/v2/hook/../../x",
		"https://open.feishu.cn/other/abcdef123456",
		"https://open.feishu.cn/open-apis/bot/v2/hook/abcdef123456?x=1",
		"https://metadata.google.internal/open-apis/bot/v2/hook/abcdef123456",
		"short",
	}
	for _, b := range bad {
		if _, err := ParseWebhook(b); err == nil {
			t.Fatalf("accepted %s", b)
		}
	}
}

func TestSignKnownVector(t *testing.T) {
	// Feishu documentation algorithm: HMAC-SHA256 keyed with
	// "timestamp\nsecret" over an empty message, base64.
	got := Sign("demo-secret", 1599360473)
	if got != Sign("demo-secret", 1599360473) || got == Sign("demo-secret", 1599360474) || len(got) != 44 {
		t.Fatalf("signature not deterministic / time bound: %s", got)
	}
}

func TestCardRedactsAndBounds(t *testing.T) {
	c := Card(Message{Kind: "firing", Workspace: "ws1", Category: CategoryInfra, Subject: "core<script>",
		Since: t0, At: t0.Add(time.Minute), Detail: map[string]string{"address": "10.0.0.1"}, Mentions: []string{"all", "bad mention"}, Language: "en-US"})
	raw, _ := json.Marshal(c)
	s := string(raw)
	if strings.Contains(s, "<script>") || strings.Contains(s, "bad mention") || !strings.Contains(s, "[ALERT] ") || !strings.Contains(s, "\\u003cat id=all\\u003e") {
		t.Fatalf("card: %s", s)
	}
	zh, _ := json.Marshal(Card(Message{Kind: "resolved", Workspace: "ws1", Category: CategoryPlayerPing, Subject: "s", Since: t0, At: t0.Add(90 * time.Second)}))
	if !strings.Contains(string(zh), "【恢复】") || !strings.Contains(string(zh), "1m30s") || !strings.Contains(string(zh), `"green"`) {
		t.Fatalf("zh card: %s", zh)
	}
}

type rt func(*http.Request) (*http.Response, error)

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func resp(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Location": {"https://127.0.0.1/x"}}}
}

func TestHTTPSenderClassifiesWithoutLeakingToken(t *testing.T) {
	ep, _ := ParseWebhook("https://open.feishu.cn/open-apis/bot/v2/hook/SECRET-TOKEN-123")
	var seen []*http.Request
	var bodies []map[string]any
	next := []*http.Response{resp(200, `{"code":0}`)}
	var nextErr error
	s := NewHTTPSender(time.Second)
	s.Now = func() time.Time { return t0 }
	s.Client.Transport = rt(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r)
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		if nextErr != nil {
			return nil, nextErr
		}
		out := next[0]
		next = next[1:]
		return out, nil
	})
	if err := s.Post(context.Background(), ep, "sign-secret", Card(Message{Kind: "test", Workspace: "w"})); err != nil {
		t.Fatal(err)
	}
	if seen[0].URL.String() != "https://open.feishu.cn/open-apis/bot/v2/hook/SECRET-TOKEN-123" || bodies[0]["sign"] != Sign("sign-secret", t0.Unix()) {
		t.Fatalf("request %s %v", seen[0].URL, bodies[0])
	}
	cases := []struct {
		resp      *http.Response
		err       error
		code      string
		retry     bool
		uncertain bool
	}{
		{resp(302, ""), nil, "redirect_refused", false, false},
		{resp(500, ""), nil, "http_500", false, true},
		{resp(503, ""), nil, "http_503", true, false},
		{resp(502, ""), nil, "http_502", false, true},
		{resp(429, ""), nil, "http_429", true, false},
		{resp(400, ""), nil, "http_400", false, false},
		{resp(200, `{"code":19021,"msg":"sign match fail"}`), nil, "feishu_19021", false, false},
		{resp(200, `{"code":11232}`), nil, "feishu_11232", true, false},
		{resp(200, `{"StatusCode":0}`), nil, "", false, false},
		{resp(200, `not json`), nil, "response_invalid", false, true},
		{nil, errors.New(`Post "https://open.feishu.cn/open-apis/bot/v2/hook/SECRET-TOKEN-123": dial tcp: connection refused`), "connect", true, false},
		{nil, context.DeadlineExceeded, "timeout", false, true},
		{nil, context.Canceled, "cancelled", false, true},
		{nil, io.ErrUnexpectedEOF, "transport_ambiguous", false, true},
		{nil, errors.New("read tcp 10.0.0.1:5000->1.2.3.4:443: read: connection reset by peer"), "transport_ambiguous", false, true},
		{nil, &net.DNSError{Err: "no such host", Name: "open.feishu.cn", IsNotFound: true}, "dns", true, false},
	}
	for _, c := range cases {
		next, nextErr = []*http.Response{c.resp}, c.err
		err := s.Post(context.Background(), ep, "", Card(Message{Kind: "test"}))
		if c.code == "" {
			if err != nil {
				t.Fatalf("legacy success: %v", err)
			}
			continue
		}
		var de *DeliveryError
		if !errors.As(err, &de) || de.Code != c.code || de.Retry != c.retry || de.Uncertain != c.uncertain || strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("want %s/retry=%v/uncertain=%v got %v", c.code, c.retry, c.uncertain, err)
		}
	}
	if len(seen) != 1+len(cases) {
		t.Fatalf("a redirect was followed: %d requests", len(seen))
	}
}

// recorder is a Transport that records posts and fails on demand.
type recorder struct {
	mu    sync.Mutex
	posts []map[string]any
	fail  []error
}

func (r *recorder) Post(_ context.Context, _ Endpoint, _ string, card map[string]any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.posts = append(r.posts, card)
	if len(r.fail) > 0 {
		err := r.fail[0]
		r.fail = r.fail[1:]
		return err
	}
	return nil
}

type harness struct {
	svc  *Service
	rec  *recorder
	sigs []Signal
	ch   Channel
	db   *sql.DB
}

func newHarness(t *testing.T, shadow bool) *harness {
	store := testutil.Store(t)
	testutil.Workspace(t, store, "ws1")
	ep, _ := ParseWebhook("abcdef123456")
	h := &harness{rec: &recorder{}, db: store.Reader()}
	h.ch = Channel{Enabled: true, Endpoint: ep, Language: "zh-CN", Rules: allOn()}
	h.svc = &Service{Store: store, Transport: h.rec, Shadow: shadow, RetryBase: time.Second,
		Scopes:  func(context.Context) ([]Scope, error) { return []Scope{{ID: "ws1", Active: true}}, nil },
		Channel: func(context.Context, string) (Channel, error) { return h.ch, nil },
		Signals: func(string, time.Time) []Signal { return h.sigs },
	}
	return h
}

func (h *harness) ticks(t *testing.T, from time.Time, n int) time.Time {
	t.Helper()
	at := from
	for i := 0; i < n; i++ {
		if err := h.svc.Tick(context.Background(), at); err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Second)
	}
	return at
}

func (h *harness) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestServiceFiresOnceAcrossRestartAndResolves(t *testing.T) {
	h := newHarness(t, false)
	h.sigs = []Signal{sig("core", CategoryInfra, StatusProblem)}
	at := h.ticks(t, t0, 90)
	if len(h.rec.posts) != 1 {
		t.Fatalf("want one firing post, got %d", len(h.rec.posts))
	}
	// Restart: a new service over the same database must not re-notify.
	h.svc = &Service{Store: h.svc.Store, Transport: h.rec, Scopes: h.svc.Scopes, Channel: h.svc.Channel, Signals: h.svc.Signals}
	at = h.ticks(t, at, 120)
	if len(h.rec.posts) != 1 || h.count(t, `SELECT count(*) FROM alert_events WHERE resolved_at IS NULL`) != 1 {
		t.Fatalf("restart re-notified: %d posts", len(h.rec.posts))
	}
	h.sigs = []Signal{sig("core", CategoryInfra, StatusOK)}
	h.ticks(t, at, 70)
	if len(h.rec.posts) != 2 || h.count(t, `SELECT count(*) FROM alert_events WHERE resolution='recovered'`) != 1 ||
		h.count(t, `SELECT count(*) FROM notification_deliveries WHERE state='sent'`) != 2 || h.count(t, `SELECT count(*) FROM alert_states`) != 0 {
		t.Fatalf("resolution not recorded once: posts %d", len(h.rec.posts))
	}
	raw, _ := json.Marshal(h.rec.posts[1])
	if !strings.Contains(string(raw), "【恢复】") {
		t.Fatalf("second post is not the recovery: %s", raw)
	}
}

func TestServiceRetriesThenFailsBounded(t *testing.T) {
	h := newHarness(t, false)
	h.svc.MaxAttempts = 3
	for i := 0; i < 10; i++ {
		h.rec.fail = append(h.rec.fail, &DeliveryError{Code: "timeout", Retry: true})
	}
	h.sigs = []Signal{sig("core", CategoryInfra, StatusProblem)}
	h.ticks(t, t0, 120)
	if len(h.rec.posts) != 3 || h.count(t, `SELECT count(*) FROM notification_deliveries WHERE state='failed' AND attempts=3 AND last_error='timeout'`) != 1 {
		t.Fatalf("want 3 attempts then failed, got %d posts", len(h.rec.posts))
	}
	// A non-retryable error fails at once.
	h2 := newHarness(t, false)
	h2.rec.fail = []error{&DeliveryError{Code: "feishu_19021"}}
	h2.sigs = h.sigs
	h2.ticks(t, t0, 120)
	if len(h2.rec.posts) != 1 || h2.count(t, `SELECT count(*) FROM notification_deliveries WHERE state='failed'`) != 1 {
		t.Fatalf("non-retryable error retried: %d", len(h2.rec.posts))
	}
}

func TestServiceShadowNeverSends(t *testing.T) {
	h := newHarness(t, true)
	h.sigs = []Signal{sig("core", CategoryInfra, StatusProblem)}
	at := h.ticks(t, t0, 90)
	h.sigs = []Signal{sig("core", CategoryInfra, StatusOK)}
	h.ticks(t, at, 70)
	var audited []string
	h.svc.Audit = func(_ context.Context, actor, ws, action, object, result string, detail map[string]any) {
		audited = append(audited, action+"|"+result+"|"+detail["state"].(string))
	}
	d, err := h.svc.Test(context.Background(), "ws1", "admin", at)
	if len(audited) != 1 || audited[0] != "notification.test|success|suppressed_shadow" {
		t.Fatalf("audit: %v", audited)
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(h.rec.posts) != 0 || d.State != DeliverySuppressedShadow ||
		h.count(t, `SELECT count(*) FROM notification_deliveries WHERE state='suppressed_shadow'`) != 3 {
		t.Fatalf("shadow mode sent %d posts (test state %s)", len(h.rec.posts), d.State)
	}
	// Events are still recorded (raw alert history).
	if h.count(t, `SELECT count(*) FROM alert_events WHERE resolution='recovered'`) != 1 {
		t.Fatal("shadow mode must still record events")
	}
}

func TestServiceDisabledChannelRecordsOnly(t *testing.T) {
	h := newHarness(t, false)
	h.ch.Enabled = false
	h.sigs = []Signal{sig("core", CategoryInfra, StatusProblem)}
	h.ticks(t, t0, 90)
	if len(h.rec.posts) != 0 || h.count(t, `SELECT count(*) FROM notification_deliveries WHERE state='suppressed_disabled'`) != 1 {
		t.Fatalf("disabled channel sent")
	}
	// Enabling later does not replay old suppressed deliveries.
	h.ch.Enabled = true
	h.ticks(t, t0.Add(100*time.Second), 5)
	if len(h.rec.posts) != 0 {
		t.Fatal("suppressed delivery was replayed")
	}
}

func TestServiceInactiveWorkspaceWithdraws(t *testing.T) {
	h := newHarness(t, false)
	h.sigs = []Signal{sig("core", CategoryInfra, StatusProblem)}
	at := h.ticks(t, t0, 90)
	h.svc.Scopes = func(context.Context) ([]Scope, error) { return []Scope{{ID: "ws1", Active: false}}, nil }
	for i := 0; i < 62; i++ {
		if err := h.svc.Tick(context.Background(), at); err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Minute)
	}
	if len(h.rec.posts) != 1 || h.count(t, `SELECT count(*) FROM alert_events WHERE resolution='withdrawn'`) != 1 {
		t.Fatalf("an inactive Workspace must withdraw without a recovery card: %d posts", len(h.rec.posts))
	}
}

func TestServicePruneKeepsOpen(t *testing.T) {
	h := newHarness(t, false)
	at := t0
	for i := 0; i < 5; i++ {
		h.sigs = []Signal{sig("k", CategoryInfra, StatusProblem)}
		at = h.ticks(t, at, 61)
		h.sigs = []Signal{sig("k", CategoryInfra, StatusOK)}
		at = h.ticks(t, at, 61)
	}
	h.sigs = []Signal{sig("open", CategoryInfra, StatusProblem)}
	h.ticks(t, at, 61)
	if _, err := h.svc.Prune(context.Background(), "ws1", 2); err != nil {
		t.Fatal(err)
	}
	if h.count(t, `SELECT count(*) FROM alert_events WHERE resolved_at IS NULL`) != 1 || h.count(t, `SELECT count(*) FROM alert_events`) > 2 {
		t.Fatal("prune removed an open event or kept too many")
	}
}
