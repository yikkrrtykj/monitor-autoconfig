package auth_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

func TestServicePrincipalIsScopedAndRevocable(t *testing.T) {
	svc, _, s := guardedService(t, auth.GuardOptions{ClientBurst: 1000})
	testutil.Workspace(t, s, "ws-b")
	p, err := auth.NewServicePrincipal("collector", "ws-a", auth.ActionMetricsRead)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Can(auth.ActionMetricsRead, "ws-a") || p.Can(auth.ActionMetricsRead, "ws-b") || p.Can(auth.ActionInventoryRead, "ws-a") ||
		p.Can(auth.ActionAuditRead, "") || p.IsAdmin() || p.HasWorkspace("ws-a") {
		t.Fatalf("service principal scope: %+v", p)
	}
	for _, a := range []auth.Action{auth.ActionConfigWrite, auth.ActionReviewResolve, auth.ActionBackupRestore} {
		if _, err := auth.NewServicePrincipal("collector", "ws-a", a); err == nil {
			t.Fatalf("service principal accepted %s", a)
		}
	}
	// A principal that merely claims the service kind (from JSON, or with
	// forged bindings) holds nothing.
	var forged auth.Principal
	if err := json.Unmarshal([]byte(`{"id":"service:x:ws-a","kind":"service","bindings":[{"role":"operator","workspace_id":"ws-a"}]}`), &forged); err != nil {
		t.Fatal(err)
	}
	if forged.Can(auth.ActionMetricsRead, "ws-a") || forged.Can(auth.ActionInventoryRead, "ws-a") {
		t.Fatal("forged service principal authorised")
	}
	ctx := context.Background()
	if ok, err := svc.StillAuthorized(ctx, forged); ok || err != nil {
		t.Fatalf("forged principal still authorised: %v %v", ok, err)
	}
	if ok, err := svc.StillAuthorized(ctx, p); !ok || err != nil {
		t.Fatalf("active Workspace: %v %v", ok, err)
	}
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE workspaces SET status='inactive' WHERE id='ws-a'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err := svc.StillAuthorized(ctx, p); ok || err != nil {
		t.Fatalf("inactive Workspace: %v %v", ok, err)
	}
	gone, _ := auth.NewServicePrincipal("collector", "no-such", auth.ActionMetricsRead)
	if ok, err := svc.StillAuthorized(ctx, gone); ok || err != nil {
		t.Fatalf("missing Workspace: %v %v", ok, err)
	}
}
