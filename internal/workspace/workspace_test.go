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
	if _, err := svc.Get(ctx, "event-1"); err != nil {
		t.Fatal(err)
	}
	_ = rev
	// Schema 2 bodies (V2.0-C aggregate) project the same settings.
	got, err := workspace.DecodeSettings(2, []byte(`{"schema_version":2,"basics":{"event_name":"E"},"bigscreen":{"layout":"tournament-64-233","stage_groups":[[1]],"language":"en-US"},"remote_ob":{"enabled":true,"mappings":[],"source":"operator"},"business_vlan":{"enabled":false,"mappings":[],"source":"v2-default"}}`))
	if err != nil || got.EventName != "E" || got.StageLayout != "tournament-64-233" || got.RemoteOB.Status() != "unconfigured" || len(got.StageGroups) != 1 {
		t.Fatalf("schema 2 projection: %+v %v", got, err)
	}
}

// C11: the big screen language comes from the schema 2 bigscreen section
// (zh-CN for schema 1 configurations, which had no such setting).
func TestC11BigscreenLanguage(t *testing.T) {
	s2, err := workspace.DecodeSettings(2, []byte(`{"basics":{"event_name":"E"},"bigscreen":{"layout":"2Layer","stage_groups":[],"language":"en-US"}}`))
	if err != nil || s2.BigscreenLanguage != "en-US" || s2.StageLayout != "2Layer" {
		t.Fatalf("schema 2: %+v %v", s2, err)
	}
	s1, err := workspace.DecodeSettings(1, []byte(`{"event_name":"E","stage_layout":"233","stage_groups":[]}`))
	if err != nil || s1.BigscreenLanguage != "zh-CN" {
		t.Fatalf("schema 1: %+v %v", s1, err)
	}
}
