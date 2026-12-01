package inventory_test

import (
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

// B0-1: the minimal identity review workflow, exercised with the real
// authorisation service and database.

type reviewEnv struct {
	t        *testing.T
	store    *storage.Store
	repo     *inventory.Repository
	auth     *auth.Service
	operator string // operator on ws-a
	viewer   string // viewer on ws-a
	otherOp  string // operator on ws-b only
}

func newReviewEnv(t *testing.T) *reviewEnv {
	t.Helper()
	repo, s := setup(t)
	svc, err := auth.NewService(s, auth.Options{IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour, KioskMaxTTL: time.Hour,
		KioskSessionTTL: time.Minute, MaxFailures: 5, Lockout: time.Minute, PasswordIterations: 1000})
	if err != nil {
		t.Fatal(err)
	}
	e := &reviewEnv{t: t, store: s, repo: repo.WithClock(func() time.Time { return testutil.Clock(500) }), auth: svc}
	mk := func(name string, role auth.Role, ws string) string {
		id, err := svc.CreateUser(ctx, "test", name, "correct horse battery staple")
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.Grant(ctx, "test", id, role, ws); err != nil {
			t.Fatal(err)
		}
		return id
	}
	e.operator = mk("op-a", auth.RoleOperator, "ws-a")
	e.viewer = mk("viewer-a", auth.RoleViewer, "ws-a")
	e.otherOp = mk("op-b", auth.RoleOperator, "ws-b")
	return e
}

func (e *reviewEnv) resolve(principal, ws, review string, req inventory.ResolveRequest) (inventory.ResolveResult, error) {
	return e.repo.ResolveReview(ctx, ws, review, req, e.auth.TrustedGuard(principal, auth.ActionReviewResolve))
}

func (e *reviewEnv) count(query string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.store.Reader().QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *reviewEnv) state(id string) string {
	e.t.Helper()
	var s string
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT identity_state FROM devices WHERE workspace_id='ws-a' AND id=?`, id).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func wantCode(t *testing.T, err error, code apperr.Code, what string) {
	t.Helper()
	if err == nil || apperr.As(err).Code != code {
		t.Fatalf("%s: got %v, want %s", what, err, code)
	}
}

func weakObs(minute int, address, host string) identity.Observation {
	return identity.Observation{ObservedAt: testutil.Clock(minute), Source: "snmp", ManagementAddress: address, Hostname: host,
		SysObjectID: "1.3.6.1.4.1.9.1.1", BootEpoch: "b1", Kind: "switch", Role: "access",
		Interfaces: []identity.Interface{itf(1, "Gi1/0/1", 6)}, CompleteInterfaces: true}
}

func TestReviewDecisionAuthorisationIsolationAndIdempotency(t *testing.T) {
	e := newReviewEnv(t)
	p := ingest(t, e.repo, "ws-a", weakObs(0, "192.0.2.60", "edge-1")).Decision.DeviceID
	res := ingest(t, e.repo, "ws-a", weakObs(5, "192.0.2.60", "edge-1-renamed"))
	if res.Disposition != inventory.DispositionIsolated || res.Decision.ConflictType != identity.ConflictWeakOnly {
		t.Fatalf("weak evidence must go to review: %+v", res)
	}
	review := res.ReviewID
	same := inventory.ResolveRequest{Decision: inventory.DecisionSame, ExpectedRevision: 1, TargetDeviceID: p, RequestKey: "req-weak-0001"}

	// Viewer: no right to decide. Operator of another Workspace: the
	// review does not exist there (no cross-Workspace reach).
	_, err := e.resolve(e.viewer, "ws-a", review, same)
	wantCode(t, err, apperr.CodeForbidden, "viewer decision")
	_, err = e.resolve(e.otherOp, "ws-a", review, same)
	wantCode(t, err, apperr.CodeForbidden, "operator of another workspace")
	_, err = e.resolve(e.otherOp, "ws-b", review, same)
	wantCode(t, err, apperr.CodeNotFound, "review reached through another workspace")
	if n := e.count(`SELECT count(*) FROM identity_reviews WHERE id=? AND state='pending'`, review); n != 1 {
		t.Fatal("refused decisions changed the review")
	}

	// The detail carries structured evidence and candidates, not raw JSON.
	detail, err := e.repo.Review(ctx, "ws-a", review)
	if err != nil || detail.Revision != 1 || detail.Evidence.Hostname != "edge-1-renamed" || len(detail.Candidates) != 1 ||
		detail.Candidates[0].DeviceID != p || len(detail.Decisions) != 4 {
		t.Fatalf("review detail: %+v %v", detail, err)
	}

	audits := e.count(`SELECT count(*) FROM audit_log WHERE action='identity.review.resolve'`)
	out, err := e.resolve(e.operator, "ws-a", review, same)
	if err != nil || out.DeviceID != p || out.Repeated || out.AuditSeq == 0 {
		t.Fatalf("operator decision: %+v %v", out, err)
	}
	if e.count(`SELECT count(*) FROM audit_log WHERE action='identity.review.resolve' AND actor=? AND object=? AND seq=?`, e.operator, review, out.AuditSeq) != 1 {
		t.Fatal("decision audit row missing")
	}
	if e.state(p) != "provisional" {
		t.Fatal("confirming weak evidence must not make a device verified")
	}
	if e.count(`SELECT count(*) FROM device_evidence WHERE device_id=? AND kind='hostname' AND value='edge-1-renamed' AND valid_to IS NULL`, p) != 1 {
		t.Fatal("confirmed evidence not recorded on the target")
	}
	var resolvedBy, resolution string
	var auditSeq int64
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT resolved_by, resolution, resolution_audit_seq FROM identity_reviews WHERE id=?`, review).
		Scan(&resolvedBy, &resolution, &auditSeq); err != nil || resolvedBy != e.operator || resolution != inventory.DecisionSame || auditSeq != out.AuditSeq {
		t.Fatalf("review record: %s %s %d %v", resolvedBy, resolution, auditSeq, err)
	}

	// Idempotent repeat: same answer, nothing runs again.
	again, err := e.resolve(e.operator, "ws-a", review, same)
	if err != nil || !again.Repeated || again.DecisionID != out.DecisionID || again.AuditSeq != out.AuditSeq {
		t.Fatalf("repeat: %+v %v", again, err)
	}
	if n := e.count(`SELECT count(*) FROM audit_log WHERE action='identity.review.resolve'`); n != audits+1 {
		t.Fatalf("repeat wrote audit rows: %d", n-audits)
	}
	// The repeat is still authorised: a viewer cannot replay it.
	_, err = e.resolve(e.viewer, "ws-a", review, same)
	wantCode(t, err, apperr.CodeForbidden, "replay by a viewer")
	// Same key, different parameters; another key on a resolved review.
	reject := same
	reject.Decision = inventory.DecisionRejected
	_, err = e.resolve(e.operator, "ws-a", review, reject)
	wantCode(t, err, apperr.CodeConflict, "key reused with other parameters")
	reject.RequestKey = "req-weak-0002"
	_, err = e.resolve(e.operator, "ws-a", review, reject)
	wantCode(t, err, apperr.CodeConflict, "second decision on a resolved review")
	if e.count(`SELECT count(*) FROM identity_decisions WHERE review_id=?`, review) != 1 {
		t.Fatal("more than one decision recorded")
	}
	// Decision rows are append-only.
	err = e.store.Write(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, `DELETE FROM identity_decisions`); return err })
	if err == nil {
		t.Fatal("identity_decisions must be append-only")
	}
}

func TestReviewRevisionAndStrongConflict(t *testing.T) {
	e := newReviewEnv(t)
	base := core(0, "192.0.2.61", "SER0000061", "core-61", itf(1, "Gi1/0/1", 6))
	base.ChassisID, base.ChassisIDSubtype, base.ChassisVerified = "02:00:00:00:00:61", "mac", true
	d := ingest(t, e.repo, "ws-a", base).Decision.DeviceID
	// Chassis unchanged, serial changed: conflict, device marked.
	swap := base
	swap.ObservedAt, swap.Serial = testutil.Clock(5), "SER0000062"
	r1 := ingest(t, e.repo, "ws-a", swap)
	if r1.Decision.ConflictType != identity.ConflictSameKind || e.state(d) != "conflict" {
		t.Fatalf("expected a same-kind conflict: %+v", r1)
	}
	// While the device is in conflict, the same evidence opens a second,
	// device_in_conflict review naming it.
	swap.ObservedAt = testutil.Clock(6)
	r2 := ingest(t, e.repo, "ws-a", swap)
	if r2.Decision.ConflictType != identity.ConflictDeviceInConflict {
		t.Fatalf("second observation: %+v", r2)
	}
	req := inventory.ResolveRequest{Decision: inventory.DecisionSame, ExpectedRevision: 1, TargetDeviceID: d, RequestKey: "req-strong-01"}
	out, err := e.resolve(e.operator, "ws-a", r1.ReviewID, req)
	if err != nil || out.DeviceID != d || len(out.ClearedConflicts) != 0 || e.state(d) != "conflict" {
		t.Fatalf("confirm supervisor swap (another review still names the device): %+v %v", out, err)
	}
	if e.count(`SELECT count(*) FROM device_evidence WHERE device_id=? AND kind='serial' AND value='SER0000062' AND valid_to IS NULL`, d) != 1 ||
		e.count(`SELECT count(*) FROM device_evidence WHERE device_id=? AND kind='serial' AND value='SER0000061' AND valid_to IS NOT NULL`, d) != 1 {
		t.Fatal("confirmed serial change must close the old window and open the new one")
	}
	out, err = e.resolve(e.operator, "ws-a", r2.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionSame, ExpectedRevision: 1,
		TargetDeviceID: d, RequestKey: "req-strong-02"})
	if err != nil || len(out.ClearedConflicts) != 1 || e.state(d) != "verified" {
		t.Fatalf("last review clears the conflict: %+v %v", out, err)
	}
	// The next observation now attaches normally.
	swap.ObservedAt = testutil.Clock(10)
	if r := ingest(t, e.repo, "ws-a", swap); r.Disposition != inventory.DispositionAttached || r.Decision.DeviceID != d {
		t.Fatalf("after confirmation: %+v", r)
	}
}

func TestReviewNeverMergesTwoDevices(t *testing.T) {
	e := newReviewEnv(t)
	d1 := ingest(t, e.repo, "ws-a", core(0, "192.0.2.62", "SER0000071", "core-a", itf(1, "Gi1/0/1", 6))).Decision.DeviceID
	other := core(1, "192.0.2.63", "SER0000072", "core-b", itf(1, "Gi1/0/1", 6))
	other.ChassisID, other.ChassisIDSubtype, other.ChassisVerified = "02:00:00:00:00:72", "mac", true
	d2 := ingest(t, e.repo, "ws-a", other).Decision.DeviceID
	// d1's serial and d2's chassis in one observation.
	both := core(5, "192.0.2.62", "SER0000071", "core-a", itf(1, "Gi1/0/1", 6))
	both.ChassisID, both.ChassisIDSubtype, both.ChassisVerified = "02:00:00:00:00:72", "mac", true
	r := ingest(t, e.repo, "ws-a", both)
	if r.Decision.ConflictType != identity.ConflictMultipleStrong {
		t.Fatalf("expected multiple strong matches: %+v", r)
	}
	ports2 := e.count(`SELECT count(*) FROM ports WHERE device_id=?`, d2)
	for _, target := range []string{d1, d2} {
		_, err := e.resolve(e.operator, "ws-a", r.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionSame,
			ExpectedRevision: 1, TargetDeviceID: target, RequestKey: "req-merge-" + target[4:12]})
		wantCode(t, err, apperr.CodeConflict, "confirming one device while the other holds evidence")
	}
	// A device outside the candidates is refused as a target.
	_, err := e.resolve(e.operator, "ws-a", r.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionSame,
		ExpectedRevision: 1, TargetDeviceID: "dev_unrelated", RequestKey: "req-merge-x"})
	wantCode(t, err, apperr.CodeBadRequest, "target outside the candidates")
	if e.count(`SELECT count(*) FROM device_evidence WHERE device_id=? AND kind='chassis_id' AND valid_to IS NULL`, d2) != 1 ||
		e.count(`SELECT count(*) FROM device_evidence WHERE device_id=? AND kind='chassis_id'`, d1) != 0 ||
		e.count(`SELECT count(*) FROM ports WHERE device_id=?`, d2) != ports2 {
		t.Fatal("a refused decision changed identity evidence or ports")
	}
	out, err := e.resolve(e.operator, "ws-a", r.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionSeparate,
		ExpectedRevision: 1, RequestKey: "req-merge-sep"})
	if err != nil || len(out.ClearedConflicts) != 2 || e.state(d1) != "verified" || e.state(d2) != "verified" {
		t.Fatalf("kept separate: %+v %v", out, err)
	}
}

func TestReviewReplacementAtTheSameAddress(t *testing.T) {
	for _, decision := range []string{inventory.DecisionReplacement, inventory.DecisionSame} {
		t.Run(decision, func(t *testing.T) {
			e := newReviewEnv(t)
			p := ingest(t, e.repo, "ws-a", weakObs(0, "192.0.2.64", "edge-64")).Decision.DeviceID
			strong := core(5, "192.0.2.64", "SER0000064", "edge-64", itf(7, "Gi1/0/7", 6))
			r := ingest(t, e.repo, "ws-a", strong)
			if r.Decision.ConflictType != identity.ConflictProvisionalStrong {
				t.Fatalf("expected provisional strong claim: %+v", r)
			}
			portsBefore := e.count(`SELECT count(*) FROM ports WHERE device_id=?`, p)
			out, err := e.resolve(e.operator, "ws-a", r.ReviewID, inventory.ResolveRequest{Decision: decision, ExpectedRevision: 1,
				TargetDeviceID: p, RequestKey: "req-repl-" + decision})
			if err != nil {
				t.Fatal(err)
			}
			if decision == inventory.DecisionSame {
				if out.DeviceID != p || e.state(p) != "verified" {
					t.Fatalf("same device: %+v", out)
				}
				return
			}
			n := out.DeviceID
			if n == p || out.ReplacedDeviceID != p || e.state(n) != "verified" || e.state(p) != "provisional" {
				t.Fatalf("replacement: %+v", out)
			}
			// The address moved; the replaced device keeps its history.
			if e.count(`SELECT count(*) FROM management_addresses WHERE device_id=? AND address='192.0.2.64' AND valid_to IS NULL`, n) != 1 ||
				e.count(`SELECT count(*) FROM management_addresses WHERE device_id=? AND address='192.0.2.64' AND valid_to IS NOT NULL`, p) != 1 ||
				e.count(`SELECT count(*) FROM ports WHERE device_id=?`, p) != portsBefore ||
				e.count(`SELECT count(*) FROM ports WHERE device_id=? AND name_key='gigabitethernet1/0/7'`, n) != 1 ||
				e.count(`SELECT count(*) FROM inventory_events WHERE kind='device_replaced' AND subject_id=?`, p) != 1 {
				t.Fatal("replacement must move the address only and keep both histories apart")
			}
		})
	}
}

func TestReviewLateEvidenceCannotBeConfirmed(t *testing.T) {
	e := newReviewEnv(t)
	p := ingest(t, e.repo, "ws-a", weakObs(10, "192.0.2.65", "edge-65")).Decision.DeviceID
	// A conflicting observation from before the device's latest one.
	r := ingest(t, e.repo, "ws-a", weakObs(5, "192.0.2.65", "edge-65-old"))
	if r.Disposition != inventory.DispositionIsolated {
		t.Fatalf("expected review: %+v", r)
	}
	_, err := e.resolve(e.operator, "ws-a", r.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionSame, ExpectedRevision: 1,
		TargetDeviceID: p, RequestKey: "req-late-001"})
	wantCode(t, err, apperr.CodeConflict, "confirming late evidence")
	if e.count(`SELECT count(*) FROM device_evidence WHERE device_id=? AND value='edge-65-old'`, p) != 0 {
		t.Fatal("late evidence was applied")
	}
	if _, err := e.resolve(e.operator, "ws-a", r.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionRejected, ExpectedRevision: 1,
		RequestKey: "req-late-002"}); err != nil {
		t.Fatalf("rejecting late evidence: %v", err)
	}
	// Rejected evidence is kept with its decision.
	if e.count(`SELECT count(*) FROM identity_reviews WHERE id=? AND resolution='evidence_rejected' AND json_extract(observation, '$.hostname')='edge-65-old'`, r.ReviewID) != 1 {
		t.Fatal("rejected evidence must be kept")
	}
}

func TestConcurrentDecisionsAndRevocationInFlight(t *testing.T) {
	e := newReviewEnv(t)
	p := ingest(t, e.repo, "ws-a", weakObs(0, "192.0.2.66", "edge-66")).Decision.DeviceID
	r := ingest(t, e.repo, "ws-a", weakObs(5, "192.0.2.66", "edge-66-b"))
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = e.resolve(e.operator, "ws-a", r.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionSame,
				ExpectedRevision: 1, TargetDeviceID: p, RequestKey: "req-conc-" + string(rune('a'+i)) + "000"})
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		} else if apperr.As(err).Code != apperr.CodeConflict {
			t.Fatalf("concurrent decision: %v", err)
		}
	}
	if ok != 1 || e.count(`SELECT count(*) FROM identity_decisions WHERE review_id=?`, r.ReviewID) != 1 {
		t.Fatalf("exactly one concurrent decision must win: %d", ok)
	}

	// The guard re-reads rights inside the decision transaction: a
	// revocation committed after the request was authorised still wins.
	r2 := ingest(t, e.repo, "ws-a", weakObs(10, "192.0.2.66", "edge-66-c"))
	guard := e.auth.TrustedGuard(e.operator, auth.ActionReviewResolve)
	if err := e.auth.Revoke(ctx, "test", e.operator, auth.RoleOperator, "ws-a"); err != nil {
		t.Fatal(err)
	}
	_, err := e.repo.ResolveReview(ctx, "ws-a", r2.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionRejected,
		ExpectedRevision: 1, RequestKey: "req-revoked-1"}, guard)
	wantCode(t, err, apperr.CodeForbidden, "decision after revocation")
	if e.count(`SELECT count(*) FROM identity_reviews WHERE id=? AND state='pending'`, r2.ReviewID) != 1 {
		t.Fatal("revoked operator changed the review")
	}
}

func TestPortKindReviewDecision(t *testing.T) {
	e := newReviewEnv(t)
	d := ingest(t, e.repo, "ws-a", core(0, "192.0.2.67", "SER0000067", "core-67", itf(1, "Gi1/0/1", 6))).Decision.DeviceID
	// Same name, now a LAG: port review, port frozen.
	ingest(t, e.repo, "ws-a", core(5, "192.0.2.67", "SER0000067", "core-67", itf(1, "Gi1/0/1", 161)))
	reviews, err := allReviews(t, e.repo, "ws-a")
	if err != nil {
		t.Fatal(err)
	}
	var review inventory.ReviewView
	for _, rv := range reviews {
		if rv.ConflictType == identity.ConflictPortKind {
			review = rv
		}
	}
	if review.ID == "" {
		t.Fatal("no port kind review")
	}
	_, err = e.resolve(e.operator, "ws-a", review.ID, inventory.ResolveRequest{Decision: inventory.DecisionReplacement, ExpectedRevision: review.Revision, RequestKey: "req-port-0001"})
	wantCode(t, err, apperr.CodeBadRequest, "replacement is not a port decision")
	if _, err := e.resolve(e.operator, "ws-a", review.ID, inventory.ResolveRequest{Decision: inventory.DecisionSame, ExpectedRevision: review.Revision, RequestKey: "req-port-0002"}); err != nil {
		t.Fatal(err)
	}
	if p := portByKey(t, e.repo, "ws-a", d, "gigabitethernet1/0/1"); p.Kind != identity.PortLAG || p.State != "present" {
		t.Fatalf("confirmed port kind: %+v", p)
	}
}

func TestReviewRevisionMovesWithEveryOccurrence(t *testing.T) {
	e := newReviewEnv(t)
	p := ingest(t, e.repo, "ws-a", weakObs(0, "192.0.2.68", "edge-68")).Decision.DeviceID
	r1 := ingest(t, e.repo, "ws-a", weakObs(5, "192.0.2.68", "edge-68-b"))
	r2 := ingest(t, e.repo, "ws-a", weakObs(6, "192.0.2.68", "edge-68-b"))
	if r1.ReviewID != r2.ReviewID {
		t.Fatal("the same weak conflict must merge into one review")
	}
	detail, err := e.repo.Review(ctx, "ws-a", r1.ReviewID)
	if err != nil || detail.Revision != 2 || detail.Occurrences != 2 {
		t.Fatalf("revision after two occurrences: %+v %v", detail, err)
	}
	// A decision based on the first occurrence's evidence is refused.
	_, err = e.resolve(e.operator, "ws-a", r1.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionSame, ExpectedRevision: 1,
		TargetDeviceID: p, RequestKey: "req-rev-0001"})
	wantCode(t, err, apperr.CodeConflict, "decision on a stale revision")
	if _, err := e.resolve(e.operator, "ws-a", r1.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionSame, ExpectedRevision: 2,
		TargetDeviceID: p, RequestKey: "req-rev-0002"}); err != nil {
		t.Fatal(err)
	}
}

// B0-R08: resolving one port review never unfreezes a port that another
// pending review still names.
func TestPortReviewKeepsOtherConflictsFrozen(t *testing.T) {
	e := newReviewEnv(t)
	d := ingest(t, e.repo, "ws-a", core(0, "192.0.2.69", "SER0000069", "core-69", itf(1, "Gi1/0/1", 6))).Decision.DeviceID
	ingest(t, e.repo, "ws-a", core(5, "192.0.2.69", "SER0000069", "core-69", itf(1, "Gi1/0/1", 161))) // now a LAG
	ingest(t, e.repo, "ws-a", core(6, "192.0.2.69", "SER0000069", "core-69", itf(1, "Gi1/0/1", 24)))  // now logical
	reviews, _ := allReviews(t, e.repo, "ws-a")
	var kind []inventory.ReviewView
	for _, rv := range reviews {
		if rv.ConflictType == identity.ConflictPortKind && rv.State == "pending" {
			kind = append(kind, rv)
		}
	}
	if len(kind) != 2 {
		t.Fatalf("expected two pending port kind reviews, got %d", len(kind))
	}
	if _, err := e.resolve(e.operator, "ws-a", kind[0].ID, inventory.ResolveRequest{Decision: inventory.DecisionRejected, ExpectedRevision: kind[0].Revision, RequestKey: "req-port-k1"}); err != nil {
		t.Fatal(err)
	}
	if p := portByKey(t, e.repo, "ws-a", d, "gigabitethernet1/0/1"); p.State != "conflict" {
		t.Fatalf("port unfrozen while another review names it: %+v", p)
	}
	if _, err := e.resolve(e.operator, "ws-a", kind[1].ID, inventory.ResolveRequest{Decision: inventory.DecisionRejected, ExpectedRevision: kind[1].Revision, RequestKey: "req-port-k2"}); err != nil {
		t.Fatal(err)
	}
	if p := portByKey(t, e.repo, "ws-a", d, "gigabitethernet1/0/1"); p.State != "present" || p.Kind != identity.PortPhysical {
		t.Fatalf("after the last review: %+v", p)
	}
}

// B0-R08 / B0-R03: an HTTP decision is bound to its session: logout,
// expiry or any right change before the decision transaction refuses it.
func TestDecisionRequiresTheOriginalSession(t *testing.T) {
	e := newReviewEnv(t)
	p := ingest(t, e.repo, "ws-a", weakObs(0, "192.0.2.70", "edge-70")).Decision.DeviceID
	login := func() auth.Principal {
		sess, err := e.auth.Login(ctx, "op-a", "correct horse battery staple", "127.0.0.1")
		if err != nil {
			t.Fatal(err)
		}
		pr, err := e.auth.Authenticate(ctx, sess.Token)
		if err != nil {
			t.Fatal(err)
		}
		return pr
	}
	changes := map[string]func(pr auth.Principal){
		"logout": func(pr auth.Principal) { e.auth.Logout(ctx, pr) },
		"expired": func(pr auth.Principal) {
			e.store.Write(ctx, func(tx *sql.Tx) error {
				_, err := tx.Exec(`UPDATE sessions SET idle_expires_at='2000-01-01T00:00:00.000000000Z' WHERE id_hash=?`, pr.SessionID)
				return err
			})
		},
		"re-granted": func(pr auth.Principal) {
			e.auth.Revoke(ctx, "test", e.operator, auth.RoleOperator, "ws-a")
			e.auth.Grant(ctx, "test", e.operator, auth.RoleOperator, "ws-a")
		},
	}
	i := 0
	for name, change := range changes {
		i++
		r := ingest(t, e.repo, "ws-a", weakObs(i, "192.0.2.70", "edge-70-"+name))
		pr := login()
		change(pr)
		_, err := e.repo.ResolveReview(ctx, "ws-a", r.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionRejected, ExpectedRevision: 1,
			RequestKey: "req-sess-" + name}, e.auth.Guard(pr, auth.ActionReviewResolve))
		if err == nil {
			t.Fatalf("%s: decision accepted with an invalid session", name)
		}
		if e.count(`SELECT count(*) FROM identity_reviews WHERE id=? AND state='pending'`, r.ReviewID) != 1 {
			t.Fatalf("%s: review changed", name)
		}
		// A valid session works.
		if _, err := e.repo.ResolveReview(ctx, "ws-a", r.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionRejected, ExpectedRevision: 1,
			RequestKey: "req-sess-ok-" + name}, e.auth.Guard(login(), auth.ActionReviewResolve)); err != nil {
			t.Fatalf("%s: valid session refused: %v", name, err)
		}
	}
	_ = p
}
