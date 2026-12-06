package infra

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

// Management addresses (IPv4, IPv6) and MAC addresses are identity values
// (inventory.identity_values). For readers without that right every
// occurrence in any string of the snapshot — values at any depth, object
// keys, IDs, anomaly codes and free text — is replaced by a keyed digest:
// stable within the process (the same address maps to the same token, so
// the view stays consistent) and not reversible without the key, which
// never leaves the process (B2-R06).
//
// Forms covered: dotted IPv4 (leading zeros included, every octet <= 255),
// IPv6 in any textual form (validated by netip, embedded IPv4 included),
// MAC as six colon or hyphen separated pairs, Cisco dotted triples
// (aabb.ccdd.eeff) and bare 12 hex digits. A bare 12-hex token in the
// value of an ID key (*_id, id) is an identifier, not a MAC, and is kept.
var (
	ipv4Pattern    = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)
	ipv6Candidate  = regexp.MustCompile(`(?i)[0-9a-f]{0,4}(?::[0-9a-f]{0,4}){2,7}(?:(?::|\b)\d{1,3}(?:\.\d{1,3}){3})?`)
	macPattern     = regexp.MustCompile(`(?i)\b[0-9a-f]{2}(?:[:-][0-9a-f]{2}){5}\b`)
	macDotted      = regexp.MustCompile(`(?i)\b[0-9a-f]{4}\.[0-9a-f]{4}\.[0-9a-f]{4}\b`)
	macBarePattern = regexp.MustCompile(`(?i)\b[0-9a-f]{12}\b`)
)

func token(prefix, m string, key []byte) string {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(m))
	return prefix + hex.EncodeToString(h.Sum(nil)[:6])
}

func validIPv4(m string) bool {
	for _, p := range strings.Split(m, ".") {
		n, err := strconv.Atoi(p)
		if err != nil || n > 255 {
			return false
		}
	}
	return true
}

// isStamp reports a fixed-width timestamp (timefmt: 2006-01-02T15:04:05.000000000Z).
func isStamp(s string) bool {
	if len(s) != 30 || s[4] != '-' || s[7] != '-' || s[10] != 'T' || s[13] != ':' || s[16] != ':' || s[19] != '.' || s[29] != 'Z' {
		return false
	}
	for i, c := range s {
		switch i {
		case 4, 7, 10, 13, 16, 19, 29:
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// mayHoldIdentity is a cheap pre-check: every covered form has a ':' or
// '.' or '-' separator, or 12 hex digits in a row.
func mayHoldIdentity(s string) bool {
	if isStamp(s) {
		return false
	}
	if strings.ContainsAny(s, ":.-") {
		return true
	}
	run := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' {
			if run++; run >= 12 {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

func redactString(s string, key []byte, idKey bool) string {
	if !mayHoldIdentity(s) {
		return s
	}
	s = ipv6Candidate.ReplaceAllStringFunc(s, func(m string) string {
		if strings.Count(m, ":") < 2 {
			return m
		}
		if a, err := netip.ParseAddr(m); err == nil && a.Is6() {
			return token("addr-", strings.ToLower(a.String()), key)
		}
		return m
	})
	s = macPattern.ReplaceAllStringFunc(s, func(m string) string { return token("mac-", normalizeMAC(m), key) })
	s = macDotted.ReplaceAllStringFunc(s, func(m string) string { return token("mac-", normalizeMAC(m), key) })
	s = ipv4Pattern.ReplaceAllStringFunc(s, func(m string) string {
		if !validIPv4(m) {
			return m
		}
		if a, ok := ipv4(stripZeros(m)); ok {
			return token("addr-", a, key)
		}
		return token("addr-", m, key)
	})
	if !idKey {
		s = macBarePattern.ReplaceAllStringFunc(s, func(m string) string {
			if n := normalizeMAC(m); n != "" {
				return token("mac-", n, key)
			}
			return m
		})
	}
	return s
}

// stripZeros turns 010.001.002.003 into 10.1.2.3 (one token per address
// whatever its spelling).
func stripZeros(m string) string {
	parts := strings.Split(m, ".")
	for i, p := range parts {
		n, _ := strconv.Atoi(p)
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ".")
}

func isIDKey(k string) bool { return k == "id" || strings.HasSuffix(k, "_id") }

func redactValue(v any, key []byte, idKey bool) any {
	switch t := v.(type) {
	case string:
		return redactString(t, key, idKey)
	case []any:
		for i := range t {
			t[i] = redactValue(t[i], key, idKey)
		}
		return t
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[redactString(k, key, false)] = redactValue(x, key, isIDKey(k))
		}
		return out
	}
	return v
}

// Redact returns body with every address replaced.
func Redact(body []byte, key []byte) ([]byte, error) {
	var tree any
	if err := json.Unmarshal(body, &tree); err != nil {
		return nil, err
	}
	return json.Marshal(redactValue(tree, key, false))
}
