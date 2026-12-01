package inventory_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
)

// B0-R04: missing, incomplete or contradictory hardware evidence never
// rewrites a port's hardware identity, its ifIndex history or its LAG
// membership; the port is frozen (mapping window ended, review opened) and
// resumes when the same hardware is identified again.

const nmSerial = "NMSER00001"

func hwObs(minute int, comps []identity.Component, complete bool, itfs ...identity.Interface) identity.Observation {
	o := core(minute, "192.0.2.91", "SER0000091", "c91")
	o.Components, o.CompleteComponents, o.Interfaces = comps, complete, itfs
	return o
}

func module(serial string) []identity.Component {
	return []identity.Component{{Class: "stack_member", Slot: "1", Serial: "SER0000091", Role: "active"}, {Class: "module", Slot: "1/1", Serial: serial, Model: "NM-8X"}}
}

func te(idx int, comp string) identity.Interface {
	return identity.Interface{IfIndex: idx, Name: "Te1/1/1", Type: 6, Component: comp, LagParent: "Po1"}
}

var (
	po  = identity.Interface{IfIndex: 500, Name: "Po1", Type: 161}
	gi1 = identity.Interface{IfIndex: 1, Name: "Gi1/0/1", Type: 6, Component: "stack_member:1"}
)

func hwCount(t *testing.T, s *storage.Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.Reader().QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func teState(t *testing.T, s *storage.Store) (activeIndex int, mapped bool, lag bool, serial string, state string) {
	t.Helper()
	s.Reader().QueryRow(`SELECT state FROM ports WHERE name_key='tengigabitethernet1/1/1'`).Scan(&state)
	err := s.Reader().QueryRow(`SELECT m.if_index FROM port_index_map m JOIN ports p ON p.id=m.port_id WHERE p.name_key='tengigabitethernet1/1/1' AND m.valid_to IS NULL`).Scan(&activeIndex)
	mapped = err == nil
	lag = hwCount(t, s, `SELECT count(*) FROM lag_members l JOIN ports p ON p.id=l.member_port_id WHERE p.name_key='tengigabitethernet1/1/1' AND l.valid_to IS NULL`) == 1
	s.Reader().QueryRow(`SELECT c.serial FROM port_components c JOIN ports p ON p.id=c.port_id WHERE p.name_key='tengigabitethernet1/1/1' AND c.valid_to IS NULL`).Scan(&serial)
	return
}

func TestMissingHardwareEvidenceFreezesPorts(t *testing.T) {
	cases := []struct {
		name string
		obs  identity.Observation
	}{
		{"interface table only", hwObs(5, nil, false, te(99, ""), po, identity.Interface{IfIndex: 1, Name: "Gi1/0/1", Type: 6})},
		{"known module missing from an incomplete component table",
			hwObs(5, module(nmSerial)[:1], false, te(99, ""), po, gi1)},
		{"complete component table that is empty", hwObs(5, []identity.Component{}, true, te(99, ""), po, identity.Interface{IfIndex: 1, Name: "Gi1/0/1", Type: 6})},
		{"module reported without a serial", hwObs(5, module(""), true, te(99, "module:1/1"), po, gi1)},
		{"contradictory module evidence", hwObs(5, append(module(nmSerial), identity.Component{Class: "module", Slot: "1/1", Serial: "NMSER00002"}), true, te(99, "module:1/1"), po, gi1)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo, s := setup(t)
			ingest(t, repo, "ws-a", hwObs(0, module(nmSerial), true, te(61, "module:1/1"), po, gi1))
			if idx, mapped, lag, serial, _ := teState(t, s); !mapped || idx != 61 || !lag || serial != nmSerial {
				t.Fatalf("baseline: %d %t %t %q", idx, mapped, lag, serial)
			}
			before := hwCount(t, s, `SELECT count(*) FROM identity_reviews WHERE conflict_type IN ('component_evidence_missing','component_conflict') AND state='pending'`)
			res := ingest(t, repo, "ws-a", c.obs)
			idx, mapped, lag, serial, state := teState(t, s)
			if res.Disposition != inventory.DispositionAttached || mapped || idx == 99 || !lag || serial != nmSerial || state != "present" || res.PortsReplaced != 0 {
				t.Fatalf("frozen port: mapped %t index %d lag %t serial %q state %s result %+v", mapped, idx, lag, serial, state, res)
			}
			if hwCount(t, s, `SELECT count(*) FROM identity_reviews WHERE conflict_type IN ('component_evidence_missing','component_conflict') AND state='pending'`) <= before {
				t.Fatal("no review for the missing evidence")
			}
			if hwCount(t, s, `SELECT count(*) FROM device_components WHERE class='module' AND serial=? AND valid_to IS NULL`, nmSerial) != 1 {
				t.Fatal("incomplete evidence closed the known module")
			}
			// The independent live view still shows what was observed.
			if hwCount(t, s, `SELECT count(*) FROM device_live_view WHERE observed_at=?`, "2026-11-01T08:05:00.000000000Z") != 1 {
				t.Fatal("live view not updated")
			}
			// Another interface may take the frozen port's old ifIndex: the
			// frozen mapping was already ended, nothing is released.
			again := c.obs
			again.ObservedAt = again.ObservedAt.Add(time.Minute)
			again.Interfaces = append(append([]identity.Interface{}, c.obs.Interfaces...), identity.Interface{IfIndex: 61, Name: "Gi1/0/2", Type: 6})
			ingest(t, repo, "ws-a", again)
			if hwCount(t, s, `SELECT count(*) FROM inventory_events WHERE kind='ifindex_released'`) != 0 {
				t.Fatal("a frozen port's mapping was released by another interface")
			}
			// The same hardware identified again: the port resumes.
			res = ingest(t, repo, "ws-a", hwObs(10, module(nmSerial), true, te(71, "module:1/1"), po, gi1))
			if idx, mapped, lag, serial, _ := teState(t, s); !mapped || idx != 71 || !lag || serial != nmSerial || res.PortsFrozen != 0 {
				t.Fatalf("recovery: %d %t %t %q %+v", idx, mapped, lag, serial, res)
			}
			// The ifIndex history keeps the frozen gap: 61 ended, 71 opened.
			if hwCount(t, s, `SELECT count(*) FROM port_index_map m JOIN ports p ON p.id=m.port_id WHERE p.name_key='tengigabitethernet1/1/1' AND m.if_index=61 AND m.valid_to IS NOT NULL`) != 1 {
				t.Fatal("ifIndex history rewritten")
			}
		})
	}
}

func TestModuleReplacementKeepsBusinessBindingOnTheOldPort(t *testing.T) {
	repo, s := setup(t)
	ingest(t, repo, "ws-a", hwObs(0, module(nmSerial), true, te(61, "module:1/1"), po, gi1))
	var oldPort string
	s.Reader().QueryRow(`SELECT id FROM ports WHERE name_key='tengigabitethernet1/1/1'`).Scan(&oldPort)
	svc, err := repo.CreateService(ctx, "ws-a", "uplink", "production", "none", time.Date(2026, 11, 1, 8, 1, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.BindPort(ctx, "ws-a", svc, oldPort, "primary", "test", time.Date(2026, 11, 1, 8, 2, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	res := ingest(t, repo, "ws-a", hwObs(5, module("NMSER00009"), true, te(61, "module:1/1"), po, gi1))
	if res.PortsReplaced != 1 {
		t.Fatalf("module replacement: %+v", res)
	}
	var newPort string
	s.Reader().QueryRow(`SELECT id FROM ports WHERE name_key='tengigabitethernet1/1/1' AND state='present'`).Scan(&newPort)
	if newPort == "" || newPort == oldPort ||
		hwCount(t, s, `SELECT count(*) FROM port_bindings WHERE port_id=? AND valid_to IS NULL`, oldPort) != 1 ||
		hwCount(t, s, `SELECT count(*) FROM port_bindings WHERE port_id=?`, newPort) != 0 {
		t.Fatal("business binding must stay on the replaced hardware's port")
	}
}

func eventMultiset(t *testing.T, s *storage.Store) map[string]int {
	t.Helper()
	rows, err := s.Reader().Query(`SELECT kind FROM inventory_events`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k string
		rows.Scan(&k)
		out[k]++
	}
	return out
}

// B0-R11: one ifIndex reported by two interfaces of one walk. The outcome
// (mappings, events, reviews) does not depend on the walk order; neither
// interface is mapped; the evidence and a review are kept; LAG membership
// of the frozen port stays.
func TestDuplicateIfIndexInOneWalk(t *testing.T) {
	type outcome struct {
		mapped61, teMapped, giMapped, lag bool
		reviews, observations             int
		events                            map[string]int
	}
	run := func(frozenFirst, moduleKnown bool) outcome {
		repo, s := setup(t)
		ingest(t, repo, "ws-a", hwObs(0, module(nmSerial), true, te(61, "module:1/1"), po, gi1, identity.Interface{IfIndex: 2, Name: "Gi1/0/2", Type: 6}))
		serial := ""
		if moduleKnown {
			serial = nmSerial // healthy hardware: only the duplicate is ambiguous
		}
		itfs := []identity.Interface{te(61, "module:1/1"), {IfIndex: 61, Name: "Gi1/0/2", Type: 6}, po, gi1}
		if !frozenFirst {
			itfs[0], itfs[1] = itfs[1], itfs[0]
		}
		ingest(t, repo, "ws-a", hwObs(5, module(serial), true, itfs...))
		var o outcome
		o.mapped61 = hwCount(t, s, `SELECT count(*) FROM port_index_map WHERE if_index=61 AND valid_to IS NULL`) > 0
		o.teMapped = hwCount(t, s, `SELECT count(*) FROM port_index_map m JOIN ports p ON p.id=m.port_id WHERE p.name_key='tengigabitethernet1/1/1' AND m.valid_to IS NULL`) > 0
		o.giMapped = hwCount(t, s, `SELECT count(*) FROM port_index_map m JOIN ports p ON p.id=m.port_id WHERE p.name_key='gigabitethernet1/0/2' AND m.valid_to IS NULL`) > 0
		_, _, o.lag, _, _ = teState(t, s)
		o.reviews = hwCount(t, s, `SELECT count(*) FROM identity_reviews WHERE conflict_type='duplicate_if_index' AND state='pending'`)
		o.observations = hwCount(t, s, `SELECT count(*) FROM device_observations WHERE observed_at='2026-11-01T08:05:00.000000000Z' AND json_array_length(interfaces)=4`)
		o.events = eventMultiset(t, s)
		return o
	}
	for _, known := range []bool{false, true} {
		a, b := run(true, known), run(false, known)
		if a.mapped61 || a.teMapped || a.giMapped || !a.lag || a.reviews != 1 || a.observations != 1 {
			t.Fatalf("module known=%t: %+v", known, a)
		}
		if a.mapped61 != b.mapped61 || a.teMapped != b.teMapped || a.giMapped != b.giMapped || a.lag != b.lag || a.reviews != b.reviews ||
			len(a.events) != len(b.events) {
			t.Fatalf("module known=%t: walk order changed the outcome: %+v vs %+v", known, a, b)
		}
		for k, n := range a.events {
			if b.events[k] != n {
				t.Fatalf("module known=%t: event %s %d vs %d", known, k, n, b.events[k])
			}
		}
	}
}

// B0-R11: a port in conflict keeps its LAG membership and gives no metric
// mapping until its review is resolved.
func TestConflictPortKeepsLAGAndHasNoMapping(t *testing.T) {
	e := newReviewEnv(t)
	walk := func(minute, ifType int) {
		ingest(t, e.repo, "ws-a", core(minute, "192.0.2.97", "SER0000097", "c97",
			identity.Interface{IfIndex: 10, Name: "Gi1/0/10", Type: ifType, LagParent: "Po1"}, identity.Interface{IfIndex: 500, Name: "Po1", Type: 161}))
	}
	state := func() (lag, mapped int) {
		lag = e.count(`SELECT count(*) FROM lag_members l JOIN ports p ON p.id=l.member_port_id WHERE p.name_key='gigabitethernet1/0/10' AND l.valid_to IS NULL`)
		mapped = e.count(`SELECT count(*) FROM port_index_map m JOIN ports p ON p.id=m.port_id WHERE p.name_key='gigabitethernet1/0/10' AND m.valid_to IS NULL`)
		return
	}
	walk(0, 6)
	walk(5, 24) // kind changes: conflict
	if lag, mapped := state(); lag != 1 || mapped != 0 {
		t.Fatalf("entering conflict: lag %d mapped %d", lag, mapped)
	}
	walk(10, 24) // still conflict on the next complete walk
	if lag, mapped := state(); lag != 1 || mapped != 0 {
		t.Fatalf("while in conflict: lag %d mapped %d", lag, mapped)
	}
	reviews, _ := allReviews(t, e.repo, "ws-a")
	for _, rv := range reviews {
		if rv.ConflictType == identity.ConflictPortKind && rv.State == "pending" {
			if _, err := e.resolve(e.operator, "ws-a", rv.ID, inventory.ResolveRequest{Decision: inventory.DecisionRejected, ExpectedRevision: rv.Revision, RequestKey: "req-" + rv.ID[4:16]}); err != nil {
				t.Fatal(err)
			}
		}
	}
	walk(15, 6)
	if lag, mapped := state(); lag != 1 || mapped != 1 {
		t.Fatalf("after the review: lag %d mapped %d", lag, mapped)
	}
}

// B0-R11: an ifIndex rotation inside one walk (each index moves to another
// interface) gives the same mappings, events and reviews whatever order the
// source lists the interfaces in.
func TestWalkOrderDoesNotDecideOutcome(t *testing.T) {
	itf := func(index int, name string) identity.Interface {
		return identity.Interface{IfIndex: index, Name: name, Type: 6}
	}
	type outcome struct {
		mapping string
		events  map[string]int
	}
	run := func(walk []identity.Interface) outcome {
		repo, s := setup(t)
		ingest(t, repo, "ws-a", core(0, "192.0.2.98", "SER0000098", "c98", itf(1, "Gi1/0/1"), itf(2, "Gi1/0/2"), itf(3, "Gi1/0/3")))
		ingest(t, repo, "ws-a", core(5, "192.0.2.98", "SER0000098", "c98", walk...))
		rows, err := s.Reader().Query(`SELECT p.name_key, m.if_index, m.valid_from, coalesce(m.valid_to,'') FROM port_index_map m JOIN ports p ON p.id=m.port_id ORDER BY 1,3`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var o outcome
		for rows.Next() {
			var name, from, to string
			var index int
			rows.Scan(&name, &index, &from, &to)
			o.mapping += fmt.Sprintf("%s=%d[%s,%s) ", name, index, from, to)
		}
		o.events = eventMultiset(t, s)
		return o
	}
	rotated := []identity.Interface{itf(2, "Gi1/0/1"), itf(3, "Gi1/0/2"), itf(1, "Gi1/0/3")}
	want := run(rotated)
	for _, order := range [][]int{{2, 1, 0}, {1, 0, 2}, {0, 2, 1}, {2, 0, 1}} {
		walk := []identity.Interface{rotated[order[0]], rotated[order[1]], rotated[order[2]]}
		got := run(walk)
		if got.mapping != want.mapping || fmt.Sprint(got.events) != fmt.Sprint(want.events) {
			t.Fatalf("order %v changed the outcome:\n%s %v\nvs\n%s %v", order, got.mapping, got.events, want.mapping, want.events)
		}
	}
}
