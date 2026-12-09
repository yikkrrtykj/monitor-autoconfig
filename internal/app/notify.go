package app

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/notify"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// V2.0-E E3 / E-R03: alert evaluation and Feishu delivery. Shadow mode and
// NotificationsEnabled=false are hard bans: the service gets Refuse{} and no
// HTTP client is created.
func (a *App) newNotify() {
	var tr notify.Transport = notify.Refuse{}
	if !a.Config.ShadowMode && a.Config.NotificationsEnabled {
		tr = notify.NewHTTPSender(a.Config.NotifySendTimeout.D())
	}
	a.Notify = &notify.Service{
		Store:                 a.Store,
		Transport:             tr,
		Shadow:                a.Config.ShadowMode,
		NotificationsDisabled: !a.Config.NotificationsEnabled,
		SendTimeout:           a.Config.NotifySendTimeout.D(),
		Scopes:                a.alertScopes,
		Channel:               a.alertChannel,
		Lifecycle:             a.notifyLifecycle,
		Signals:               a.alertSignals,
		Audit: func(ctx context.Context, actor, ws, action, object, result string, detail map[string]any) {
			if a.Auth == nil {
				return
			}
			if err := a.Auth.Audit(ctx, actor, ws, action, object, result, detail); err != nil {
				a.Logger.Warn("notification audit failed", "error", err.Error())
			}
		},
	}
}

func (a *App) notifyLifecycle(ctx context.Context, ws string) (notify.LifecycleInfo, error) {
	var info notify.LifecycleInfo
	err := a.Store.Read(ctx, func(tx *sql.Tx) error {
		lc, err := workspace.LoadLifecycleTx(ctx, tx, ws)
		if err != nil {
			return err
		}
		info = notify.LifecycleInfo{State: lc.State, Generation: lc.Generation}
		return nil
	})
	return info, err
}

func (a *App) alertScopes(ctx context.Context) ([]notify.Scope, error) {
	list, err := a.Workspaces.List(ctx, nil)
	if err != nil {
		return nil, err
	}
	out := make([]notify.Scope, 0, len(list))
	for _, ws := range list {
		if ws.Lifecycle == workspace.StateTemplate {
			continue
		}
		out = append(out, notify.Scope{ID: ws.ID, Active: ws.Lifecycle == workspace.StateActive})
	}
	return out, nil
}

// alertChannel resolves the applied notification configuration of ws.
// A Workspace without an applied configuration evaluates the default
// categories with the channel off.
func (a *App) alertChannel(ctx context.Context, ws string) (notify.Channel, error) {
	agg, _, err := a.ConfigSvc.ActiveSealed(ctx, ws)
	if err != nil {
		agg = wsconfig.Default()
	}
	return channelOf(agg, ws, keyringSealer{a.Keys})
}

func channelOf(agg wsconfig.Aggregate, ws string, sealer wsconfig.Sealer) (notify.Channel, error) {
	f := agg.Notifications.Feishu
	rules := notify.Rules{Sustain: notify.DefaultSustain, Recover: notify.DefaultRecover, Withdraw: notify.DefaultWithdraw, Enabled: map[string]bool{}}
	if f.SustainSeconds > 0 {
		rules.Sustain = time.Duration(f.SustainSeconds) * time.Second
	}
	if f.RecoverSeconds > 0 {
		rules.Recover = time.Duration(f.RecoverSeconds) * time.Second
	}
	cats := f.Categories
	if cats == nil {
		cats = []string{notify.CategoryInfra, notify.CategoryAPICMP, notify.CategoryAPController}
	}
	for _, c := range cats {
		rules.Enabled[c] = true
	}
	ch := notify.Channel{Mentions: f.Mentions, Language: f.Language, EventName: agg.Basics.EventName, Rules: rules}
	if !f.Enabled || len(f.Webhook) == 0 || len(wsconfig.ValidateNotification(f)) > 0 {
		return ch, nil
	}
	hook, ok, err := wsconfig.OpenField(sealer, ws, wsconfig.PathFeishuWebhook, f.Webhook)
	if err != nil || !ok {
		// An unreadable secret disables delivery (recorded as suppressed),
		// never evaluation.
		return ch, nil
	}
	ep, err := notify.ParseWebhook(hook)
	if err != nil {
		return ch, nil
	}
	sign, _, err := wsconfig.OpenField(sealer, ws, wsconfig.PathFeishuSign, f.SignSecret)
	if err != nil {
		return ch, nil
	}
	ch.Enabled, ch.Endpoint, ch.SignSecret = true, ep, sign
	return ch, nil
}

// alertSignals maps the current Ping and Infra views of ws to signals.
// Each category has its own source: player Ping targets (player), AP ICMP
// targets (ap_icmp), the controller scrape (ap_controller) and every other
// Ping group (infra). A result past its valid_until, out of scope or not
// up/down is unknown.
func (a *App) alertSignals(ws string, now time.Time) []notify.Signal {
	var out []notify.Signal
	if a.Ping != nil {
		if v, ok := a.Ping.Get(ws); ok {
			out = append(out, pingSignals(v, now)...)
		}
	}
	if a.Infra != nil {
		if v, ok := a.Infra.Get(ws, true); ok && v.Snapshot != nil && v.Snapshot.Wireless.State != "unconfigured" {
			st := notify.StatusUnknown
			switch {
			case v.Freshness != "fresh":
			case v.Snapshot.Wireless.Controller.Scrape == "up":
				st = notify.StatusOK
			case v.Snapshot.Wireless.Controller.Scrape == "down":
				st = notify.StatusProblem
			}
			out = append(out, notify.Signal{Key: "ap_controller", Category: notify.CategoryAPController, Subject: "AP controller", Status: st,
				Detail: map[string]string{"scrape": v.Snapshot.Wireless.Controller.Scrape}})
		}
	}
	return out
}

func pingSignals(v *ping.View, now time.Time) []notify.Signal {
	viewValid := validAt(v.ValidUntil, now)
	out := make([]notify.Signal, 0, len(v.Targets))
	for _, r := range v.Targets {
		cat := notify.CategoryInfra
		switch r.Group {
		case ping.GroupPlayer:
			cat = notify.CategoryPlayerPing
		case ping.GroupAP:
			cat = notify.CategoryAPICMP
		}
		st := notify.StatusUnknown
		if viewValid && r.Scope == "ok" && r.ValidUntil != nil && validAt(*r.ValidUntil, now) {
			switch r.State {
			case "down":
				st = notify.StatusProblem
			case "up", "degraded":
				st = notify.StatusOK
			}
		}
		subject := r.Name
		if cat == notify.CategoryPlayerPing {
			subject = "T" + strconv.Itoa(r.Team) + "-S" + strconv.Itoa(r.Seat) + " " + r.Name
		}
		detail := map[string]string{"group": r.Group, "address": r.Address}
		if r.Reason != "" {
			detail["reason"] = r.Reason
		}
		// The Ping key is the target identity (job|address, or custom
		// id + generation): a new address is a new alert, never a
		// continuation of another target's episode.
		key := cat + ":" + r.Key
		out = append(out, notify.Signal{Key: key, Category: cat, Subject: subject, Status: st, Detail: detail})
	}
	return out
}

func validAt(s string, now time.Time) bool {
	t, err := timefmt.Parse(s)
	return err == nil && now.Before(t)
}

// runNotify recovers stale in-flight deliveries left by prior process runs,
// then runs the evaluator until ctx ends.
func (a *App) runNotify(ctx context.Context) {
	if n, err := a.Notify.RecoverInFlight(ctx, time.Now()); err != nil && !errors.Is(err, context.Canceled) {
		a.Logger.Warn("notify in-flight recovery failed", "error", err.Error())
	} else if n > 0 {
		a.Logger.Warn("recovered interrupted notification deliveries", "count", n)
	}
	a.Notify.Run(ctx, a.Config.NotifyInterval.D(), func(err error) {
		if !errors.Is(err, context.Canceled) {
			a.Logger.Warn("alert evaluation failed", "error", err.Error())
		}
	})
}
