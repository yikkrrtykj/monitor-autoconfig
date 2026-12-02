package infra

import (
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Synthetic fixture (source: V1 ap_placement.py / network_inspector.py
// label usage of unpoller v2.15.3; no real capture): UNVERIFIED.
func apInfo(mac, ip, name string, at time.Time) Series {
	return Series{Labels: map[string]string{"__name__": "unpoller_device_info", "job": WirelessJob, "instance": testWL.Controller, "type": "uap",
		"mac": mac, "ip": ip, "name": name, "site_name": "default"}, Samples: []Sample{{At: at, V: 1}}}
}

func ctrlUp(v float64, at time.Time) Series {
	return Series{Labels: map[string]string{"__name__": "up", "job": WirelessJob, "instance": testWL.Controller}, Samples: []Sample{{At: at, V: v}}}
}

var testWL = Wireless{Enabled: true, Controller: "unpoller:9130", Sites: []string{"default"},
	APRanges: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")}}

func build(prev APTargetSet, s []Series, err string, at time.Time) APTargetSet {
	return BuildAPTargets(prev, s, err, testWL, nil, at)
}

func aps(n int, at time.Time) []Series {
	out := []Series{ctrlUp(1, at)}
	for i := 0; i < n; i++ {
		out = append(out, apInfo("AA:BB:CC:00:00:"+strconv.FormatInt(int64(16+i), 16), "10.20.0."+strconv.Itoa(10+i), "ap"+strconv.Itoa(i), at))
	}
	return out
}

func TestAPTargetsDedupGenerationsAndProtection(t *testing.T) {
	s := aps(12, end)
	// Duplicates: one MAC with two addresses, one address with two MACs,
	// an exact repeat (same MAC and IP) and an invalid identity.
	s = append(s, apInfo("aa-bb-cc-00-00-10", "10.20.0.10", "ap0", end),
		apInfo("aa:bb:cc:00:01:01", "10.20.1.1", "x", end), apInfo("aa:bb:cc:00:01:01", "10.20.1.2", "x", end),
		apInfo("aa:bb:cc:00:02:01", "10.20.2.1", "y", end), apInfo("aa:bb:cc:00:02:02", "10.20.2.1", "z", end),
		apInfo("zz", "10.20.3.1", "bad", end))
	set := build(APTargetSet{}, s, "", end)
	if set.State != "current" || len(set.Targets) != 12 || set.Generation != 1 || set.Excluded["mac_with_several_ips"] != 1 ||
		set.Excluded["ip_shared_by_macs"] != 2 || set.Excluded["invalid_identity"] != 1 {
		t.Fatalf("set %+v", set)
	}
	// Unchanged input: same generation.
	if again := build(set, s, "", end.Add(time.Minute)); again.Generation != 1 {
		t.Fatalf("generation bumped without change: %d", again.Generation)
	}
	// Controller read failure: previous targets held, marked stale, then expired.
	failed := build(set, nil, "timeout", end.Add(time.Minute))
	if failed.State != "stale" || len(failed.Targets) != 12 || failed.SourceError != "timeout" {
		t.Fatalf("failure dropped targets: %+v", failed)
	}
	if exp := build(failed, nil, "timeout", end.Add(2*time.Hour)); exp.State != "expired" || len(exp.Targets) != 12 {
		t.Fatalf("expiry: %+v", exp)
	}
	// Controller scrape down: the identities are not current.
	down := build(set, append(aps(0, end), ctrlUp(0, end)), "", end)
	if down.State != "stale" || len(down.Targets) != 12 {
		t.Fatalf("scrape down: %+v", down)
	}
	// A mass drop is held once, then published when confirmed.
	drop := build(set, aps(3, end), "", end.Add(time.Minute))
	if drop.State != "held_mass_drop" || len(drop.Targets) != 12 {
		t.Fatalf("mass drop published at once: %+v", drop)
	}
	confirmed := build(drop, aps(3, end.Add(2*time.Minute)), "", end.Add(2*time.Minute))
	if confirmed.State != "current" || len(confirmed.Targets) != 3 || confirmed.Generation != 2 {
		t.Fatalf("confirmed drop: %+v", confirmed)
	}
	// Stale identities are not targets.
	old := build(APTargetSet{}, aps(2, end.Add(-5*time.Minute)), "", end)
	if len(old.Targets) != 0 {
		t.Fatalf("stale identities: %+v", old)
	}
}

// B2-R05 counterexamples: scope, ranges, set-based mass-drop
// confirmation.
func TestAPTargetsScopeRangesAndDropConfirmation(t *testing.T) {
	// Another controller's / site's identities never enter the set.
	s := aps(2, end)
	foreign := apInfo("aa:bb:cc:dd:00:01", "10.20.9.9", "foreign", end)
	foreign.Labels["instance"] = "other:9130"
	site := apInfo("aa:bb:cc:dd:00:02", "10.20.9.8", "site", end)
	site.Labels["site_name"] = "other-site"
	set := build(APTargetSet{}, append(s, foreign, site), "", end)
	if len(set.Targets) != 2 {
		t.Fatalf("out-of-scope identities: %+v", set.Targets)
	}
	// R05-b: an address outside the AP ranges (8.8.8.8) is never a target.
	set = build(APTargetSet{}, append(aps(2, end), apInfo("aa:bb:cc:dd:00:03", "8.8.8.8", "public", end)), "", end)
	if len(set.Targets) != 2 || set.Excluded["outside_ap_ranges"] != 1 {
		t.Fatalf("R05-b: %+v", set)
	}
	// Exclusion hook (address held by another Workspace's device).
	set = BuildAPTargets(APTargetSet{}, aps(3, end), "", testWL, func(ip string) string {
		if ip == "10.20.0.11" {
			return "held_by_other_workspace"
		}
		return ""
	}, end)
	if len(set.Targets) != 2 || set.Excluded["held_by_other_workspace"] != 1 {
		t.Fatalf("exclusion: %+v", set)
	}
	// R05-c: 12 APs -> set X(2) held -> a different set Y(2) is not a
	// confirmation of X: held again; Y on the next read confirms Y.
	full := build(APTargetSet{}, aps(12, end), "", end)
	x := []Series{ctrlUp(1, end.Add(time.Minute)), apInfo("aa:bb:cc:00:01:01", "10.20.1.1", "x1", end.Add(time.Minute)),
		apInfo("aa:bb:cc:00:01:02", "10.20.1.2", "x2", end.Add(time.Minute))}
	y := []Series{ctrlUp(1, end.Add(2*time.Minute)), apInfo("aa:bb:cc:00:02:01", "10.20.2.1", "y1", end.Add(2*time.Minute)),
		apInfo("aa:bb:cc:00:02:02", "10.20.2.2", "y2", end.Add(2*time.Minute))}
	h1 := build(full, x, "", end.Add(time.Minute))
	h2 := build(h1, y, "", end.Add(2*time.Minute))
	if h1.State != "held_mass_drop" || h2.State != "held_mass_drop" || len(h2.Targets) != 12 {
		t.Fatalf("R05-c a different set confirmed the drop: %+v", h2)
	}
	for i := range y {
		y[i].Samples[0].At = end.Add(3 * time.Minute)
	}
	if h3 := build(h2, y, "", end.Add(3*time.Minute)); h3.State != "current" || len(h3.Targets) != 2 || h3.Targets[0].IP != "10.20.2.1" {
		t.Fatalf("consecutive same set: %+v", h3)
	}
	// A failed read between two identical drops is not a confirmation.
	f := build(h1, nil, "timeout", end.Add(2*time.Minute))
	for i := range x {
		x[i].Samples[0].At = end.Add(3 * time.Minute)
	}
	if h := build(f, x, "", end.Add(3*time.Minute)); h.State != "held_mass_drop" {
		t.Fatalf("non-consecutive confirmation: %+v", h)
	}
	// Queries are scoped to the controller and sites.
	q := WirelessQueries(testWL)
	if len(q) != 2 || !strings.Contains(q[0].PromQL, `instance="unpoller:9130"`) || !strings.Contains(q[0].PromQL, `site_name=~"default"`) ||
		!strings.Contains(q[1].PromQL, `instance="unpoller:9130"`) {
		t.Fatalf("R05-a unscoped queries: %+v", q)
	}
	if q := WirelessQueries(Wireless{Enabled: true}); len(q) != 0 {
		t.Fatalf("unscoped wireless queried: %+v", q)
	}
}

func TestAPTargetPublishAtomicAndWirelessSummary(t *testing.T) {
	dir, err := OpenTargetDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	set := build(APTargetSet{}, aps(2, end), "", end)
	if res, err := dir.Publish("ws-a", set); err != nil || res != PublishDone {
		t.Fatal(res, err)
	}
	var doc []struct {
		Targets []string          `json:"targets"`
		Labels  map[string]string `json:"labels"`
	}
	b, _ := os.ReadFile(dir.Path("ws-a"))
	if json.Unmarshal(b, &doc) != nil || len(doc) != 2 || doc[0].Labels["display_name"] != doc[0].Targets[0] {
		t.Fatalf("file_sd %s", b)
	}
	// Every Workspace has its own file.
	if dir.Path("ws-a") == dir.Path("ws-b") || filepath.Dir(dir.Path("ws-b")) != filepath.Dir(dir.Path("ws-a")) {
		t.Fatal("paths not per Workspace")
	}
	// A path that is not a regular file (a link to another file) is never
	// written through; the target stays intact.
	victim := filepath.Join(t.TempDir(), "victim.json")
	os.WriteFile(victim, []byte("keep"), 0o644)
	if err := os.Symlink(victim, dir.Path("ws-b")); err != nil {
		t.Fatal(err)
	}
	if res, err := dir.Publish("ws-b", set); err == nil || res != PublishNotWritten {
		t.Fatal("published through a link", res)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatal("link target overwritten")
	}
	// No temporary file is left behind.
	entries, _ := os.ReadDir(filepath.Dir(dir.Path("ws-a")))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover %s", e.Name())
		}
	}
	// Restart recovery: held (stale), never current.
	rec, ok := dir.Recover("ws-a", time.Now())
	if !ok || rec.State != "stale" || len(rec.Targets) != 2 || rec.SourceError != "recovered_after_restart" {
		t.Fatalf("recover: %+v", rec)
	}
	if rec, _ := dir.Recover("ws-a", time.Now().Add(2*time.Hour)); rec.State != "expired" {
		t.Fatalf("old file: %+v", rec)
	}
	icmpRes := []GatewayResult{{State: "up"}, {State: "down", GatewayTarget: GatewayTarget{Address: "10.20.0.11"}}, {State: "unknown"}}
	w := ComputeWireless(true, set, aps(2, end), "", icmpRes, end)
	if w.Controller.Scrape != "up" || w.Controller.APState != "unverified" || w.ICMP.Total != 3 || w.ICMP.Down != 1 ||
		w.Contract != "fixture_only_unverified" || len(w.Anomalies) != 1 {
		t.Fatalf("summary %+v", w)
	}
	// Controller down does not change the AP ICMP facts.
	w = ComputeWireless(true, set, []Series{ctrlUp(0, end)}, "", icmpRes, end)
	if w.Controller.Scrape != "down" || w.ICMP.Up != 1 {
		t.Fatalf("independence %+v", w)
	}
	if w := ComputeWireless(false, set, nil, "", nil, end); w.State != "unconfigured" {
		t.Fatal("disabled")
	}
	for _, g := range APGatewayTargets(set) {
		if g.Key || g.Job != APPingJob {
			t.Fatalf("AP target counted as key infrastructure: %+v", g)
		}
	}
	// An expired list has no ICMP targets and reports no AP.
	exp := set
	exp.State = "expired"
	if len(APGatewayTargets(exp)) != 0 || ComputeWireless(true, exp, aps(2, end), "", nil, end).Controller.APsReported != 0 {
		t.Fatal("expired list served as current")
	}
}

func TestTargetDirRejectsV1Overlap(t *testing.T) {
	for _, d := range []string{V1APTargetDir, "/etc/prometheus/targets", "/etc/prometheus/targets/topology/sub", "relative"} {
		if _, err := OpenTargetDir(d); err == nil {
			t.Fatalf("accepted %s", d)
		}
	}
}
