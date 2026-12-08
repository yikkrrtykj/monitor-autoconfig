package wsconfig_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/v1import"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// Final C closure of the V1 import enable gate (EnableGateTx), on real
// SQLite and the real configuration transaction: only applying the
// latest import run's own import draft releases it.

const cand = "cand"

// gateHook is registered before the in-flight cancellation, as in the
// application (internal/app/configapply.go).
func gateHook(ctx context.Context, tx *sql.Tx, ws, _, to string, _ int64, _ time.Time) error {
	return v1import.EnableGateTx(ctx, tx, ws, to)
}

func importFx(t *testing.T, blocking bool) *fx {
	t.Helper()
	return importFxWith(t, blocking, nil)
}

func importFxWith(t *testing.T, blocking bool, mutate func(*v1import.Plan)) *fx {
	t.Helper()
	f := newFx(t, gateHook)
	dir := filepath.Join("..", "..", "fixtures", "v2", "v1-import", "full")
	read := func(n string) []byte {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	plan, err := v1import.BuildPlan(v1import.Inputs{EventConfig: read("event-config.yml"), Env: read("v1.env"),
		CustomPing: read("custom-ping.json"), DNSState: read("custom-ping-dns.json")})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Conversion.Blocking == 0 {
		t.Fatal("fixture has no critical rows")
	}
	if !blocking {
		// A conversion without critical rows (all inputs complete).
		plan.Conversion.Blocking = 0
	}
	if mutate != nil {
		mutate(&plan)
	}
	if _, _, err := v1import.ApplyCandidate(context.Background(), f.ws, f.auth.TrustedGuard(f.adm, auth.ActionWorkspaceCreate), cand, "C", plan, f.now); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fx) enable() error {
	ctx := context.Background()
	lc, err := f.ws.GetLifecycle(ctx, cand)
	if err != nil {
		return err
	}
	_, err = f.ws.Transition(ctx, f.auth.TrustedGuard(f.adm, auth.ActionWorkspaceManage), cand,
		workspace.TransitionRequest{To: workspace.StateActive, ExpectedGeneration: lc.Generation}, f.now)
	return err
}

func reviewOf(t *testing.T, err error) string {
	t.Helper()
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Reason != v1import.ReasonImportReviewRequired {
		t.Fatalf("want import_review_required, got %v", err)
	}
	s, _ := ae.Params["review"].(string)
	return s
}

// completeAndApply completes the import draft's Admin input (HA mode),
// passes its pre-flight and applies it; it returns the operation state.
func (f *fx) completeAndApply(t *testing.T, d wsconfig.Draft, key string) string {
	t.Helper()
	ctx := context.Background()
	cur, err := f.svc.GetDraft(ctx, cand, d.ID, f.adm)
	if err != nil {
		t.Fatal(err)
	}
	var inf map[string]any
	_ = json.Unmarshal(cur.Body.Infra, &inf)
	inf["firewall"].(map[string]any)["ha_mode"] = "active_standby"
	cur.Body.Infra, _ = json.Marshal(inf)
	b, _ := json.Marshal(cur.Body)
	if d, err = f.svc.SaveDraft(ctx, f.g(), cand, wsconfig.SaveDraftRequest{ID: d.ID, ExpectedVersion: cur.Version, Body: b}); err != nil {
		t.Fatal(err)
	}
	pf, err := f.svc.RunPreflight(ctx, f.g(), cand, d.ID)
	if err != nil || !pf.OK {
		t.Fatalf("import pre-flight: %+v %v", pf.Checks, err)
	}
	_, rev, _ := f.svc.Active(ctx, cand)
	op, _, err := f.svc.Apply(ctx, f.g(), cand, wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: rev.Revision, RequestKey: key})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		f.exec.RunDue(ctx)
		f.now = f.now.Add(15 * time.Second)
	}
	o, err := f.svc.GetOperation(ctx, cand, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	return o.State
}

func (f *fx) unrelatedApply(t *testing.T, key string) {
	t.Helper()
	ctx := context.Background()
	base, rev, _ := f.svc.Active(ctx, cand)
	base.Basics.EventName = "unrelated " + key
	b, _ := json.Marshal(base)
	d, err := f.svc.SaveDraft(ctx, f.g(), cand, wsconfig.SaveDraftRequest{Body: b})
	if err != nil {
		t.Fatal(err)
	}
	pf, err := f.svc.RunPreflight(ctx, f.g(), cand, d.ID)
	if err != nil || !pf.OK {
		t.Fatalf("unrelated pre-flight: %+v %v", pf.Checks, err)
	}
	op, _, err := f.svc.Apply(ctx, f.g(), cand, wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: rev.Revision, RequestKey: key})
	if err != nil {
		t.Fatal(err)
	}
	f.exec.RunDue(ctx)
	f.exec.RunDue(ctx)
	if o, _ := f.svc.GetOperation(ctx, cand, op.ID); o.State != wsconfig.OpApplied {
		t.Fatalf("unrelated apply: %+v", o)
	}
}

// Counter-examples 1 and 2: neither an unrelated Applied revision nor a
// conversion without critical rows lets the candidate run without the
// imported configuration; applying the import draft does.
func TestImportGateOnlyTheImportDraftReleases(t *testing.T) {
	for _, blocking := range []bool{true, false} {
		ctx := context.Background()
		f := importFx(t, blocking)
		d, err := f.svc.ImportDraft(ctx, f.g(), cand)
		if err != nil {
			t.Fatal(err)
		}
		if r := reviewOf(t, f.enable()); r != v1import.ReviewNotApplied {
			t.Fatalf("blocking=%v before review: %s", blocking, r)
		}
		f.unrelatedApply(t, "unrelated-01")
		if r := reviewOf(t, f.enable()); r != v1import.ReviewNotApplied {
			t.Fatalf("blocking=%v after an unrelated Apply: %s", blocking, r)
		}
		// The import draft was based on revision 1: it is recreated on the
		// current revision (the unrelated Apply moved it).
		if d, err = f.svc.ImportDraft(ctx, f.g(), cand); err != nil {
			t.Fatal(err)
		}
		if st := f.completeAndApply(t, d, "import-apply-01"); st != wsconfig.OpApplied {
			t.Fatalf("import apply: %s", st)
		}
		if err := f.enable(); err != nil {
			t.Fatalf("blocking=%v enable after the import Apply: %v", blocking, err)
		}
		a, _, _ := f.svc.Active(ctx, cand)
		if a.Collection == nil || a.Infra == nil || a.Monitor == nil {
			t.Fatalf("blocking=%v: enabled without the converted sections", blocking)
		}
	}
}

// A superseded import draft is not the review: only the newest link counts.
func TestImportGateStaleDraftDoesNotRelease(t *testing.T) {
	ctx := context.Background()
	f := importFx(t, true)
	old, err := f.svc.ImportDraft(ctx, f.g(), cand)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ImportDraft(ctx, f.g(), cand); err != nil {
		t.Fatal(err)
	}
	if st := f.completeAndApply(t, old, "stale-import-1"); st != wsconfig.OpApplied {
		t.Fatalf("stale apply: %s", st)
	}
	if r := reviewOf(t, f.enable()); r != v1import.ReviewNotApplied {
		t.Fatalf("a superseded import draft released the gate: %s", r)
	}
}

// Counter-example 3: draft creation failure and a failed import Apply have
// an explicit recovery path (ImportDraft from the stored plan).
func TestImportGateDraftFailureAndFailedApplyRecover(t *testing.T) {
	ctx := context.Background()
	f := importFx(t, true)
	// Draft creation fails (the importing Admin's draft limit).
	var fill []string
	for i := 0; i < wsconfig.MaxDraftsPerOwner; i++ {
		b, _ := json.Marshal(wsconfig.Default())
		d, err := f.svc.SaveDraft(ctx, f.g(), cand, wsconfig.SaveDraftRequest{Body: b})
		if err != nil {
			t.Fatal(err)
		}
		fill = append(fill, d.ID)
	}
	if _, err := f.svc.ImportDraft(ctx, f.g(), cand); apperr.ReasonOf(err) != "draft_limit_reached" {
		t.Fatalf("draft creation failure: %v", err)
	}
	if r := reviewOf(t, f.enable()); r != v1import.ReviewDraftMissing {
		t.Fatalf("missing draft: %s", r)
	}
	if err := f.svc.DeleteDraft(ctx, f.g(), cand, fill[0]); err != nil {
		t.Fatal(err)
	}
	d, err := f.svc.ImportDraft(ctx, f.g(), cand)
	if err != nil {
		t.Fatal(err)
	}

	// While the import Apply is in flight the gate stays closed (and the
	// refused transition does not cancel it).
	cur, err := f.svc.GetDraft(ctx, cand, d.ID, f.adm)
	if err != nil {
		t.Fatal(err)
	}
	var inf map[string]any
	_ = json.Unmarshal(cur.Body.Infra, &inf)
	inf["firewall"].(map[string]any)["ha_mode"] = "active_standby"
	cur.Body.Infra, _ = json.Marshal(inf)
	b, _ := json.Marshal(cur.Body)
	if d, err = f.svc.SaveDraft(ctx, f.g(), cand, wsconfig.SaveDraftRequest{ID: d.ID, ExpectedVersion: cur.Version, Body: b}); err != nil {
		t.Fatal(err)
	}
	pf, err := f.svc.RunPreflight(ctx, f.g(), cand, d.ID)
	if err != nil || !pf.OK {
		t.Fatalf("pre-flight: %+v %v", pf.Checks, err)
	}
	op, _, err := f.svc.Apply(ctx, f.g(), cand, wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: 1, RequestKey: "inflight-imp-1"})
	if err != nil {
		t.Fatal(err)
	}
	if r := reviewOf(t, f.enable()); r != "operation_pending" {
		t.Fatalf("in-flight import Apply: %s", r)
	}
	if o, _ := f.svc.GetOperation(ctx, cand, op.ID); o.State != wsconfig.OpPending {
		t.Fatalf("the refused enable changed the import operation: %+v", o)
	}
	// A terminal failure of the import operation (a disabled candidate
	// does not run its runtimes, so this is the stored outcome of e.g. a
	// lifecycle cancellation): the gate stays closed; the import draft
	// was consumed by the Apply.
	if err := f.st.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE config_operations SET state='failed', error_reason='lifecycle_changed' WHERE workspace_id=? AND id=?`, cand, op.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if r := reviewOf(t, f.enable()); r != "operation_failed" {
		t.Fatalf("failed import Apply: %s", r)
	}
	if _, err := f.svc.GetDraft(ctx, cand, d.ID, f.adm); apperr.ReasonOf(err) == "" && err == nil {
		t.Fatal("the applied import draft still exists")
	}
	// Recovery: the draft is recreated from the stored plan and applied.
	f.drv.loadErr = nil
	if d, err = f.svc.ImportDraft(ctx, f.g(), cand); err != nil {
		t.Fatal(err)
	}
	if r := reviewOf(t, f.enable()); r != v1import.ReviewNotApplied {
		t.Fatalf("recreated draft: %s", r)
	}
	if st := f.completeAndApply(t, d, "retry-import-01"); st != wsconfig.OpApplied {
		t.Fatalf("retried import apply: %s", st)
	}
	if err := f.enable(); err != nil {
		t.Fatal(err)
	}
}

// A CLI import (no draft) is recoverable the same way; a Workspace without
// any import is not gated.
func TestImportGateCLIImportAndNoImport(t *testing.T) {
	ctx := context.Background()
	f := newFx(t, gateHook)
	mg := f.auth.TrustedGuard(f.adm, auth.ActionWorkspaceManage)
	if _, err := f.ws.Transition(ctx, mg, "ev", workspace.TransitionRequest{To: "disabled", ExpectedGeneration: 2}, f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ws.Transition(ctx, mg, "ev", workspace.TransitionRequest{To: "active", ExpectedGeneration: 3}, f.now); err != nil {
		t.Fatalf("a Workspace without an import was gated: %v", err)
	}
	if _, err := f.svc.ImportDraft(ctx, f.g(), "ev"); apperr.ReasonOf(err) != "import_not_found" {
		t.Fatalf("import draft without an import: %v", err)
	}
}
