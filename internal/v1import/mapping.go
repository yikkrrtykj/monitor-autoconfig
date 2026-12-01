package v1import

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/logging"
)

// Status classifies how one V1 configuration path is handled (F-06). Every
// path present in a V1 config receives exactly one status; nothing is
// dropped without a report entry.
type Status string

const (
	StatusMigrated          Status = "MIGRATED"
	StatusTransformed       Status = "TRANSFORMED"
	StatusDeferred          Status = "DEFERRED"
	StatusRetired           Status = "RETIRED"
	StatusSensitiveExcluded Status = "SENSITIVE_EXCLUDED"
	StatusUnsupported       Status = "UNSUPPORTED"
	StatusInvalid           Status = "INVALID"
)

// V2.0 batches that pick up deferred configuration (MASTER-ROADMAP "V2.0 批次").
const (
	PhaseB   = "V2.0-B" // collection, snapshots, ISP/WAN/HA, B/C traffic, Ping/DNS, players
	PhaseC   = "V2.0-C" // Workspace configuration writes, identity confirmation, import switch-over
	PhaseD   = "V2.0-D" // Prototype Gate pages and bigscreen
	PhaseE   = "V2.0-E" // notifications, deployment/upgrade/rollback, Grafana, shadow run
	PhaseV21 = "V2.1"   // passive events (Syslog/Trap) and syslog-derived alerts
)

type rule struct {
	status Status
	phase  string
	retain bool // non-sensitive value kept in the import record
	note   string
}

// mappingVersion versions the table below (reviewed contract change).
const mappingVersion = 1

// rules covers every path V1 platform_config reads (validate_config,
// render_env, normalize_config) plus traffic (traffic_bc). Item keys of
// lists use "[]".
var rules = map[string]rule{
	"schema_version": {StatusTransformed, "", false, "checked; V2 Workspace config has its own schema version"},

	"event.name":           {StatusMigrated, "", false, "settings.event_name"},
	"event.default_layout": {StatusTransformed, "", false, "settings.stage_layout + frozen physical stage order"},
	"event.team_orders":    {StatusDeferred, PhaseD, true, "team display order for bigscreen pages"},

	"networks.player_vlan":                {StatusDeferred, PhaseB, true, "player latency collection"},
	"networks.player_subnets":             {StatusDeferred, PhaseB, true, "player latency collection"},
	"networks.player_gateways":            {StatusDeferred, PhaseB, true, "player gateway checks"},
	"networks.wireless_vlan":              {StatusDeferred, PhaseB, true, "wireless player seats (kept capability)"},
	"networks.wireless_subnets":           {StatusDeferred, PhaseB, true, "wireless player seats (kept capability)"},
	"networks.switch_management_ranges":   {StatusDeferred, PhaseB, true, "switch discovery ranges"},
	"networks.firewall_management_ranges": {StatusDeferred, PhaseB, true, "firewall discovery ranges"},

	"snmp.community":          {StatusSensitiveExcluded, PhaseB, false, "credential; re-enter in V2 credential store"},
	"snmp.firewall_community": {StatusSensitiveExcluded, PhaseB, false, "credential; re-enter in V2 credential store"},

	"topology.data_source":               {StatusDeferred, PhaseB, true, "V1 LibreNMS/hybrid selector; V2 collection contract replaces it"},
	"topology.poll_max_age_seconds":      {StatusDeferred, PhaseB, true, "collection freshness budget"},
	"topology.discovery_max_age_seconds": {StatusDeferred, PhaseB, true, "discovery freshness budget"},

	"devices.core":                   {StatusTransformed, "", false, "device seed (weak evidence); identity comes from collection"},
	"devices.core.ip":                {StatusTransformed, "", false, "device seed address"},
	"devices.core.name":              {StatusTransformed, "", false, "device seed name"},
	"devices.firewall":               {StatusTransformed, "", false, "device seed (weak evidence)"},
	"devices.firewall.ip":            {StatusTransformed, "", false, "device seed address"},
	"devices.firewall.name":          {StatusTransformed, "", false, "device seed name"},
	"devices.firewall.snmp":          {StatusDeferred, PhaseB, true, "HA SNMP addresses (not a credential)"},
	"devices.firewall.unit_snmp":     {StatusDeferred, PhaseB, true, "HA physical member addresses"},
	"devices.stage_switches":         {StatusTransformed, "", false, "device seeds"},
	"devices.stage_switches[].ip":    {StatusTransformed, "", false, "device seed address"},
	"devices.stage_switches[].name":  {StatusTransformed, "", false, "device seed name"},
	"devices.access_switches":        {StatusTransformed, "", false, "device seeds"},
	"devices.access_switches[].ip":   {StatusTransformed, "", false, "device seed address"},
	"devices.access_switches[].name": {StatusTransformed, "", false, "device seed name"},
	"devices.servers":                {StatusTransformed, "", false, "device seeds"},
	"devices.servers[].ip":           {StatusTransformed, "", false, "device seed address"},
	"devices.servers[].name":         {StatusTransformed, "", false, "device seed name"},
	"devices.switches":               {StatusTransformed, "", false, "legacy alias of stage_switches (V1 normalize_config)"},
	"devices.switches[].ip":          {StatusTransformed, "", false, "device seed address"},
	"devices.switches[].name":        {StatusTransformed, "", false, "device seed name"},

	"isp.auto_discovery":         {StatusDeferred, PhaseB, true, "ISP/WAN discovery"},
	"isp.wan_if_filter":          {StatusDeferred, PhaseB, true, "ISP/WAN discovery"},
	"isp.max_bandwidth_mbps":     {StatusDeferred, PhaseB, true, "ISP utilisation"},
	"isp.saturation_percent":     {StatusDeferred, PhaseB, true, "ISP saturation alert"},
	"isp.down_for_seconds":       {StatusDeferred, PhaseB, true, "ISP down alert"},
	"isp.links":                  {StatusDeferred, PhaseB, true, "configured ISP links"},
	"isp.links[].name":           {StatusDeferred, PhaseB, true, "ISP link"},
	"isp.links[].ip":             {StatusDeferred, PhaseB, true, "ISP link"},
	"isp.links[].ping":           {StatusDeferred, PhaseB, true, "ISP probe target"},
	"isp.links[].target":         {StatusDeferred, PhaseB, true, "ISP probe target"},
	"isp.links[].level":          {StatusDeferred, PhaseB, true, "ISP link level"},
	"isp.links[].bandwidth_mbps": {StatusDeferred, PhaseB, true, "ISP link bandwidth"},

	"unifi.enabled":        {StatusTransformed, "", false, "wireless boundary report (kept capability)"},
	"unifi.sites":          {StatusTransformed, "", false, "wireless boundary report (kept capability)"},
	"unifi.controller_url": {StatusDeferred, PhaseB, true, "Unpoller target"},
	"unifi.verify_ssl":     {StatusDeferred, PhaseB, true, "Unpoller TLS setting"},
	"unifi.user":           {StatusSensitiveExcluded, PhaseB, false, "controller account; re-enter in V2 credential store"},
	"unifi.password":       {StatusSensitiveExcluded, PhaseB, false, "credential; re-enter in V2 credential store"},

	"alerts.feishu_robot_token":      {StatusSensitiveExcluded, PhaseE, false, "credential"},
	"alerts.feishu_app_secret":       {StatusSensitiveExcluded, PhaseE, false, "credential"},
	"alerts.feishu_app_id":           {StatusSensitiveExcluded, PhaseE, false, "notification identifier; re-enter in V2 notify config"},
	"alerts.feishu_chat_id":          {StatusSensitiveExcluded, PhaseE, false, "notification identifier; re-enter in V2 notify config"},
	"alerts.cpu_alert_percent":       {StatusDeferred, PhaseE, true, "alert threshold"},
	"alerts.memory_alert_percent":    {StatusDeferred, PhaseE, true, "alert threshold"},
	"alerts.syslog_alert_types":      {StatusDeferred, PhaseV21, true, "passive events (V2.1)"},
	"alerts.gateway_macs":            {StatusDeferred, PhaseV21, true, "MAC flap detection (V2.1)"},
	"alerts.gateway_uplink_ports":    {StatusDeferred, PhaseV21, true, "MAC flap detection (V2.1)"},
	"alerts.mac_flap_window_seconds": {StatusDeferred, PhaseV21, true, "MAC flap detection (V2.1)"},
	"alerts.mac_flap_threshold":      {StatusDeferred, PhaseV21, true, "MAC flap detection (V2.1)"},

	"security.grafana_anonymous": {StatusDeferred, PhaseE, true, "Grafana deployment setting; V2 bigscreen uses kiosk credentials"},

	"traffic.tunnels":                    {StatusMigrated, "", false, "settings.remote_ob"},
	"traffic.tunnels[].name":             {StatusMigrated, "", false, "mapping name"},
	"traffic.tunnels[].instance":         {StatusMigrated, "", false, "mapping target"},
	"traffic.tunnels[].if_name":          {StatusMigrated, "", false, "mapping interface"},
	"traffic.tunnels[].egress_isp":       {StatusMigrated, "", false, "configured label, never a measured egress"},
	"traffic.business_vlans":             {StatusMigrated, "", false, "settings.business_vlan"},
	"traffic.business_vlans[].name":      {StatusMigrated, "", false, "mapping name"},
	"traffic.business_vlans[].target_ip": {StatusMigrated, "", false, "mapping target"},
	"traffic.business_vlans[].vlan":      {StatusTransformed, "", false, "mapping interface VlanN"},
}

// sections are mapping containers whose own entry is implied by children.
var sections = map[string]bool{"event": true, "networks": true, "snmp": true, "topology": true, "devices": true,
	"isp": true, "unifi": true, "alerts": true, "security": true, "traffic": true}

// opaque paths are retained as a whole (their keys are data, not schema).
var opaque = map[string]bool{"event.team_orders": true}

var indexPattern = regexp.MustCompile(`\[\d+\]`)

// Entry is one row of the migration report. Values of sensitive paths are
// never included.
type Entry struct {
	Path     string `json:"path"`
	Status   Status `json:"status"`
	Phase    string `json:"phase,omitempty"`
	Retained bool   `json:"retained,omitempty"`
	Count    int    `json:"count,omitempty"`
	Note     string `json:"note"`
}

// classify walks the parsed V1 document and returns one report entry per
// distinct path (list items folded with a count) and the retained values of
// deferred, non-sensitive paths.
func classify(doc map[string]any) ([]Entry, map[string]any) {
	entries := map[string]*Entry{}
	retained := map[string]any{}
	var walk func(path string, value any)
	add := func(path string, value any) {
		generic := indexPattern.ReplaceAllString(path, "[]")
		r, known := rules[generic]
		last := generic[strings.LastIndexAny(generic, ".]")+1:]
		switch {
		case logging.IsSensitiveKey(last) && (!known || r.status != StatusSensitiveExcluded):
			// Backstop: any credential-looking key is excluded even if unmapped.
			r = rule{status: StatusSensitiveExcluded, note: "credential-looking key; not imported"}
		case !known:
			r = rule{status: StatusUnsupported, note: "not part of the V1 configuration contract; review manually"}
		}
		e := entries[generic]
		if e == nil {
			e = &Entry{Path: generic, Status: r.status, Phase: r.phase, Note: r.note}
			entries[generic] = e
		}
		e.Count++
		if r.retain && r.status == StatusDeferred {
			e.Retained = true
			if _, isMap := value.(map[string]any); !isMap || opaque[generic] {
				retained[path] = value
			}
		}
	}
	walk = func(path string, value any) {
		switch v := value.(type) {
		case map[string]any:
			if opaque[indexPattern.ReplaceAllString(path, "[]")] {
				add(path, v)
				return
			}
			if path != "" && !sections[path] {
				add(path, nil)
			}
			keys := make([]string, 0, len(v))
			for k := range v {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				child := k
				if path != "" {
					child = path + "." + k
				}
				walk(child, v[k])
			}
		case []any:
			add(path, nil)
			if r := rules[indexPattern.ReplaceAllString(path, "[]")]; r.retain {
				retained[path] = v
			}
			for i, item := range v {
				if m, ok := item.(map[string]any); !ok {
					// Scalar list items are covered by the list entry.
					continue
				} else {
					keys := make([]string, 0, len(m))
					for k := range m {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					for _, k := range keys {
						walk(fmt.Sprintf("%s[%d].%s", path, i, k), m[k])
					}
				}
			}
		default:
			add(path, value)
		}
	}
	walk("", doc)
	out := make([]Entry, 0, len(entries))
	for _, e := range entries {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	// Retained values of list items are covered by the list itself.
	for path := range retained {
		if strings.Contains(path, "[") && strings.Contains(path, "].") {
			delete(retained, path)
		}
	}
	return out, retained
}

// Number renders an imported numeric value exactly (tests, reports).
func Number(v any) string {
	switch t := v.(type) {
	case json.Number:
		return t.String()
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}
