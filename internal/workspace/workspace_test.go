package workspace_test

import (
	"context"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

func TestConditionalRevisionAndDefaults(t *testing.T) {
	ctx := context.Background()
	s := testutil.Store(t)
	svc := workspace.New(s)
	ws, err := svc.Create(ctx, "event-1", "Event 1", workspace.DefaultSettings(), "test", "a", testutil.Clock(0))
	if err != nil || ws.ConfigRevision != 1 {
		t.Fatalf("create: %+v %v", ws, err)
	}
	if _, err := svc.Create(ctx, "event-1", "dup", workspace.DefaultSettings(), "test", "a", testutil.Clock(0)); !apperr.Is(err, apperr.CodeConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := svc.Create(ctx, "Bad ID!", "x", workspace.DefaultSettings(), "test", "a", testutil.Clock(0)); !apperr.Is(err, apperr.CodeBadRequest) {
		t.Fatalf("bad id: %v", err)
	}
	settings, rev, _ := svc.Settings(ctx, "event-1")
	if settings.RemoteOB.Enabled || settings.RemoteOB.Status() != "disabled" {
		t.Fatal("new workspace must default Remote OB off")
	}
	settings.RemoteOB.Enabled = true
	next, err := svc.UpdateSettings(ctx, "event-1", rev, settings, "test", "a", testutil.Clock(1))
	if err != nil || next != 2 {
		t.Fatalf("update: %d %v", next, err)
	}
	// A stale writer loses and changes nothing.
	stale := settings
	stale.EventName = "stale"
	if _, err := svc.UpdateSettings(ctx, "event-1", rev, stale, "test", "b", testutil.Clock(2)); !apperr.Is(err, apperr.CodeConflict) {
		t.Fatalf("stale revision accepted: %v", err)
	}
	current, currentRev, _ := svc.Settings(ctx, "event-1")
	if currentRev != 2 || current.EventName == "stale" || current.RemoteOB.Status() != "unconfigured" {
		t.Fatalf("active config after conflict: rev=%d %+v", currentRev, current)
	}
	var revisions int
	s.Reader().QueryRow(`SELECT count(*) FROM workspace_config WHERE workspace_id='event-1'`).Scan(&revisions)
	if revisions != 2 {
		t.Fatalf("config history rows: %d", revisions)
	}
}
