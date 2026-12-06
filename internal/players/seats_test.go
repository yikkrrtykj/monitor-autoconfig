package players

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
)

type fakeFDB map[string][]collect.FDBEvidenceLocation

func (f fakeFDB) LookupFDBEvidence(_ context.Context, _, mac string, _ inventory.FDBEvidencePolicy, _ time.Time) ([]collect.FDBEvidenceLocation, error) {
	if mac == "02:00:00:00:00:99" {
		return nil, errors.New("down")
	}
	return f[mac], nil
}

func loc(dev string, idx int, level, role string) collect.FDBEvidenceLocation {
	// The collector attributes a location to a stable device and port.
	return collect.FDBEvidenceLocation{FDBLocation: snmp.FDBLocation{Address: dev, DeviceID: "dev-" + dev, IfIndex: idx, PortID: fmt.Sprintf("p-%s-%d", dev, idx), PortMapped: true},
		Evidence: inventory.FDBEvidence{Level: level, PortRole: role}}
}

func f64(v float64) *float64 { return &v }

func res(ip, state string, rtt, loss float64) ping.Result {
	return ping.Result{Target: ping.Target{Key: infra.PlayerPingJob + "|" + ip, Job: infra.PlayerPingJob, Address: ip, Scope: "ok"}, State: state, RTTms: f64(rtt), Loss: f64(loss)}
}

func TestBuildSeatStatuses(t *testing.T) {
	cfg, err := Parse(json.RawMessage(`{"enabled":true,"layout":"tournament-64-2layer",
		"static":["1-1=10.10.1.11","1-2=10.10.1.12","1-3=10.10.1.13","1-4=10.10.1.14","2-1=10.10.2.11","2-2=10.10.2.12","2-3=10.10.2.13",
			"2-4=10.10.1.11","3-1=10.10.3.11","3-2=10.10.3.12","3-3=10.10.3.13","3-4=10.10.3.14","4-1=10.10.4.11","4-2=10.10.4.12","17-1=10.10.17.11"],
		"macs":{"10.10.1.11":"02:00:00:00:00:01","10.10.1.12":"02:00:00:00:00:02","10.10.1.13":"02:00:00:00:00:03",
			"10.10.3.11":"02:00:00:00:00:31","10.10.3.12":"02:00:00:00:00:31","10.10.3.13":"02:00:00:00:00:33","10.10.3.14":"02:00:00:00:00:99"},
		"seat_ports":[{"team":1,"seat":1,"device":"10.0.0.5","if_index":1},{"team":1,"seat":2,"device":"10.0.0.5","if_index":2},
			{"team":1,"seat":3,"device":"10.0.0.5","if_index":3},{"team":3,"seat":3,"device":"10.0.0.6","if_index":3},
			{"team":3,"seat":4,"device":"10.0.0.6","if_index":4},{"team":5,"seat":1,"device":"10.0.0.7","if_index":1}]}`))
	if err != nil {
		t.Fatal(err)
	}
	fdb := fakeFDB{
		// Confirmed on the seat port, plus a trunk and a LAG hit elsewhere:
		// non-edge hits never move the seat.
		"02:00:00:00:00:01": {loc("10.0.0.1", 49, inventory.FDBSuspected, inventory.PortRoleUplink), loc("10.0.0.5", 1, inventory.FDBConfirmed, inventory.PortRoleEdge), loc("10.0.0.2", 50, inventory.FDBSuspected, inventory.PortRoleLAG)},
		// First hit is a trunk on another switch: V1 would take it; V2 sees
		// only weak evidence on the seat port.
		"02:00:00:00:00:02": {loc("10.0.0.1", 49, inventory.FDBSuspected, inventory.PortRoleShared), loc("10.0.0.5", 2, inventory.FDBSuspected, inventory.PortRoleEdge)},
		// Confirmed on another edge port: conflict.
		"02:00:00:00:00:03": {loc("10.0.0.5", 3, inventory.FDBConfirmed, inventory.PortRoleEdge), loc("10.0.0.9", 7, inventory.FDBConfirmed, inventory.PortRoleEdge)},
		"02:00:00:00:00:33": {loc("10.0.0.1", 49, inventory.FDBSuspected, inventory.PortRoleUplink), loc("10.0.0.6", 3, inventory.FDBHistorical, inventory.PortRoleUnmapped)},
	}
	results := []ping.Result{
		res("10.10.1.11", "up", 3, 0), res("10.10.1.12", "up", 5, 0), res("10.10.1.13", "up", 5, 0), res("10.10.1.14", "down", 0, 1),
		res("10.10.2.11", "degraded", 12, 0.2), res("10.10.2.12", "up", 95, 0), res("10.10.2.13", "stale", 5, 0),
		res("10.10.3.11", "up", 2, 0), res("10.10.3.12", "up", 2, 0), res("10.10.3.13", "up", 2, 0), res("10.10.3.14", "up", 45, 0),
		res("10.10.17.11", "up", 2, 0),
		// Not a player target: ignored.
		{Target: ping.Target{Key: "infra-core-ping|10.10.4.11", Job: "infra-core-ping", Address: "10.10.4.11"}, State: "up"},
	}
	v := Build(context.Background(), "w1", cfg, results, fdb, time.Now())
	seat := func(team, n int) Seat {
		for _, tm := range v.Teams {
			for _, s := range tm.Seats {
				if s.Team == team && s.Seat == n {
					return s
				}
			}
		}
		t.Fatalf("seat %d-%d missing", team, n)
		return Seat{}
	}
	want := map[[2]int]string{
		{1, 1}: StatusOnline, {1, 2}: StatusDiscoveredUnconfirmed, {1, 3}: StatusPositionConflict, {1, 4}: StatusOffline,
		{2, 1}: StatusLoss, {2, 2}: StatusLatency, {2, 3}: StatusStale, {2, 4}: StatusDuplicateIP,
		{3, 1}: StatusDuplicateMAC, {3, 2}: StatusDuplicateMAC, {3, 3}: StatusDiscoveredUnconfirmed, {3, 4}: StatusDiscoveredUnconfirmed,
		{4, 1}: StatusStale, {4, 2}: StatusStale, {4, 3}: StatusNotConfigured, {5, 1}: StatusNotDiscovered,
	}
	for k, w := range want {
		if s := seat(k[0], k[1]); s.Status != w {
			t.Errorf("seat %v: %s, want %s (%+v)", k, s.Status, w, s.Entries)
		}
	}
	if e := seat(1, 1).Entries[0]; e.Position != PositionConfirmed || len(e.Evidence) != 3 {
		t.Fatalf("1-1 position: %+v", e)
	}
	if e := seat(1, 2).Entries[0]; e.Position != PositionSuspected {
		t.Fatalf("1-2 must not take the first (trunk) hit: %+v", e)
	}
	if e := seat(3, 3).Entries[0]; e.Position != PositionUnknown || e.PositionReasons[0] != "only_non_edge_locations" {
		t.Fatalf("3-3 historical/uplink only: %+v", e)
	}
	if e := seat(3, 4).Entries[0]; e.PositionReasons[0] != "fdb_lookup_failed" || e.LatencyLevel != "warn" || v.FDBErrors != 1 {
		t.Fatalf("3-4 lookup failure: %+v", e)
	}
	if e := seat(1, 4).Entries[0]; e.Position != PositionDeclared || e.PositionReasons[0] != "no_mac_binding" {
		t.Fatalf("1-4: %+v", e)
	}
	if e := seat(2, 4).Entries[0]; e.Probed || e.Reasons[0] != "ip_already_assigned" {
		t.Fatalf("2-4 duplicate: %+v", e)
	}
	if len(v.Extra) != 1 || v.Extra[0].Team != 17 {
		t.Fatalf("unplaced: %+v", v.Extra)
	}
	// Physical stage order: rows as configured.
	if v.Rows[0][0] != 9 || len(v.Teams) != 16 || len(v.Teams[0].Seats) != 4 {
		t.Fatalf("layout: %v", v.Rows)
	}
	// Ping targets: V1 dedupe (the duplicate IP is not probed twice).
	ts := Targets(cfg)
	if len(ts) != 14 || ts[0].Key != "player-ping|10.10.1.11" || ts[0].Team != 1 {
		t.Fatalf("targets: %d %+v", len(ts), ts[0])
	}
	// The seat picks the best entry like V1 (online first, lower latency).
	cfg2, _ := Parse(json.RawMessage(`{"layout":"match-5v5","static":["1-1=10.10.1.11:wired","1-1=10.10.9.11:wireless"]}`))
	v2 := Build(context.Background(), "w1", cfg2, []ping.Result{res("10.10.1.11", "down", 0, 1), res("10.10.9.11", "up", 9, 0)}, nil, time.Now())
	if s := v2.Teams[0].Seats[0]; s.Status != StatusOnline || len(s.Entries) != 2 {
		t.Fatalf("seat choice: %+v", s)
	}
}
