package collect

import (
	"context"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
)

// FDBEvidenceLocation is one cached location with its B3-4 evidence
// classification (confirmed, suspected, unknown, historical).
type FDBEvidenceLocation struct {
	snmp.FDBLocation
	Evidence inventory.FDBEvidence `json:"evidence_class"`
}

// LookupFDBEvidence returns where mac was learned in ws, each location
// classified as of its observation time (mapping window, freeze / resume,
// ifIndex reuse, port role, VLAN scope, continuity strength). Consumers
// (B3-5 players) use only this lookup; a location is never upgraded by a
// later read of another port.
func (e *Engine) LookupFDBEvidence(ctx context.Context, ws, mac string, p inventory.FDBEvidencePolicy, now time.Time) ([]FDBEvidenceLocation, error) {
	locs := e.d.FDB.Lookup(ws, mac, now)
	claims := make([]inventory.FDBEvidenceClaim, len(locs))
	for i, l := range locs {
		claims[i] = inventory.FDBEvidenceClaim{Address: l.Address, Confirmed: l.Attribution == snmp.FDBConfirmed, DeviceID: l.DeviceID,
			Epoch: l.BootEpoch, IfIndex: l.IfIndex, PortID: l.PortID, FDBID: l.FDBID, PortMACs: l.PortMACs, ObservedAt: l.ObservedAt,
			Incomplete: l.Incomplete || l.Truncated}
	}
	active, ev, err := e.d.Inventory.ClassifyFDB(ctx, ws, snmp.ObservationSource, claims, p, now)
	if err != nil {
		return nil, err
	}
	if !active {
		e.d.FDB.ForgetWorkspace(ws)
		return nil, nil
	}
	out := make([]FDBEvidenceLocation, len(locs))
	for i, l := range locs {
		if ev[i].Level == inventory.FDBHistorical || ev[i].Level == inventory.FDBUnknown && !claims[i].Confirmed {
			l.PortID, l.PortMapped = "", false
		}
		out[i] = FDBEvidenceLocation{FDBLocation: l, Evidence: ev[i]}
		e.count(e.counters, "fdb_evidence_"+ev[i].Level, 1)
	}
	return out, nil
}
