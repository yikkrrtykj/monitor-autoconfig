package collect

import (
	"strings"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp/snmptest"
)

// B1-R05 through the full path: SNMP agent → Collector → Convert → Intake
// → Inventory. Port hardware placement comes from ENTITY evidence only.

type portRow struct {
	id, key, state, serial string
	mapped                 int
}

func (r *rig) stackPorts(t *testing.T) map[string]portRow {
	t.Helper()
	rows, err := r.store.Reader().Query(`SELECT p.id, p.name_key, p.state,
		ifnull((SELECT serial FROM port_components c WHERE c.workspace_id=p.workspace_id AND c.port_id=p.id AND c.valid_to IS NULL), ''),
		(SELECT count(*) FROM port_index_map m WHERE m.workspace_id=p.workspace_id AND m.port_id=p.id AND m.valid_to IS NULL)
		FROM ports p JOIN devices d ON d.workspace_id=p.workspace_id AND d.id=p.device_id
		WHERE p.workspace_id='ws-a' AND p.name_key LIKE 'gigabitethernet%' ORDER BY p.created_at`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]portRow{}
	for rows.Next() {
		var p portRow
		if err := rows.Scan(&p.id, &p.key, &p.state, &p.serial, &p.mapped); err != nil {
			t.Fatal(err)
		}
		if p.state != "absent" || out[p.key].id == "" {
			out[p.key] = p
		}
	}
	return out
}

func (r *rig) stackTable(t *testing.T, change func(map[string]snmptest.Value)) {
	t.Helper()
	table := loadFixture(t, "synthetic-cisco-stack.snmprec")
	if change != nil {
		change(table)
	}
	r.stack.SetTable(table)
}

func TestHardwarePortEvidenceFullPath(t *testing.T) {
	r := setup(t)
	tg := target(r.stack, "core", 10*time.Minute)
	r.inventoryOnce(t, tg)
	ports := r.stackPorts(t)
	want := map[string]string{"gigabitethernet1/0/1": "SYN0000A001", "gigabitethernet1/0/2": "SYN0000A001", "gigabitethernet1/0/3": "SYN0000A001",
		"gigabitethernet2/0/1": "SYN0000A002", "gigabitethernet2/0/2": "SYN0000A002"}
	for key, serial := range want {
		if p := ports[key]; p.serial != serial || p.mapped != 1 {
			t.Fatalf("%s: %+v (want bound to %s)", key, p, serial)
		}
	}
	// Same hardware again: identities stay.
	r.inventoryOnce(t, tg)
	again := r.stackPorts(t)
	for key := range want {
		if again[key].id != ports[key].id {
			t.Fatalf("%s: port identity changed without a hardware change", key)
		}
	}
	// Member 2 swapped (new serial in slot 2).
	r.stackTable(t, func(m map[string]snmptest.Value) {
		m["1.3.6.1.2.1.47.1.1.1.1.11.2000"] = snmptest.Value{Type: gosnmp.OctetString, Value: []byte("SYN0000A099")}
	})
	r.inventoryOnce(t, tg)
	swapped := r.stackPorts(t)
	for key := range want {
		old, now := ports[key], swapped[key]
		if strings.HasPrefix(key, "gigabitethernet2/") {
			// A new port identity on the new member; the old one retired
			// with its history (no inheritance).
			if now.id == old.id || now.serial != "SYN0000A099" || now.mapped != 1 {
				t.Fatalf("%s inherited the swapped member's history: %+v", key, now)
			}
			if p := swapped[key+"#retired:"+old.id]; p.id != old.id || p.state != "absent" || p.mapped != 0 || p.serial != "" {
				t.Fatalf("%s: old port not retired: %+v", key, p)
			}
		} else if now.id != old.id || now.serial != "SYN0000A001" || now.mapped != 1 {
			t.Fatalf("%s on the untouched member changed: %+v", key, now)
		}
	}
	// Hardware evidence missing (no alias mapping): bound ports are not
	// mapped from names; B0 freezes them instead.
	r.stackTable(t, func(m map[string]snmptest.Value) {
		for k := range m {
			if strings.HasPrefix(k, "1.3.6.1.2.1.47.1.3.2.1.2.") {
				delete(m, k)
			}
		}
	})
	r.inventoryOnce(t, tg)
	missing := r.stackPorts(t)
	for key := range want {
		if p := missing[key]; p.mapped != 0 || p.id != swapped[key].id {
			t.Fatalf("%s mapped without hardware evidence: %+v", key, p)
		}
	}
	if r.engine.Status().Gaps["entity_alias_unavailable"] == 0 {
		t.Fatal("missing alias mapping not recorded as an evidence gap")
	}
}
