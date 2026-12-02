package snmp

import (
	"reflect"
	"testing"

	"github.com/gosnmp/gosnmp"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp/snmptest"
)

// B1-R05: interfaces are placed on stack members from ENTITY alias and
// containment evidence only.

func stackReport(t *testing.T, change func(map[string]snmptest.Value)) Report {
	t.Helper()
	table := fixture(t, "synthetic-cisco-stack.snmprec")
	if change != nil {
		change(table)
	}
	a := agent(t, table)
	return collect(t, dial(t, a, fastLimits()), allCaps())
}

func placement(t *testing.T, r Report) (map[int]string, map[string]int) {
	t.Helper()
	conv := Convert("ws-a", "c", meta, r, NewEpochTracker(10))
	if !conv.OK {
		t.Fatal("conversion failed")
	}
	out := map[int]string{}
	for _, itf := range conv.Envelope.Observation.Interfaces {
		if itf.Component != "" {
			out[itf.IfIndex] = itf.Component
		}
	}
	return out, conv.Gaps
}

const aliasOID = "1.3.6.1.2.1.47.1.3.2.1.2."

func aliasTo(phys string, ifIndex string) (string, snmptest.Value) {
	return aliasOID + phys + ".0", snmptest.Value{Type: gosnmp.ObjectIdentifier, Value: "1.3.6.1.2.1.2.2.1.1." + ifIndex}
}

func TestInterfacePlacementFromEntityEvidence(t *testing.T) {
	want := map[int]string{10101: "stack_member:1", 10102: "stack_member:1", 10103: "stack_member:1", 20101: "stack_member:2", 20102: "stack_member:2"}
	got, gaps := placement(t, stackReport(t, nil))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("placement %v, want %v", got, want)
	}
	for _, g := range []string{GapEntityAliasUnavailable, GapEntityAliasIncomplete, GapPortContainment, GapEntityAliasConflict, GapInterfaceComponentUnmap} {
		if gaps[g] != 0 {
			t.Fatalf("unexpected gap %s: %v", g, gaps)
		}
	}

	cases := []struct {
		name   string
		change func(map[string]snmptest.Value)
		want   map[int]string
		gap    string
	}{
		{"names and stack numbers alone place nothing", func(m map[string]snmptest.Value) {
			for k := range m {
				if len(k) > len(aliasOID) && k[:len(aliasOID)] == aliasOID {
					delete(m, k)
				}
			}
		}, map[int]string{}, GapEntityAliasUnavailable},
		{"broken containment", func(m map[string]snmptest.Value) {
			m["1.3.6.1.2.1.47.1.1.1.1.4.2101"] = snmptest.Value{Type: gosnmp.Integer, Value: 7777} // parent absent
		}, map[int]string{10101: "stack_member:1", 10102: "stack_member:1", 10103: "stack_member:1", 20102: "stack_member:2"}, GapPortContainment},
		{"containment loop", func(m map[string]snmptest.Value) {
			m["1.3.6.1.2.1.47.1.1.1.1.4.1101"] = snmptest.Value{Type: gosnmp.Integer, Value: 1102}
			m["1.3.6.1.2.1.47.1.1.1.1.4.1102"] = snmptest.Value{Type: gosnmp.Integer, Value: 1101}
		}, map[int]string{10103: "stack_member:1", 20101: "stack_member:2", 20102: "stack_member:2"}, GapPortContainment},
		{"containment loop above the members", func(m map[string]snmptest.Value) {
			m["1.3.6.1.2.1.47.1.1.1.1.4.1"] = snmptest.Value{Type: gosnmp.Integer, Value: 1} // stack contained in itself
		}, map[int]string{}, GapPortContainment},
		{"one ifIndex on two members", func(m map[string]snmptest.Value) {
			k, v := aliasTo("2101", "10101")
			m[k] = v
		}, map[int]string{10102: "stack_member:1", 10103: "stack_member:1", 20102: "stack_member:2"}, GapEntityAliasConflict},
		{"one ifIndex proven and unproven", func(m map[string]snmptest.Value) {
			m["1.3.6.1.2.1.47.1.1.1.1.4.2102"] = snmptest.Value{Type: gosnmp.Integer, Value: 0}
			k, v := aliasTo("2102", "10101")
			m[k] = v
		}, map[int]string{10102: "stack_member:1", 10103: "stack_member:1", 20101: "stack_member:2"}, GapEntityAliasConflict},
		{"member nested in another member", func(m map[string]snmptest.Value) {
			m["1.3.6.1.4.1.9.9.500.1.2.1.1.1.1001"] = snmptest.Value{Type: gosnmp.Gauge32, Value: uint(3)}
			m["1.3.6.1.4.1.9.9.500.1.2.1.1.3.1001"] = snmptest.Value{Type: gosnmp.Integer, Value: 2}
			m["1.3.6.1.4.1.9.9.500.1.2.1.1.6.1001"] = snmptest.Value{Type: gosnmp.Integer, Value: 4}
		}, map[int]string{10103: "stack_member:1", 20101: "stack_member:2", 20102: "stack_member:2"}, GapPortContainment},
		{"alias not an ifIndex", func(m map[string]snmptest.Value) {
			m[aliasOID+"1103.0"] = snmptest.Value{Type: gosnmp.ObjectIdentifier, Value: "1.3.6.1.2.1.4.20.1.1.192.0.2.1"}
		}, map[int]string{10101: "stack_member:1", 10102: "stack_member:1", 20101: "stack_member:2", 20102: "stack_member:2"}, GapInterfaceComponentUnmap},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, gaps := placement(t, stackReport(t, c.change))
			if c.want != nil && !reflect.DeepEqual(got, c.want) {
				t.Fatalf("placement %v, want %v (gaps %v)", got, c.want, gaps)
			}
			if c.gap != "" && gaps[c.gap] == 0 {
				t.Fatalf("missing gap %s: %v", c.gap, gaps)
			}
			// Whatever is placed must be proven by an alias.
			for idx := range got {
				if _, ok := map[int]bool{10101: true, 10102: true, 10103: true, 20101: true, 20102: true}[idx]; !ok {
					t.Fatalf("placed %d without evidence", idx)
				}
			}
		})
	}
}

// An incomplete inventory is never treated as complete: a truncated or
// failed ENTITY read or alias walk places nothing.
func TestInterfacePlacementNeedsCompleteEvidence(t *testing.T) {
	r := stackReport(t, nil)
	for _, status := range []string{SectionTruncated, SectionTimeout, SectionError, SectionParseError} {
		bad := r
		bad.EntityAliasStatus = status
		if got, gaps := placement(t, bad); len(got) != 0 || gaps[GapEntityAliasIncomplete] == 0 {
			t.Fatalf("alias %s: placed %v gaps %v", status, got, gaps)
		}
		bad = r
		bad.Sections = map[string]Section{}
		for k, v := range r.Sections {
			bad.Sections[k] = v
		}
		bad.Sections[CapEntity] = Section{Status: status}
		if got, _ := placement(t, bad); len(got) != 0 {
			t.Fatalf("entity %s: placed %v", status, got)
		}
	}
	// A single switch (no stack) never claims hardware placement.
	access := collect(t, dial(t, agent(t, fixture(t, "synthetic-cisco-access.snmprec")), fastLimits()), allCaps())
	if got, gaps := placement(t, access); len(got) != 0 || gaps[GapInterfaceComponentUnmap] != 0 {
		t.Fatalf("single switch: %v %v", got, gaps)
	}
}
