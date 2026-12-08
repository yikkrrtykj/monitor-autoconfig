package v1import

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/logging"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/players"
)

// Conversion statuses of the V1 -> Schema 2 aggregate conversion (C-R04).
// Every V1 source (event config path, .env key, custom Ping manifest item)
// gets exactly one.
const (
	FieldConverted     = "converted"
	FieldNeedsInput    = "needs_manual_input"
	FieldSensitive     = "sensitive_not_imported"
	FieldRetired       = "retired"
	FieldNotApplicable = "not_applicable"
	FieldConflict      = "conflict_unsupported"
)

// Credential environment names the converted collection section refers
// to. Communities are never imported: the operator provides them.
const (
	CredentialSNMP         = "v1-snmp"
	CredentialSNMPFirewall = "v1-snmp-firewall"
	CredentialEnv          = "MONITOR_V1_SNMP_COMMUNITY"
	CredentialEnvFirewall  = "MONITOR_V1_FIREWALL_SNMP_COMMUNITY"
)

// Field is one row of the conversion matrix. Target is the aggregate JSON
// pointer the value lands in. A Critical row blocks enabling the candidate
// until an Admin has applied a reviewed revision (see EnableGateTx); some
// critical rows also keep pre-flight failing until they are resolved.
type Field struct {
	Source   string `json:"source"`
	Target   string `json:"target,omitempty"`
	Status   string `json:"status"`
	Critical bool   `json:"critical,omitempty"`
	Note     string `json:"note"`
}

// CustomTarget is one V1 custom Ping target (custom-ping.json).
type CustomTarget struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Group        string   `json:"group"`
	Kind         string   `json:"kind"`
	Address      string   `json:"address"`
	PrivateCIDRs []string `json:"private_cidrs"`
	// V1Enabled is the V1 state; the candidate imports every target
	// disabled (new probe authorization needs an explicit enable).
	V1Enabled bool `json:"v1_enabled"`
}

// Conversion is the Schema 2 content built from V1. Sections are in the
// runtime formats the aggregate carries (collection, infra, monitor).
type Conversion struct {
	Collection    json.RawMessage `json:"collection,omitempty"`
	Infra         json.RawMessage `json:"infra,omitempty"`
	Monitor       json.RawMessage `json:"monitor,omitempty"`
	UnpollerURL   string          `json:"unpoller_url,omitempty"`
	Unpoller      bool            `json:"unpoller_enabled"`
	Fields        []Field         `json:"fields"`
	Blocking      int             `json:"blocking"`
	CustomTargets []CustomTarget  `json:"custom_targets"`
}

type converter struct {
	doc    map[string]any
	env    map[string]string
	hasEnv bool
	out    Conversion
	// addresses already used by a converted device (conflict detection).
	owner map[string]string
}

func (c *converter) field(source, target, status string, critical bool, note string, args ...any) {
	if len(args) > 0 {
		note = fmt.Sprintf(note, args...)
	}
	c.out.Fields = append(c.out.Fields, Field{Source: source, Target: target, Status: status, Critical: critical, Note: note})
}

// splitValues is V1 split_values: comma/newline separated strings, lists
// (recursively) and numbers.
func splitValues(v any) []string {
	var raw []string
	switch t := v.(type) {
	case nil:
		return nil
	case []any:
		for _, item := range t {
			raw = append(raw, splitValues(item)...)
		}
		return raw
	case string:
		raw = regexp.MustCompile(`[\n,]+`).Split(t, -1)
	default:
		raw = []string{str(t)}
	}
	var out []string
	for _, s := range raw {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// prefixesOf converts V1 address values (CIDR, single IPv4, last-octet
// range a.b.c.x-y) to CIDRs; anything else is returned as invalid.
func prefixesOf(values []string) (out []string, invalid []string) {
	for _, v := range values {
		if p, err := netip.ParsePrefix(v); err == nil && p.Addr().Is4() {
			out = append(out, p.Masked().String())
			continue
		}
		if a, err := netip.ParseAddr(v); err == nil && a.Is4() {
			out = append(out, a.String()+"/32")
			continue
		}
		if i := strings.LastIndex(v, "-"); i > 0 {
			start, err1 := netip.ParseAddr(v[:i])
			end, err2 := strconv.Atoi(v[i+1:])
			if err1 == nil && start.Is4() && err2 == nil && end >= int(start.As4()[3]) && end <= 255 {
				b := start.As4()
				for x := int(b[3]); x <= end; x++ {
					b[3] = byte(x)
					out = append(out, netip.AddrFrom4(b).String()+"/32")
				}
				continue
			}
		}
		invalid = append(invalid, v)
	}
	return out, invalid
}

func ipv4(s string) (string, bool) {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil || !a.Is4() {
		return "", false
	}
	return a.String(), true
}

// rawJSON encodes a runtime section; the aggregate carries sections
// without workspace_id (the Workspace is the aggregate's own).
func rawJSON(v any) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	var m map[string]json.RawMessage
	if json.Unmarshal(b.Bytes(), &m) == nil {
		delete(m, "workspace_id")
		for k, x := range m {
			if string(x) == "null" {
				delete(m, k)
			}
		}
		b.Reset()
		_ = enc.Encode(m)
	}
	return json.RawMessage(bytes.TrimSpace(b.Bytes()))
}

// device is one V1-configured device.
type device struct {
	role, name, address, field string
}

// convert builds the Schema 2 sections and the per-field matrix. It never
// fails: anything it cannot convert is a matrix row.
func convert(doc map[string]any, mapping []Entry, env map[string]string, hasEnv bool, custom []CustomTarget, customErr error) Conversion {
	c := &converter{doc: doc, env: env, hasEnv: hasEnv, owner: map[string]string{}, out: Conversion{Fields: []Field{}, CustomTargets: []CustomTarget{}}}
	devices := section(doc, "devices")
	networks := section(doc, "networks")
	isp := section(doc, "isp")
	snmpSec := section(doc, "snmp")

	// --- devices (collection targets, ICMP gateways, Ping targets) ---
	var devs []device
	addDev := func(role string, v any, field string) {
		m, ok := v.(map[string]any)
		if !ok {
			return
		}
		raw := str(m["ip"])
		if raw == "" {
			return
		}
		a, ok := ipv4(raw)
		if !ok {
			c.field(field+".ip", "", FieldNeedsInput, false, "not an IPv4 address; device not converted")
			return
		}
		if prev, dup := c.owner[a]; dup {
			c.field(field+".ip", "", FieldConflict, true, "address %s is already configured as %s; V2 polls one device per address", a, prev)
			return
		}
		c.owner[a] = field
		devs = append(devs, device{role: role, name: str(m["name"]), address: a, field: field})
	}
	addDev("core", devices["core"], "devices.core")
	stageKey := "stage_switches"
	if _, present := devices["stage_switches"]; !present {
		stageKey = "switches"
	}
	for _, g := range []struct{ key, role string }{{stageKey, "stage"}, {"access_switches", "access"}, {"servers", "server"}} {
		items, _ := devices[g.key].([]any)
		for i, item := range items {
			addDev(g.role, item, fmt.Sprintf("devices.%s[%d]", g.key, i))
		}
	}
	fw, _ := devices["firewall"].(map[string]any)
	var fwVIP, fwSNMP, fwName string
	var units []string
	if fw != nil {
		fwName = str(fw["name"])
		if raw := str(fw["ip"]); raw != "" {
			if a, ok := ipv4(raw); ok {
				fwVIP = a
			} else {
				c.field("devices.firewall.ip", "", FieldNeedsInput, true, "firewall VIP is not an IPv4 address")
			}
		}
		snmpTargets := splitValues(fw["snmp"])
		if len(snmpTargets) > 1 {
			c.field("devices.firewall.snmp", "/collection/targets", FieldNeedsInput, false, "several firewall SNMP addresses; the first is polled, the others need review")
		}
		if len(snmpTargets) > 0 {
			if a, ok := ipv4(snmpTargets[0]); ok {
				fwSNMP = a
			}
		} else {
			fwSNMP = fwVIP
		}
		for _, u := range splitValues(fw["unit_snmp"]) {
			if a, ok := ipv4(u); ok {
				units = append(units, a)
			} else {
				c.field("devices.firewall.unit_snmp", "", FieldNeedsInput, true, "HA unit address %q is not IPv4", u)
			}
		}
	}
	for _, a := range append([]string{fwVIP}, units...) {
		if a == "" {
			continue
		}
		if prev, dup := c.owner[a]; dup {
			c.field("devices.firewall", "", FieldConflict, true, "firewall address %s is also configured as %s", a, prev)
		}
	}

	// --- collection ---
	cidrs, bad := prefixesOf(splitValues(networks["switch_management_ranges"]))
	fwRanges, bad2 := prefixesOf(splitValues(networks["firewall_management_ranges"]))
	cidrs = append(cidrs, fwRanges...)
	for _, b := range append(bad, bad2...) {
		c.field("networks.*_management_ranges", "/collection/allowed_cidrs", FieldNeedsInput, false, "range %q is not a CIDR, IPv4 or last-octet range", b)
	}
	if len(splitValues(networks["switch_management_ranges"])) > 0 {
		c.field("networks.switch_management_ranges", "/collection/allowed_cidrs", FieldConverted, false,
			"bounds the collection targets; V2 polls listed targets only, so switches V1 discovered in the range must be added as targets (review the V1 discovery list)")
	} else {
		c.field("networks.switch_management_ranges", "", FieldNotApplicable, false, "absent")
	}
	if _, present := networks["firewall_management_ranges"]; present {
		c.field("networks.firewall_management_ranges", "/collection/allowed_cidrs", FieldConverted, false, "explicit V1 value")
	} else {
		c.field("networks.firewall_management_ranges", "", FieldNotApplicable, false, "absent; the V1 legacy fallback 192.168.9.0/24 is not widened into V2 allowed_cidrs")
	}
	inside := func(a string) bool {
		addr := netip.MustParseAddr(a)
		for _, s := range cidrs {
			if netip.MustParsePrefix(s).Contains(addr) {
				return true
			}
		}
		return false
	}
	var targets []collect.TargetFile
	addTarget := func(a, kind, role, cred string, caps []string) {
		if !inside(a) {
			cidrs = append(cidrs, a+"/32")
		}
		targets = append(targets, collect.TargetFile{Address: a, Kind: kind, Role: role, Credential: cred, Capabilities: caps})
	}
	switchCaps := []string{"ifmib", "entity", "lldp", "cdp", "fdb"}
	for _, d := range devs {
		switch d.role {
		case "core":
			addTarget(d.address, "switch", "core", CredentialSNMP, append(append([]string{}, switchCaps...), "arp"))
			c.field(d.field, "/collection/targets", FieldConverted, false, "core switch: interfaces, neighbours, FDB and ARP (player gateway)")
		case "stage", "access":
			addTarget(d.address, "switch", d.role, CredentialSNMP, switchCaps)
			c.field(d.field, "/collection/targets", FieldConverted, false, "%s switch: interfaces, neighbours and FDB", d.role)
		case "server":
			c.field(d.field, "/infra/gateways", FieldConverted, false, "server: ICMP only (V1 SERVER_PING), not polled by SNMP")
		}
	}
	fwCred := CredentialSNMP
	if str(snmpSec["firewall_community"]) != "" {
		fwCred = CredentialSNMPFirewall
	}
	if fwSNMP != "" {
		if prev, dup := c.owner[fwSNMP]; dup && prev != "devices.firewall" {
			c.field("devices.firewall.snmp", "", FieldConflict, true, "firewall SNMP address %s is also configured as %s", fwSNMP, prev)
		} else {
			c.owner[fwSNMP] = "devices.firewall"
			addTarget(fwSNMP, "firewall", "firewall", fwCred, []string{"ifmib", "wan"})
			c.field("devices.firewall.snmp", "/collection/targets", FieldConverted, false, "firewall (VIP): ISP/WAN authoritative inventory source")
		}
	}
	creds := map[string]collect.CredentialRef{}
	if len(targets) > 0 {
		creds[CredentialSNMP] = collect.CredentialRef{Version: "2c", CommunityEnv: CredentialEnv}
		if fwCred == CredentialSNMPFirewall {
			creds[CredentialSNMPFirewall] = collect.CredentialRef{Version: "2c", CommunityEnv: CredentialEnvFirewall}
		}
		sort.Slice(targets, func(i, j int) bool {
			return netip.MustParseAddr(targets[i].Address).Less(netip.MustParseAddr(targets[j].Address))
		})
		c.out.Collection = rawJSON(collect.WorkspaceFile{AllowedCIDRs: cidrs, Credentials: creds, Targets: targets})
	}
	for _, k := range []struct{ key, env string }{{"community", CredentialEnv}, {"firewall_community", CredentialEnvFirewall}} {
		if _, present := snmpSec[k.key]; !present {
			continue
		}
		critical := len(targets) > 0 && (k.key == "community" || fwCred == CredentialSNMPFirewall)
		c.field("snmp."+k.key, "/collection/credentials", FieldSensitive, critical,
			"credential value not imported; provide it in environment variable %s (pre-flight fails until it is set)", k.env)
	}

	// --- infra: firewall HA, ISP, gateways, traffic ---
	var inf infra.WorkspaceFile
	if fwVIP != "" || len(units) > 0 {
		f := &infra.FirewallFile{Name: fwName, VIP: fwVIP}
		if f.Name == "" {
			f.Name = "firewall"
		}
		for i, u := range units {
			f.Units = append(f.Units, infra.UnitFile{Name: fmt.Sprintf("%s-%d", f.Name, i+1), Address: u})
		}
		switch len(units) {
		case 0:
			// No physical unit: V2 HA status needs at least one unit
			// distinct from the VIP, so the firewall block is left out.
			f = nil
			c.field("devices.firewall.unit_snmp", "/infra/firewall", FieldNeedsInput, false,
				"no HA units in V1 (V1 warns: HA member status and unit-offline alerts need them); HA status stays off until units are entered")
		case 1:
			f.HAMode = "none"
			c.field("devices.firewall.unit_snmp", "/infra/firewall/units", FieldConverted, false, "single unit")
		default:
			// V1 has no HA mode setting; V2 needs it explicitly. Left empty
			// so pre-flight fails until an Admin chooses.
			c.field("devices.firewall.unit_snmp", "/infra/firewall/units", FieldConverted, false, "HA physical units")
			c.field("devices.firewall (ha_mode)", "/infra/firewall/ha_mode", FieldNeedsInput, true,
				"V1 has no HA mode; choose active_standby or active_active (pre-flight fails until set)")
		}
		for _, u := range units {
			if u == fwVIP {
				c.field("devices.firewall.unit_snmp", "", FieldConflict, true, "an HA unit uses the VIP address")
			}
		}
		if f != nil {
			inf.Firewall = f
		}
		if fwVIP != "" {
			c.field("devices.firewall.ip", "/infra/firewall/vip", FieldConverted, false, "HA logical VIP (ICMP infra-fw-ping)")
		}
	}
	auto := true
	if v, present := isp["auto_discovery"]; present && v != nil && v != "" {
		auto = v == true || strings.EqualFold(str(v), "true")
	}
	if c.hasEnv {
		a, okA := c.env["ISP_GATEWAY_AUTO_DISCOVER"]
		b, okB := c.env["BIGSCREEN_ISP_AUTO_DISCOVER"]
		switch {
		case okA && okB && !strings.EqualFold(a, b):
			c.field(".env ISP_GATEWAY_AUTO_DISCOVER", "/infra/isp/auto_discovery", FieldConflict, true,
				"canonical flag and its BIGSCREEN_ISP_AUTO_DISCOVER alias disagree (V1 contract: a conflict must fail)")
		case okA && !strings.EqualFold(a, strconv.FormatBool(auto)):
			c.field(".env ISP_GATEWAY_AUTO_DISCOVER", "/infra/isp/auto_discovery", FieldConflict, true,
				".env (%s) disagrees with event config isp.auto_discovery (%v)", a, auto)
		}
	}
	inf.ISP.AutoDiscovery = auto
	if auto {
		if fwSNMP != "" {
			inf.ISP.DiscoveryTargets = []string{fwSNMP}
			c.field("isp.auto_discovery", "/infra/isp/auto_discovery", FieldConverted, false, "WAN discovery on the firewall VIP")
		} else {
			inf.ISP.AutoDiscovery = false
			c.field("isp.auto_discovery", "/infra/isp/auto_discovery", FieldNeedsInput, true, "auto discovery needs a firewall SNMP target; left off")
		}
	} else {
		c.field("isp.auto_discovery", "/infra/isp/auto_discovery", FieldConverted, false, "off")
	}
	if kw := splitValues(isp["wan_if_filter"]); len(kw) > 0 {
		inf.ISP.WANKeywords = kw
		c.field("isp.wan_if_filter", "/infra/isp/wan_keywords", FieldConverted, false, "operator WAN interface filter")
	}
	defaultBW, hasDefault := positive(isp["max_bandwidth_mbps"])
	var gateways []infra.GatewayFile
	gwNames := map[string]bool{}
	addGW := func(name, kind, addr string) {
		if name == "" {
			name = addr
		}
		base := name
		for i := 2; gwNames[name]; i++ {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		gwNames[name] = true
		gateways = append(gateways, infra.GatewayFile{Name: name, Kind: kind, Address: addr})
	}
	links, _ := isp["links"].([]any)
	lineNames := map[string]bool{}
	for i, item := range links {
		field := fmt.Sprintf("isp.links[%d]", i)
		m, ok := item.(map[string]any)
		if !ok {
			c.field(field, "", FieldNeedsInput, false, "not an object")
			continue
		}
		name := str(m["name"])
		line := infra.ISPLineFile{Name: name}
		if raw := str(m["ip"]); raw != "" {
			if a, ok := ipv4(raw); ok {
				line.WANIP = a
			} else {
				c.field(field+".ip", "", FieldNeedsInput, false, "WAN IP is not IPv4")
			}
		}
		gw := str(m["ping"])
		if gw == "" && str(m["target"]) != "" {
			gw = str(m["target"])
		}
		if gw != "" {
			if a, ok := ipv4(gw); ok {
				line.Gateway = a
				addGW(name, "isp_gateway", a)
				c.field(field+".ping", "/infra/gateways", FieldConverted, false, "ISP gateway ICMP target (infra-isp-ping)")
			} else {
				c.field(field+".ping", "", FieldNeedsInput, false, "ISP ping target is not IPv4")
			}
		}
		if name == "" {
			// V1: unnamed rows only feed ping targets; they never bind
			// per-link metadata.
			c.field(field+".name", "", FieldNotApplicable, false, "unnamed row: no line metadata (V1 binds metadata by name only)")
		} else if lineNames[strings.ToLower(name)] {
			c.field(field+".name", "", FieldConflict, true, "ISP name %q repeated", name)
			continue
		} else {
			lineNames[strings.ToLower(name)] = true
			if line.WANIP != "" || line.Gateway != "" {
				inf.ISP.Lines = append(inf.ISP.Lines, line)
			}
			c.field(field+".name", "/infra/isp/lines", FieldConverted, false, "metadata bound to a discovered line by name/WAN IP (frozen ISP model)")
			if bw, ok := positive(m["bandwidth_mbps"]); ok {
				inf.ISP.Capacity = append(inf.ISP.Capacity, infra.CapacityFile{ISP: name, DownMbps: &bw, UpMbps: ptr(bw), Source: "v1_port_speed"})
				c.field(field+".bandwidth_mbps", "/infra/isp/capacity", FieldConverted, false, "V1 port speed override applies to both directions")
			}
		}
		if _, present := m["level"]; present {
			c.field(field+".level", "", FieldNotApplicable, false, "not read by V1 render_env")
		}
	}
	if hasDefault {
		inf.ISP.Capacity = append(inf.ISP.Capacity, infra.CapacityFile{ISP: "*", DownMbps: &defaultBW, UpMbps: ptr(defaultBW), Source: "v1_default"})
		c.field("isp.max_bandwidth_mbps", "/infra/isp/capacity", FieldConverted, false, "wildcard default: shown, untrusted for utilisation (V2 never assumes 1 Gbps)")
	} else {
		c.field("isp.max_bandwidth_mbps", "", FieldNotApplicable, false, "absent: V1 assumed 1000 Mbps, V2 keeps capacity Unknown")
	}
	for _, k := range []string{"saturation_percent", "down_for_seconds"} {
		if _, present := isp[k]; present {
			c.field("isp."+k, "", FieldNotApplicable, false, "alert threshold: notifications belong to V2.0-E")
		}
	}
	coreIP := ""
	for _, d := range devs {
		switch d.role {
		case "core":
			coreIP = d.address
			addGW(nonEmpty(d.name, "core"), "core", d.address)
		case "stage":
			addGW(d.name, "stage", d.address)
		case "access":
			addGW(d.name, "distribution", d.address)
		case "server":
			addGW(d.name, "server", d.address)
		}
	}
	if fwVIP != "" {
		addGW(nonEmpty(fwName, "firewall"), "firewall_vip", fwVIP)
	}
	for i, u := range units {
		addGW(fmt.Sprintf("%s-%d", nonEmpty(fwName, "firewall"), i+1), "firewall_unit", u)
	}
	inf.Gateways = gateways
	traffic := section(doc, "traffic")
	if items, ok := traffic["tunnels"].([]any); ok {
		for i, item := range items {
			m, _ := item.(map[string]any)
			t := infra.TunnelFile{Name: str(m["name"]), Target: str(m["instance"]), Interface: str(m["if_name"]), ConfiguredISP: str(m["egress_isp"])}
			if _, ok := ipv4(t.Target); !ok || t.Name == "" || !ifNamePattern.MatchString(t.Interface) {
				c.field(fmt.Sprintf("traffic.tunnels[%d]", i), "", FieldNeedsInput, false, "invalid tunnel entry; not converted")
				continue
			}
			inf.Tunnels = append(inf.Tunnels, t)
			c.field(fmt.Sprintf("traffic.tunnels[%d]", i), "/infra/tunnels", FieldConverted, false, "Remote OB tunnel; configured ISP is a label only")
		}
	}
	if items, ok := traffic["business_vlans"].([]any); ok {
		for i, item := range items {
			m, _ := item.(map[string]any)
			vlan, _ := strconv.Atoi(str(m["vlan"]))
			v := infra.VLANFile{Name: str(m["name"]), Target: str(m["target_ip"]), VLAN: vlan, Purpose: "other"}
			if _, ok := ipv4(v.Target); !ok || v.Name == "" || vlan < 1 || vlan > 4094 {
				c.field(fmt.Sprintf("traffic.business_vlans[%d]", i), "", FieldNeedsInput, false, "invalid business VLAN entry; not converted")
				continue
			}
			inf.BusinessVLANs = append(inf.BusinessVLANs, v)
			c.field(fmt.Sprintf("traffic.business_vlans[%d]", i), "/infra/business_vlans", FieldConverted, false,
				"SVI; V1 has no purpose: set to other (review)")
		}
	}

	// ICMP quality thresholds (.env) feed both Ping and infra.
	var loss, rtt *float64
	if c.hasEnv {
		l, okL := floatEnv(c.env, "BIGSCREEN_PING_QUALITY_LOSS_PCT")
		r, okR := floatEnv(c.env, "BIGSCREEN_PING_QUALITY_RTT_MS")
		if okL && okR && l > 0 && l <= 100 && r > 0 {
			loss, rtt = &l, &r
			inf.ICMP = &infra.ICMPFile{LossPct: loss, RTTMs: rtt}
		}
	}
	unifi := section(doc, "unifi")
	if unifi["enabled"] == true {
		c.field("unifi.enabled", "/infra/wireless", FieldNeedsInput, false,
			"AP summary stays off until the unpoller exporter address, explicit sites and AP ranges are entered; AP target publication stays off (B2 gate)")
	} else {
		c.field("unifi.enabled", "", FieldConverted, false, "wireless summary off")
	}
	if s := str(unifi["sites"]); s != "" {
		status, note := FieldNeedsInput, "V1 site list needs review: V2 needs explicit site names"
		if strings.EqualFold(s, "all") {
			note = `V1 "all" has no V2 equivalent: list the sites of this Workspace`
		}
		c.field("unifi.sites", "/infra/wireless/sites", status, false, note)
	}
	if u := str(unifi["controller_url"]); u != "" {
		if strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://") {
			c.out.UnpollerURL = u
			c.out.Unpoller = unifi["enabled"] == true
			c.field("unifi.controller_url", "/integrations/unpoller/url", FieldConverted, false, "controller URL; credentials re-entered in V2")
		} else {
			c.field("unifi.controller_url", "", FieldNeedsInput, false, "not an http(s) URL")
		}
	}
	if _, present := unifi["verify_ssl"]; present {
		c.field("unifi.verify_ssl", "", FieldNotApplicable, false, "Unpoller deployment setting (V2.0-E)")
	}
	c.field("wireless (AP placement / AP topology / FDB placement)", "", FieldRetired, false, strings.Join(RetiredWireless, "; "))
	c.out.Infra = rawJSON(inf)

	// --- monitor: Ping targets, thresholds, custom policy, players, topology ---
	var mon ping.WorkspaceFile
	jobOf := map[string]string{"core": "infra-core-ping", "stage": "infra-dist-ping", "distribution": "infra-dist-ping",
		"firewall_vip": "infra-fw-ping", "firewall_unit": "infra-fw-unit-ping", "isp_gateway": "infra-isp-ping", "server": "infra-srv-ping"}
	seenT := map[string]bool{}
	for _, g := range gateways {
		key := jobOf[g.Kind] + "|" + g.Address
		if seenT[key] {
			continue
		}
		seenT[key] = true
		mon.Targets = append(mon.Targets, ping.TargetFile{Job: jobOf[g.Kind], Address: g.Address, Name: g.Name})
	}
	if mon.Targets == nil {
		mon.Targets = []ping.TargetFile{}
	}
	mon.LossPct, mon.RTTMs = loss, rtt
	if c.hasEnv {
		if loss != nil {
			c.field(".env BIGSCREEN_PING_QUALITY_*", "/monitor/loss_pct", FieldConverted, false, "configured ICMP quality thresholds")
		} else {
			c.field(".env BIGSCREEN_PING_QUALITY_*", "", FieldNotApplicable, false, "absent or invalid: V1 defaults (5 %%, 50 ms) apply")
		}
		if terms := splitValues(c.env["BIGSCREEN_STAGE_DEVICE_FILTER"]); len(terms) > 0 {
			mon.StageTerms = terms
			c.field(".env BIGSCREEN_STAGE_DEVICE_FILTER", "/monitor/stage_terms", FieldConverted, false, "stage device name terms")
		}
	}
	playerNets, _ := prefixesOf(splitValues(networks["player_subnets"]))
	wirelessNets, _ := prefixesOf(splitValues(networks["wireless_subnets"]))
	mon.Custom = ping.CustomFile{ReservedCIDRs: append(append([]string{}, playerNets...), wirelessNets...)}
	if c.hasEnv {
		if v := splitValues(c.env["PLATFORM_CUSTOM_PING_ALLOWED_CIDRS"]); len(v) > 0 {
			allowed, bad := prefixesOf(v)
			mon.Custom.AllowedCIDRs = allowed
			status := FieldConverted
			if len(bad) > 0 {
				status = FieldNeedsInput
			}
			c.field(".env PLATFORM_CUSTOM_PING_ALLOWED_CIDRS", "/monitor/custom/allowed_cidrs", status, false, "custom Ping address policy")
		}
		if _, present := c.env["PLATFORM_CUSTOM_PING_DNS_ENABLED"]; present {
			c.field(".env PLATFORM_CUSTOM_PING_DNS_ENABLED", "/monitor/custom/nameservers", FieldNeedsInput, false,
				"V1 used the host resolver; V2 needs explicit nameservers (DNS targets stay pending until set)")
		}
	}
	mon.Custom.Enabled = len(custom) > 0
	c.out.CustomTargets = custom
	if customErr != nil {
		c.field("custom-ping.json", "", FieldNeedsInput, false, "%s", customErr.Error())
	}
	for _, t := range custom {
		c.field("custom-ping.json targets["+t.ID+"]", "custom_ping_targets", FieldNeedsInput, false,
			"imported disabled (V1 enabled=%v): enable after review; V1 history is never a V2 probe authorization", t.V1Enabled)
	}
	c.field("custom Ping publication", "/monitor/custom/publish", FieldConverted, false, "off: V1 owns the production custom-ping scrape until the V2.0-E cut-over")

	pl := players.File{Layout: str(section(doc, "event")["default_layout"]), WiredCIDRs: playerNets, WirelessCIDRs: wirelessNets}
	if pl.Layout == "" {
		pl.Layout = "tournament-64-2layer"
	}
	if orders, ok := section(doc, "event")["team_orders"].(map[string]any); ok {
		if order, ok := orders[pl.Layout].([]any); ok {
			pl.TeamOrder = order
			c.field("event.team_orders."+pl.Layout, "/monitor/players/team_order", FieldConverted, false, "team order of the default layout")
		}
		for layout := range orders {
			if layout != pl.Layout {
				c.field("event.team_orders."+layout, "", FieldNeedsInput, false, "team order of a non-default layout: V2 keeps one order per Workspace")
			}
		}
	}
	for _, v := range splitValues(networks["player_vlan"]) {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 4094 {
			pl.FDBIDs = append(pl.FDBIDs, n)
		}
	}
	if len(pl.FDBIDs) > 0 {
		c.field("networks.player_vlan", "/monitor/players/fdb_ids", FieldConverted, false, "player seat FDB VLANs")
	}
	if len(playerNets) > 0 {
		c.field("networks.player_subnets", "/monitor/players/wired_cidrs", FieldConverted, false, "also reserved from custom Ping")
	}
	if len(wirelessNets) > 0 {
		c.field("networks.wireless_subnets", "/monitor/players/wireless_cidrs", FieldConverted, false, "wireless players (kept capability)")
	}
	if v := str(networks["wireless_vlan"]); v != "" {
		c.field("networks.wireless_vlan", "", FieldNotApplicable, false, "V2 places wireless players by subnet")
	}
	if gws := splitValues(networks["player_gateways"]); len(gws) > 0 {
		if len(gws) == 1 && gws[0] == coreIP {
			c.field("networks.player_gateways", "/collection/targets", FieldConverted, false, "ARP read from the core target (arp capability)")
		} else {
			c.field("networks.player_gateways", "/collection/targets", FieldNeedsInput, false, "gateways other than the core need a collection target with the arp capability")
		}
	}
	if c.hasEnv {
		if raw := strings.TrimSpace(c.env["PLAYER_STATIC_TARGETS"]); raw != "" {
			pl.Static = splitValues(raw)
			c.field(".env PLAYER_STATIC_TARGETS", "/monitor/players/static", FieldConverted, false, "static seats (V1 syntax; invalid items are reported by the player runtime)")
		}
	}
	pl.Enabled = len(playerNets) > 0 || len(wirelessNets) > 0 || len(pl.Static) > 0
	if pl.Enabled {
		c.field("player auto discovery", "/monitor/players/enabled", FieldConverted, false, "ARP/FDB seat discovery from collection (stage switch fdb, core arp)")
	}
	mon.Players = rawJSON(pl)
	if len(targets) > 0 {
		mon.Topology = json.RawMessage(`{"enabled":true}`)
		c.field("topology (backbone)", "/monitor/topology", FieldConverted, false, "built from collection (LLDP/CDP)")
	}
	if ds := str(section(doc, "topology")["data_source"]); ds != "" {
		c.field("topology.data_source", "", FieldRetired, false, "LibreNMS/hybrid selector: V2 collects itself (LibreNMS integration left off)")
	}
	for _, k := range []string{"poll_max_age_seconds", "discovery_max_age_seconds"} {
		if _, present := section(doc, "topology")[k]; present {
			c.field("topology."+k, "", FieldRetired, false, "LibreNMS freshness budget")
		}
	}
	c.out.Monitor = rawJSON(mon)

	// --- notifications, history, alert boundaries ---
	alerts := section(doc, "alerts")
	keys := make([]string, 0, len(alerts))
	for k := range alerts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if logging.IsSensitiveKey(k) || strings.HasPrefix(k, "feishu_") {
			c.field("alerts."+k, "/notifications/feishu", FieldSensitive, false, "notification identifier/credential; re-entered for V2.0-E")
		} else {
			c.field("alerts."+k, "", FieldNotApplicable, false, "alert rule setting: V2.0-E (V2.1 for syslog)")
		}
	}
	c.field("incident history (V1 alert/feishu state)", "", FieldNotApplicable, false, "not imported; V1 history stays with V1 (archive: V2.0-E)")
	if _, present := section(doc, "security")["grafana_anonymous"]; present {
		c.field("security.grafana_anonymous", "", FieldNotApplicable, false, "Grafana deployment setting (V2.0-E)")
	}

	// --- .env keys not covered above ---
	if c.hasEnv {
		names := make([]string, 0, len(c.env))
		for k := range c.env {
			names = append(names, k)
		}
		sort.Strings(names)
		covered := map[string]bool{"PLAYER_STATIC_TARGETS": true, "BIGSCREEN_PING_QUALITY_LOSS_PCT": true, "BIGSCREEN_PING_QUALITY_RTT_MS": true,
			"BIGSCREEN_STAGE_DEVICE_FILTER": true, "PLATFORM_CUSTOM_PING_ALLOWED_CIDRS": true, "PLATFORM_CUSTOM_PING_DNS_ENABLED": true,
			"ISP_GATEWAY_AUTO_DISCOVER": true, "BIGSCREEN_ISP_AUTO_DISCOVER": true}
		for _, k := range names {
			switch {
			case covered[k]:
			case logging.IsSensitiveKey(k) || strings.Contains(k, "COMMUNITY") || strings.HasSuffix(k, "_PASS") || strings.Contains(k, "SECRET"):
				c.field(".env "+k, "", FieldSensitive, false, "value not imported")
			case k == "BIGSCREEN_AP_PLACEMENT_ENABLED":
				c.field(".env "+k, "", FieldRetired, false, "AP placement retired")
			case derivedEnv[k]:
				c.field(".env "+k, "", FieldNotApplicable, false, "rendered from the event config (the event config is the source)")
			default:
				c.field(".env "+k, "", FieldNotApplicable, false, "V1 deployment/runtime setting; V2 has its own deployment configuration")
			}
		}
	}
	c.cover(mapping)
	for _, f := range c.out.Fields {
		if f.Critical {
			c.out.Blocking++
		}
	}
	sort.SliceStable(c.out.Fields, func(i, j int) bool { return c.out.Fields[i].Source < c.out.Fields[j].Source })
	return c.out
}

// settingsTargets are the aggregate targets of the paths BuildPlan already
// converts into Settings (basics, big screen, Remote OB, Business VLAN).
var settingsTargets = map[string]string{
	"schema_version":         "/schema_version",
	"event.name":             "/basics/event_name",
	"event.default_layout":   "/bigscreen/layout",
	"traffic.tunnels":        "/remote_ob",
	"traffic.business_vlans": "/business_vlan",
}

// cover gives every event-config path of the F-06 mapping that no
// conversion row covers exactly one row, derived from its mapping status:
// nothing present in the V1 file is left without a status.
func (c *converter) cover(mapping []Entry) {
	norm := func(s string) string {
		if i := strings.Index(s, " ("); i > 0 {
			s = s[:i]
		}
		return indexPattern.ReplaceAllString(s, "[]")
	}
	related := func(a, b string) bool {
		return a == b || strings.HasPrefix(a, b+".") || strings.HasPrefix(a, b+"[") || strings.HasPrefix(b, a+".") || strings.HasPrefix(b, a+"[")
	}
	for _, e := range mapping {
		covered := false
		for _, f := range c.out.Fields {
			if related(norm(f.Source), e.Path) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		switch e.Status {
		case StatusSensitiveExcluded:
			c.field(e.Path, "", FieldSensitive, false, "value not imported: %s", e.Note)
		case StatusRetired:
			c.field(e.Path, "", FieldRetired, false, "%s", e.Note)
		case StatusUnsupported:
			c.field(e.Path, "", FieldConflict, false, "not part of the V1 configuration contract; review manually")
		case StatusInvalid:
			c.field(e.Path, "", FieldNeedsInput, false, "%s", e.Note)
		case StatusMigrated, StatusTransformed:
			target := ""
			for p, t := range settingsTargets {
				if related(e.Path, p) {
					target = t
				}
			}
			if target == "" && strings.HasPrefix(e.Path, "devices.") {
				target = "/collection/targets"
			}
			c.field(e.Path, target, FieldConverted, false, "%s", e.Note)
		default:
			c.field(e.Path, "", FieldNotApplicable, false, "not consumed by any V2.0-C runtime: %s", e.Note)
		}
	}
}

// derivedEnv are the keys V1 render_env writes from the event config.
var derivedEnv = func() map[string]bool {
	m := map[string]bool{}
	for _, k := range strings.Fields(`EVENT_NAME BIGSCREEN_DEFAULT_LAYOUT BIGSCREEN_TEAM_ORDERS TOPOLOGY_DATA_SOURCE
		TOPOLOGY_LIBRENMS_POLL_MAX_AGE_SECONDS TOPOLOGY_LIBRENMS_DISCOVERY_MAX_AGE_SECONDS CORE_SWITCH_PING DIST_SWITCH_PING
		SWITCH_DISCOVERY_RANGE SWITCH_DISCOVERY_LEGACY_GRACE_SECONDS TOURNAMENT_SWITCHES FIREWALL_PING FIREWALL_SNMP_TARGETS
		FIREWALL_UNIT_SNMP_TARGETS SERVER_PING PLAYER_SUBNETS WIRELESS_SUBNETS PLAYER_GATEWAYS LIBRENMS_CORE_IP PLAYER_VLAN_IDS
		LIBRENMS_DISCOVERY_TARGETS FIREWALL_DISCOVERY_RANGE FIREWALL_WAN_IF_FILTER BIGSCREEN_ISP_NAMES ISP_PING BIGSCREEN_ISP_IPS
		BIGSCREEN_ISP_MAX_BANDWIDTH ISP_SATURATION_PERCENT ISP_DOWN_FOR_SECONDS COMPOSE_PROFILES UNIFI_CONTROLLER_URL
		UNIFI_CONTROLLER_SITES UNIFI_CONTROLLER_VERIFY_SSL DEVICE_CPU_ALERT_PERCENT DEVICE_CPU_RECOVER_PERCENT
		DEVICE_MEMORY_ALERT_PERCENT DEVICE_MEMORY_RECOVER_PERCENT SYSLOG_ALERT_TYPES SYSLOG_GATEWAY_MACS
		SYSLOG_GATEWAY_UPLINK_PORTS SYSLOG_MAC_FLAP_WINDOW_SECONDS SYSLOG_MAC_FLAP_THRESHOLD GRAFANA_ANONYMOUS_ENABLED`) {
		m[k] = true
	}
	return m
}()

func positive(v any) (float64, bool) {
	f, err := strconv.ParseFloat(str(v), 64)
	if err != nil || !(f > 0 && f <= 1e6) {
		return 0, false
	}
	return f, true
}

func floatEnv(env map[string]string, k string) (float64, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(env[k]), 64)
	return f, err == nil
}

func ptr(f float64) *float64 { return &f }

func nonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// parseEnv is V1 read_env: KEY=VALUE lines, comments, inline " #"
// comments outside quotes and quoted values. Only keys are kept for
// sensitive entries (values are dropped before they leave this function).
func parseEnv(raw []byte) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") || !strings.Contains(line, "=") {
			continue
		}
		i := strings.Index(line, "=")
		key, value := strings.TrimSpace(line[:i]), stripInlineComment(line[i+1:])
		if len(value) >= 2 && (value[0] == '"' && value[len(value)-1] == '"') {
			var s string
			if json.Unmarshal([]byte(value), &s) == nil {
				value = s
			}
		} else if len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
			value = value[1 : len(value)-1]
		}
		if logging.IsSensitiveKey(key) || strings.Contains(key, "COMMUNITY") || strings.HasSuffix(key, "_PASS") || strings.Contains(key, "SECRET") {
			value = ""
		}
		out[key] = value
	}
	return out
}

func stripInlineComment(v string) string {
	quote, escaped := byte(0), false
	for i := 0; i < len(v); i++ {
		ch := v[i]
		switch {
		case escaped:
			escaped = false
		case quote != 0 && ch == '\\':
			escaped = true
		case quote != 0:
			if ch == quote {
				quote = 0
			}
		case ch == '"' || ch == '\'':
			quote = ch
		case ch == '#' && i > 0 && (v[i-1] == ' ' || v[i-1] == '\t'):
			return strings.TrimSpace(v[:i])
		}
	}
	return strings.TrimSpace(v)
}

var uuid4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// parseCustom reads the V1 custom Ping manifest (schema 1 or 2). Invalid
// targets are skipped and reported; receipts (V1 audit) are not imported.
func parseCustom(raw []byte) ([]CustomTarget, error) {
	var m struct {
		Schema  int              `json:"schema"`
		Targets []map[string]any `json:"targets"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("custom Ping manifest is not valid JSON")
	}
	if m.Schema != 1 && m.Schema != 2 {
		return nil, fmt.Errorf("unsupported custom Ping manifest schema")
	}
	if len(m.Targets) > 300 {
		return nil, fmt.Errorf("custom Ping manifest has more than 300 targets")
	}
	out := []CustomTarget{}
	seen := map[string]bool{}
	var skipped []string
	for _, t := range m.Targets {
		ct := CustomTarget{ID: str(t["id"]), Name: str(t["name"]), Group: str(t["group"]), Kind: "ipv4", V1Enabled: t["enabled"] == true, PrivateCIDRs: []string{}}
		if str(t["kind"]) == "dns" {
			ct.Kind, ct.Address = "dns", strings.ToLower(str(t["address"]))
			for _, p := range splitValues(t["privateCidrs"]) {
				ct.PrivateCIDRs = append(ct.PrivateCIDRs, p)
			}
		} else {
			ct.Address = str(t["ip"])
		}
		key := ct.Kind + "|" + ct.Address
		ok := uuid4.MatchString(ct.ID) && ping.ValidName(ct.Name) && (ct.Group == "Remote" || ct.Group == "Server" || ct.Group == "Other") && !seen[key] && !seen[ct.ID]
		if ct.Kind == "ipv4" {
			_, okIP := ipv4(ct.Address)
			ok = ok && okIP
		} else {
			ok = ok && len(ct.Address) >= 3 && len(ct.Address) <= 253
		}
		if !ok {
			skipped = append(skipped, ct.ID)
			continue
		}
		seen[key], seen[ct.ID] = true, true
		out = append(out, ct)
	}
	if len(skipped) > 0 {
		return out, fmt.Errorf("%d custom Ping targets are invalid or duplicated and were not imported", len(skipped))
	}
	return out, nil
}
