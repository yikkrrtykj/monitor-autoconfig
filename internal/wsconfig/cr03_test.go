package wsconfig_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// failRev2 makes the first apply (revision 2) fail definitely so a
// recovery operation (revision 3) starts.
func (f *fx) failingApply(t *testing.T, key string) wsconfig.Operation {
	t.Helper()
	ctx := context.Background()
	f.drv.loadErr = func(rev int) error {
		if rev == 2 {
			return errors.New("runtime rejected the plan")
		}
		return nil
	}
	d, pf := f.draftAndPreflight(t, body(t, func(m map[string]any) { m["monitor"] = json.RawMessage(monitorV1) }))
	op, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: 1, RequestKey: key})
	if err != nil {
		t.Fatal(err)
	}
	return op
}

func (f *fx) step(ctx context.Context, by time.Duration, n int) {
	for i := 0; i < n; i++ {
		f.now = f.now.Add(by)
		f.exec.RunDue(ctx)
	}
}

func (f *fx) recovery(t *testing.T) wsconfig.Operation {
	t.Helper()
	ops, err := f.svc.Operations(context.Background(), "ev", 10)
	if err != nil || len(ops) == 0 || ops[0].Kind != "recovery" {
		t.Fatalf("no recovery op: %+v %v", ops, err)
	}
	return ops[0]
}

// C-R03: a recovery whose verification times out keeps its kind through
// Pending: a later verification ends Recovered (never Applied); a recovery
// that fails while Pending ends RecoveryFailed and never starts another
// recovery (no unbounded recursion); history and audit are kept.
func TestCR03RecoveryKindSurvivesPendingAndNeverRecurses(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		later wsconfig.Verification
		want  string
	}{
		{"recheck verifies", wsconfig.Verification{Loaded: wsconfig.StepDone, Published: wsconfig.StepDone, Sampled: wsconfig.StepDone}, wsconfig.OpRecovered},
		{"recheck fails", wsconfig.Verification{Loaded: wsconfig.StepDone, Published: wsconfig.StepFailed, Error: "file_revoke_failed"}, wsconfig.OpRecoveryFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t)
			// The recovery revision (3) never shows samples at first.
			f.drv.verify = func(rev int) wsconfig.Verification {
				return wsconfig.Verification{Loaded: wsconfig.StepDone, Published: wsconfig.StepDone, Sampled: wsconfig.StepPending}
			}
			parent := f.failingApply(t, "req-cr03-rec-"+tc.want)
			f.step(ctx, 2*time.Second, 6)
			rec := f.recovery(t)
			f.now = f.now.Add(wsconfig.VerifyWindow + time.Second)
			f.exec.RunDue(ctx)
			cur, _ := f.svc.GetOperation(ctx, "ev", rec.ID)
			if cur.State != wsconfig.OpPending || cur.Kind != "recovery" || cur.ErrorReason != "verification_timeout" {
				t.Fatalf("recovery timeout: %+v", cur)
			}
			f.drv.verify = func(int) wsconfig.Verification { return tc.later }
			f.step(ctx, time.Minute, 3)
			cur, _ = f.svc.GetOperation(ctx, "ev", rec.ID)
			if cur.State != tc.want {
				t.Fatalf("recovery after Pending: %+v", cur)
			}
			ops, _ := f.svc.Operations(ctx, "ev", 10)
			if len(ops) != 2 || ops[1].ID != parent.ID || ops[1].State != wsconfig.OpFailed {
				t.Fatalf("recursive recovery or lost history: %+v", ops)
			}
			if n := countRows(t, f.st, `SELECT count(*) FROM workspace_config WHERE workspace_id='ev' AND source='recovery'`); n != 1 {
				t.Fatalf("recovery revisions: %d", n)
			}
			if n := countRows(t, f.st, `SELECT count(*) FROM audit_log WHERE action='workspace.config.recovery'`); n != 1 {
				t.Fatalf("recovery audit rows: %d", n)
			}
		})
	}
}

// C-R03: an operation saved by a previous process is re-loaded and
// re-verified against what the new process runs; the steps a previous
// process recorded are not trusted (restart after Apply, restart while
// Recovering).
func TestCR03RestartReloadsBeforeVerifying(t *testing.T) {
	ctx := context.Background()

	t.Run("applying", func(t *testing.T) {
		f := newFx(t)
		f.drv.verify = func(int) wsconfig.Verification {
			return wsconfig.Verification{Loaded: wsconfig.StepDone, Published: wsconfig.StepPending, Sampled: wsconfig.StepPending}
		}
		d, pf := f.draftAndPreflight(t, body(t, func(m map[string]any) { m["monitor"] = json.RawMessage(monitorV1) }))
		op, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: 1, RequestKey: "req-cr03-restart"})
		if err != nil {
			t.Fatal(err)
		}
		f.step(ctx, time.Second, 2)
		before := len(f.drv.loads)
		if cur, _ := f.svc.GetOperation(ctx, "ev", op.ID); cur.State != wsconfig.OpApplying || cur.Steps["ping"].RuntimeLoaded != wsconfig.StepDone {
			t.Fatalf("before restart: %+v", cur)
		}
		// A new process: its runtimes load nothing until told to.
		f.now = f.now.Add(time.Second)
		f.drv.verify = nil
		f.exec = &wsconfig.Executor{Store: f.st, Now: func() time.Time { return f.now }, Drivers: f.exec.Drivers, Audit: f.exec.Audit, Interval: time.Second}
		f.step(ctx, time.Second, 3)
		cur, _ := f.svc.GetOperation(ctx, "ev", op.ID)
		if cur.State != wsconfig.OpApplied || len(f.drv.loads) != before+3 {
			t.Fatalf("restart did not reload (%d -> %d loads): %+v", before, len(f.drv.loads), cur)
		}
	})

	t.Run("recovering", func(t *testing.T) {
		f := newFx(t)
		f.drv.verify = func(rev int) wsconfig.Verification {
			return wsconfig.Verification{Loaded: wsconfig.StepDone, Published: wsconfig.StepPending, Sampled: wsconfig.StepPending}
		}
		f.failingApply(t, "req-cr03-restart-rec")
		f.step(ctx, 2*time.Second, 6)
		rec := f.recovery(t)
		if rec.State != wsconfig.OpRecovering {
			t.Fatalf("recovery: %+v", rec)
		}
		before := len(f.drv.loads)
		f.now = f.now.Add(time.Second)
		f.drv.verify = nil
		f.exec = &wsconfig.Executor{Store: f.st, Now: func() time.Time { return f.now }, Drivers: f.exec.Drivers, Audit: f.exec.Audit, Interval: time.Second}
		f.step(ctx, time.Second, 3)
		cur, _ := f.svc.GetOperation(ctx, "ev", rec.ID)
		if cur.State != wsconfig.OpRecovered || len(f.drv.loads) <= before {
			t.Fatalf("restart while recovering: loads %d -> %d %+v", before, len(f.drv.loads), cur)
		}
	})
}

// C-R03: a periodic reload of the same revision keeps the load time and
// load generation, so evidence published after the first load is not
// starved; a new revision, an error or a Workspace re-entering the plan
// is a new load.
func TestCR03TrackerLoadTime(t *testing.T) {
	var tr wsconfig.Tracker
	t0 := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	tr.Set("ping", map[string]int{"ws": 2}, map[string]bool{"ws": true}, t0)
	first, _ := tr.Get("ping", "ws")
	for i := 1; i <= 5; i++ {
		tr.Set("ping", map[string]int{"ws": 2}, map[string]bool{"ws": true}, t0.Add(time.Duration(i)*time.Second))
	}
	if l, _ := tr.Get("ping", "ws"); !l.At.Equal(t0) || l.LoadGen != first.LoadGen {
		t.Fatalf("periodic reload moved the load: %+v", l)
	}
	tr.Set("ping", map[string]int{"ws": 3}, map[string]bool{"ws": true}, t0.Add(time.Minute))
	l3, _ := tr.Get("ping", "ws")
	if !l3.At.Equal(t0.Add(time.Minute)) || l3.LoadGen <= first.LoadGen {
		t.Fatalf("new revision: %+v", l3)
	}
	tr.Set("ping", map[string]int{}, nil, t0.Add(2*time.Minute))
	tr.Set("ping", map[string]int{"ws": 3}, map[string]bool{"ws": true}, t0.Add(3*time.Minute))
	if l, _ := tr.Get("ping", "ws"); l.LoadGen <= l3.LoadGen || !l.At.Equal(t0.Add(3*time.Minute)) {
		t.Fatalf("re-entered plan must be a new load: %+v", l)
	}
	tr.SetError("ping", "ws", 3, t0.Add(4*time.Minute), "managed_read_failed")
	tr.Set("ping", map[string]int{"ws": 3}, map[string]bool{"ws": true}, t0.Add(5*time.Minute))
	if l, _ := tr.Get("ping", "ws"); l.Error != "" || !l.At.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("load after an error: %+v", l)
	}
}

// C-R03: a stored active revision that no longer decodes is reported as
// managed (undecodable), never silently treated as "not managed".
func TestCR03UndecodableRevisionIsReported(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	d, pf := f.draftAndPreflight(t, body(t, func(m map[string]any) { m["monitor"] = json.RawMessage(monitorV1) }))
	if _, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: 1, RequestKey: "req-cr03-decode"}); err != nil {
		t.Fatal(err)
	}
	m, err := wsconfig.ManagedConfigs(ctx, f.st.Reader())
	if err != nil || m["ev"].Undecodable || m["ev"].Monitor == nil {
		t.Fatalf("managed: %+v %v", m, err)
	}
	if err := f.st.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE workspace_config SET body='{"schema_version":2,"unknown":1}' WHERE workspace_id='ev' AND revision=2`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	m, err = wsconfig.ManagedConfigs(ctx, f.st.Reader())
	if err != nil || !m["ev"].Undecodable || m["ev"].Revision != 2 || m["ev"].Monitor != nil {
		t.Fatalf("undecodable revision: %+v %v", m["ev"], err)
	}
}
