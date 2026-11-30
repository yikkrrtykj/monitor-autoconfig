package logging

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestSensitiveValuesAreRedactedAtEveryLevel(t *testing.T) {
	var buf bytes.Buffer
	logger := New(&buf, slog.LevelDebug)
	logger.Info("event", "password", "hunter2hunter2", "snmp_community", "private-comm",
		slog.Group("request", "Authorization", "Bearer abc.def", "session_token", "tok123"), "device", "core-1")
	out := buf.String()
	for _, secret := range []string{"hunter2hunter2", "private-comm", "abc.def", "tok123"} {
		if strings.Contains(out, secret) {
			t.Fatalf("secret %q logged: %s", secret, out)
		}
	}
	if !strings.Contains(out, `"device":"core-1"`) || strings.Count(out, Redacted) != 4 {
		t.Fatalf("redaction wrong: %s", out)
	}
}
