package inventory_test

import (
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// B3-4: FDB evidence is judged as of its observation time.
func TestClassifyFDBWindowsRolesAndStrength(t *testing.T) {
	repo, store := setup(t)
	const addr = "192.0.2.84"
	obs := core(10, addr, "SER0000084", "core-84", itf(10101, "Gi1/0/1", 6), itf(10102, "Gi1/0/2", 6), itf(10103, "Gi1/0/3", 6))
	obs.Source = "snmp"
	dev := ingest(t, repo, "ws-a", obs).Decision.DeviceID
	portOf := func(idx int) string {
		var p string
		if err := store.Reader().QueryRow(`SELECT port_id FROM port_index_map WHERE workspace_id='ws-a' AND device_id=? AND if_index=? AND valid_to IS NULL`, dev, idx).Scan(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p1, p2, p3 := portOf(10101), portOf(10102), portOf(10103)
	at := testutil.Clock(12) // two minutes after the identity read
	claim := func(idx int, port string, macs int) inventory.FDBEvidenceClaim {
		return inventory.FDBEvidenceClaim{Address: addr, Confirmed: true, DeviceID: dev, Epoch: "boot-1", IfIndex: idx, PortID: port, FDBID: 20, PortMACs: macs, ObservedAt: at}
	}
	now := testutil.Clock(13)
	classify := func(p inventory.FDBEvidencePolicy, cs ...inventory.FDBEvidenceClaim) []inventory.FDBEvidence {
		t.Helper()
		active, out, err := repo.ClassifyFDB(ctx, "ws-a", "snmp", cs, p, now)
		if err != nil || !active {
			t.Fatalf("active=%v err=%v", active, err)
		}
		return out
	}
	expect := func(e inventory.FDBEvidence, level, role, reason string) {
		t.Helper()
		if e.Level != level || (role != "" && e.PortRole != role) {
			t.Fatalf("got %+v, want %s/%s", e, level, role)
		}
		if reason != "" {
			found := false
			for _, r := range e.Reasons {
				found = found || r == reason
			}
			if !found {
				t.Fatalf("reason %q missing: %+v", reason, e)
			}
		}
	}
	pol := inventory.FDBEvidencePolicy{FDBIDs: map[int]bool{20: true}, MaxAge: 10 * time.Minute}
	got := classify(pol, claim(10101, p1, 1), claim(10102, p2, 7), func() inventory.FDBEvidenceClaim {
		c := claim(10101, p1, 1)
		c.FDBID = 30
		return c
	}(), func() inventory.FDBEvidenceClaim {
		c := claim(10101, p1, 1)
		c.Confirmed = false
		return c
	}(), func() inventory.FDBEvidenceClaim {
		c := claim(10101, p1, 1)
		c.ObservedAt = testutil.Clock(1)
		return c
	}(), func() inventory.FDBEvidenceClaim {
		c := claim(10101, p1, 1)
		c.Epoch = "boot-0"
		return c
	}())
	expect(got[0], inventory.FDBConfirmed, inventory.PortRoleEdge, "")
	expect(got[1], inventory.FDBSuspected, inventory.PortRoleShared, "port_not_edge")
	expect(got[2], inventory.FDBUnknown, "", "vlan_out_of_scope")
	expect(got[3], inventory.FDBUnknown, "", "attribution_unconfirmed")
	expect(got[4], inventory.FDBUnknown, "", "observation_stale")
	expect(got[5], inventory.FDBHistorical, "", "identity_changed")

	// Observation before the mapping began (ifIndex reuse): historical.
	early := claim(10101, p1, 1)
	early.ObservedAt = testutil.Clock(5)
	expect(classify(inventory.FDBEvidencePolicy{}, early)[0], inventory.FDBHistorical, "", "mapping_window_mismatch")
	// Same ifIndex now mapped to another port (replacement): the claimed
	// port had no mapping of this ifIndex.
	expect(classify(pol, claim(10101, p2, 1))[0], inventory.FDBHistorical, "", "mapping_window_mismatch")

	// LAG membership and an active link make the port non-edge.
	ts := timefmt.Format(testutil.Clock(10))
	exec(t, store, `INSERT INTO lag_members (workspace_id, device_id, lag_port_id, member_port_id, valid_from) VALUES ('ws-a', ?, ?, ?, ?)`, dev, p3, p2, ts)
	expect(classify(pol, claim(10102, p2, 1))[0], inventory.FDBSuspected, inventory.PortRoleLAG, "port_not_edge")

	// Continuity only: the last full identity read is far from the
	// observation -> at most suspected.
	late := claim(10101, p1, 1)
	late.ObservedAt = testutil.Clock(12).Add(30 * time.Minute)
	now = late.ObservedAt.Add(time.Minute)
	expect(classify(inventory.FDBEvidencePolicy{}, late)[0], inventory.FDBSuspected, inventory.PortRoleEdge, "continuity_only")
	now = testutil.Clock(13)

	// Freeze after the observation: the window the entry was seen in has
	// ended -> historical. Resume (a new window opening after the
	// observation) is still historical: nothing proves the port in between.
	exec(t, store, `UPDATE port_index_map SET valid_to=? WHERE workspace_id='ws-a' AND device_id=? AND if_index=10101 AND valid_to IS NULL`,
		timefmt.Format(testutil.Clock(12).Add(30*time.Second)), dev)
	expect(classify(pol, claim(10101, p1, 1))[0], inventory.FDBHistorical, "", "mapping_ended_after_observation")
	exec(t, store, `INSERT INTO port_index_map (workspace_id, device_id, port_id, if_index, boot_epoch, valid_from) VALUES ('ws-a', ?, ?, 10101, 'boot-1', ?)`,
		dev, p1, timefmt.Format(testutil.Clock(12).Add(40*time.Second)))
	expect(classify(pol, claim(10101, p1, 1))[0], inventory.FDBHistorical, "", "mapping_ended_after_observation")
	// An observation inside the resumed window is current again.
	resumed := claim(10101, p1, 1)
	resumed.ObservedAt = testutil.Clock(12).Add(50 * time.Second)
	expect(classify(pol, resumed)[0], inventory.FDBConfirmed, inventory.PortRoleEdge, "")

	// Incomplete FDB walk cannot prove edge status or confirmed identity.
	inc := resumed
	inc.Incomplete = true
	evInc := classify(pol, inc)[0]
	if !evInc.Incomplete || evInc.Level != inventory.FDBSuspected || evInc.PortRole != inventory.PortRoleUnmapped {
		t.Fatalf("incomplete FDB: %+v", evInc)
	}

	// Historical LAG membership: ended after observation at +10m, so at +10m30s it was still LAG!
	exec(t, store, `UPDATE lag_members SET valid_to=? WHERE workspace_id='ws-a' AND device_id=? AND member_port_id=?`,
		timefmt.Format(testutil.Clock(11)), dev, p2)
	lagObs := claim(10102, p2, 1)
	lagObs.ObservedAt = testutil.Clock(10).Add(30 * time.Second)
	now = lagObs.ObservedAt.Add(time.Minute)
	expect(classify(pol, lagObs)[0], inventory.FDBSuspected, inventory.PortRoleLAG, "port_not_edge")

	// Observation in the future (> now + 1m) is unknown.
	fut := resumed
	fut.ObservedAt = now.Add(2 * time.Minute)
	expect(classify(pol, fut)[0], inventory.FDBUnknown, "", "observation_in_future")

	// Retroactive LastSuccess > ObservedAt cannot confirm an earlier gap when IdentityConfirmedAt > ObservedAt too.
	exec(t, store, `UPDATE device_live_view SET last_success_at=?, identity_confirmed_at=? WHERE workspace_id='ws-a' AND device_id=?`,
		timefmt.Format(testutil.Clock(40)), timefmt.Format(testutil.Clock(40)), dev)
	retro := resumed
	retro.ObservedAt = testutil.Clock(30)
	now = retro.ObservedAt.Add(time.Minute)
	if evR := classify(inventory.FDBEvidencePolicy{}, retro)[0]; evR.Level != inventory.FDBSuspected || evR.IdentityEvidence != "continuity_only" {
		t.Fatalf("retroactive identity must stay continuity_only: %+v", evR)
	}

	exec(t, store, `UPDATE workspaces SET status='inactive' WHERE id='ws-a'`)
	if active, _, err := repo.ClassifyFDB(ctx, "ws-a", "snmp", []inventory.FDBEvidenceClaim{claim(10101, p1, 1)}, pol, now); err != nil || active {
		t.Fatalf("inactive Workspace classified: %v %v", active, err)
	}
}
