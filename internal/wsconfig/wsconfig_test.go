package wsconfig_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

type testSealer struct{}

func (testSealer) KeyID() string { return "k1" }
func (testSealer) Key(kid, ws string) ([]byte, error) {
	if kid != "k1" {
		return nil, errors.New("unknown key")
	}
	sum := sha256.Sum256([]byte("test-key|" + ws))
	return sum[:], nil
}

type fx struct {
	st   *storage.Store
	ws   *workspace.Service
	auth *auth.Service
	svc  *wsconfig.Service
	exec *wsconfig.Executor
	adm  string
	now  time.Time
	drv  *fakeDriver
}

type fakeDriver struct {
	loads     []int
	loadErr   func(rev int) error
	verify    func(rev int) wsconfig.Verification
	published string
}

func (d *fakeDriver) Load(_ context.Context, _ string, rev int, _ bool) error {
	d.loads = append(d.loads, rev)
	if d.loadErr != nil {
		return d.loadErr(rev)
	}
	return nil
}

func (d *fakeDriver) Verify(_ context.Context, _ string, rev int, _ time.Time) wsconfig.Verification {
	if d.verify != nil {
		return d.verify(rev)
	}
	return wsconfig.Verification{Loaded: wsconfig.StepDone, Published: wsconfig.StepDone, Sampled: wsconfig.StepDone}
}

func newFx(t *testing.T, before ...workspace.TxHook) *fx {
	t.Helper()
	ctx := context.Background()
	f := &fx{st: testutil.Store(t), now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC), drv: &fakeDriver{}}
	f.ws = workspace.New(f.st)
	clock := func() time.Time { return f.now }
	a, err := auth.NewService(f.st, auth.Options{IdleTimeout: time.Hour, AbsoluteTimeout: 12 * time.Hour, KioskMaxTTL: time.Hour,
		KioskSessionTTL: time.Hour, MaxFailures: 3, Lockout: time.Minute, PasswordIterations: 1000, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	f.auth = a
	f.adm, _ = a.CreateUser(ctx, "t", "admin", "correct horse battery")
	_ = a.Grant(ctx, "t", f.adm, auth.RoleAdmin, "")
	env := collect.Env{Getenv: func(string) string { return "public" }, ReadFile: func(string) ([]byte, error) { return nil, errors.New("no") }}
	f.svc = &wsconfig.Service{Store: f.st, Sealer: testSealer{}, Env: env, Now: clock}
	f.exec = &wsconfig.Executor{Store: f.st, Now: clock, Drivers: map[string]wsconfig.Driver{"ping": f.drv, "players": f.drv, "topology": f.drv},
		Audit: a.SystemAudit, MaxRechecks: 2, RecheckBackoff: 10 * time.Second, Interval: time.Second}
	for _, h := range before {
		f.ws.OnLifecycleTx(h)
	}
	f.ws.OnLifecycleTx(func(ctx context.Context, tx *sql.Tx, ws, _, _ string, _ int64, now time.Time) error {
		return wsconfig.CancelInFlightTx(ctx, tx, ws, now)
	})
	if _, err := f.ws.CreateDisabled(ctx, a.TrustedGuard(f.adm, auth.ActionWorkspaceCreate), workspace.CreateRequest{ID: "ev", Name: "Ev"}, f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ws.Transition(ctx, a.TrustedGuard(f.adm, auth.ActionWorkspaceManage), "ev", workspace.TransitionRequest{To: "active", ExpectedGeneration: 1}, f.now); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fx) g() auth.TxGuard {
	return f.auth.TrustedGuard(f.adm, auth.ActionConfigWrite).WithStates(workspace.StateActive, workspace.StateDisabled)
}

const monitorV1 = `{"targets":[{"job":"infra-core-ping","address":"192.0.2.1","name":"core"}],"custom":{}}`

func body(t *testing.T, mutate func(m map[string]any)) json.RawMessage {
	t.Helper()
	raw, _ := json.Marshal(wsconfig.Default())
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if mutate != nil {
		mutate(m)
	}
	out, _ := json.Marshal(m)
	return out
}

func (f *fx) draftAndPreflight(t *testing.T, b json.RawMessage) (wsconfig.Draft, wsconfig.PreflightRecord) {
	t.Helper()
	ctx := context.Background()
	d, err := f.svc.SaveDraft(ctx, f.g(), "ev", wsconfig.SaveDraftRequest{Body: b})
	if err != nil {
		t.Fatal(err)
	}
	pf, err := f.svc.RunPreflight(ctx, f.g(), "ev", d.ID)
	if err != nil {
		t.Fatal(err)
	}
	return d, pf
}

func TestSecretsRedactedKeptAndNeverPlaceholder(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	set := body(t, func(m map[string]any) {
		m["integrations"].(map[string]any)["librenms"] = map[string]any{"enabled": true, "url": "https://nms.example", "token": map[string]any{"$secret": map[string]any{"value": "tok-PLAINTEXT-1"}}}
	})
	d, err := f.svc.SaveDraft(ctx, f.g(), "ev", wsconfig.SaveDraftRequest{Body: set})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(d)
	if strings.Contains(string(raw), "PLAINTEXT") || !strings.Contains(string(raw), `"set":true`) {
		t.Fatalf("draft response leaks or loses the secret: %s", raw)
	}
	var stored string
	f.st.Reader().QueryRow(`SELECT body FROM config_drafts WHERE id=?`, d.ID).Scan(&stored)
	if strings.Contains(stored, "PLAINTEXT") || !strings.Contains(stored, `"kid":"k1"`) {
		t.Fatalf("draft stored in plaintext: %s", stored)
	}
	// The client echoes the redacted form back (or sends keep): the sealed
	// value is kept, never replaced by the placeholder.
	echo, _ := json.Marshal(d.Body)
	d2, err := f.svc.SaveDraft(ctx, f.g(), "ev", wsconfig.SaveDraftRequest{ID: d.ID, ExpectedVersion: 1, Body: echo})
	if err != nil {
		t.Fatal(err)
	}
	var stored2 string
	f.st.Reader().QueryRow(`SELECT body FROM config_drafts WHERE id=?`, d.ID).Scan(&stored2)
	if stored2 != stored || d2.Digest != d.Digest {
		t.Fatal("echoing the redacted secret changed the stored value")
	}
	// A stale draft version is refused.
	if _, err := f.svc.SaveDraft(ctx, f.g(), "ev", wsconfig.SaveDraftRequest{ID: d.ID, ExpectedVersion: 1, Body: echo}); apperr.ReasonOf(err) != wsconfig.ReasonDraftVersion {
		t.Fatalf("stale draft version: %v", err)
	}
	// Keeping a secret that has no value is a conflict, not an empty write.
	keepNone := body(t, func(m map[string]any) {
		m["integrations"].(map[string]any)["unpoller"] = map[string]any{"enabled": false, "password": map[string]any{"$secret": map[string]any{"keep": true}}}
	})
	if _, err := f.svc.SaveDraft(ctx, f.g(), "ev", wsconfig.SaveDraftRequest{Body: keepNone}); apperr.ReasonOf(err) != wsconfig.ReasonSecretKeepWithoutValue {
		t.Fatalf("keep without value: %v", err)
	}
	// Ciphertext cannot be injected.
	inject := body(t, func(m map[string]any) {
		m["integrations"].(map[string]any)["unpoller"] = map[string]any{"enabled": false, "password": map[string]any{"$secret": map[string]any{"kid": "k1", "n": "x", "c": "y"}}}
	})
	if _, err := f.svc.SaveDraft(ctx, f.g(), "ev", wsconfig.SaveDraftRequest{Body: inject}); apperr.ReasonOf(err) != wsconfig.ReasonSecretInvalid {
		t.Fatalf("injected ciphertext: %v", err)
	}
	// The diff marks the secret change without any value.
	diff, err := f.svc.DraftDiff(ctx, "ev", d.ID, f.adm)
	if err != nil {
		t.Fatal(err)
	}
	draw, _ := json.Marshal(diff)
	if strings.Contains(string(draw), "PLAINTEXT") || strings.Contains(string(draw), `"kid"`) || !strings.Contains(string(draw), `"secret":true`) {
		t.Fatalf("diff: %s", draw)
	}
	// Server-side consumers can open it.
	_, sealedAgg, _ := f.loadDraftSealed(t, d.ID)
	var tok map[string]wsconfig.Sealed
	_ = json.Unmarshal(sealedAgg.Integrations.LibreNMS.Token, &tok)
	if v, err := wsconfig.Open(testSealer{}, "ev", "/integrations/librenms/token", tok["$secret"]); err != nil || v != "tok-PLAINTEXT-1" {
		t.Fatalf("open: %q %v", v, err)
	}
}

func (f *fx) loadDraftSealed(t *testing.T, id string) (string, wsconfig.Aggregate, error) {
	var b string
	if err := f.st.Reader().QueryRow(`SELECT body FROM config_drafts WHERE id=?`, id).Scan(&b); err != nil {
		t.Fatal(err)
	}
	a, err := wsconfig.DecodeStrict([]byte(b))
	return b, a, err
}

func countRows(t *testing.T, st *storage.Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := st.Reader().QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPreflightIsSideEffectFreeAndBound(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	bad := body(t, func(m map[string]any) {
		m["monitor"] = json.RawMessage(`{"targets":[{"job":"infra-core-ping","address":"not-an-ip"}],"custom":{}}`)
		m["bigscreen"] = map[string]any{"layout": "tournament-99", "stage_groups": []any{}, "language": "en-US"}
		m["infra"] = json.RawMessage(`{"workspace_id":"","isp":{"auto_discovery":false,"discovery_targets":[],"wan_keywords":[],"lines":[],"capacity":[]},"tunnels":[],"business_vlans":[],"gateways":[],"resources":[],"wireless":{"enabled":true,"publish_targets":true}}`)
	})
	before := map[string]int{}
	tables := []string{"workspace_config", "ping_target_windows", "config_operations", "custom_ping_endpoint_windows", "audit_log"}
	for _, tb := range tables {
		before[tb] = countRows(t, f.st, "SELECT count(*) FROM "+tb)
	}
	rev0 := countRows(t, f.st, `SELECT revision FROM workspace_state WHERE workspace_id='ev'`)
	_, pf := f.draftAndPreflight(t, bad)
	if pf.OK || pf.Errors < 3 {
		t.Fatalf("bad candidate passed: %+v", pf.Checks)
	}
	reasons := map[string]bool{}
	for _, c := range pf.Checks {
		reasons[c.Reason] = true
	}
	for _, want := range []string{"monitor_invalid", "stage_layout_unknown", "ap_publication_gate_closed"} {
		if !reasons[want] {
			t.Errorf("missing %s in %+v", want, pf.Checks)
		}
	}
	for _, tb := range tables {
		if n := countRows(t, f.st, "SELECT count(*) FROM "+tb); n != before[tb] {
			t.Errorf("pre-flight wrote %s: %d -> %d", tb, before[tb], n)
		}
	}
	if countRows(t, f.st, `SELECT revision FROM workspace_state WHERE workspace_id='ev'`) != rev0 {
		t.Error("pre-flight moved the Workspace state revision")
	}
	if pf.CandidateDigest == "" || pf.BaseRevision != 1 || pf.Generation != 2 || pf.EvidenceDigest == "" || pf.ExpiresAt == "" {
		t.Fatalf("binding: %+v", pf.Result)
	}
	// A failed pre-flight cannot be applied.
	if _, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: pf.DraftID, PreflightID: pf.ID, ExpectedRevision: 1, RequestKey: "req-bad-0001"}); apperr.ReasonOf(err) != wsconfig.ReasonPreflightFailed {
		t.Fatalf("apply of a failed pre-flight: %v", err)
	}
	// Remote OB defaults off; enabled without a mapping is a warning
	// (Unconfigured), not silently dropped.
	ob := body(t, func(m map[string]any) {
		m["remote_ob"] = map[string]any{"enabled": true, "mappings": []any{}, "source": "operator"}
	})
	_, pf2 := f.draftAndPreflight(t, ob)
	if !pf2.OK || pf2.Warnings == 0 {
		t.Fatalf("remote ob unconfigured: %+v", pf2.Checks)
	}
	// The draft changed after the pre-flight: stale.
	d3, pf3 := f.draftAndPreflight(t, body(t, func(m map[string]any) { m["monitor"] = json.RawMessage(monitorV1) }))
	changed := body(t, func(m map[string]any) {
		m["monitor"] = json.RawMessage(monitorV1)
		m["basics"] = map[string]any{"event_name": "renamed"}
	})
	if _, err := f.svc.SaveDraft(ctx, f.g(), "ev", wsconfig.SaveDraftRequest{ID: d3.ID, ExpectedVersion: 1, Body: changed}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d3.ID, PreflightID: pf3.ID, ExpectedRevision: 1, RequestKey: "req-stale-001"}); apperr.ReasonOf(err) != wsconfig.ReasonPreflightStale {
		t.Fatalf("stale pre-flight: %v", err)
	}
	// Expired.
	pf4rec, _ := f.svc.RunPreflight(ctx, f.g(), "ev", d3.ID)
	f.now = f.now.Add(wsconfig.PreflightTTL + time.Second)
	if _, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d3.ID, PreflightID: pf4rec.ID, ExpectedRevision: 1, RequestKey: "req-exp-0001"}); apperr.ReasonOf(err) != wsconfig.ReasonPreflightExpired {
		t.Fatalf("expired pre-flight: %v", err)
	}
}

func TestApplyConflictIdempotencyAndStateMachine(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	d, pf := f.draftAndPreflight(t, body(t, func(m map[string]any) { m["monitor"] = json.RawMessage(monitorV1) }))
	// A concurrent writer moves the revision: 409 with a redacted diff of
	// what changed since the base; nothing is overwritten.
	other, opf := f.draftAndPreflight(t, body(t, func(m map[string]any) { m["basics"] = map[string]any{"event_name": "other"} }))
	if _, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: other.ID, PreflightID: opf.ID, ExpectedRevision: 1, RequestKey: "req-other-01"}); err != nil {
		t.Fatal(err)
	}
	f.exec.RunDue(ctx)
	f.exec.RunDue(ctx)
	_, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: 1, RequestKey: "req-main-001"})
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Reason != wsconfig.ReasonRevisionConflict || ae.Detail == nil {
		t.Fatalf("revision conflict: %v", err)
	}
	draw, _ := json.Marshal(ae.Detail)
	if !strings.Contains(string(draw), "/basics/event_name") {
		t.Fatalf("conflict diff: %s", draw)
	}
	if countRows(t, f.st, `SELECT config_revision FROM workspaces WHERE id='ev'`) != 2 {
		t.Fatal("conflicting apply changed the active revision")
	}
	// Rebase: a new draft on revision 2.
	d, pf = f.draftAndPreflight(t, body(t, func(m map[string]any) {
		m["monitor"] = json.RawMessage(monitorV1)
		m["basics"] = map[string]any{"event_name": "other"}
	}))
	req := wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: 2, RequestKey: "req-main-002"}
	op, repeated, err := f.svc.Apply(ctx, f.g(), "ev", req)
	if err != nil || repeated || op.State != wsconfig.OpPending || op.ToRevision != 3 || len(op.Modules) != 3 {
		t.Fatalf("apply: %+v %v %v", op, repeated, err)
	}
	// The commit is not Applied.
	if rr, _ := f.svc.RuntimeRevisions(ctx, "ev"); len(rr) != 0 {
		t.Fatalf("runtime revision recorded at commit: %+v", rr)
	}
	// Same request key and request: the recorded operation; other params:
	// refused.
	op2, repeated, err := f.svc.Apply(ctx, f.g(), "ev", req)
	if err != nil || !repeated || op2.ID != op.ID {
		t.Fatalf("idempotent apply: %+v %v %v", op2, repeated, err)
	}
	req.ExpectedRevision = 3
	if _, _, err := f.svc.Apply(ctx, f.g(), "ev", req); apperr.ReasonOf(err) != wsconfig.ReasonRequestKeyReused {
		t.Fatalf("reused key: %v", err)
	}
	// Second operation while one is in flight: refused.
	d5, pf5 := f.draftAndPreflight(t, body(t, func(m map[string]any) {
		m["monitor"] = json.RawMessage(monitorV1)
		m["basics"] = map[string]any{"event_name": "third"}
	}))
	if _, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d5.ID, PreflightID: pf5.ID, ExpectedRevision: 3, RequestKey: "req-third-01"}); apperr.ReasonOf(err) != wsconfig.ReasonOperationInFlight {
		t.Fatalf("second in-flight operation: %v", err)
	}
	// Verification pending until samples arrive.
	sampled := wsconfig.StepPending
	f.drv.verify = func(int) wsconfig.Verification {
		return wsconfig.Verification{Loaded: wsconfig.StepDone, Published: wsconfig.StepDone, Sampled: sampled}
	}
	f.exec.RunDue(ctx) // load
	f.now = f.now.Add(time.Second)
	f.exec.RunDue(ctx) // verify: pending
	cur, _ := f.svc.GetOperation(ctx, "ev", op.ID)
	if cur.State != wsconfig.OpApplying || cur.Steps["ping"].RuntimeLoaded != "done" || cur.Steps["ping"].Verified {
		t.Fatalf("applying: %+v", cur)
	}
	sampled = wsconfig.StepDone
	f.now = f.now.Add(time.Second)
	f.exec.RunDue(ctx)
	cur, _ = f.svc.GetOperation(ctx, "ev", op.ID)
	if cur.State != wsconfig.OpApplied {
		t.Fatalf("applied: %+v", cur)
	}
	rr, _ := f.svc.RuntimeRevisions(ctx, "ev")
	if len(rr) != 3 || rr[0].AppliedRevision != 3 {
		t.Fatalf("runtime revisions: %+v", rr)
	}
}

func TestVerificationTimeoutPendingAndBoundedRecheck(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	f.drv.verify = func(int) wsconfig.Verification {
		return wsconfig.Verification{Loaded: wsconfig.StepDone, Published: wsconfig.StepDone, Sampled: wsconfig.StepPending}
	}
	d, pf := f.draftAndPreflight(t, body(t, func(m map[string]any) { m["monitor"] = json.RawMessage(monitorV1) }))
	op, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: 1, RequestKey: "req-timeout-1"})
	if err != nil {
		t.Fatal(err)
	}
	f.exec.RunDue(ctx)
	f.now = f.now.Add(wsconfig.VerifyWindow + time.Second)
	f.exec.RunDue(ctx)
	cur, _ := f.svc.GetOperation(ctx, "ev", op.ID)
	if cur.State != wsconfig.OpPending || cur.Rechecks != 1 || cur.ErrorReason != "verification_timeout" {
		t.Fatalf("timeout: %+v", cur)
	}
	for i := 0; i < 5; i++ {
		f.now = f.now.Add(10 * time.Minute)
		f.exec.RunDue(ctx)
	}
	cur, _ = f.svc.GetOperation(ctx, "ev", op.ID)
	if cur.State != wsconfig.OpPending || cur.NextCheckAt != "" || cur.ErrorReason != "verification_unconfirmed" {
		t.Fatalf("bounded rechecks: %+v", cur)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM workspace_config WHERE workspace_id='ev' AND source='recovery'`); n != 0 {
		t.Fatal("a verification timeout triggered a rollback")
	}
	// One load per module (ping, players, topology share the fake driver).
	if len(f.drv.loads) != 3 {
		t.Fatalf("rechecks reloaded the runtime: %v", f.drv.loads)
	}
	// Manual recheck after samples arrive.
	f.drv.verify = nil
	if _, err := f.svc.Recheck(ctx, f.g(), "ev", op.ID); err != nil {
		t.Fatal(err)
	}
	f.exec.RunDue(ctx)
	if cur, _ = f.svc.GetOperation(ctx, "ev", op.ID); cur.State != wsconfig.OpApplied {
		t.Fatalf("after recheck: %+v", cur)
	}
}

func TestDefiniteFailureRecoversAffectedModulesAsNewRevision(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	f.drv.loadErr = func(rev int) error {
		if rev == 2 {
			return errors.New("runtime rejected the plan")
		}
		return nil
	}
	d, pf := f.draftAndPreflight(t, body(t, func(m map[string]any) { m["monitor"] = json.RawMessage(monitorV1) }))
	op, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: 1, RequestKey: "req-fail-0001"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		f.now = f.now.Add(2 * time.Second)
		f.exec.RunDue(ctx)
	}
	cur, _ := f.svc.GetOperation(ctx, "ev", op.ID)
	if cur.State != wsconfig.OpFailed || cur.ErrorReason != "runtime_load_failed" || cur.Attempts != 3 {
		t.Fatalf("failed op: %+v", cur)
	}
	ops, _ := f.svc.Operations(ctx, "ev", 10)
	if len(ops) != 2 || ops[0].Kind != "recovery" || ops[0].State != wsconfig.OpRecovered || ops[0].ToRevision != 3 || ops[0].ParentID != op.ID {
		t.Fatalf("recovery op: %+v", ops)
	}
	// The restored content is revision 1's, written as revision 3; history
	// keeps 1, 2 and 3.
	a1, _, _ := f.svc.RevisionBody(ctx, "ev", 1)
	a3, r3, _ := f.svc.RevisionBody(ctx, "ev", 3)
	d1, _ := wsconfig.Digest(a1)
	d3, _ := wsconfig.Digest(a3)
	if d1 != d3 || r3.Source != "recovery" {
		t.Fatalf("restored revision: %+v", r3)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM audit_log WHERE action='workspace.config.recovery'`); n != 1 {
		t.Fatalf("recovery audit rows: %d", n)
	}
}

func TestRestartResumesByOperationIDAndLifecycleCancels(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	d, pf := f.draftAndPreflight(t, body(t, func(m map[string]any) { m["monitor"] = json.RawMessage(monitorV1) }))
	op, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: 1, RequestKey: "req-crash-001"})
	if err != nil {
		t.Fatal(err)
	}
	// "Crash" after the commit: a new executor (fresh process) resumes the
	// persisted intent by its ID.
	fresh := &wsconfig.Executor{Store: f.st, Now: func() time.Time { return f.now }, Drivers: f.exec.Drivers}
	fresh.RunDue(ctx)
	fresh.RunDue(ctx)
	if cur, _ := f.svc.GetOperation(ctx, "ev", op.ID); cur.State != wsconfig.OpApplied {
		t.Fatalf("resumed: %+v", cur)
	}

	// An in-flight operation is cancelled by a lifecycle change in the
	// lifecycle transaction and never continues.
	f.drv.verify = func(int) wsconfig.Verification {
		return wsconfig.Verification{Loaded: wsconfig.StepDone, Published: wsconfig.StepPending, Sampled: wsconfig.StepPending}
	}
	d2, pf2 := f.draftAndPreflight(t, body(t, func(m map[string]any) {
		m["monitor"] = json.RawMessage(monitorV1)
		m["basics"] = map[string]any{"event_name": "x"}
	}))
	op2, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d2.ID, PreflightID: pf2.ID, ExpectedRevision: 2, RequestKey: "req-cancel-01"})
	if err != nil {
		t.Fatal(err)
	}
	f.exec.RunDue(ctx)
	if _, err := f.ws.Transition(ctx, f.auth.TrustedGuard(f.adm, auth.ActionWorkspaceManage), "ev", workspace.TransitionRequest{To: "disabled", ExpectedGeneration: 2}, f.now); err != nil {
		t.Fatal(err)
	}
	f.drv.verify = nil
	f.now = f.now.Add(time.Minute)
	f.exec.RunDue(ctx)
	cur, _ := f.svc.GetOperation(ctx, "ev", op2.ID)
	if cur.State != wsconfig.OpFailed || cur.ErrorReason != wsconfig.ReasonLifecycleChanged {
		t.Fatalf("cancelled op: %+v", cur)
	}
	if rr, _ := f.svc.RuntimeRevisions(ctx, "ev"); rr[0].AppliedRevision != 2 {
		t.Fatalf("a cancelled operation recorded a runtime revision: %+v", rr)
	}
	// A disabled Workspace still accepts configuration: persisted, not run.
	d3, pf3 := f.draftAndPreflight(t, body(t, func(m map[string]any) {
		m["monitor"] = json.RawMessage(strings.Replace(monitorV1, "192.0.2.1", "192.0.2.2", 1))
		m["basics"] = map[string]any{"event_name": "y"}
	}))
	op3, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d3.ID, PreflightID: pf3.ID, ExpectedRevision: 3, RequestKey: "req-disabled-1"})
	if err != nil {
		t.Fatal(err)
	}
	loads := len(f.drv.loads)
	f.exec.RunDue(ctx)
	f.exec.RunDue(ctx)
	cur, _ = f.svc.GetOperation(ctx, "ev", op3.ID)
	if cur.State != wsconfig.OpApplied || cur.Steps["ping"].RuntimeLoaded != wsconfig.StepNotApplicable || len(f.drv.loads) != loads {
		t.Fatalf("disabled apply: %+v loads=%d", cur, len(f.drv.loads)-loads)
	}
}

func TestDBWriteFailureLeavesActiveConfiguration(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	d, pf := f.draftAndPreflight(t, body(t, func(m map[string]any) { m["monitor"] = json.RawMessage(monitorV1) }))
	// The audit write fails inside the apply transaction (as a full disk
	// would): nothing of the apply survives.
	failing := failingAudit{f.g()}
	if _, _, err := f.svc.Apply(ctx, failing, "ev", wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: 1, RequestKey: "req-diskfull1"}); err == nil {
		t.Fatal("apply succeeded with a failed audit")
	}
	if countRows(t, f.st, `SELECT config_revision FROM workspaces WHERE id='ev'`) != 1 ||
		countRows(t, f.st, `SELECT count(*) FROM workspace_config WHERE workspace_id='ev'`) != 1 ||
		countRows(t, f.st, `SELECT count(*) FROM config_operations`) != 0 ||
		countRows(t, f.st, `SELECT count(*) FROM config_drafts WHERE id=?`, d.ID) != 1 {
		t.Fatal("a failed apply transaction left partial state")
	}
}

type failingAudit struct{ auth.TxGuard }

func (failingAudit) Audit(context.Context, *sql.Tx, string, string, string, string, map[string]any) (int64, error) {
	return 0, errors.New("database or disk is full")
}

func TestSchema1UpgradeKeepsV1Switches(t *testing.T) {
	legacy := `{"event_name":"E","stage_layout":"tournament-64-233","stage_groups":[[1,2]],"remote_ob":{"enabled":true,"mappings":[{"name":"t1","target":"10.0.0.1","interface":"tunnel.1"}],"source":"v1-import"},"business_vlan":{"enabled":false,"mappings":[],"source":"v2-default"}}`
	a, err := wsconfig.Decode(1, []byte(legacy))
	if err != nil {
		t.Fatal(err)
	}
	if !a.RemoteOB.Enabled || len(a.RemoteOB.Mappings) != 1 || a.RemoteOB.Source != "v1-import" || a.Bigscreen.Layout != "tournament-64-233" || a.Bigscreen.Language != "zh-CN" {
		t.Fatalf("upgrade: %+v", a)
	}
	if wsconfig.Default().RemoteOB.Enabled {
		t.Fatal("Remote OB must default off")
	}
}
