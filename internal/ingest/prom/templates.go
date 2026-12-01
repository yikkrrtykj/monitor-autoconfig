package prom

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
)

// Scope is what a template is bound to.
type Scope string

const (
	ScopeDevice Scope = "device"
	ScopePort   Scope = "port"
)

// LabelContract names the labels that carry trusted identity in the
// scraped series (configurable: raw metrics carry no Workspace label).
type LabelContract struct {
	Target  string // label holding the device management address, e.g. instance
	IfIndex string // label holding ifIndex
}

// Expression is one named PromQL expression of a template. Metric names
// are fixed; %s is replaced by the generated selector body and %d by the
// range window in seconds.
type Expression struct {
	Name   string
	Metric string
	Format string
	// Unit and Kind describe the values ("bits_per_second", gauge/rate).
	Unit string
}

// Template is a server-defined query. Users choose a template and a
// subject; they never send PromQL or label matchers.
type Template struct {
	Name        string
	Description string
	Scope       Scope
	Action      auth.Action
	// FixedLabels are extra exact matchers (e.g. job) from the contract.
	FixedLabels map[string]string
	Expressions []Expression
	// Window is the rate window; it must cover at least two scrapes.
	Window time.Duration
	// Recorded marks templates served from Recording Rules.
	Recorded bool
}

// metricName is the allowlist pattern for metric names in templates; every
// template metric must also be listed in AllowedMetrics.
var metricName = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)

// AllowedMetrics is the metric allowlist (B0-4). Templates may only read
// these; Recording Rule outputs follow the monitor_v2:<subject>:<op>
// naming contract (deploy/v2/prometheus/monitor-v2.rules.yml).
var AllowedMetrics = map[string]bool{
	"ifHCInOctets": true, "ifHCOutOctets": true, "ifInErrors": true, "ifOutErrors": true, "up": true,
	"monitor_v2:interface_in_bits:rate5m": true, "monitor_v2:interface_out_bits:rate5m": true,
}

// Templates are the representative B0 templates. WAN, HA, Tunnel, SVI,
// Ping, DNS and player adapters belong to the formal B stage.
var Templates = map[string]Template{
	"interface_traffic": {Name: "interface_traffic", Description: "interface throughput (bits/s) from 64-bit IF-MIB counters",
		Scope: ScopePort, Action: auth.ActionMetricsRead, Window: 5 * time.Minute, Expressions: []Expression{
			{Name: "in", Metric: "ifHCInOctets", Format: "rate(ifHCInOctets{%s}[%ds]) * 8", Unit: "bits_per_second"},
			{Name: "out", Metric: "ifHCOutOctets", Format: "rate(ifHCOutOctets{%s}[%ds]) * 8", Unit: "bits_per_second"},
		}},
	"interface_errors": {Name: "interface_errors", Description: "interface error rate (errors/s)",
		Scope: ScopePort, Action: auth.ActionMetricsRead, Window: 5 * time.Minute, Expressions: []Expression{
			{Name: "in", Metric: "ifInErrors", Format: "rate(ifInErrors{%s}[%ds])", Unit: "errors_per_second"},
			{Name: "out", Metric: "ifOutErrors", Format: "rate(ifOutErrors{%s}[%ds])", Unit: "errors_per_second"},
		}},
	"device_scrape_up": {Name: "device_scrape_up", Description: "SNMP scrape success of the device (1 up, 0 down)",
		Scope: ScopeDevice, Action: auth.ActionMetricsRead, FixedLabels: map[string]string{"job": "snmp"}, Expressions: []Expression{
			{Name: "up", Metric: "up", Format: "up{%s}", Unit: "boolean"},
		}},
	"interface_traffic_recorded": {Name: "interface_traffic_recorded", Description: "interface throughput from Recording Rules (5m rate)",
		Scope: ScopePort, Action: auth.ActionMetricsRead, Recorded: true, Window: 5 * time.Minute, Expressions: []Expression{
			{Name: "in", Metric: "monitor_v2:interface_in_bits:rate5m", Format: "monitor_v2:interface_in_bits:rate5m{%s}", Unit: "bits_per_second"},
			{Name: "out", Metric: "monitor_v2:interface_out_bits:rate5m", Format: "monitor_v2:interface_out_bits:rate5m{%s}", Unit: "bits_per_second"},
		}},
}

// TemplateNames lists the templates (stable order).
func TemplateNames() []string {
	out := make([]string, 0, len(Templates))
	for name := range Templates {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// escapeLabelValue quotes v as a PromQL string literal. Values come from
// validated bindings (IP addresses, integers); escaping is defence in depth.
func escapeLabelValue(v string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range v {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// selector builds the exact-match selector body for one segment. Only
// label names from the contract and the template's fixed labels appear.
func selector(t Template, labels LabelContract, seg Segment) string {
	matchers := map[string]string{labels.Target: seg.Target}
	if t.Scope == ScopePort {
		matchers[labels.IfIndex] = strconv.Itoa(seg.IfIndex)
	}
	for k, v := range t.FixedLabels {
		matchers[k] = v
	}
	keys := make([]string, 0, len(matchers))
	for k := range matchers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+escapeLabelValue(matchers[k]))
	}
	return strings.Join(parts, ",")
}

// promQL renders expression e of t for one segment.
func promQL(t Template, e Expression, labels LabelContract, seg Segment) string {
	sel := selector(t, labels, seg)
	if strings.Count(e.Format, "%") == 2 {
		return fmt.Sprintf(e.Format, sel, int(t.Window/time.Second))
	}
	return fmt.Sprintf(e.Format, sel)
}

// validateTemplates checks the static template table (tests and startup).
func validateTemplates() error {
	for name, t := range Templates {
		if t.Name != name || len(t.Expressions) == 0 || t.Action == "" {
			return fmt.Errorf("template %s is incomplete", name)
		}
		for _, e := range t.Expressions {
			if !AllowedMetrics[e.Metric] || !metricName.MatchString(e.Metric) || !strings.Contains(e.Format, e.Metric+"{%s}") {
				return fmt.Errorf("template %s uses a metric outside the allowlist or without the selector", name)
			}
		}
	}
	return nil
}
