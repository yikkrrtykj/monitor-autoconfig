package prom

import (
	"testing"
)

func TestB1TemplateLabels(t *testing.T) {
	c := LabelContract{Target: "instance", IfIndex: "ifIndex"}
	cases := map[string]string{
		"icmp_core":                  `probe_success{job="infra-core-ping",target_ip="192.0.2.10"}`,
		"icmp_fw_unit":               `probe_success{job="infra-fw-unit-ping",target_ip="192.0.2.10"}`,
		"switch_uptime_raw":          `sysUpTime{job="infra-switch-snmp",target_ip="192.0.2.10"}`,
		"switch_port_traffic":        `rate(ifHCInOctets{ifIndex="7",job="infra-switch-ifmib",target_ip="192.0.2.10"}[120s]) * 8`,
		"firewall_interface_traffic": `rate(ifHCInOctets{ifIndex="7",instance="192.0.2.10",job="firewall-snmp"}[60s]) * 8`,
	}
	for name, want := range cases {
		tpl := Templates[name]
		if got := promQL(tpl, tpl.Expressions[0], c, Segment{Target: "192.0.2.10", IfIndex: 7}); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
	// Raw counter expressions keep the raw value (no rate, no fill).
	tpl := Templates["switch_port_traffic"]
	if got := promQL(tpl, tpl.Expressions[2], c, Segment{Target: "192.0.2.10", IfIndex: 7}); got != `ifHCInOctets{ifIndex="7",job="infra-switch-ifmib",target_ip="192.0.2.10"}` {
		t.Fatal(got)
	}
}

func TestB1TemplateValidation(t *testing.T) {
	saved := Templates
	defer func() { Templates = saved }()
	bad := map[string]Template{
		// An application probe job must not be bound by a probe template.
		"app": func() Template { x := icmpTemplate("app", "app-http", "x"); return x }(),
		// probe metrics without a probe declaration.
		"noprobe": func() Template { x := icmpTemplate("noprobe", "infra-core-ping", "x"); x.Probe = ""; return x }(),
		// http prober declared.
		"http": func() Template { x := icmpTemplate("http", "infra-core-ping", "x"); x.Probe = "http"; return x }(),
		// identity from file_sd metadata.
		"display": func() Template {
			x := icmpTemplate("display", "infra-core-ping", "x")
			x.TargetLabel = "display_name"
			return x
		}(),
	}
	for name, tpl := range bad {
		Templates = map[string]Template{name: tpl}
		if err := validateTemplates(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	Templates = saved
	if err := validateTemplates(); err != nil {
		t.Fatal(err)
	}
}
