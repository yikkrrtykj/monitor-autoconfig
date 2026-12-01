package inventory_test

import (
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
