package infra

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// B2-R06: every identity form is redacted, in values and in map keys, with
// stable tokens; ids, timestamps and counters are kept.
func TestRedactAllIdentityForms(t *testing.T) {
	key := []byte("k")
	in := map[string]any{
		"v4":       "192.0.2.1",
		"v4zero":   "192.000.002.001",
		"in_text":  "target 198.51.100.7:9116 down",
		"v6":       "2001:db8::1",
		"v6full":   "2001:0db8:0000:0000:0000:0000:0000:0002",
		"v6mapped": "::ffff:203.0.113.9",
		"mac":      "AA:BB:CC:DD:EE:FF",
		"machy":    "aa-bb-cc-dd-ee-01",
		"macdot":   "aabb.ccdd.ee02",
		"macbare":  "aabbccddee03",
		"keys":     map[string]any{"192.0.2.66": 1, "aa:bb:cc:dd:ee:04": 2},
		"list":     []any{"203.0.113.10", map[string]any{"x": "fe80::1%eth0"}},
		"line_id":  "wan:aabbccddee05",
		"at":       "2026-11-20T11:00:00.000000000Z",
		"version":  "1.2.3.4-rc",
		"count":    123456789012,
	}
	body, _ := json.Marshal(in)
	out, err := Redact(body, key)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, leak := range []string{"192.0.2", "192.000", "198.51.100", "2001:db8", "2001:0db8", "203.0.113", "aa:bb", "AA:BB", "aa-bb",
		"aabb.ccdd", "aabbccddee03", "fe80"} {
		if strings.Contains(s, leak) {
			t.Errorf("leak %q in %s", leak, s)
		}
	}
	var got map[string]any
	json.Unmarshal(out, &got)
	if got["v4"] != got["v4zero"] || got["v4"] == got["v6"] || !strings.HasPrefix(got["mac"].(string), "mac-") || got["mac"] == got["machy"] {
		t.Errorf("tokens: %v", got)
	}
	if got["at"] != in["at"] || got["count"].(float64) != 123456789012 || got["line_id"] != "wan:aabbccddee05" {
		t.Errorf("non-identity values changed: %v", got)
	}
	// Same input, same token; another key, another token.
	again, _ := Redact(body, key)
	other, _ := Redact(body, []byte("other"))
	if string(again) != s || string(other) == s {
		t.Error("tokens not stable per key")
	}
	if regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}\b`).MatchString(strings.ReplaceAll(s, `"1.2.3.4-rc"`, "")) {
		t.Errorf("dotted quad left: %s", s)
	}
}

// The fast path never skips a string holding an identity form.
func TestRedactFastPathKeepsCoverage(t *testing.T) {
	for _, s := range []string{"192.0.2.1", "2001:db8::1", "aa-bb-cc-dd-ee-ff", "aabb.ccdd.eeff", "xaabbccddeeffx", "aabbccddeeff",
		"2026-11-20T11:00:00.000000000Z 192.0.2.1"} {
		if !mayHoldIdentity(s) {
			t.Errorf("fast path skips %q", s)
		}
	}
	for _, s := range []string{"2026-11-20T11:00:00.000000000Z", "healthy", "wan_line"} {
		if mayHoldIdentity(s) {
			t.Errorf("fast path scans %q", s)
		}
	}
}
