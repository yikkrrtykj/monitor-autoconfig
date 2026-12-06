package infra

import (
	"strings"
	"testing"
	"time"
)

func haSeries(addr string, code float64, last time.Time) Series {
	return Series{Labels: map[string]string{"__name__": "sysHAStatus", "job": HAJob, "target_ip": addr},
		Samples: constant(code, last.Add(-2*time.Minute), last)}
}

func up(at time.Time) Reachability { s := stamp(at); return Reachability{State: "up", SampleAt: &s} }
func down(at time.Time) Reachability {
	s := stamp(at)
	return Reachability{State: "down", SampleAt: &s}
}

func TestHAStates(t *testing.T) {
	fw := baseConfig().Firewall
	allUp := map[string]Reachability{"192.0.2.1": up(end), "192.0.2.11": up(end), "192.0.2.12": up(end)}
	cases := []struct {
		name               string
		series             []Series
		reach              map[string]Reachability
		prev               string
		status, redundancy string
		switched           bool
		note               string
	}{
		{"normal", []Series{haSeries("192.0.2.11", 4, end), haSeries("192.0.2.12", 3, end)}, allUp, "fw-a", "normal", "redundant", false, ""},
		{"standby faulty", []Series{haSeries("192.0.2.11", 4, end), haSeries("192.0.2.12", 1, end)}, allUp, "", "standby_faulty", "degraded", false, ""},
		{"role switch", []Series{haSeries("192.0.2.11", 3, end), haSeries("192.0.2.12", 4, end)}, allUp, "fw-a", "normal", "redundant", true, ""},
		{"dual active", []Series{haSeries("192.0.2.11", 4, end), haSeries("192.0.2.12", 4, end)}, allUp, "", "dual_active_suspected", "unknown", false, ""},
		{"dual active, one stale", []Series{haSeries("192.0.2.11", 4, end), haSeries("192.0.2.12", 4, end.Add(-10*time.Minute))}, allUp, "", "unknown", "unknown", false, ""},
		{"dual standby", []Series{haSeries("192.0.2.11", 3, end), haSeries("192.0.2.12", 3, end)}, allUp, "", "no_active", "none", false, ""},
		{"no active (none/init)", []Series{haSeries("192.0.2.11", 0, end), haSeries("192.0.2.12", 1, end)}, allUp, "", "no_active", "none", false, ""},
		{"vip down units up", []Series{haSeries("192.0.2.11", 4, end), haSeries("192.0.2.12", 3, end)},
			map[string]Reachability{"192.0.2.1": down(end), "192.0.2.11": up(end), "192.0.2.12": up(end)}, "", "normal", "redundant", false, "vip_down_units_up"},
		{"unit icmp down, HA fresh", []Series{haSeries("192.0.2.11", 4, end), haSeries("192.0.2.12", 3, end)},
			map[string]Reachability{"192.0.2.11": up(end), "192.0.2.12": down(end)}, "", "normal", "redundant", false, "unit_icmp_down_ha_fresh:fw-b"},
		{"HA missing", []Series{haSeries("192.0.2.11", 4, end)}, allUp, "", "unknown", "unknown", false, ""},
		{"HA stale", []Series{haSeries("192.0.2.11", 4, end), haSeries("192.0.2.12", 3, end.Add(-181*time.Second))}, allUp, "", "unknown", "unknown", false, ""},
		{"unknown enum", []Series{haSeries("192.0.2.11", 4, end), haSeries("192.0.2.12", 9, end)}, allUp, "", "unknown", "unknown", false, ""},
		{"AA reported in A/S", []Series{haSeries("192.0.2.11", 6, end), haSeries("192.0.2.12", 6, end)}, allUp, "", "mode_mismatch", "unknown", false, ""},
		{"duplicate series", []Series{haSeries("192.0.2.11", 4, end), haSeries("192.0.2.12", 3, end), haSeries("192.0.2.12", 4, end)}, allUp, "", "unknown", "unknown", false, ""},
	}
	for _, c := range cases {
		r := ComputeHA(fw, c.series, "", c.reach, c.prev, end)
		if r.Status != c.status || r.Redundancy != c.redundancy || r.RoleSwitched != c.switched {
			t.Errorf("%s: status %s redundancy %s switched %v", c.name, r.Status, r.Redundancy, r.RoleSwitched)
		}
		if c.note != "" && !strings.Contains(strings.Join(r.Notes, ","), c.note) {
			t.Errorf("%s: notes %v", c.name, r.Notes)
		}
	}
	// Ping never decides a role: every unit unreachable, HA fresh, roles stand.
	r := ComputeHA(fw, []Series{haSeries("192.0.2.11", 4, end), haSeries("192.0.2.12", 3, end)}, "",
		map[string]Reachability{"192.0.2.11": down(end), "192.0.2.12": down(end)}, "", end)
	if r.Units[0].Role != "master" || r.Units[1].Role != "backup" || r.Status != "normal" {
		t.Fatalf("ping decided a role: %+v", r)
	}
	// Units reachable but no HA data: roles stay unknown.
	r = ComputeHA(fw, nil, "", allUp, "", end)
	if r.Units[0].Role != "unknown" || r.Status != "unknown" || r.CollectionOK {
		t.Fatalf("roles from ping: %+v", r)
	}
	// Source error is not "missing".
	r = ComputeHA(fw, nil, "timeout", allUp, "", end)
	if r.State != "error" || r.Units[0].HAQuality != "source_error" || r.Status != "unknown" {
		t.Fatalf("source error: %+v", r)
	}
}

func TestHAModes(t *testing.T) {
	aa := &Firewall{Name: "fw", VIP: "192.0.2.1", HAMode: "active_active", Units: []UnitFile{{Name: "a", Address: "192.0.2.11"}, {Name: "b", Address: "192.0.2.12"}}}
	if r := ComputeHA(aa, []Series{haSeries("192.0.2.11", 6, end), haSeries("192.0.2.12", 6, end)}, "", nil, "", end); r.Status != "normal" || r.Redundancy != "redundant" {
		t.Fatalf("AA: %+v", r)
	}
	single := &Firewall{Name: "fw", VIP: "192.0.2.1", HAMode: "none", Units: []UnitFile{{Name: "a", Address: "192.0.2.11"}}}
	if r := ComputeHA(single, []Series{haSeries("192.0.2.11", 0, end)}, "", nil, "", end); r.Status != "single_unit" || r.Redundancy != "not_applicable" {
		t.Fatalf("single: %+v", r)
	}
	if r := ComputeHA(nil, nil, "", nil, "", end); r.State != "unconfigured" {
		t.Fatalf("unconfigured: %+v", r)
	}
	q, ok := HAQuery(baseConfig().Firewall)
	if !ok || !strings.Contains(q.PromQL, `job="infra-fw-ha-snmp"`) || !strings.Contains(q.PromQL, `target_ip=~`) {
		t.Fatalf("query %s", q.PromQL)
	}
}
