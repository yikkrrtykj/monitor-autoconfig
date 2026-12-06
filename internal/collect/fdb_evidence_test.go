package collect

import (
	"context"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// B3-4 through the engine: a real SNMP read, then the evidence lookup.
func TestFDBEvidenceThroughTheEngine(t *testing.T) {
	r := setup(t)
	tg, _ := r.confirmedBaseline(t)
	lookup := func(p inventory.FDBEvidencePolicy) []FDBEvidenceLocation {
		t.Helper()
		got, err := r.engine.LookupFDBEvidence(context.Background(), "ws-a", fdbMAC, p, time.Now())
		if err != nil || len(got) != 1 {
			t.Fatalf("lookup: %+v %v", got, err)
		}
		return got
	}
	got := lookup(inventory.FDBEvidencePolicy{MaxAge: time.Minute})
	if got[0].Evidence.Level != inventory.FDBConfirmed || got[0].Evidence.PortRole != inventory.PortRoleEdge || !got[0].PortMapped {
		t.Fatalf("fresh read on an edge port: %+v", got[0])
	}
	// Outside the consumer's VLANs: unknown, never confirmed.
	got = lookup(inventory.FDBEvidencePolicy{FDBIDs: map[int]bool{got[0].FDBID + 1000: true}})
	if got[0].Evidence.Level != inventory.FDBUnknown {
		t.Fatalf("vlan scope: %+v", got[0])
	}
	// The port's mapping is frozen after the read: historical, no port.
	r.sql(t, `UPDATE port_index_map SET valid_to=? WHERE workspace_id='ws-a' AND if_index=10101 AND valid_to IS NULL`, timefmt.Format(time.Now().Add(time.Second)))
	got = lookup(inventory.FDBEvidencePolicy{})
	if got[0].Evidence.Level != inventory.FDBHistorical || got[0].PortMapped || got[0].PortID != "" {
		t.Fatalf("frozen after the read: %+v", got[0])
	}
	// A new read after the freeze cannot bind the port: no current mapping.
	r.fdbOnce(t, tg)
	if got = lookup(inventory.FDBEvidencePolicy{}); got[0].Evidence.Level == inventory.FDBConfirmed {
		t.Fatalf("read after freeze confirmed: %+v", got[0])
	}
}
