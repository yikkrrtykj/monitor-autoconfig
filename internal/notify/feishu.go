package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Webhook hosts. The request host is always one of these constants: the
// stored secret only selects the host and carries the bot token, so a
// configured value can never point the server at another address (SSRF).
var webhookHosts = map[string]bool{"open.feishu.cn": true, "open.larksuite.com": true}

const webhookPath = "/open-apis/bot/v2/hook/"

var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9-]{8,128}$`)

// Endpoint is a validated Feishu custom bot webhook.
type Endpoint struct {
	host, token string
}

// TargetFingerprint returns a non-reversible SHA-256 hex digest binding a
// delivery to its Workspace and webhook destination without exposing the token.
func TargetFingerprint(ws string, ep Endpoint) string {
	if ep.host == "" || ep.token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("feishu-target/1|" + ws + "|" + ep.host + "|" + ep.token))
	return hex.EncodeToString(sum[:])
}

// Error codes (never carry a URL, token or response body).
const (
	ErrWebhookInvalid = "webhook_invalid"
	ErrWebhookHost    = "webhook_host_not_allowed"
	ErrSignInvalid    = "sign_secret_invalid"
)

// ParseWebhook accepts a bare bot token (V1 FEISHU_ROBOT_TOKEN) or the full
// https URL of an allowed host.
func ParseWebhook(s string) (Endpoint, error) {
	s = strings.TrimSpace(s)
	if tokenPattern.MatchString(s) {
		return Endpoint{host: "open.feishu.cn", token: s}, nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Port() != "" {
		return Endpoint{}, errors.New(ErrWebhookInvalid)
	}
	if !webhookHosts[strings.ToLower(u.Hostname())] {
		return Endpoint{}, errors.New(ErrWebhookHost)
	}
	if !strings.HasPrefix(u.Path, webhookPath) {
		return Endpoint{}, errors.New(ErrWebhookInvalid)
	}
	tok := strings.TrimPrefix(u.Path, webhookPath)
	if !tokenPattern.MatchString(tok) {
		return Endpoint{}, errors.New(ErrWebhookInvalid)
	}
	return Endpoint{host: strings.ToLower(u.Hostname()), token: tok}, nil
}

// ValidateSignSecret checks a signing secret's form.
func ValidateSignSecret(s string) error {
	if len(s) < 8 || len(s) > 128 || strings.ContainsAny(s, " \t\r\n") {
		return errors.New(ErrSignInvalid)
	}
	return nil
}

// Host is the allowed host the endpoint posts to.
func (e Endpoint) Host() string { return e.host }

func (e Endpoint) url() string { return "https://" + e.host + webhookPath + e.token }

// Sign is the Feishu custom bot signature: base64(HMAC-SHA256(key =
// timestamp + "\n" + secret, message = "")).
func Sign(secret string, ts int64) string {
	mac := hmac.New(sha256.New, []byte(strconv.FormatInt(ts, 10)+"\n"+secret))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// Message is one notification, language-neutral facts plus the language.
type Message struct {
	Kind      string // firing, resolved, test
	Workspace string
	EventName string
	Category  string
	Subject   string
	Since     time.Time
	At        time.Time
	Detail    map[string]string
	Mentions  []string
	Language  string // zh-CN (default) or en-US
	Shadow    bool
}

var cardText = map[string]map[string]string{
	"zh-CN": {
		"firing": "【告警】", "resolved": "【恢复】", "test": "【测试通知】",
		CategoryInfra: "基础设施", CategoryPlayerPing: "选手 Ping", CategoryAPICMP: "AP ICMP", CategoryAPController: "AP 控制器",
		"subject": "对象", "category": "类别", "since": "异常开始", "at": "时间", "duration": "持续", "event": "赛事",
		"test_body": "这是一条测试通知，用于确认飞书通道可用。", "workspace": "Workspace",
	},
	"en-US": {
		"firing": "[ALERT] ", "resolved": "[RECOVERED] ", "test": "[TEST] ",
		CategoryInfra: "Infrastructure", CategoryPlayerPing: "Player Ping", CategoryAPICMP: "AP ICMP", CategoryAPController: "AP controller",
		"subject": "Subject", "category": "Category", "since": "Problem since", "at": "Time", "duration": "Duration", "event": "Event",
		"test_body": "Test notification: the Feishu channel works.", "workspace": "Workspace",
	},
}

var mentionPattern = regexp.MustCompile(`^(all|ou_[A-Za-z0-9]{8,64})$`)

// ValidMention reports whether m is "all" or a Feishu open_id.
func ValidMention(m string) bool { return mentionPattern.MatchString(m) }

// Card builds the interactive card body (V1 card shape: header with a
// colour template, markdown lines).
func Card(m Message) map[string]any {
	lang := m.Language
	if _, ok := cardText[lang]; !ok {
		lang = "zh-CN"
	}
	t := cardText[lang]
	template := map[string]string{"firing": "red", "resolved": "green", "test": "blue"}[m.Kind]
	title := t[m.Kind] + escape(m.Subject)
	if m.Kind == "test" {
		title = t["test"] + escape(m.Workspace)
	}
	if len(title) > 200 {
		title = title[:200]
	}
	var lines []string
	if m.EventName != "" {
		lines = append(lines, fmt.Sprintf("**%s**: %s", t["event"], escape(m.EventName)))
	}
	lines = append(lines, fmt.Sprintf("**%s**: %s", t["workspace"], escape(m.Workspace)))
	if m.Kind == "test" {
		lines = append(lines, t["test_body"])
	} else {
		lines = append(lines, fmt.Sprintf("**%s**: %s", t["category"], t[m.Category]))
		lines = append(lines, fmt.Sprintf("**%s**: %s", t["subject"], escape(m.Subject)))
		lines = append(lines, fmt.Sprintf("**%s**: %s", t["since"], m.Since.UTC().Format(time.RFC3339)))
		if m.Kind == "resolved" {
			lines = append(lines, fmt.Sprintf("**%s**: %s", t["duration"], m.At.Sub(m.Since).Truncate(time.Second)))
		}
		keys := make([]string, 0, len(m.Detail))
		for k := range m.Detail {
			keys = append(keys, k)
		}
		sortStrings(keys)
		for _, k := range keys {
			lines = append(lines, fmt.Sprintf("**%s**: %s", escape(k), escape(m.Detail[k])))
		}
	}
	lines = append(lines, fmt.Sprintf("**%s**: %s", t["at"], m.At.UTC().Format(time.RFC3339)))
	for _, mention := range m.Mentions {
		if !ValidMention(mention) {
			continue
		}
		if mention == "all" {
			lines = append(lines, `<at id=all></at>`)
		} else {
			lines = append(lines, fmt.Sprintf(`<at id=%s></at>`, mention))
		}
	}
	return map[string]any{
		"msg_type": "interactive",
		"card": map[string]any{
			"config":   map[string]any{"wide_screen_mode": true},
			"header":   map[string]any{"template": template, "title": map[string]any{"tag": "plain_text", "content": title}},
			"elements": []any{map[string]any{"tag": "markdown", "content": strings.Join(lines, "\n")}},
		},
	}
}

func escape(s string) string {
	s = strings.NewReplacer("<", "＜", ">", "＞", "*", "＊", "\r", " ", "\n", " ").Replace(s)
	if len(s) > 256 {
		s = s[:256]
	}
	return s
}

func sortStrings(xs []string) {
	for i := 1; i < len(xs); i++ {
		for j := i; j > 0 && xs[j] < xs[j-1]; j-- {
			xs[j], xs[j-1] = xs[j-1], xs[j]
		}
	}
}

// Transport posts one card. The production transport is HTTPSender; tests
// use a recorder. Shadow mode installs a transport that refuses.
type Transport interface {
	Post(ctx context.Context, ep Endpoint, signSecret string, card map[string]any) error
}

// DeliveryError is a classified failure: Code never contains a URL, token
// or response body; Retry says whether a later attempt may succeed;
// Uncertain means the request may already have reached Feishu, so automatic
// resending must stop and the row stays uncertain instead of duplicating.
// HTTP webhook delivery to Feishu is intentionally NOT exactly-once across
// transport ambiguity or post-send crash windows.
type DeliveryError struct {
	Code      string
	Retry     bool
	Uncertain bool
}

func (e *DeliveryError) Error() string { return e.Code }

// MaxResponseBytes bounds a read Feishu response.
const MaxResponseBytes = 64 << 10

// HTTPSender posts to Feishu over HTTPS. It never follows redirects and
// classifies every error without echoing the request URL.
type HTTPSender struct {
	Client *http.Client
	Now    func() time.Time
}

// NewHTTPSender returns a sender with a bounded timeout (proxy from the
// environment, TLS verification on, no redirects).
func NewHTTPSender(timeout time.Duration) *HTTPSender {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxResponseHeaderBytes = 16 << 10
	return &HTTPSender{Client: &http.Client{Timeout: timeout, Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// Post sends card to ep. Note: Feishu HTTP webhook calls are not transactional
// (not strictly exactly-once when response/timeout ambiguity happens).
func (s *HTTPSender) Post(ctx context.Context, ep Endpoint, signSecret string, card map[string]any) error {
	if !webhookHosts[ep.host] || !tokenPattern.MatchString(ep.token) {
		return &DeliveryError{Code: ErrWebhookInvalid}
	}
	body := map[string]any{}
	for k, v := range card {
		body[k] = v
	}
	if signSecret != "" {
		now := time.Now
		if s.Now != nil {
			now = s.Now
		}
		ts := now().Unix()
		body["timestamp"] = strconv.FormatInt(ts, 10)
		body["sign"] = Sign(signSecret, ts)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return &DeliveryError{Code: "encode"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.url(), bytes.NewReader(raw))
	if err != nil {
		return &DeliveryError{Code: ErrWebhookInvalid}
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := s.Client.Do(req)
	if err != nil {
		return classifyTransport(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes))
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return &DeliveryError{Code: "redirect_refused"}
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable:
		// Explicit back-pressure: the request was refused, not processed.
		return &DeliveryError{Code: fmt.Sprintf("http_%d", resp.StatusCode), Retry: true}
	case resp.StatusCode >= 500:
		// Any other 5xx (500, 502, 504, ...) may come from a gateway after the
		// bot already accepted the message; a blind retry could duplicate it.
		return &DeliveryError{Code: fmt.Sprintf("http_%d", resp.StatusCode), Uncertain: true}
	}
	if resp.StatusCode != http.StatusOK {
		return &DeliveryError{Code: fmt.Sprintf("http_%d", resp.StatusCode)}
	}
	return feishuResult(data)
}

// feishuResult reads {"code":0} (current) or {"StatusCode":0} (legacy).
// On HTTP 200 with malformed or unreadable body, the request already reached
// Feishu, so we report Uncertain instead of retrying and risking duplicates.
func feishuResult(data []byte) error {
	var r struct {
		Code       *int `json:"code"`
		StatusCode *int `json:"StatusCode"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return &DeliveryError{Code: "response_invalid", Uncertain: true}
	}
	code := -1
	switch {
	case r.Code != nil:
		code = *r.Code
	case r.StatusCode != nil:
		code = *r.StatusCode
	}
	switch code {
	case 0:
		return nil
	case 11232, 9499: // rate limited / frequency control
		return &DeliveryError{Code: "feishu_" + strconv.Itoa(code), Retry: true}
	case -1:
		return &DeliveryError{Code: "response_invalid", Uncertain: true}
	}
	return &DeliveryError{Code: "feishu_" + strconv.Itoa(code)}
}

// classifyTransport separates errors that provably happened before the
// request left this host (DNS, dial, TLS handshake, proxy CONNECT: safe to
// retry) from everything else. A timeout, cancellation, reset or EOF after
// the connection was established may follow a request Feishu already
// received, so it is Uncertain and never retried automatically: internal
// deduplication covers attempts, not external receipt.
func classifyTransport(err error) error {
	var (
		dnsErr  *net.DNSError
		opErr   *net.OpError
		recErr  tls.RecordHeaderError
		certErr *tls.CertificateVerificationError
		uaErr   x509.UnknownAuthorityError
		hostErr x509.HostnameError
		invErr  x509.CertificateInvalidError
	)
	msg := err.Error()
	switch {
	case errors.As(err, &dnsErr) || strings.Contains(msg, "no such host"):
		return &DeliveryError{Code: "dns", Retry: true}
	case (errors.As(err, &opErr) && opErr.Op == "dial") || strings.Contains(msg, "dial tcp") || strings.Contains(msg, "connection refused"):
		return &DeliveryError{Code: "connect", Retry: true}
	case strings.Contains(msg, "proxyconnect"):
		return &DeliveryError{Code: "proxy", Retry: true}
	case errors.As(err, &certErr) || errors.As(err, &uaErr) || errors.As(err, &hostErr) || errors.As(err, &invErr) ||
		errors.As(err, &recErr) || strings.Contains(msg, "tls: ") || strings.Contains(msg, "x509"):
		return &DeliveryError{Code: "tls", Retry: true}
	case errors.Is(err, context.Canceled):
		return &DeliveryError{Code: "cancelled", Uncertain: true}
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &opErr) && opErr.Timeout()):
		return &DeliveryError{Code: "timeout", Uncertain: true}
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return &DeliveryError{Code: "timeout", Uncertain: true}
	}
	return &DeliveryError{Code: "transport_ambiguous", Uncertain: true}
}

// Refuse is the shadow-mode transport: nothing leaves the process.
type Refuse struct{}

// ErrShadow is returned by Refuse.
var ErrShadow = &DeliveryError{Code: "shadow_mode"}

func (Refuse) Post(context.Context, Endpoint, string, map[string]any) error { return ErrShadow }
