package ping

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

// hookReader runs hook once, on the first Prometheus query (between the
// custom target load and the final publication).
type hookReader struct {
	inner interface {
		QueryRawSamples(context.Context, string, time.Time) ([]prom.RawSeries, error)
	}
	once sync.Once
	hook func()
}

func (h *hookReader) QueryRawSamples(ctx context.Context, q string, at time.Time) ([]prom.RawSeries, error) {
	h.once.Do(h.hook)
	return h.inner.QueryRawSamples(ctx, q, at)
}

// countingAttributor fails every Resolve from call number failFrom on.
type countingAttributor struct {
	inner    infra.Attributor
	calls    atomic.Int64
	failFrom int64
}

func (c *countingAttributor) Resolve(ctx context.Context, ws string, s []infra.Subject, a []string, from, to time.Time) (infra.Bindings, error) {
	if n := c.calls.Add(1); c.failFrom > 0 && n >= c.failFrom {
		return infra.Bindings{}, errors.New("attribution store down")
	}
	return c.inner.Resolve(ctx, ws, s, a, from, to)
}

func okPolicy(netip.Addr) (string, string) { return PolicyOK, "" }

func r2Setup(t *testing.T) (*storage.Store, *CustomStore, TargetDir, time.Time) {
	t.Helper()
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	testutil.Workspace(t, st, "ws-b")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	td, err := OpenTargetDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return st, &CustomStore{Store: st, Now: func() time.Time { return now }}, td, now
}

func r2Config(t *testing.T) Config {
	t.Helper()
	cfg, err := Validate("ws-a", WorkspaceFile{Targets: []TargetFile{{Job: "infra-srv-ping", Address: "192.0.2.40", Name: "srv"}},
		Custom: CustomFile{Enabled: true, Publish: true, Nameservers: []string{"127.0.0.1:53"}}})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func fileText(t *testing.T, td TargetDir, ws string) string {
	t.Helper()
	b, err := os.ReadFile(td.Path(ws))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// B3-R2-2: a custom target deleted after Custom.Load and before the final
// publication is neither written to the file nor published in the view by
// the refresh that loaded it.
func TestB3R2DeletedCustomTargetNotPublishedByOldRefresh(t *testing.T) {
	st, cs, td, now := r2Setup(t)
	ctx := context.Background()
	ct, err := cs.Create(ctx, &allowGuard{}, "ws-a", CustomChange{Name: ptr("pub"), Group: ptr("Remote"), Kind: ptr(KindIPv4), Address: ptr("1.1.1.1"), Enabled: ptr(true)}, okPolicy)
	if err != nil {
		t.Fatal(err)
	}
	rd := &hookReader{inner: &promqlFake{}, hook: func() {
		if err := cs.Delete(ctx, &allowGuard{}, "ws-a", ct.ID, ct.Revision); err != nil {
			t.Error(err)
		}
	}}
	rt := NewRuntime(Options{Reader: rd, Custom: cs, TargetDir: &td, ActiveWorkspace: activeWSCheck(st), Now: func() time.Time { return now }})
	rt.Apply([]Config{r2Config(t)})
	rt.Refresh(ctx, "ws-a")
	if text := fileText(t, td, "ws-a"); strings.Contains(text, "1.1.1.1") {
		t.Fatalf("deleted custom target written by the old refresh:\n%s", text)
	}
	if v, ok := rt.Get("ws-a"); ok {
		for _, cv := range v.Custom {
			if cv.ID == ct.ID {
				t.Fatalf("deleted custom target published in the view: %+v", cv)
			}
		}
	}
	// The next refresh publishes the current state.
	rt.Refresh(ctx, "ws-a")
	if _, ok := rt.Get("ws-a"); !ok {
		t.Fatal("no view after the fenced refresh")
	}
}

// B3-R2-2: an attribution recheck error after the Prometheus query degrades
// the computed results and publishes no unconfirmed target.
func TestB3R2PostQueryAttributionErrorDegrades(t *testing.T) {
	st, cs, td, now := r2Setup(t)
	ctx := context.Background()
	if _, err := cs.Create(ctx, &allowGuard{}, "ws-a", CustomChange{Name: ptr("pub"), Group: ptr("Remote"), Kind: ptr(KindIPv4), Address: ptr("1.1.1.1"), Enabled: ptr(true)}, okPolicy); err != nil {
		t.Fatal(err)
	}
	rd := &promqlFake{series: probes(map[string]string{"job": "infra-srv-ping", "target_ip": "192.0.2.40", "instance": "192.0.2.40"},
		now.Add(-time.Minute), now, 2*time.Second, always(1), nil, 4)}
	att := &countingAttributor{inner: infra.StoreAttributor{Store: st}, failFrom: 2}
	rt := NewRuntime(Options{Reader: rd, Custom: cs, TargetDir: &td, Attributor: att, ActiveWorkspace: activeWSCheck(st), Now: func() time.Time { return now }})
	rt.Apply([]Config{r2Config(t)})
	rt.Refresh(ctx, "ws-a")
	if text := fileText(t, td, "ws-a"); strings.Contains(text, "1.1.1.1") {
		t.Fatalf("custom target published without confirmed attribution:\n%s", text)
	}
	v, ok := rt.Get("ws-a")
	if !ok {
		t.Fatal("no degraded view")
	}
	for _, r := range v.Targets {
		if r.Scope == "ok" || r.State == "up" {
			t.Fatalf("result kept as trusted after the attribution error: %+v", r)
		}
	}
	if v.SourceErrors["attribution"] == "" {
		t.Fatalf("attribution failure not reported: %+v", v.SourceErrors)
	}
}

// B3-R2-2: a dynamic claim of another Workspace that appears during the
// Prometheus query is rechecked before publication.
func TestB3R2DynamicClaimChangeDuringQueryRechecked(t *testing.T) {
	_, _, _, now := r2Setup(t)
	ctx := context.Background()
	var mu sync.Mutex
	claims := map[string]map[string]bool{}
	rd := &hookReader{inner: &promqlFake{series: probes(map[string]string{"job": "infra-srv-ping", "target_ip": "192.0.2.40", "instance": "192.0.2.40"},
		now.Add(-time.Minute), now, 2*time.Second, always(1), nil, 4)}, hook: func() {
		mu.Lock()
		claims["192.0.2.40"] = map[string]bool{"ws-b": true}
		mu.Unlock()
	}}
	cfg, err := Validate("ws-a", WorkspaceFile{Targets: []TargetFile{{Job: "infra-srv-ping", Address: "192.0.2.40", Name: "srv"}}})
	if err != nil {
		t.Fatal(err)
	}
	rt := NewRuntime(Options{Reader: rd, Now: func() time.Time { return now }, ExtraClaims: func() map[string]map[string]bool {
		mu.Lock()
		defer mu.Unlock()
		out := map[string]map[string]bool{}
		for a, w := range claims {
			out[a] = w
		}
		return out
	}})
	rt.Apply([]Config{cfg})
	rt.Refresh(ctx, "ws-a")
	v, ok := rt.Get("ws-a")
	if !ok {
		t.Fatal("no view")
	}
	if r, _ := v.Target("infra-srv-ping|192.0.2.40"); r.Scope == "ok" || r.State == "up" {
		t.Fatalf("result published although another Workspace claimed the address during the query: %+v", r)
	}
}

// B3-R2-2: the DNS address policy covers the new resolved candidates: an
// answer held by another Workspace's B0 device is never committed.
func TestB3R2DNSCandidateHeldByOtherWorkspaceBlocked(t *testing.T) {
	st, cs, td, now := r2Setup(t)
	ctx := context.Background()
	seedDeviceB0(t, st, "ws-b", "dev-b", "router", "core", "verified", "active", "8.8.4.4", now.Add(-time.Hour), nil)
	ct, err := cs.Create(ctx, &allowGuard{}, "ws-a", CustomChange{Name: ptr("dns"), Group: ptr("Remote"), Kind: ptr(KindDNS), Address: ptr("svc.example.test"), Enabled: ptr(true)}, okPolicy)
	if err != nil {
		t.Fatal(err)
	}
	rt := NewRuntime(Options{Reader: &promqlFake{}, Custom: cs, TargetDir: &td, Attributor: infra.StoreAttributor{Store: st}, ActiveWorkspace: activeWSCheck(st),
		NewResolver: func([]netip.AddrPort) Resolver {
			return fakeResolverFunc(func(context.Context, string) Answer {
				return Answer{IPs: []netip.Addr{netip.MustParseAddr("8.8.4.4")}, TTL: 600, StartedAt: now}
			})
		}, Now: func() time.Time { return now }})
	rt.Apply([]Config{r2Config(t)})
	rt.Refresh(ctx, "ws-a")
	v, ok := rt.Get("ws-a")
	if !ok {
		t.Fatal("no view")
	}
	for _, cv := range v.Custom {
		if cv.ID == ct.ID && (cv.ProbeIP == "8.8.4.4" || cv.Key != "") {
			t.Fatalf("DNS answer held by another Workspace committed: %+v", cv)
		}
	}
	if text := fileText(t, td, "ws-a"); strings.Contains(text, "8.8.4.4") {
		t.Fatalf("held DNS answer published:\n%s", text)
	}
}
