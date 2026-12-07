package wsconfig_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/v1import"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// C final exit: the import draft stays editable, but an import draft that
// lost the converted configuration does not release the enable gate, and
// critical V1 values are resolved or recorded as review items — never
// dropped silently.

// editImportDraft creates the import draft, applies edit to its body and
// saves it; it returns the saved draft.
func editImportDraft(t *testing.T, f *fx, edit func(body map[string]any)) wsconfig.Draft {
	t.Helper()
	ctx := context.Background()
	d, err := f.svc.ImportDraft(ctx, f.g(), cand)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := f.svc.GetDraft(ctx, cand, d.ID, f.adm)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(cur.Body)
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	edit(body)
	b, _ := json.Marshal(body)
	if d, err = f.svc.SaveDraft(ctx, f.g(), cand, wsconfig.SaveDraftRequest{ID: d.ID, ExpectedVersion: cur.Version, Body: b}); err != nil {
		t.Fatal(err)
	}
	return d
}

func setHA(body map[string]any) {
	body["infra"].(map[string]any)["firewall"].(map[string]any)["ha_mode"] = "active_standby"
}

func importChecks(pf wsconfig.PreflightRecord) (fail, warn []string) {
	for _, c := range pf.Result.Checks {
		if c.ID != "import.review" {
			continue
		}
		switch c.Status {
		case wsconfig.CheckFail:
			fail = append(fail, c.Params["path"].(string))
		case wsconfig.CheckWarn:
			warn = append(warn, c.Params["source"].(string))
		}
	}
	sort.Strings(fail)
	sort.Strings(warn)
	return
}

func applyDraft(t *testing.T, f *fx, d wsconfig.Draft, pf wsconfig.PreflightRecord, key string) string {
	t.Helper()
	ctx := context.Background()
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

// Counter-example: the import draft is edited back to the pre-import base
// (no collection / infra / monitor): its pre-flight fails, so it cannot be
// applied, and the gate stays closed.
func TestImportGateStrippedDraftDoesNotRelease(t *testing.T) {
	ctx := context.Background()
	f := importFx(t, true)
	d := editImportDraft(t, f, func(body map[string]any) {
		delete(body, "collection")
		delete(body, "infra")
		delete(body, "monitor")
	})
	pf, err := f.svc.RunPreflight(ctx, f.g(), cand, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	fail, _ := importChecks(pf)
	want := []string{"/collection", "/collection/credentials", "/infra", "/infra/firewall/ha_mode", "/monitor"}
	if pf.Result.OK || !reflect.DeepEqual(fail, want) {
		t.Fatalf("stripped import draft pre-flight: ok=%v import fails=%v", pf.Result.OK, fail)
	}
	_, rev, _ := f.svc.Active(ctx, cand)
	if _, _, err := f.svc.Apply(ctx, f.g(), cand, wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: rev.Revision, RequestKey: "strip-apply-1"}); err == nil {
		t.Fatal("a failed pre-flight was applied")
	}
	if r := reviewOf(t, f.enable()); r != v1import.ReviewNotApplied {
		t.Fatalf("stripped draft: %s", r)
	}
}

// A critical target removed from an otherwise complete import draft fails
// its pre-flight too (the HA mode row may not be dropped by deleting it).
func TestImportGateCriticalTargetRemoved(t *testing.T) {
	ctx := context.Background()
	f := importFx(t, true)
	d := editImportDraft(t, f, func(body map[string]any) {
		delete(body["infra"].(map[string]any)["firewall"].(map[string]any), "ha_mode")
	})
	pf, err := f.svc.RunPreflight(ctx, f.g(), cand, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fail, _ := importChecks(pf); pf.Result.OK || len(fail) != 1 || fail[0] != "/infra/firewall/ha_mode" {
		t.Fatalf("critical target removed: ok=%v fails=%v", pf.Result.OK, fail)
	}
}

// Normal revision of the converted configuration is allowed: the Admin
// edits inside the sections (a WAN keyword, a gateway name) and the import
// draft still releases the gate.
func TestImportGateRevisedDraftReleases(t *testing.T) {
	ctx := context.Background()
	f := importFx(t, true)
	d := editImportDraft(t, f, func(body map[string]any) {
		setHA(body)
		isp := body["infra"].(map[string]any)["isp"].(map[string]any)
		isp["wan_keywords"] = []any{"telecom", "wan"}
		gw := body["infra"].(map[string]any)["gateways"].([]any)[0].(map[string]any)
		gw["name"] = "Telecom-renamed"
	})
	pf, err := f.svc.RunPreflight(ctx, f.g(), cand, d.ID)
	if err != nil || !pf.Result.OK {
		t.Fatalf("revised import draft pre-flight: %+v %v", pf.Result.Checks, err)
	}
	if fail, warn := importChecks(pf); len(fail)+len(warn) != 0 {
		t.Fatalf("revised import draft: fails=%v warns=%v", fail, warn)
	}
	if st := applyDraft(t, f, d, pf, "revised-import-1"); st != wsconfig.OpApplied {
		t.Fatalf("revised import apply: %s", st)
	}
	if err := f.enable(); err != nil {
		t.Fatalf("revised import draft did not release the gate: %v", err)
	}
}

// A critical V1 value without a V2 target is listed in the pre-flight as a
// review item (warn, persisted with the pre-flight the Apply is bound to):
// it does not block, and it is not dropped silently.
func TestImportGateCriticalWithoutTargetIsRecorded(t *testing.T) {
	ctx := context.Background()
	f := importFxWith(t, true, func(p *v1import.Plan) {
		p.Conversion.Fields = append(p.Conversion.Fields, v1import.Field{Source: "devices.access[3].ip", Status: v1import.FieldConflict, Critical: true, Note: "address conflict"})
		p.Conversion.Blocking++
	})
	d := editImportDraft(t, f, setHA)
	pf, err := f.svc.RunPreflight(ctx, f.g(), cand, d.ID)
	if err != nil || !pf.Result.OK {
		t.Fatalf("pre-flight: %+v %v", pf.Result.Checks, err)
	}
	if _, warn := importChecks(pf); len(warn) != 1 || warn[0] != "devices.access[3].ip" {
		t.Fatalf("review item: %v", warn)
	}
	// The record is the stored pre-flight bound to the Apply.
	var stored string
	if err := f.st.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT result FROM config_preflights WHERE workspace_id=? AND id=?`, cand, pf.ID).Scan(&stored)
	}); err != nil {
		t.Fatal(err)
	}
	var res wsconfig.Result
	_ = json.Unmarshal([]byte(stored), &res)
	found := false
	for _, c := range res.Checks {
		found = found || (c.Reason == v1import.ReasonImportCriticalReview && c.Params["source"] == "devices.access[3].ip")
	}
	if !found {
		t.Fatal("the review item is not in the stored pre-flight")
	}
	if st := applyDraft(t, f, d, pf, "review-import-1"); st != wsconfig.OpApplied {
		t.Fatalf("apply: %s", st)
	}
	if err := f.enable(); err != nil {
		t.Fatal(err)
	}
}

// Defence in depth: if the applied import revision lacks the conversion
// (here: altered in storage after the Apply), the gate itself refuses.
func TestImportGateChecksTheAppliedRevision(t *testing.T) {
	ctx := context.Background()
	f := importFx(t, true)
	d := editImportDraft(t, f, setHA)
	pf, err := f.svc.RunPreflight(ctx, f.g(), cand, d.ID)
	if err != nil || !pf.Result.OK {
		t.Fatalf("pre-flight: %v", err)
	}
	if st := applyDraft(t, f, d, pf, "applied-rev-01"); st != wsconfig.OpApplied {
		t.Fatalf("apply: %s", st)
	}
	_, rev, _ := f.svc.Active(ctx, cand)
	if err := f.st.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE workspace_config SET body=json_remove(body, '$.monitor') WHERE workspace_id=? AND revision=?`, cand, rev.Revision)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	err = f.enable()
	if r := reviewOf(t, err); r != v1import.ReviewConversionMissing {
		t.Fatalf("applied revision without the conversion: %s", r)
	}
	var ae *apperr.Error
	_ = errors.As(err, &ae)
	if m, _ := ae.Params["missing"].([]string); len(m) != 1 || m[0] != "/monitor" {
		t.Fatalf("missing: %v", ae.Params["missing"])
	}
}
