package infra

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
)

// Management addresses (IPv4) and MAC addresses are identity values
// (inventory.identity_values). For readers without that right every
// occurrence in any string value of the snapshot, IDs and anomaly codes
// included, is replaced by a keyed digest: stable within the process (the
// same address maps to the same token, so the view stays consistent) and
// not reversible without the key, which never leaves the process.
var (
	ipv4Pattern = regexp.MustCompile(`\b(?:25[0-5]|2[0-4]\d|1?\d?\d)(?:\.(?:25[0-5]|2[0-4]\d|1?\d?\d)){3}\b`)
	macPattern  = regexp.MustCompile(`(?i)\b[0-9a-f]{2}(?:[:-][0-9a-f]{2}){5}\b`)
)

func redactString(s string, key []byte) string {
	sub := func(prefix string) func(string) string {
		return func(m string) string {
			h := hmac.New(sha256.New, key)
			h.Write([]byte(m))
			return prefix + hex.EncodeToString(h.Sum(nil)[:6])
		}
	}
	s = macPattern.ReplaceAllStringFunc(s, sub("mac-"))
	return ipv4Pattern.ReplaceAllStringFunc(s, sub("addr-"))
}

func redactValue(v any, key []byte) any {
	switch t := v.(type) {
	case string:
		return redactString(t, key)
	case []any:
		for i := range t {
			t[i] = redactValue(t[i], key)
		}
		return t
	case map[string]any:
		for k, x := range t {
			t[k] = redactValue(x, key)
		}
		return t
	}
	return v
}

// Redact returns body with every address replaced.
func Redact(body []byte, key []byte) ([]byte, error) {
	var tree any
	if err := json.Unmarshal(body, &tree); err != nil {
		return nil, err
	}
	return json.Marshal(redactValue(tree, key))
}
