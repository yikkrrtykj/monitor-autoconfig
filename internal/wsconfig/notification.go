package wsconfig

import (
	"github.com/yikkrrtykj/monitor-autoconfig/internal/notify"
)

// Notification paths whose secret values are validated before sealing.
const (
	PathFeishuWebhook = "/notifications/feishu/webhook"
	PathFeishuSign    = "/notifications/feishu/sign_secret"
)

// secretValidators reject a malformed secret before it is sealed: the
// webhook must be a bot token or an allowed Feishu / Lark https URL (no
// other host can ever be stored, SSRF), the signing secret a plain token.
var secretValidators = map[string]func(string) error{
	PathFeishuWebhook: func(v string) error { _, err := notify.ParseWebhook(v); return err },
	PathFeishuSign:    notify.ValidateSignSecret,
}

// ValidateNotification returns the reason codes of an invalid channel.
func ValidateNotification(n Notification) []string {
	var out []string
	if n.Language != "" && n.Language != "zh-CN" && n.Language != "en-US" {
		out = append(out, "notify_language_invalid")
	}
	if len(n.Mentions) > 20 {
		out = append(out, "notify_mentions_too_many")
	}
	for _, m := range n.Mentions {
		if !notify.ValidMention(m) {
			out = append(out, "notify_mention_invalid")
			break
		}
	}
	seen := map[string]bool{}
	for _, c := range n.Categories {
		ok := false
		for _, k := range notify.Categories {
			ok = ok || k == c
		}
		if !ok || seen[c] {
			out = append(out, "notify_category_invalid")
			break
		}
		seen[c] = true
	}
	for _, s := range []int{n.SustainSeconds, n.RecoverSeconds} {
		if s != 0 && (s < 10 || s > 3600) {
			out = append(out, "notify_period_invalid")
			break
		}
	}
	return out
}
