package snmp

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp/snmptest"
)

func strVal(s string) snmptest.Value  { return snmptest.Value{Type: gosnmp.OctetString, Value: []byte(s)} }
func oidVal(o string) snmptest.Value  { return snmptest.Value{Type: gosnmp.ObjectIdentifier, Value: o} }
func tickVal(u uint32) snmptest.Value { return snmptest.Value{Type: gosnmp.TimeTicks, Value: u} }
func intVal(n int) snmptest.Value     { return snmptest.Value{Type: gosnmp.Integer, Value: n} }
func octVal(b []byte) snmptest.Value  { return snmptest.Value{Type: gosnmp.OctetString, Value: b} }

func baseSysTable() map[string]snmptest.Value {
	return map[string]snmptest.Value{
		"1.3.6.1.2.1.1.1.0": strVal("synthetic-router"),
		"1.3.6.1.2.1.1.2.0": oidVal("1.3.6.1.4.1.9.1.65535"),
		"1.3.6.1.2.1.1.3.0": tickVal(12000),
		"1.3.6.1.2.1.1.5.0": strVal("rtr-1"),
		"1.3.6.1.2.1.2.1.0": intVal(2),
	}
}

func TestCollectARPPhysicalAndMediaFallback(t *testing.T) {
	caps, err := ParseCapabilities([]string{CapARP})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("ipNetToPhysical prefers IPv4 and skips IPv6 invalid zero broadcast", func(t *testing.T) {
		tbl := baseSysTable()
		// valid IPv4 on ifIndex 10: 10.10.1.11 -> 02:00:00:00:01:01 (dynamic=3)
		tbl["1.3.6.1.2.1.4.35.1.4.10.1.4.10.10.1.11"] = octVal([]byte{0x02, 0x00, 0x00, 0x00, 0x01, 0x01})
		tbl["1.3.6.1.2.1.4.35.1.6.10.1.4.10.10.1.11"] = intVal(3)
		// invalid(2) type: must be skipped & counted in ARPInvalid
		tbl["1.3.6.1.2.1.4.35.1.4.10.1.4.10.10.1.12"] = octVal([]byte{0x02, 0x00, 0x00, 0x00, 0x01, 0x02})
		tbl["1.3.6.1.2.1.4.35.1.6.10.1.4.10.10.1.12"] = intVal(2)
		// broadcast MAC: skipped & counted
		tbl["1.3.6.1.2.1.4.35.1.4.10.1.4.10.10.1.13"] = octVal([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
		tbl["1.3.6.1.2.1.4.35.1.6.10.1.4.10.10.1.13"] = intVal(3)
		// non-IPv4 (addrType=2 IPv6): skipped cleanly without parse errors
		tbl["1.3.6.1.2.1.4.35.1.4.10.2.16.32.1.13.184.0.0.0.0.0.0.0.0.0.0.0.1"] = octVal([]byte{0x02, 0x00, 0x00, 0x00, 0x01, 0x09})
		tbl["1.3.6.1.2.1.4.35.1.6.10.2.16.32.1.13.184.0.0.0.0.0.0.0.0.0.0.0.1"] = intVal(3)

		a := agent(t, tbl)
		r := Collector{MaxARPRows: 100}.Collect(context.Background(), dial(t, a, fastLimits()), caps)
		if !r.SystemOK || r.Sections[CapARP].Status != SectionComplete || len(r.ARP) != 1 || r.ARPInvalid != 2 {
			t.Fatalf("unexpected physical arp report: sec=%+v arp=%+v invalid=%d", r.Sections[CapARP], r.ARP, r.ARPInvalid)
		}
		if r.ARP[0].IP != "10.10.1.11" || r.ARP[0].MAC != "02:00:00:00:01:01" || r.ARP[0].IfIndex != 10 || r.ARP[0].Source != "ip_net_to_physical" {
			t.Fatalf("unexpected arp entry: %+v", r.ARP[0])
		}
	})

	t.Run("ipNetToMedia fallback when ipNetToPhysical empty", func(t *testing.T) {
		tbl := baseSysTable()
		tbl["1.3.6.1.2.1.4.22.1.2.20.10.10.2.21"] = octVal([]byte{0x02, 0x00, 0x00, 0x00, 0x02, 0x01})
		tbl["1.3.6.1.2.1.4.22.1.4.20.10.10.2.21"] = intVal(3)
		tbl["1.3.6.1.2.1.4.22.1.2.20.10.10.2.22"] = octVal([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00})
		tbl["1.3.6.1.2.1.4.22.1.4.20.10.10.2.22"] = intVal(3)

		a := agent(t, tbl)
		r := Collector{MaxARPRows: 100}.Collect(context.Background(), dial(t, a, fastLimits()), caps)
		if !r.SystemOK || r.Sections[CapARP].Status != SectionComplete || len(r.ARP) != 1 || r.ARPInvalid != 1 {
			t.Fatalf("unexpected media arp report: sec=%+v arp=%+v invalid=%d", r.Sections[CapARP], r.ARP, r.ARPInvalid)
		}
		if r.ARP[0].IP != "10.10.2.21" || r.ARP[0].MAC != "02:00:00:00:02:01" || r.ARP[0].IfIndex != 20 || r.ARP[0].Source != "ip_net_to_media" {
			t.Fatalf("unexpected media entry: %+v", r.ARP[0])
		}
	})

	t.Run("bounded walk truncation marks SectionTruncated", func(t *testing.T) {
		tbl := baseSysTable()
		for i := 1; i <= 5; i++ {
			ip := netip.AddrFrom4([4]byte{10, 10, 3, byte(i)})
			tbl["1.3.6.1.2.1.4.22.1.2.1."+ip.String()] = octVal([]byte{0x02, 0x00, 0x00, 0x00, 0x03, byte(i)})
			tbl["1.3.6.1.2.1.4.22.1.4.1."+ip.String()] = intVal(3)
		}
		a := agent(t, tbl)
		r := Collector{MaxARPRows: 2}.Collect(context.Background(), dial(t, a, fastLimits()), caps)
		if r.Sections[CapARP].Status != SectionTruncated || len(r.ARP) > 2 {
			t.Fatalf("expected truncated arp section <= 2 entries, got %+v len=%d", r.Sections[CapARP], len(r.ARP))
		}
	})
}

func TestARPCacheIsolationBoundsAndExpiry(t *testing.T) {
	base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	lim := ARPLimits{MaxDevices: 4, MaxPerDevice: 3, MaxPerWorkspace: 3, MaxEntries: 6, MaxDevicesPerWork: 2}
	c := NewARPCache(lim, 5*time.Minute)

	attrA := FDBAttribution{DeviceID: "rtr-a", Epoch: "ep1", Confirmed: true}
	res := c.Update("ws-a", "192.0.2.1", attrA, base, []ARPEntry{
		{IP: "10.1.0.1", MAC: "02:00:00:00:00:11", IfIndex: 1},
		{IP: "10.1.0.2", MAC: "02:00:00:00:00:12", IfIndex: 1},
	}, true)
	if !res.Applied || res.Entries != 2 || res.Truncated {
		t.Fatalf("unexpected initial update: %+v", res)
	}

	// Late update ignored.
	if late := c.Update("ws-a", "192.0.2.1", attrA, base, []ARPEntry{{IP: "10.1.0.9", MAC: "02:00:00:00:00:19", IfIndex: 1}}, true); !late.Late {
		t.Fatalf("expected late rejection: %+v", late)
	}

	// Cross-workspace isolation.
	attrB := FDBAttribution{DeviceID: "rtr-b", Epoch: "ep1", Confirmed: true}
	c.Update("ws-b", "192.0.2.1", attrB, base.Add(time.Second), []ARPEntry{{IP: "10.1.0.1", MAC: "02:00:00:00:00:22", IfIndex: 1}}, true)
	if got := c.LookupByIP("ws-a", "10.1.0.1", base.Add(2*time.Second)); len(got) != 1 || got[0].MAC != "02:00:00:00:00:11" || got[0].Incomplete {
		t.Fatalf("ws-a lookup: %+v", got)
	}
	if got := c.LookupByMAC("ws-b", "02-00-00-00-00-22", base.Add(2*time.Second)); len(got) != 1 || got[0].IP != "10.1.0.1" {
		t.Fatalf("ws-b mac lookup: %+v", got)
	}

	// Partial update marks Incomplete=true; exceeding MaxPerDevice sets Truncated=true.
	c.Update("ws-a", "192.0.2.1", attrA, base.Add(3*time.Second), []ARPEntry{{IP: "10.1.0.3", MAC: "02:00:00:00:00:13", IfIndex: 1}}, false)
	if snap := c.SnapshotWorkspace("ws-a", base.Add(4*time.Second)); len(snap) != 3 || !snap[0].Incomplete || snap[0].Truncated {
		t.Fatalf("expected partial incomplete snap len 3, got %+v", snap)
	}
	truncRes := c.Update("ws-a", "192.0.2.1", attrA, base.Add(4*time.Second), []ARPEntry{{IP: "10.1.0.99", MAC: "02:00:00:00:00:99", IfIndex: 1}}, false)
	if !truncRes.Truncated {
		t.Fatalf("expected truncated at device limit 3, got %+v", truncRes)
	}
	attrA2 := FDBAttribution{DeviceID: "rtr-a", Epoch: "ep2", Confirmed: true}
	upd := c.Update("ws-a", "192.0.2.1", attrA2, base.Add(5*time.Second), []ARPEntry{{IP: "10.1.0.4", MAC: "02:00:00:00:00:14", IfIndex: 1}}, true)
	if upd.Discarded != 3 || upd.Entries != 1 {
		t.Fatalf("expected epoch change to discard 3 entries, got %+v", upd)
	}

	// Unconfirmed attribution serves Attribution=FDBUnconfirmed with empty DeviceID/Epoch.
	c.Update("ws-a", "192.0.2.1", FDBAttribution{Confirmed: false}, base.Add(6*time.Second), []ARPEntry{{IP: "10.1.0.5", MAC: "02:00:00:00:00:15", IfIndex: 1}}, true)
	if snap := c.SnapshotWorkspace("ws-a", base.Add(7*time.Second)); len(snap) != 1 || snap[0].Attribution != FDBUnconfirmed || snap[0].DeviceID != "" {
		t.Fatalf("expected unconfirmed snap, got %+v", snap)
	}

	// Expiry reclaims entries and devices.
	c.Expire(base.Add(6 * time.Minute))
	if st := c.Stats(); st.Entries != 0 || st.Devices != 0 || st.Counters.DevicesExpired != 2 {
		t.Fatalf("expected expired cleanup, got %+v", st)
	}
}
