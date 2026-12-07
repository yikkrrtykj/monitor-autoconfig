package wsconfig_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// activeOther creates another active Workspace.
func (f *fx) activeOther(t *testing.T, id string) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.ws.CreateDisabled(ctx, f.auth.TrustedGuard(f.adm, auth.ActionWorkspaceCreate), workspace.CreateRequest{ID: id, Name: id}, f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ws.Transition(ctx, f.auth.TrustedGuard(f.adm, auth.ActionWorkspaceManage), id, workspace.TransitionRequest{To: "active", ExpectedGeneration: 1}, f.now); err != nil {
		t.Fatal(err)
	}
}

func checkOf(pf wsconfig.PreflightRecord, id string) (wsconfig.Check, bool) {
	for _, c := range pf.Checks {
		if c.ID == id {
			return c, true
		}
	}
	return wsconfig.Check{}, false
}

const monitorPlayers = `{"targets":[{"job":"infra-core-ping","address":"192.0.2.1","name":"core"}],"custom":{},
	"players":{"enabled":true,"wired_cidrs":["10.10.0.0/16"],"static":["1-1=10.10.1.1"]}}`

// C-R05: another Workspace whose configuration cannot be read is never
// skipped: the pre-flight fails (evidence_unavailable) and an earlier
// passing pre-flight can no longer be applied.
func TestCR05UnreadableWorkspaceFailsClosed(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	f.activeOther(t, "w2")
	d, pf := f.draftAndPreflight(t, body(t, func(m map[string]any) { m["monitor"] = json.RawMessage(monitorV1) }))
	if !pf.OK {
		t.Fatalf("baseline pre-flight: %+v", pf.Checks)
	}
	if err := f.sqlExec(`UPDATE workspace_config SET schema_version=99 WHERE workspace_id='w2'`); err != nil {
		t.Fatal(err)
	}
	_, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: 1, RequestKey: "req-unreadable-1"})
	if apperr.ReasonOf(err) != wsconfig.ReasonPreflightStale {
		t.Fatalf("apply over unreadable evidence: %v", err)
	}
	pf2, err := f.svc.RunPreflight(ctx, f.g(), "ev", d.ID)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := checkOf(pf2, "evidence")
	if pf2.OK || !ok || c.Status != wsconfig.CheckFail || c.Reason != "evidence_unavailable" {
		t.Fatalf("unreadable Workspace passed: ok=%v %+v", pf2.OK, pf2.Checks)
	}
	if _, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf2.ID, ExpectedRevision: 1, RequestKey: "req-unreadable-2"}); apperr.ReasonOf(err) != wsconfig.ReasonPreflightFailed {
		t.Fatalf("failed pre-flight applied: %v", err)
	}
}

// C-R05: other Workspaces' runtime claims and applied configuration are
// pre-flight evidence: a static player address bound by another
// Workspace's player binding or configuration fails; a Ping target under
// another Workspace's open window warns.
func TestCR05CrossWorkspaceClaims(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	f.activeOther(t, "w2")
	now := timefmt.Format(f.now)
	if err := f.sqlExec(`INSERT INTO ping_target_windows (workspace_id, target_key, address, valid_from) VALUES ('w2', 'infra-core-ping|192.0.2.1', '192.0.2.1', ?)`, now); err != nil {
		t.Fatal(err)
	}
	cand := body(t, func(m map[string]any) { m["monitor"] = json.RawMessage(monitorPlayers) })
	d, pf := f.draftAndPreflight(t, cand)
	if c, _ := checkOf(pf, "cross_workspace.ping"); c.Status != wsconfig.CheckWarn || c.Params["workspace"] != "w2" || c.Params["claim"] != wsconfig.ClaimPing {
		t.Fatalf("ping window claim: %+v", pf.Checks)
	}
	if c, _ := checkOf(pf, "cross_workspace.players"); !pf.OK || c.Status != wsconfig.CheckPass {
		t.Fatalf("unclaimed player address: ok=%v %+v", pf.OK, pf.Checks)
	}

	// Another Workspace's open player binding on the same address.
	if err := f.sqlExec(`INSERT INTO player_seat_bindings (workspace_id, team, seat, network, ip, source, evidence_level, bound_at, valid_from)
		VALUES ('w2', 3, 1, 'wired', '10.10.1.1', 'arp_fdb', 'confirmed', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: 1, RequestKey: "req-claims-01"}); apperr.ReasonOf(err) != wsconfig.ReasonPreflightStale {
		t.Fatalf("apply after a new claim: %v", err)
	}
	pf2, _ := f.svc.RunPreflight(ctx, f.g(), "ev", d.ID)
	if c, _ := checkOf(pf2, "cross_workspace.players"); pf2.OK || c.Status != wsconfig.CheckFail || c.Params["claim"] != wsconfig.ClaimPlayer {
		t.Fatalf("player binding claim: ok=%v %+v", pf2.OK, pf2.Checks)
	}
	if err := f.sqlExec(`UPDATE player_seat_bindings SET valid_to=? WHERE workspace_id='w2'`, now); err != nil {
		t.Fatal(err)
	}

	// w2's applied configuration holds the address (static player).
	d2, err := f.svc.SaveDraft(ctx, f.g(), "w2", wsconfig.SaveDraftRequest{Body: cand})
	if err != nil {
		t.Fatal(err)
	}
	pfw2, err := f.svc.RunPreflight(ctx, f.g(), "w2", d2.ID)
	if err != nil || !pfw2.OK {
		t.Fatalf("w2 pre-flight: %v %+v", err, pfw2.Checks)
	}
	if _, _, err := f.svc.Apply(ctx, f.g(), "w2", wsconfig.ApplyRequest{DraftID: d2.ID, PreflightID: pfw2.ID, ExpectedRevision: 1, RequestKey: "req-claims-w2"}); err != nil {
		t.Fatal(err)
	}
	pf3, _ := f.svc.RunPreflight(ctx, f.g(), "ev", d.ID)
	if c, _ := checkOf(pf3, "cross_workspace.players"); pf3.OK || c.Status != wsconfig.CheckFail || c.Params["claim"] != wsconfig.ClaimConfig {
		t.Fatalf("configured player claim: ok=%v %+v", pf3.OK, pf3.Checks)
	}

	// A disabled Workspace holds no runtime claims or configuration.
	if err := f.sqlExec(`UPDATE workspaces SET status='inactive' WHERE id='w2'`); err != nil {
		t.Fatal(err)
	}
	pf4, _ := f.svc.RunPreflight(ctx, f.g(), "ev", d.ID)
	if !pf4.OK {
		t.Fatalf("inactive Workspace still conflicts: %+v", pf4.Checks)
	}
}

// C-R05: this Workspace's dynamic state is bound to the pre-flight: a
// Custom Ping change or a new authorization window after the pre-flight
// makes it stale; Custom Ping CRUD is refused while a configuration
// operation is in flight (no bypass of the transaction).
func TestCR05DynamicEvidenceAndCustomFence(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	cs := &ping.CustomStore{Store: f.st, Now: func() time.Time { return f.now }}
	allow := func(netip.Addr) (string, string) { return ping.PolicyOK, "" }
	name, grp, kind, addr := "edge", "Remote", ping.KindIPv4, "198.51.100.7"
	change := ping.CustomChange{Name: &name, Group: &grp, Kind: &kind, Address: &addr}

	d, pf := f.draftAndPreflight(t, body(t, func(m map[string]any) { m["monitor"] = json.RawMessage(monitorV1) }))
	if _, err := cs.Create(ctx, f.g(), "ev", change, allow); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: 1, RequestKey: "req-dynamic-01"}); apperr.ReasonOf(err) != wsconfig.ReasonPreflightStale {
		t.Fatalf("apply after a Custom Ping change: %v", err)
	}
	pf2, _ := f.svc.RunPreflight(ctx, f.g(), "ev", d.ID)
	if err := f.sqlExec(`INSERT INTO ping_target_windows (workspace_id, target_key, address, valid_from) VALUES ('ev', 'infra-core-ping|192.0.2.9', '192.0.2.9', ?)`, timefmt.Format(f.now)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf2.ID, ExpectedRevision: 1, RequestKey: "req-dynamic-02"}); apperr.ReasonOf(err) != wsconfig.ReasonPreflightStale {
		t.Fatalf("apply after a new window: %v", err)
	}
	pf3, _ := f.svc.RunPreflight(ctx, f.g(), "ev", d.ID)
	if _, _, err := f.svc.Apply(ctx, f.g(), "ev", wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf3.ID, ExpectedRevision: 1, RequestKey: "req-dynamic-03"}); err != nil {
		t.Fatal(err)
	}

	// In flight: Custom CRUD is refused, and allowed again once Applied.
	name2, addr2 := "edge2", "198.51.100.8"
	change2 := ping.CustomChange{Name: &name2, Group: &grp, Kind: &kind, Address: &addr2}
	if _, err := cs.Create(ctx, f.g(), "ev", change2, allow); apperr.ReasonOf(err) != ping.ReasonConfigInFlight {
		t.Fatalf("custom create during an operation: %v", err)
	}
	var n int
	f.st.Reader().QueryRow(`SELECT count(*) FROM custom_ping_targets WHERE workspace_id='ev'`).Scan(&n)
	if n != 1 {
		t.Fatalf("refused create wrote a target: %d", n)
	}
	f.step(ctx, 10*time.Second, 4)
	if ops, _ := f.svc.Operations(ctx, "ev", 1); len(ops) == 0 || ops[0].State != "applied" {
		t.Fatalf("operation not finished: %+v", ops)
	}
	if _, err := cs.Create(ctx, f.g(), "ev", change2, allow); err != nil {
		t.Fatalf("custom create after the operation: %v", err)
	}
}

func (f *fx) sqlExec(q string, args ...any) error {
	return f.st.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(q, args...)
		return err
	})
}

// C-R05: a committed revision (Apply, recovery) notifies the snapshot
// publisher once; an idempotent repeat and a refused Apply do not.
func TestCR05RevisionNotifiesSnapshot(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	var told []string
	f.svc.OnRevision = func(ws string) { told = append(told, "apply:"+ws) }
	f.exec.OnRevision = func(ws string) { told = append(told, "recovery:"+ws) }
	d, pf := f.draftAndPreflight(t, body(t, func(m map[string]any) { m["monitor"] = json.RawMessage(monitorV1) }))
	req := wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: 1, RequestKey: "req-notify-01"}
	if _, _, err := f.svc.Apply(ctx, f.g(), "ev", req); err != nil {
		t.Fatal(err)
	}
	if _, repeated, err := f.svc.Apply(ctx, f.g(), "ev", req); err != nil || !repeated {
		t.Fatalf("repeat: %v %v", repeated, err)
	}
	if len(told) != 1 || told[0] != "apply:ev" {
		t.Fatalf("notifications after apply: %v", told)
	}
	// A definite runtime failure commits a recovery revision.
	f.drv.loadErr = func(rev int) error {
		if rev == 2 {
			return errors.New("runtime rejected the plan")
		}
		return nil
	}
	f.step(ctx, time.Second, 3)
	if len(told) != 2 || told[1] != "recovery:ev" {
		t.Fatalf("notifications after recovery: %v", told)
	}
}
