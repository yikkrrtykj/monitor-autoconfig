package ping

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
)

// fakeProm answers ICMP selectors from in-memory series, honouring the
// job and address-label matchers of the query (so a test sees exactly the
// series a real Prometheus would return).
type fakeProm struct {
	mu      sync.Mutex
	series  []infra.Series
	queries []string
	fail    map[string]bool // job -> fail
}

var (
	jobRe   = regexp.MustCompile(`job="([^"]+)"`)
	inSetRe = regexp.MustCompile(`(target_ip|instance)=~"([^"]+)"`)
)

func (f *fakeProm) QueryRawSamples(_ context.Context, q string, _ time.Time) ([]prom.RawSeries, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, q)
	job := jobRe.FindStringSubmatch(q)[1]
	if f.fail[job] {
		return nil, &prom.QueryError{Kind: "unavailable"}
	}
	m := inSetRe.FindStringSubmatch(q)
	want := map[string]bool{}
	for _, v := range strings.Split(strings.ReplaceAll(m[2], `\\.`, "."), "|") {
		want[v] = true
	}
	var out []prom.RawSeries
	for _, s := range f.series {
		if s.Labels["job"] != job || !want[s.Labels[m[1]]] {
			continue
		}
		rs := prom.RawSeries{Labels: s.Labels}
		for _, p := range s.Samples {
			rs.Samples = append(rs.Samples, prom.Sample{T: float64(p.At.UnixMilli()) / 1000, V: p.V})
		}
		out = append(out, rs)
	}
	return out, nil
}

type fixedResolver struct {
	mu  sync.Mutex
	ips []string
	err string
	n   int
}

func (f *fixedResolver) ResolveA(_ context.Context, _ string) Answer {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	return ans2(f.ips, f.err)
}

func ans2(ips []string, err string) Answer {
	a := Answer{TTL: 120, Err: err} // zero start: the commit time
	for _, s := range ips {
		a.IPs = append(a.IPs, netip.MustParseAddr(s))
	}
	return a
}

func TestRuntimeViewCustomLeasesAndPublication(t *testing.T) {
	cs, c := newCustomStore(t)
	ctx := context.Background()
	now := c.t
	g := &allowGuard{}
	dnsT, err := cs.Create(ctx, g, "w1", CustomChange{Name: sp("svc"), Group: sp("Server"), Kind: sp(KindDNS), Address: sp("svc.example.com")}, openPolicy)
	if err != nil {
		t.Fatal(err)
	}
	ipT, _ := cs.Create(ctx, g, "w1", CustomChange{Name: sp("pub"), Group: sp("Remote"), Kind: sp(KindIPv4), Address: sp("1.1.1.1")}, openPolicy)
	fp := &fakeProm{}
	fp.series = append(fp.series, probes(map[string]string{"job": "infra-core-ping", "target_ip": "10.0.0.1"}, now.Add(-70*time.Second), now, 2*time.Second, always(1), nil, 2)...)
	fp.series = append(fp.series, probes(map[string]string{"job": "custom-ping", "target_ip": "9.9.9.9", "instance": dnsT.ID, "custom_id": dnsT.ID}, now.Add(-70*time.Second), now, 2*time.Second, always(1), nil, 30)...)
	res := &fixedResolver{ips: []string{"9.9.9.9"}}
	dir := t.TempDir()
	td, err := OpenTargetDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	rt := NewRuntime(Options{Reader: fp, Custom: cs, NewResolver: func([]netip.AddrPort) Resolver { return res }, TargetDir: &td, Now: c.now})
	cfg, err := Validate("w1", WorkspaceFile{Targets: []TargetFile{{Job: "infra-core-ping", Address: "10.0.0.1", Name: "core"}},
		Custom: CustomFile{Enabled: true, Publish: true, Nameservers: []string{"127.0.0.1:53"}}})
	if err != nil {
		t.Fatal(err)
	}
	rt.Apply([]Config{cfg})
	rt.Refresh(ctx, "w1")
	v, ok := rt.Get("w1")
	if !ok || v.Version == 0 || v.Publication != PublishDone {
		t.Fatalf("view: %+v", v)
	}
	var dv CustomView
	for _, cv := range v.Custom {
		if cv.ID == dnsT.ID {
			dv = cv
		}
	}
	if dv.DNSStatus != DNSOK || dv.ProbeIP != "9.9.9.9" || dv.Generation != 1 || dv.Key == "" {
		t.Fatalf("dns custom view: %+v", dv)
	}
	if r, ok := v.Target(dv.Key); !ok || r.State != "unknown" {
		// the generation just started at now: no sample after NotBefore
		t.Fatalf("new generation inherits nothing: %+v", r)
	}
	if r, ok := v.Target("infra-core-ping|10.0.0.1"); !ok || r.State != "up" {
		t.Fatalf("core: %+v", r)
	}
	// Published file: both targets, V1 labels, no V1 file touched.
	body, err := os.ReadFile(td.Path("w1"))
	if err != nil {
		t.Fatal(err)
	}
	var groups []struct {
		Targets []string          `json:"targets"`
		Labels  map[string]string `json:"labels"`
	}
	if err := json.Unmarshal(body, &groups); err != nil || len(groups) != 2 {
		t.Fatalf("file: %s", body)
	}
	for _, gr := range groups {
		if gr.Labels["custom_id"] == dnsT.ID && (gr.Targets[0] != "9.9.9.9" || gr.Labels["__meta_custom_ping_resolution_generation"] != "1") {
			t.Fatalf("dns group: %+v", gr)
		}
		if gr.Labels["custom_id"] == ipT.ID && gr.Targets[0] != "1.1.1.1" {
			t.Fatalf("ip group: %+v", gr)
		}
	}
	// Restart: a new runtime holds no lease -> restart_pending, not probed
	// and not published until re-resolved.
	res2 := &fixedResolver{err: DNSErrTimeout}
	rt2 := NewRuntime(Options{Reader: fp, Custom: cs, NewResolver: func([]netip.AddrPort) Resolver { return res2 }, Now: c.now})
	rt2.Apply([]Config{cfg})
	rt2.Refresh(ctx, "w1")
	v2, _ := rt2.Get("w1")
	for _, cv := range v2.Custom {
		if cv.ID == dnsT.ID && (cv.DNSStatus != DNSStale || cv.DNSError != "restart_pending" || cv.Key != "") {
			t.Fatalf("restart must not revive an unverified answer: %+v", cv)
		}
	}
	if v2.Publication != PublishDisabled {
		t.Fatalf("no target dir: %s", v2.Publication)
	}
	// After the refresh time a failed resolution with a valid lease... the
	// new process has no lease, so it stays unprobed.
	c.add(2 * time.Minute)
	rt2.Refresh(ctx, "w1")
	v3, _ := rt2.Get("w1")
	if v3.Version <= v2.Version {
		t.Fatal("version must increase")
	}
	if res2.n == 0 {
		t.Fatal("due target must be re-resolved")
	}
	// Validity is fixed at publication.
	if !v3.Expired(c.t.Add(time.Minute)) || v3.Expired(c.t) {
		t.Fatalf("validity: %s", v3.ValidUntil)
	}
}

func TestRuntimeFenceClaimsAndErrors(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	fp := &fakeProm{fail: map[string]bool{"infra-isp-ping": true}}
	fp.series = probes(map[string]string{"job": "infra-core-ping", "target_ip": "10.0.0.1"}, now.Add(-70*time.Second), now, 2*time.Second, always(1), nil, 2)
	rt := NewRuntime(Options{Reader: fp, Now: func() time.Time { return now }})
	c1, _ := Validate("w1", WorkspaceFile{Targets: []TargetFile{{Job: "infra-core-ping", Address: "10.0.0.1"}, {Job: "infra-isp-ping", Address: "100.1.1.1"}}})
	c2, _ := Validate("w2", WorkspaceFile{Targets: []TargetFile{{Job: "infra-isp-ping", Address: "100.1.1.1"}}})
	rt.Apply([]Config{c1, c2})
	rt.RefreshAll(context.Background())
	v, _ := rt.Get("w1")
	if r, _ := v.Target("infra-isp-ping|100.1.1.1"); r.Scope != "held_by_other_workspace" || r.State != "unknown" {
		t.Fatalf("shared address must not be attributed: %+v", r)
	}
	if r, _ := v.Target("infra-core-ping|10.0.0.1"); r.State != "up" {
		t.Fatalf("core: %+v", r)
	}
	for _, q := range fp.queries {
		if strings.Contains(q, "100") && strings.Contains(q, "isp") {
			t.Fatalf("an unattributable address must not be queried: %s", q)
		}
	}
	// Removing a Workspace withdraws its view at once.
	rt.Apply([]Config{c1})
	if _, ok := rt.Get("w2"); ok {
		t.Fatal("removed workspace still served")
	}
	// A configuration change while a refresh is in flight: the old
	// computation is never published (generation fence).
	gen := v.ConfigGeneration
	c1b, _ := Validate("w1", WorkspaceFile{Targets: []TargetFile{{Job: "infra-core-ping", Address: "10.0.0.1", Name: "renamed"}}})
	rt.Apply([]Config{c1b})
	if v, _ := rt.Get("w1"); v.ConfigGeneration != gen {
		t.Fatal("apply must not fabricate a view")
	}
	rt.Refresh(context.Background(), "w1")
	if v, _ := rt.Get("w1"); v.ConfigGeneration == gen || v.Targets[0].Name != "renamed" {
		t.Fatalf("new generation: %+v", v)
	}
	// Prometheus failure for a job: Unknown with the classified error.
	c3, _ := Validate("w3", WorkspaceFile{Targets: []TargetFile{{Job: "infra-isp-ping", Address: "100.2.2.2"}}})
	rt.Apply([]Config{c1b, c3})
	rt.Refresh(context.Background(), "w3")
	v3, _ := rt.Get("w3")
	if v3.SourceErrors["infra-isp-ping"] != "unavailable" || v3.Targets[0].State != "unknown" {
		t.Fatalf("fetch error: %+v %+v", v3.SourceErrors, v3.Targets[0])
	}
}

func TestTargetDirRefusesV1Directories(t *testing.T) {
	for _, d := range []string{"/etc/prometheus/targets/custom", "relative/dir", ""} {
		if _, err := OpenTargetDir(d); err == nil {
			t.Errorf("%q accepted", d)
		}
	}
	td, err := OpenTargetDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(td.Path("w1"), "custom_targets.json") || td.Path("w1") == td.Path("w2") {
		t.Fatal("file names must be per Workspace and never the V1 name")
	}
	// A symlink at the target path is never written through.
	if err := os.Symlink("/dev/null", td.Path("w1")); err != nil {
		t.Fatal(err)
	}
	if out, err := td.Publish("w1", nil); err == nil || out != PublishNotWritten {
		t.Fatalf("symlink: %s %v", out, err)
	}
}

func TestParseFileRejectsUnknownAndBad(t *testing.T) {
	good := `{"workspaces":{"w1":{"targets":[{"job":"infra-core-ping","address":"10.0.0.1"}],"custom":{"enabled":true,"nameservers":["10.0.0.53:53"]}}}}`
	cfgs, err := ParseFile(strings.NewReader(good))
	if err != nil || len(cfgs) != 1 || cfgs[0].LossPct != 5 || cfgs[0].RTTMs != 50 || cfgs[0].Custom.Publish {
		t.Fatalf("good: %+v %v", cfgs, err)
	}
	for _, bad := range []string{
		`{"workspaces":{"w1":{"targets":[],"x":1}}}`,
		`{"workspaces":{"w1":{"targets":[{"job":"player-ping","address":"10.0.0.1"}]}}}`,
		`{"workspaces":{"w1":{"targets":[{"job":"infra-core-ping","address":"10.0.0.01"}]}}}`,
		`{"workspaces":{"w1":{"targets":[],"loss_pct":5}}}`,
		`{"workspaces":{"w1":{"targets":[],"custom":{"nameservers":["dns.example:53"]}}}}`,
		`{"workspaces":{}} {}`,
	} {
		if _, err := ParseFile(strings.NewReader(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
