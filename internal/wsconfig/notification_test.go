package wsconfig_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/notify"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// V2.0-E E3: the Feishu webhook is validated before sealing (an arbitrary
// host can never be stored), stays sealed, and pre-flight validates the
// alert rules.
func TestNotificationSecretsAndPreflight(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	for _, hook := range []string{"https://127.0.0.1/open-apis/bot/v2/hook/abcdef123456", "http://open.feishu.cn/open-apis/bot/v2/hook/abcdef123456", "https://evil.example/x"} {
		b := body(t, func(m map[string]any) {
			m["notifications"] = map[string]any{"feishu": map[string]any{"enabled": true,
				"webhook": map[string]any{"$secret": map[string]any{"value": hook}}}}
		})
		if _, err := f.svc.SaveDraft(ctx, f.g(), "ev", wsconfig.SaveDraftRequest{Body: b}); err == nil || strings.Contains(err.Error(), "127.0.0.1") {
			t.Fatalf("webhook %s accepted or echoed: %v", hook, err)
		}
	}
	good := body(t, func(m map[string]any) {
		m["notifications"] = map[string]any{"feishu": map[string]any{"enabled": true, "language": "en-US", "mentions": []any{"all"},
			"categories": []any{"infra", "player_ping"}, "sustain_seconds": 30,
			"webhook":     map[string]any{"$secret": map[string]any{"value": "https://open.feishu.cn/open-apis/bot/v2/hook/TOKEN-PLAINTEXT-1"}},
			"sign_secret": map[string]any{"$secret": map[string]any{"value": "SIGN-PLAINTEXT"}}}}
	})
	d, pf := f.draftAndPreflight(t, good)
	if !pf.OK {
		t.Fatalf("good notification: %+v", pf.Checks)
	}
	raw, _ := json.Marshal(d)
	if strings.Contains(string(raw), "PLAINTEXT") {
		t.Fatal("notification secret leaked")
	}
	_, sealed, _ := f.loadDraftSealed(t, d.ID)
	hook, ok, err := wsconfig.OpenField(testSealer{}, "ev", wsconfig.PathFeishuWebhook, sealed.Notifications.Feishu.Webhook)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if ep, err := notify.ParseWebhook(hook); err != nil || ep.Host() != "open.feishu.cn" {
		t.Fatalf("stored webhook: %v", err)
	}

	bad := body(t, func(m map[string]any) {
		m["notifications"] = map[string]any{"feishu": map[string]any{"enabled": true, "language": "fr", "mentions": []any{"<at>"},
			"categories": []any{"infra", "infra"}, "recover_seconds": 5}}
	})
	_, pf = f.draftAndPreflight(t, bad)
	got := map[string]bool{}
	for _, c := range pf.Checks {
		got[c.Reason] = true
	}
	for _, want := range []string{"notify_language_invalid", "notify_mention_invalid", "notify_category_invalid", "notify_period_invalid", "notify_webhook_not_set"} {
		if !got[want] {
			t.Fatalf("missing %s in %+v", want, pf.Checks)
		}
	}
	if pf.OK {
		t.Fatal("bad notification passed")
	}
}
