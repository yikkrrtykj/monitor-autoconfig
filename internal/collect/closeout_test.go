package collect

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect/sched"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp/snmptest"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
)

// B1 close-out: FDB attribution checked at lookup time, the FDB publish
// fenced by the Workspace state, and the isolated-observation memo ended by
// identity decisions.

func (r *rig) sql(t *testing.T, q string, args ...any) {
	t.Helper()
	if err := r.store.Write(context.Background(), func(tx *sql.Tx) error { _, err := tx.Exec(q, args...); return err }); err != nil {
		t.Fatal(err)
	}
}

// pendingDeviceReview returns the pending device review and its first
// candidate.
func (r *rig) pendingDeviceReview(t *testing.T) (string, string) {
	t.Helper()
	var review, candidate string
	if err := r.store.Reader().QueryRow(`SELECT id, json_extract(candidates, '$[0]') FROM identity_reviews
		WHERE workspace_id='ws-a' AND state='pending' AND subject='device'`).Scan(&review, &candidate); err != nil {
		t.Fatal(err)
	}
	return review, candidate
}

var decisionSeq int

// decide resolves a review through the real decision path as a named
// operator.
func (r *rig) decide(t *testing.T, review, decision, target string) {
	t.Helper()
	ctx := context.Background()
	svc, err := auth.NewService(r.store, auth.Options{IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour, KioskMaxTTL: time.Hour,
		KioskSessionTTL: time.Minute, MaxFailures: 5, Lockout: time.Minute, PasswordIterations: 1000})
	if err != nil {
		t.Fatal(err)
	}
	decisionSeq++
	id, err := svc.CreateUser(ctx, "test", fmt.Sprintf("op-%d", decisionSeq), "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Grant(ctx, "test", id, auth.RoleOperator, "ws-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.inv.ResolveReview(ctx, "ws-a", review, inventory.ResolveRequest{Decision: decision, ExpectedRevision: 1,
		TargetDeviceID: target, RequestKey: fmt.Sprintf("req-closeout-%04d", decisionSeq)}, svc.TrustedGuard(id, auth.ActionReviewResolve)); err != nil {
		t.Fatal(err)
	}
}

func wantHistorical(t *testing.T, what string, got []snmp.FDBLocation, reason, device string) {
	t.Helper()
	if len(got) != 1 || got[0].Historical == nil || got[0].Historical.Reason != reason || got[0].Historical.DeviceID != device ||
		got[0].PortID != "" || got[0].PortMapped {
		t.Fatalf("%s: want %s history of %s, got %+v", what, reason, device, got)
	}
	if reason == inventory.FDBClaimIdentityChanged && (got[0].Attribution != snmp.FDBUnconfirmed || got[0].DeviceID != "" || got[0].BootEpoch != "") {
		t.Fatalf("%s: identity changed but still attributed: %+v", what, got)
	}
}

func wantCurrent(t *testing.T, what string, got []snmp.FDBLocation, device string) {
	t.Helper()
	if len(got) != 1 || got[0].Attribution != snmp.FDBConfirmed || got[0].DeviceID != device || got[0].Historical != nil ||
		!got[0].PortMapped || got[0].Evidence != snmp.EvidenceContinuity {
		t.Fatalf("%s: want current attribution to %s, got %+v", what, device, got)
	}
}

// The cache holds what the last read proved; what is served is checked
// against the database at lookup time, so decisions and mapping changes
// made after the read are never hidden by it.
func TestFDBLookupChecksTheCurrentState(t *testing.T) {
	// A conflicting inventory read (same chassis, another serial) isolates
	// and marks the device; each decision then sets what is served.
	isolate := func(t *testing.T) (*rig, Target, string, string) {
		r := setup(t)
		tg, dev := r.confirmedBaseline(t)
		r.setAccess(t, map[string]snmptest.Value{oidSerial: str("SYN0000B999")})
		r.inventoryOnce(t, tg)
		wantHistorical(t, "device marked by the conflicting read", r.locate(t), inventory.FDBClaimIdentityChanged, dev)
		review, candidate := r.pendingDeviceReview(t)
		if candidate != dev {
			t.Fatalf("review candidate %s, device %s", candidate, dev)
		}
		return r, tg, dev, review
	}
	t.Run("human decision: same device", func(t *testing.T) {
		r, tg, dev, review := isolate(t)
		r.decide(t, review, inventory.DecisionSame, dev)
		wantCurrent(t, "confirmed same", r.locate(t), dev)
		r.fdbOnce(t, tg)
		wantCurrent(t, "next read", r.locate(t), dev)
	})
	t.Run("human decision: replacement", func(t *testing.T) {
		r, tg, dev, review := isolate(t)
		r.decide(t, review, inventory.DecisionReplacement, dev)
		wantHistorical(t, "replaced", r.locate(t), inventory.FDBClaimIdentityChanged, dev)
		// The next read is attributed to the replacement only once proven.
		r.fdbOnce(t, tg)
		for _, l := range r.locate(t) {
			if l.DeviceID == dev {
				t.Fatalf("replaced device still served: %+v", l)
			}
		}
	})
	t.Run("human decision: rejected", func(t *testing.T) {
		r, _, dev, review := isolate(t)
		r.decide(t, review, inventory.DecisionRejected, "")
		// Rejecting the conflicting reading clears the mark (the device
		// stays verified): the earlier read is current again and nothing
		// was re-attributed.
		var state string
		if err := r.store.Reader().QueryRow(`SELECT identity_state FROM devices WHERE workspace_id='ws-a' AND id=?`, dev).Scan(&state); err != nil || state != "verified" {
			t.Fatalf("state after rejection %q %v", state, err)
		}
		wantCurrent(t, "rejected", r.locate(t), dev)
	})
	t.Run("port mapping frozen and restored after the read", func(t *testing.T) {
		r := setup(t)
		_, dev := r.confirmedBaseline(t)
		r.sql(t, `UPDATE port_index_map SET valid_to=valid_from WHERE workspace_id='ws-a' AND device_id=? AND if_index=10101`, dev)
		got := r.locate(t)
		wantHistorical(t, "frozen", got, inventory.FDBClaimPortChanged, dev)
		if got[0].Attribution != snmp.FDBConfirmed || got[0].DeviceID != dev {
			t.Fatalf("a frozen port is not an identity change: %+v", got)
		}
		r.sql(t, `UPDATE port_index_map SET valid_to=NULL WHERE workspace_id='ws-a' AND device_id=? AND if_index=10101`, dev)
		wantCurrent(t, "restored", r.locate(t), dev)
	})
	t.Run("module swap after the read: ifIndex maps to a new port", func(t *testing.T) {
		r := setup(t)
		tg, dev := r.confirmedBaseline(t)
		before := r.locate(t)[0].PortID
		// The real inventory path: ifIndex 10101 now names another interface.
		r.setAccess(t, map[string]snmptest.Value{
			"1.3.6.1.2.1.31.1.1.1.1.10101": str("TenGigabitEthernet1/1/1"),
			"1.3.6.1.2.1.2.2.1.2.10101":    str("TenGigabitEthernet1/1/1"),
		})
		r.inventoryOnce(t, tg)
		var now string
		if err := r.store.Reader().QueryRow(`SELECT ifnull((SELECT port_id FROM port_index_map WHERE workspace_id='ws-a' AND device_id=? AND if_index=10101 AND valid_to IS NULL), '')`,
			dev).Scan(&now); err != nil {
			t.Fatal(err)
		}
		if now == before {
			t.Fatalf("fixture did not move ifIndex 10101 off port %s", before)
		}
		got := r.locate(t)
		wantHistorical(t, "module swap", got, inventory.FDBClaimPortChanged, dev)
		if got[0].Historical.PortID != before {
			t.Fatalf("history lost the earlier port: %+v", got[0].Historical)
		}
		// A new read binds the MAC to the port current now.
		r.fdbOnce(t, tg)
		got = r.locate(t)
		if len(got) != 1 || got[0].Historical != nil || got[0].PortID != now {
			t.Fatalf("new read: %+v (port now %q)", got, now)
		}
	})
}

// The FDB publish is fenced by the Workspace state at every point of the
// run; the served path re-checks it at lookup time.
func TestFDBPublishFencedByWorkspaceState(t *testing.T) {
	deactivateAt := func(t *testing.T, point string) (*rig, sched.Outcome) {
		r := setup(t)
		tg := r.accessFDB(t)
		r.inventoryOnce(t, tg)
		g := installGate(t, point)
		done := make(chan sched.Outcome, 1)
		go func() { done <- r.engine.runFDB(context.Background(), sched.RunInfo{}, "ws-a", tg) }()
		g.wait(t)
		r.sql(t, `UPDATE workspaces SET status='inactive' WHERE id='ws-a'`)
		g.open()
		return r, <-done
	}
	for _, c := range []struct{ point, counter string }{
		{"before_fdb_publish", "fdb_publish_refused_inactive"},
		{"after_fdb_publish", "fdb_publish_withdrawn_inactive"},
	} {
		t.Run("deactivated at "+c.point, func(t *testing.T) {
			r, out := deactivateAt(t, c.point)
			if out.Status != sched.StatusCanceled || out.ErrorCategory != "workspace_inactive" {
				t.Fatalf("outcome %+v", out)
			}
			if st := r.fdb.Stats(); st.Entries != 0 || st.Devices != 0 {
				t.Fatalf("entries kept for an inactive Workspace: %+v", st)
			}
			if r.engine.Status().Counters[c.counter] != 1 {
				t.Fatalf("counters %+v", r.engine.Status().Counters)
			}
		})
	}
	t.Run("deactivated after the run", func(t *testing.T) {
		r := setup(t)
		r.confirmedBaseline(t)
		r.sql(t, `UPDATE workspaces SET status='inactive' WHERE id='ws-a'`)
		if got := r.locate(t); len(got) != 0 {
			t.Fatalf("served for an inactive Workspace: %+v", got)
		}
		if st := r.fdb.Stats(); st.Entries != 0 {
			t.Fatalf("entries kept after an inactive lookup: %+v", st)
		}
		// Reactivated: nothing from before is served until a new read.
		r.sql(t, `UPDATE workspaces SET status='active' WHERE id='ws-a'`)
		if got := r.locate(t); len(got) != 0 {
			t.Fatalf("entries resurrected on reactivation: %+v", got)
		}
	})
}

// An unchanged isolated observation is suppressed (low write) only while
// the state it depends on is unchanged: a human decision ends the memo at
// the next run, not after the refresh interval.
func TestIsolatedMemoEndsOnStateChange(t *testing.T) {
	r := setup(t)
	tg := r.accessFDB(t)
	r.inventoryOnce(t, tg)
	r.setAccess(t, map[string]snmptest.Value{oidSerial: str("SYN0000B999")})
	r.inventoryOnce(t, tg)
	rows := func() int {
		return count(t, r.store, `SELECT count(*) FROM device_observations WHERE workspace_id='ws-a'`)
	}
	st := r.engine.Status()
	if st.Dispositions[inventory.DispositionIsolated] != 1 {
		t.Fatalf("setup: %+v", st.Dispositions)
	}
	// Nothing changed: suppressed, nothing written.
	before := rows()
	r.inventoryOnce(t, tg)
	r.inventoryOnce(t, tg)
	if n := r.engine.Status().Counters["intake_unchanged_suppressed"]; n != 2 || rows() != before {
		t.Fatalf("unchanged isolated observation not suppressed: suppressed=%d rows %d -> %d", n, before, rows())
	}
	review, dev := r.pendingDeviceReview(t)
	r.decide(t, review, inventory.DecisionSame, dev)
	r.inventoryOnce(t, tg)
	st = r.engine.Status()
	if st.Counters["intake_unchanged_suppressed"] != 2 || st.Counters["isolation_changed"] != 1 {
		t.Fatalf("memo survived the decision: %+v", st.Counters)
	}
	if st.Dispositions[inventory.DispositionAttached] == 0 {
		t.Fatalf("observation not attached after the decision: %+v", st.Dispositions)
	}
	// Attached now: the next unchanged run takes the low-write refresh.
	r.inventoryOnce(t, tg)
	if r.engine.Status().Counters["observations_refreshed"] != 1 {
		t.Fatalf("refresh path after the decision: %+v", r.engine.Status().Counters)
	}
}
