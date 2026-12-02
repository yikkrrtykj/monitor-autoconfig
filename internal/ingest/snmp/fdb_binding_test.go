package snmp

import (
	"testing"
	"time"
)

// B1 close-out: within one confirmed device and boot epoch, an entry stays
// bound to the stable port its ifIndex mapped to when it was read. A later
// partial read never re-attributes it to another physical port.
func TestFDBEntriesKeepTheirPortBinding(t *testing.T) {
	const (
		ws, addr     = "ws", "192.0.2.90"
		macA, macB   = "00:00:5e:00:53:a1", "00:00:5e:00:53:b1"
		dev, epoch   = "dev", "e1"
		oldP, newP   = "port-old", "port-new"
		otherP, keep = "port-other", "port-keep"
	)
	confirmed := func(ports map[int]string) FDBAttribution {
		return FDBAttribution{DeviceID: dev, Epoch: epoch, Confirmed: true, Ports: ports}
	}
	t0 := time.Now()
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	find := func(c *FDBCache, mac string, s int) []FDBLocation { return c.Lookup(ws, mac, at(s)) }
	start := func(ports map[int]string) *FDBCache {
		c := NewFDBCache(DefaultFDBLimits(), 15*time.Minute)
		c.Update(ws, addr, confirmed(ports), at(0), []FDBEntry{{MAC: macA, IfIndex: 7, FDBID: 1}, {MAC: macB, IfIndex: 9, FDBID: 1}}, true)
		got := find(c, macA, 1)
		if len(got) != 1 || got[0].PortID != oldP || !got[0].PortMapped || got[0].Evidence != EvidenceContinuity {
			t.Fatalf("baseline: %+v", got)
		}
		return c
	}
	t.Run("module swap: same ifIndex, another port", func(t *testing.T) {
		c := start(map[int]string{7: oldP, 9: keep})
		c.Update(ws, addr, confirmed(map[int]string{7: newP, 9: keep}), at(2), []FDBEntry{{MAC: macB, IfIndex: 9, FDBID: 1}}, false)
		if got := find(c, macA, 3); len(got) != 0 {
			t.Fatalf("entry re-attributed after a module swap: %+v", got)
		}
		if got := find(c, macB, 3); len(got) != 1 || got[0].PortID != keep {
			t.Fatalf("unaffected entry: %+v", got)
		}
		if c.Stats().Counters.PortRemapDropped != 1 {
			t.Fatalf("counters %+v", c.Stats().Counters)
		}
		// The MAC seen again on the new port is bound to the new port.
		c.Update(ws, addr, confirmed(map[int]string{7: newP, 9: keep}), at(4), []FDBEntry{{MAC: macA, IfIndex: 7, FDBID: 1}}, false)
		if got := find(c, macA, 5); len(got) != 1 || got[0].PortID != newP {
			t.Fatalf("new reading: %+v", got)
		}
	})
	t.Run("ifIndex reuse: the old port moved to another ifIndex", func(t *testing.T) {
		c := start(map[int]string{7: oldP, 9: keep})
		c.Update(ws, addr, confirmed(map[int]string{7: otherP, 8: oldP, 9: keep}), at(2), []FDBEntry{{MAC: macB, IfIndex: 9, FDBID: 1}}, false)
		if got := find(c, macA, 3); len(got) != 0 {
			t.Fatalf("entry follows the reused ifIndex: %+v", got)
		}
	})
	t.Run("frozen then restored mapping", func(t *testing.T) {
		c := start(map[int]string{7: oldP, 9: keep})
		// Frozen: ifIndex 7 unmapped. The old binding is dropped; a MAC
		// read while frozen carries no port.
		c.Update(ws, addr, confirmed(map[int]string{9: keep}), at(2), []FDBEntry{{MAC: macB, IfIndex: 7, FDBID: 1}}, false)
		if got := find(c, macA, 3); len(got) != 0 {
			t.Fatalf("frozen mapping kept the old binding: %+v", got)
		}
		if got := find(c, macB, 3); len(got) != 1 || got[0].PortMapped || got[0].PortID != "" {
			t.Fatalf("read while frozen: %+v", got)
		}
		// Restored: the entry read while frozen is not silently given the
		// port; only a new reading binds it.
		c.Update(ws, addr, confirmed(map[int]string{7: oldP, 9: keep}), at(4), []FDBEntry{{MAC: macA, IfIndex: 7, FDBID: 1}}, false)
		if got := find(c, macB, 5); len(got) != 0 {
			t.Fatalf("entry read while frozen gained the restored port: %+v", got)
		}
		if got := find(c, macA, 5); len(got) != 1 || got[0].PortID != oldP {
			t.Fatalf("restored reading: %+v", got)
		}
	})
	t.Run("unchanged mapping merges", func(t *testing.T) {
		c := start(map[int]string{7: oldP, 9: keep})
		c.Update(ws, addr, confirmed(map[int]string{7: oldP, 9: keep}), at(2), []FDBEntry{{MAC: macB, IfIndex: 9, FDBID: 1}}, false)
		if got := find(c, macA, 3); len(got) != 1 || got[0].PortID != oldP {
			t.Fatalf("merge lost an entry: %+v", got)
		}
		if c.Stats().Counters.PortRemapDropped != 0 {
			t.Fatalf("counters %+v", c.Stats().Counters)
		}
	})
	t.Run("unconfirmed carries no evidence", func(t *testing.T) {
		c := NewFDBCache(DefaultFDBLimits(), 15*time.Minute)
		c.Update(ws, addr, FDBAttribution{Epoch: epoch}, at(0), []FDBEntry{{MAC: macA, IfIndex: 7, FDBID: 1}}, true)
		if got := find(c, macA, 1); len(got) != 1 || got[0].Evidence != "" || got[0].PortID != "" || got[0].DeviceID != "" {
			t.Fatalf("unconfirmed: %+v", got)
		}
	})
}
