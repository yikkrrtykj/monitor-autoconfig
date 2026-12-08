package wsconfig

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

// Progress values of a step.
const (
	StepDone          = "done"
	StepPending       = "pending"
	StepFailed        = "failed"
	StepNotApplicable = "not_applicable"
)

// Verification is what a runtime module reports for a Workspace revision.
type Verification struct {
	Loaded    string // the module runs exactly this revision
	Published string // its targets / files / windows are published
	Sampled   string // new valid samples since the load
	Error     string // stable reason when a value is failed
}

// Driver loads and verifies one runtime module. Load must be idempotent
// (it re-applies the active revisions of all Workspaces); a definite
// rejection returns an error.
type Driver interface {
	Load(ctx context.Context, ws string, rev int, active bool) error
	Verify(ctx context.Context, ws string, rev int, since time.Time) Verification
}

// Executor runs configuration operations to a final state. Every step is
// persisted before the next one, so a restart resumes by Operation ID.
type Executor struct {
	Store   *storage.Store
	Drivers map[string]Driver
	Now     func() time.Time
	// RecheckBackoff bounds Pending rechecks after a verification
	// timeout; after MaxRechecks the operation stays Pending (never a
	// false Applied, never a blind rollback) until a manual recheck.
	RecheckBackoff time.Duration
	MaxRechecks    int
	// MaxAttempts bounds load retries of transient errors.
	MaxAttempts int
	// Interval between checks of an applying operation.
	Interval time.Duration
	// Audit records system-initiated changes (recovery revisions) in the
	// same transaction.
	Audit func(ctx context.Context, tx *sql.Tx, ws, action, object, result string, detail map[string]any) (int64, error)
	// OnRevision is told after a recovery revision is committed (optional).
	OnRevision func(ws string)
	wake       chan struct{}
	// epoch is when this executor (process) started: an unfinished
	// operation last saved before it is re-loaded and re-verified against
	// what this process actually runs, never trusted from the steps a
	// previous process recorded.
	epoch string
}

// isRecovery reports whether the operation restores a previous revision
// (its kind survives Pending; its failure never starts another recovery).
func isRecovery(op Operation) bool { return op.Kind == "recovery" }

func (e *Executor) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

func (e *Executor) defaults() {
	if e.RecheckBackoff <= 0 {
		e.RecheckBackoff = 30 * time.Second
	}
	if e.MaxRechecks <= 0 {
		e.MaxRechecks = 5
	}
	if e.MaxAttempts <= 0 {
		e.MaxAttempts = 3
	}
	if e.Interval <= 0 {
		e.Interval = 2 * time.Second
	}
	if e.epoch == "" {
		e.epoch = timefmt.Format(e.now())
	}
}

// restartedSteps resets the runtime steps of an operation saved by a
// previous process: the runtime state they describe is gone.
func restartedSteps(op *Operation) {
	for m, st := range op.Steps {
		st.RuntimeLoaded, st.Published, st.Sampled, st.Verified, st.Error = StepPending, StepPending, StepPending, false, ""
		op.Steps[m] = st
	}
}

// Kick wakes the executor loop.
func (e *Executor) Kick() {
	if e.wake == nil {
		return
	}
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// Run processes due operations until ctx ends.
func (e *Executor) Run(ctx context.Context, tick time.Duration) {
	e.defaults()
	e.wake = make(chan struct{}, 1)
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		e.RunDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-e.wake:
		}
	}
}

// RunDue advances every due operation once (tests call it directly).
func (e *Executor) RunDue(ctx context.Context) {
	e.defaults()
	now := timefmt.Format(e.now())
	rows, err := e.Store.Reader().QueryContext(ctx, `SELECT workspace_id, id FROM config_operations
		WHERE state IN ('pending', 'applying', 'recovering') AND next_check_at IS NOT NULL AND next_check_at <= ? ORDER BY created_at LIMIT 32`, now)
	if err != nil {
		return
	}
	type key struct{ ws, id string }
	var due []key
	for rows.Next() {
		var k key
		if rows.Scan(&k.ws, &k.id) == nil {
			due = append(due, k)
		}
	}
	rows.Close()
	for _, k := range due {
		_ = e.Step(ctx, k.ws, k.id)
	}
}

// Step advances one operation by one stage and persists the result.
func (e *Executor) Step(ctx context.Context, ws, id string) error {
	e.defaults()
	op, err := loadOpTx(ctx, e.Store.Reader(), ws, id)
	if err != nil {
		return err
	}
	now := e.now()
	// The lifecycle fence: an operation of an older generation never
	// continues (C1 also cancels in-flight operations in its transaction).
	var gen int64
	var state string
	if err := e.Store.Reader().QueryRowContext(ctx, `SELECT generation, state FROM workspace_lifecycle WHERE workspace_id=?`, ws).Scan(&gen, &state); err != nil {
		return err
	}
	if gen != op.Generation {
		return e.finish(ctx, op, OpFailed, ReasonLifecycleChanged, now)
	}
	active := state == workspace.StateActive
	if op.UpdatedAt < e.epoch {
		restartedSteps(&op)
		if op.State == OpPending {
			op.State = OpApplying
			if isRecovery(op) {
				op.State = OpRecovering
			}
		}
		return e.load(ctx, op, op.State, active, now)
	}
	switch op.State {
	case OpPending:
		if op.Rechecks > 0 {
			// Verification timed out earlier: recheck without reloading.
			return e.verify(ctx, op, active, now, true)
		}
		return e.load(ctx, op, OpApplying, active, now)
	case OpApplying, OpRecovering:
		if !allLoaded(op) {
			return e.load(ctx, op, op.State, active, now)
		}
		return e.verify(ctx, op, active, now, false)
	}
	return nil
}

func allLoaded(op Operation) bool {
	for _, s := range op.Steps {
		if s.RuntimeLoaded != StepDone && s.RuntimeLoaded != StepNotApplicable {
			return false
		}
	}
	return true
}

// load applies the operation's revision to each module that is not loaded.
func (e *Executor) load(ctx context.Context, op Operation, state string, active bool, now time.Time) error {
	op.State = state
	op.Attempts++
	failed := ""
	for _, m := range op.Modules {
		st := op.Steps[m]
		if st.RuntimeLoaded == StepDone || st.RuntimeLoaded == StepNotApplicable {
			continue
		}
		d := e.Drivers[m]
		switch {
		case d == nil:
			st.RuntimeLoaded, st.Published, st.Sampled = StepNotApplicable, StepNotApplicable, StepNotApplicable
		case !active:
			// A disabled Workspace does not run: the revision is persisted
			// and loads when an Admin enables it.
			st.RuntimeLoaded, st.Published, st.Sampled = StepNotApplicable, StepNotApplicable, StepNotApplicable
		default:
			if err := d.Load(ctx, op.WorkspaceID, op.ToRevision, active); err != nil {
				st.RuntimeLoaded, st.Error = StepFailed, sanitize(err.Error())
				failed = m
			} else {
				st.RuntimeLoaded = StepDone
			}
		}
		op.Steps[m] = st
	}
	if failed != "" {
		if op.Attempts < e.MaxAttempts && !errors.Is(ctx.Err(), context.Canceled) {
			return e.save(ctx, op, now.Add(e.Interval), "")
		}
		if isRecovery(op) {
			return e.finish(ctx, op, OpRecoveryFailed, "recovery_load_failed", now)
		}
		return e.fail(ctx, op, "runtime_load_failed", now)
	}
	return e.save(ctx, op, now, "")
}

// verify checks every loaded module. All verified: Applied (or Recovered)
// and the runtime revision is recorded. Past the deadline: Pending with a
// bounded recheck schedule.
func (e *Executor) verify(ctx context.Context, op Operation, active bool, now time.Time, recheck bool) error {
	all := true
	failed := ""
	since, _ := timefmt.Parse(op.CreatedAt)
	for _, m := range op.Modules {
		st := op.Steps[m]
		if st.Verified {
			continue
		}
		if st.RuntimeLoaded == StepNotApplicable {
			st.Verified = true
			op.Steps[m] = st
			continue
		}
		v := e.Drivers[m].Verify(ctx, op.WorkspaceID, op.ToRevision, since)
		st.Published, st.Sampled = v.Published, v.Sampled
		if v.Loaded == StepFailed || v.Published == StepFailed || v.Sampled == StepFailed {
			st.Error = v.Error
			failed = m
		}
		done := func(x string) bool { return x == StepDone || x == StepNotApplicable }
		st.Verified = v.Loaded == StepDone && done(v.Published) && done(v.Sampled)
		if !st.Verified {
			all = false
		}
		op.Steps[m] = st
	}
	switch {
	case failed != "" && isRecovery(op):
		// No recursive recovery: RecoveryFailed is final and observable;
		// the manual entry is a new Apply (or a recheck while Pending).
		return e.finish(ctx, op, OpRecoveryFailed, "recovery_verification_failed", now)
	case failed != "":
		return e.fail(ctx, op, "verification_failed", now)
	case all:
		final := OpApplied
		if isRecovery(op) {
			final = OpRecovered
		}
		return e.applied(ctx, op, final, active, now)
	}
	deadline, _ := timefmt.Parse(op.DeadlineAt)
	if !recheck && now.Before(deadline) {
		return e.save(ctx, op, now.Add(e.Interval), "")
	}
	// Verification timeout: Pending with bounded rechecks; never Applied
	// without evidence and never an automatic rollback.
	op.State = OpPending
	op.Rechecks++
	if op.Rechecks > e.MaxRechecks {
		op.Rechecks = e.MaxRechecks
		return e.saveFinal(ctx, op, "verification_unconfirmed", now)
	}
	backoff := e.RecheckBackoff << (op.Rechecks - 1)
	return e.save(ctx, op, now.Add(backoff), "verification_timeout")
}

// fail marks a definite failure and starts the targeted recovery of the
// affected modules: the previous revision's content is written as a new
// revision (restoring never rewrites history) and applied to the same
// modules only.
func (e *Executor) fail(ctx context.Context, op Operation, reason string, now time.Time) error {
	committed := false
	err := e.Store.Write(ctx, func(tx *sql.Tx) error {
		committed = false
		if err := setStateTx(ctx, tx, op, OpFailed, reason, nil, now); err != nil {
			return err
		}
		var cur int
		if err := tx.QueryRowContext(ctx, `SELECT config_revision FROM workspaces WHERE id=?`, op.WorkspaceID).Scan(&cur); err != nil {
			return err
		}
		if cur != op.ToRevision {
			// Someone applied a newer revision meanwhile: nothing to undo.
			return nil
		}
		prev, _, err := LoadRevisionTx(ctx, tx, op.WorkspaceID, op.FromRevision)
		if err != nil {
			return err
		}
		raw, err := Encode(prev)
		if err != nil {
			return err
		}
		next := cur + 1
		if err := writeRevisionTx(ctx, tx, op.WorkspaceID, cur, next, raw, "recovery", "system:recovery", now); err != nil {
			return err
		}
		var auditSeq int64
		if e.Audit != nil {
			if auditSeq, err = e.Audit(ctx, tx, op.WorkspaceID, "workspace.config.recovery", "revision:"+strconv.Itoa(next), "success",
				map[string]any{"failed_operation": op.ID, "restored_revision": op.FromRevision, "to_revision": next, "modules": op.Modules, "reason": reason}); err != nil {
				return err
			}
		}
		rop, err := insertOpTx(ctx, tx, op.WorkspaceID, "recovery", op.ID, "recovery:"+op.ID, "recovery", cur, next, op.Generation, op.Modules, "system:recovery", auditSeq, now)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE config_operations SET state='recovering' WHERE workspace_id=? AND id=?`, op.WorkspaceID, rop.ID); err != nil {
			return err
		}
		if _, err = storage.BumpState(ctx, tx, op.WorkspaceID, now); err != nil {
			return err
		}
		committed = true
		return nil
	})
	if err == nil && committed && e.OnRevision != nil {
		e.OnRevision(op.WorkspaceID)
	}
	return err
}

func (e *Executor) applied(ctx context.Context, op Operation, final string, active bool, now time.Time) error {
	return e.Store.Write(ctx, func(tx *sql.Tx) error {
		if err := setStateTx(ctx, tx, op, final, "", nil, now); err != nil {
			return err
		}
		if !active {
			return nil
		}
		for _, m := range op.Modules {
			if op.Steps[m].RuntimeLoaded != StepDone {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO config_runtime_state (workspace_id, module, applied_revision, generation, verified_at, operation_id) VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT (workspace_id, module) DO UPDATE SET applied_revision=excluded.applied_revision, generation=excluded.generation, verified_at=excluded.verified_at, operation_id=excluded.operation_id`,
				op.WorkspaceID, m, op.ToRevision, op.Generation, timefmt.Format(now), op.ID); err != nil {
				return err
			}
		}
		if op.ParentID != "" && final == OpRecovered {
			// The failed parent stays Failed; its recovery is recorded.
			return nil
		}
		return nil
	})
}

func (e *Executor) finish(ctx context.Context, op Operation, state, reason string, now time.Time) error {
	return e.Store.Write(ctx, func(tx *sql.Tx) error { return setStateTx(ctx, tx, op, state, reason, nil, now) })
}

func (e *Executor) save(ctx context.Context, op Operation, next time.Time, reason string) error {
	return e.Store.Write(ctx, func(tx *sql.Tx) error { return setStateTx(ctx, tx, op, op.State, reason, &next, e.now()) })
}

func (e *Executor) saveFinal(ctx context.Context, op Operation, reason string, now time.Time) error {
	return e.Store.Write(ctx, func(tx *sql.Tx) error { return setStateTx(ctx, tx, op, OpPending, reason, nil, now) })
}

// setStateTx persists the operation only while it is still unfinished and
// of the current generation (a cancelled operation is never resurrected).
func setStateTx(ctx context.Context, tx *sql.Tx, op Operation, state, reason string, next *time.Time, now time.Time) error {
	steps, _ := json.Marshal(op.Steps)
	var nx, rs any
	if next != nil {
		nx = timefmt.Format(*next)
	}
	if reason != "" {
		rs = reason
	}
	res, err := tx.ExecContext(ctx, `UPDATE config_operations SET state=?, steps=?, attempts=?, rechecks=?, next_check_at=?, error_reason=?, updated_at=?
		WHERE workspace_id=? AND id=? AND state IN ('pending', 'applying', 'recovering')
		AND generation = (SELECT generation FROM workspace_lifecycle WHERE workspace_id=?)`,
		state, string(steps), op.Attempts, op.Rechecks, nx, rs, timefmt.Format(now), op.WorkspaceID, op.ID, op.WorkspaceID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("operation is no longer in flight")
	}
	return nil
}

// Recheck schedules an immediate verification of a Pending operation
// whose automatic rechecks ran out (manual intervention).
func (s *Service) Recheck(ctx context.Context, g Guard, ws, id string) (Operation, error) {
	now := s.now()
	var op Operation
	err := s.Store.Write(ctx, func(tx *sql.Tx) error {
		if err := g.Authorize(ctx, tx, ws); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE config_operations SET next_check_at=?, updated_at=? WHERE workspace_id=? AND id=? AND state='pending' AND rechecks > 0`,
			timefmt.Format(now), timefmt.Format(now), ws, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return conflictState()
		}
		if _, err := g.Audit(ctx, tx, ws, "workspace.config.recheck", id, "success", nil); err != nil {
			return err
		}
		op, err = loadOpTx(ctx, tx, ws, id)
		return err
	})
	if err == nil && s.Kick != nil {
		s.Kick()
	}
	return op, err
}

func conflictState() error {
	return apperr.Reasoned(apperr.CodeConflict, "operation_not_rechecked", "only a Pending operation whose automatic rechecks ran out can be rechecked", nil)
}
