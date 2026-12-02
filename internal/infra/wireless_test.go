package infra

import (
	"encoding/json"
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
	return Series{Labels: map[string]string{"__name__": "unpoller_device_info", "job": WirelessJob, "type": "uap", "mac": mac, "ip": ip, "name": name, "site_name": "default"},
		Samples: []Sample{{At: at, V: 1}}}
}

func ctrlUp(v float64, at time.Time) Series {
	return Series{Labels: map[string]string{"__name__": "up", "job": WirelessJob}, Samples: []Sample{{At: at, V: v}}}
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
	set := BuildAPTargets(APTargetSet{}, s, "", end)
	if set.State != "current" || len(set.Targets) != 12 || set.Generation != 1 || set.Excluded["mac_with_several_ips"] != 1 ||
		set.Excluded["ip_shared_by_macs"] != 2 || set.Excluded["invalid_identity"] != 1 {
		t.Fatalf("set %+v", set)
	}
	// Unchanged input: same generation.
	if again := BuildAPTargets(set, s, "", end.Add(time.Minute)); again.Generation != 1 {
		t.Fatalf("generation bumped without change: %d", again.Generation)
	}
	// Controller read failure: previous targets held, marked stale, then expired.
	failed := BuildAPTargets(set, nil, "timeout", end.Add(time.Minute))
	if failed.State != "stale" || len(failed.Targets) != 12 || failed.SourceError != "timeout" {
		t.Fatalf("failure dropped targets: %+v", failed)
	}
	if exp := BuildAPTargets(failed, nil, "timeout", end.Add(2*time.Hour)); exp.State != "expired" || len(exp.Targets) != 12 {
		t.Fatalf("expiry: %+v", exp)
	}
	// Controller scrape down: the identities are not current.
	down := BuildAPTargets(set, append(aps(0, end), ctrlUp(0, end)), "", end)
	if down.State != "stale" || len(down.Targets) != 12 {
		t.Fatalf("scrape down: %+v", down)
	}
	// A mass drop is held once, then published when confirmed.
	drop := BuildAPTargets(set, aps(3, end), "", end.Add(time.Minute))
	if drop.State != "held_mass_drop" || len(drop.Targets) != 12 {
		t.Fatalf("mass drop published at once: %+v", drop)
	}
	confirmed := BuildAPTargets(drop, aps(3, end.Add(2*time.Minute)), "", end.Add(2*time.Minute))
	if confirmed.State != "current" || len(confirmed.Targets) != 3 || confirmed.Generation != 2 {
		t.Fatalf("confirmed drop: %+v", confirmed)
	}
	// Stale identities are not targets.
	old := BuildAPTargets(APTargetSet{}, aps(2, end.Add(-5*time.Minute)), "", end)
	if len(old.Targets) != 0 {
		t.Fatalf("stale identities: %+v", old)
	}
}

func TestAPTargetPublishAtomicAndWirelessSummary(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ap.json")
	set := BuildAPTargets(APTargetSet{}, aps(2, end), "", end)
	if err := PublishAPTargets(path, set); err != nil {
		t.Fatal(err)
	}
	var doc []struct {
		Targets []string          `json:"targets"`
		Labels  map[string]string `json:"labels"`
	}
	b, _ := os.ReadFile(path)
	if json.Unmarshal(b, &doc) != nil || len(doc) != 2 || doc[0].Labels["display_name"] != doc[0].Targets[0] {
		t.Fatalf("file_sd %s", b)
	}
	// A failed write leaves the previous file intact and no temp file.
	if err := PublishAPTargets(filepath.Join(dir, "missing", "ap.json"), set); err == nil {
		t.Fatal("write into a missing directory succeeded")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("leftovers %v", entries)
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
	if q := WirelessQueries(); len(q) != 1 || !strings.Contains(q[0].PromQL, `job="unifi"`) {
		t.Fatalf("queries %+v", q)
	}
}
