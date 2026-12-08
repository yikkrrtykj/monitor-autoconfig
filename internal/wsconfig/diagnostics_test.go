package wsconfig_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// V2.0-D F01: the diagnostics section (DHCP source, iPerf servers) is part
// of the aggregate: secrets sealed, pre-flight validated, nothing reloaded.
func TestDiagnosticsSectionSecretsAndPreflight(t *testing.T) {
	f := newFx(t)
	good := body(t, func(m map[string]any) {
		m["diagnostics"] = map[string]any{
			"dhcp": map[string]any{"kind": "cisco_telnet", "address": "192.0.2.10", "port": 23, "username": "admin",
				"password": map[string]any{"$secret": map[string]any{"value": "dhcp-PLAINTEXT"}}},
			"iperf": map[string]any{"enabled": true, "servers": []any{map[string]any{"label": "HK", "server": "speedtest.hkg12.hk.leaseweb.net", "ports": "5201-5210"}}},
		}
	})
	d, pf := f.draftAndPreflight(t, good)
	if !pf.OK {
		t.Fatalf("good diagnostics: %+v", pf)
	}
	raw, _ := json.Marshal(d)
	if strings.Contains(string(raw), "PLAINTEXT") {
		t.Fatal("dhcp password leaked")
	}
	_, sealed, _ := f.loadDraftSealed(t, d.ID)
	v, ok, err := wsconfig.OpenField(testSealer{}, "ev", "/diagnostics/dhcp/password", sealed.Diagnostics.DHCP.Password)
	if err != nil || !ok || v != "dhcp-PLAINTEXT" {
		t.Fatalf("open: %q %v %v", v, ok, err)
	}
	if _, ok, err := wsconfig.OpenField(testSealer{}, "ev", "/diagnostics/dhcp/enable_password", sealed.Diagnostics.DHCP.EnablePassword); ok || err != nil {
		t.Fatalf("unset field: %v %v", ok, err)
	}
	// A plaintext value in place of a sealed one is never used.
	if _, _, err := wsconfig.OpenField(testSealer{}, "ev", "/x", json.RawMessage(`"plain"`)); err == nil {
		t.Fatal("plaintext accepted as a secret")
	}
	// The impact names no runtime module (read on request).
	if len(pf.Impact.Modules) != 0 {
		t.Fatalf("modules: %v", pf.Impact.Modules)
	}

	bad := body(t, func(m map[string]any) {
		m["diagnostics"] = map[string]any{
			"dhcp":  map[string]any{"kind": "cisco_telnet", "address": "core-switch", "username": "a\nb"},
			"iperf": map[string]any{"enabled": true, "servers": []any{map[string]any{"server": "10.0.0.1", "ports": "1-99"}}},
		}
	})
	_, pf = f.draftAndPreflight(t, bad)
	if pf.OK {
		t.Fatal("bad diagnostics passed")
	}
	got := map[string]bool{}
	for _, c := range pf.Checks {
		got[c.Reason] = true
	}
	for _, want := range []string{"dhcp_address_invalid", "dhcp_username_invalid", "iperf_server_ports_invalid", "iperf_server_internal"} {
		if !got[want] {
			t.Fatalf("missing %s in %+v", want, pf.Checks)
		}
	}
	_ = context.Background()
}

func TestDiagnosticsCiscoSSHSecretsPreflightAndDiff(t *testing.T) {
	f := newFx(t)
	hostKey := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
	good := body(t, func(m map[string]any) {
		m["diagnostics"] = map[string]any{
			"dhcp": map[string]any{
				"kind":         "cisco_ssh",
				"address":      "core-switch.example.net",
				"port":         22,
				"username":     "netops",
				"password":     map[string]any{"$secret": map[string]any{"value": "ssh-PLAINTEXT"}},
				"ssh_host_key": hostKey,
			},
			"iperf": map[string]any{"enabled": false},
		}
	})
	d, pf := f.draftAndPreflight(t, good)
	if !pf.OK {
		t.Fatalf("good cisco_ssh preflight failed: %+v", pf)
	}
	for _, c := range pf.Checks {
		if c.ID == "diagnostics.dhcp" && c.Status != wsconfig.CheckPass {
			t.Fatalf("expected clean pass check for complete cisco_ssh, got %+v", c)
		}
	}
	raw, _ := json.Marshal(d)
	if strings.Contains(string(raw), "PLAINTEXT") {
		t.Fatal("cisco_ssh password leaked in draft view")
	}
	_, sealed, _ := f.loadDraftSealed(t, d.ID)
	v, ok, err := wsconfig.OpenField(testSealer{}, "ev", "/diagnostics/dhcp/password", sealed.Diagnostics.DHCP.Password)
	if err != nil || !ok || v != "ssh-PLAINTEXT" {
		t.Fatalf("open password: %q %v %v", v, ok, err)
	}
	if sealed.Diagnostics.DHCP.SSHHostKey != hostKey {
		t.Fatalf("host key not preserved: %q", sealed.Diagnostics.DHCP.SSHHostKey)
	}

	// Missing password, missing host key, and legacy algorithm opt-in emit non-blocking warnings.
	warnBody := body(t, func(m map[string]any) {
		m["diagnostics"] = map[string]any{
			"dhcp": map[string]any{
				"kind":                  "cisco_ssh",
				"address":               "192.0.2.20",
				"username":              "netops",
				"ssh_legacy_algorithms": true,
			},
			"iperf": map[string]any{"enabled": false},
		}
	})
	_, pfWarn := f.draftAndPreflight(t, warnBody)
	if !pfWarn.OK {
		t.Fatalf("cisco_ssh warnings should not fail preflight: %+v", pfWarn)
	}
	seenWarn := map[string]bool{}
	for _, c := range pfWarn.Checks {
		if c.ID == "diagnostics.dhcp" && c.Status == wsconfig.CheckWarn {
			seenWarn[c.Reason] = true
		}
	}
	for _, want := range []string{"dhcp_password_not_set", "dhcp_host_key_untrusted", "dhcp_ssh_legacy_algorithms_enabled"} {
		if !seenWarn[want] {
			t.Fatalf("missing warning %s in %+v", want, pfWarn.Checks)
		}
	}

	// Missing username and invalid SSH host key fail preflight.
	bad := body(t, func(m map[string]any) {
		m["diagnostics"] = map[string]any{
			"dhcp": map[string]any{
				"kind":         "cisco_ssh",
				"address":      "bad host",
				"username":     "",
				"ssh_host_key": "not-a-valid-key",
			},
			"iperf": map[string]any{"enabled": false},
		}
	})
	_, pfBad := f.draftAndPreflight(t, bad)
	if pfBad.OK {
		t.Fatal("bad cisco_ssh passed preflight")
	}
	seenBad := map[string]bool{}
	for _, c := range pfBad.Checks {
		seenBad[c.Reason] = true
	}
	for _, want := range []string{"dhcp_address_invalid", "dhcp_username_required", "dhcp_host_key_invalid"} {
		if !seenBad[want] {
			t.Fatalf("missing failure %s in %+v", want, pfBad.Checks)
		}
	}
}
