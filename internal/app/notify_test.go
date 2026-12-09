package app

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/config"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/logging"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/notify"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// V2.0-E E3: each category comes from its own Ping group; a result past
// its valid_until, out of scope or without a verdict is unknown.
func TestPingSignalsIsolationAndValidity(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	future, past := timefmt.Format(now.Add(5*time.Second)), timefmt.Format(now.Add(-time.Second))
	res := func(key, group, state, scope string, until *string) ping.Result {
		return ping.Result{Target: ping.Target{Key: key, Group: group, Name: key, Scope: scope, Team: 1, Seat: 2}, State: state, ValidUntil: until}
	}
	v := &ping.View{ValidUntil: future, Targets: []ping.Result{
		res("core", ping.GroupCore, "down", "ok", &future),
		res("p1", ping.GroupPlayer, "down", "ok", &future),
		res("ap1", ping.GroupAP, "up", "ok", &future),
		res("isp", ping.GroupISP, "down", "ok", &past),
		res("srv", ping.GroupServer, "down", "held_by_other_workspace", &future),
		res("fw", ping.GroupFirewallVIP, "degraded", "ok", &future),
		res("x", ping.GroupStage, "unknown", "ok", &future),
	}}
	got := map[string]notify.Signal{}
	for _, s := range pingSignals(v, now) {
		got[s.Key] = s
	}
	want := map[string][2]string{
		"infra:core": {notify.CategoryInfra, "problem"}, "player_ping:p1": {notify.CategoryPlayerPing, "problem"},
		"ap_icmp:ap1": {notify.CategoryAPICMP, "ok"}, "infra:isp": {notify.CategoryInfra, "unknown"},
		"infra:srv": {notify.CategoryInfra, "unknown"}, "infra:fw": {notify.CategoryInfra, "ok"}, "infra:x": {notify.CategoryInfra, "unknown"},
	}
	for k, w := range want {
		s, ok := got[k]
		if !ok || s.Category != w[0] || string(s.Status) != w[1] {
			t.Fatalf("%s: got %+v want %v", k, s, w)
		}
	}
	if got["player_ping:p1"].Subject != "T1-S2 p1" {
		t.Fatalf("player subject %q", got["player_ping:p1"].Subject)
	}
	// An expired view makes every target unknown.
	v.ValidUntil = past
	for _, s := range pingSignals(v, now) {
		if s.Status != notify.StatusUnknown {
			t.Fatalf("expired view produced %s for %s", s.Status, s.Key)
		}
	}
}

func TestChannelDefaultsAndDisabledWithoutWebhook(t *testing.T) {
	agg := wsconfig.Default()
	ch, err := channelOf(agg, "ws", nil)
	if err != nil || ch.Enabled {
		t.Fatalf("default channel must be off: %+v %v", ch, err)
	}
	if !ch.Rules.Enabled[notify.CategoryInfra] || !ch.Rules.Enabled[notify.CategoryAPICMP] || !ch.Rules.Enabled[notify.CategoryAPController] || ch.Rules.Enabled[notify.CategoryPlayerPing] {
		t.Fatalf("default categories: %v (player Ping is opt-in)", ch.Rules.Enabled)
	}
	agg.Notifications.Feishu.Enabled = true // no webhook: evaluation only
	if ch, _ = channelOf(agg, "ws", nil); ch.Enabled {
		t.Fatal("enabled without webhook")
	}
}

func TestNewNotifyStandaloneOptInAndLifecycle(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws1")
	ep, err := notify.ParseWebhook("abcdef123456")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.ShadowMode = false
	cfg.DeployMode = "standalone"
	cfg.NotificationsEnabled = false

	a := &App{Config: cfg, Store: st, Logger: logging.New(io.Discard, slog.LevelInfo)}
	a.newNotify()
	if _, ok := a.Notify.Transport.(notify.Refuse); !ok {
		t.Fatalf("expected Refuse transport when notifications_enabled=false, got %T", a.Notify.Transport)
	}
	a.Notify.Channel = func(context.Context, string) (notify.Channel, error) {
		return notify.Channel{Enabled: true, Endpoint: ep, Language: "zh-CN", Rules: notify.Rules{}}, nil
	}
	d, err := a.Notify.Test(context.Background(), "ws1", "admin", time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if d.State != notify.DeliverySuppressedDisabled {
		t.Fatalf("want suppressed_disabled when NotificationsEnabled=false, got %+v", d)
	}

	cfg.NotificationsEnabled = true
	a2 := &App{Config: cfg, Store: st, Logger: logging.New(io.Discard, slog.LevelInfo)}
	a2.newNotify()
	if _, ok := a2.Notify.Transport.(*notify.HTTPSender); !ok {
		t.Fatalf("expected HTTPSender when shadow=false and notifications_enabled=true, got %T", a2.Notify.Transport)
	}
	lc, err := a2.notifyLifecycle(context.Background(), "ws1")
	if err != nil || lc.State == "" || lc.Generation < 1 {
		t.Fatalf("notifyLifecycle failed: %+v err=%v", lc, err)
	}
}
