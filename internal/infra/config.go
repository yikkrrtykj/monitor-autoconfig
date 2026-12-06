// Package infra is the V2.0-B2 infrastructure monitoring domain: ISP / WAN
// inventory and traffic, Hillstone HA, Remote OB tunnels, business VLAN
// SVIs, gateway ICMP and device resources, and the wireless (UniFi
// controller and independent AP ICMP) summary.
//
// Collection, computation and HTTP reads are separate (B2-8): a refresher
// issues a fixed, bounded set of Prometheus requests per Workspace per
// period and publishes one immutable Snapshot; GET serves the published
// pointer and only re-evaluates the age of what it already holds. A read
// never triggers a Prometheus query, an SNMP walk or a database scan.
//
// Every value carries its own source, sample time and quality. Missing,
// stale, partial or contradictory evidence is Unknown or Stale, never 0
// and never Normal.
package infra

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/config"
)

// Bounds of the configuration (V1 traffic_bc MAX_ITEMS = 8 for tunnels and
// business VLANs; network_ha UNIT_LIMIT = 16).
const (
	MaxISPLines     = 16
	MaxTrafficItems = 8
	MaxUnits        = 16
	MaxGateways     = 256
	MaxResources    = 256
	MaxNameLength   = 96
	maxFileBytes    = 1 << 20
)

// File is the infrastructure configuration file. It is read-only input in
// B2; editing belongs to V2.0-C.
type File struct {
	Workspaces []WorkspaceFile `json:"workspaces"`
}

// WorkspaceFile configures one Workspace.
type WorkspaceFile struct {
	ID            string         `json:"workspace_id"`
	ISP           ISPFile        `json:"isp"`
	Firewall      *FirewallFile  `json:"firewall,omitempty"`
	Tunnels       []TunnelFile   `json:"tunnels"`
	BusinessVLANs []VLANFile     `json:"business_vlans"`
	Gateways      []GatewayFile  `json:"gateways"`
	Resources     []ResourceFile `json:"resources"`
	Wireless      *WirelessFile  `json:"wireless,omitempty"`
	// ICMP configures the ICMP quality thresholds and job intervals.
	ICMP *ICMPFile `json:"icmp,omitempty"`
	// FirewallScrapeInterval is the firewall-snmp scrape interval (V1
	// global scrape_interval, default 10s); SwitchIfmibInterval the
	// infra-switch-ifmib interval (V1 default 30s).
	FirewallScrapeInterval config.Duration `json:"firewall_scrape_interval,omitempty"`
	SwitchIfmibInterval    config.Duration `json:"switch_ifmib_interval,omitempty"`
}

// ISPFile configures the ISP inventory.
type ISPFile struct {
	// AutoDiscovery enables WAN discovery on DiscoveryTargets (collection
	// targets with the wan capability; for an HA pair the VIP only).
	AutoDiscovery    bool     `json:"auto_discovery"`
	DiscoveryTargets []string `json:"discovery_targets"`
	// WANKeywords is the operator-configured WAN interface filter (V1
	// WAN_IF_FILTER, default telecom,telcom,unicom,isp,wan). It is an
	// explicit operator statement, matched exactly as V1 does; it never
	// creates a line without route or address evidence.
	WANKeywords []string       `json:"wan_keywords"`
	Lines       []ISPLineFile  `json:"lines"`
	Capacity    []CapacityFile `json:"capacity"`
	// DiscoveryMaxAge is how long a discovered inventory stays current
	// without a complete discovery run (default 30m).
	DiscoveryMaxAge config.Duration `json:"discovery_max_age,omitempty"`
}

// ISPLineFile is one manual ISP line. With MetricTarget and MetricIfIndex
// it is a fixed WAN (frozen identity); with WANIP only it is metadata bound
// to a discovered line by stable evidence (V1 ISP_NAMES / ISP_IPS).
type ISPLineFile struct {
	Name          string `json:"name"`
	MetricTarget  string `json:"metric_target,omitempty"`
	MetricIfIndex int    `json:"metric_ifindex,omitempty"`
	Gateway       string `json:"gateway,omitempty"`
	WANIP         string `json:"wan_ip,omitempty"`
	// Role: active, standby or independent ("" = independent).
	Role  string `json:"role,omitempty"`
	Order int    `json:"order,omitempty"`
}

// CapacityFile is the contracted capacity of one ISP line, by exact name
// (case-insensitive, V1 ISP_MAX_BANDWIDTH_MBPS) or line ID. Down and Up are
// separate: no symmetric capacity is assumed.
type CapacityFile struct {
	ISP      string   `json:"isp"`
	DownMbps *float64 `json:"down_mbps"`
	UpMbps   *float64 `json:"up_mbps"`
	// Source names where the value comes from (contract, measured, ...).
	Source string `json:"source"`
}

// FirewallFile configures the firewall cluster.
type FirewallFile struct {
	Name string `json:"name"`
	VIP  string `json:"vip"`
	// HAMode: active_standby, active_active or none (single unit).
	HAMode string     `json:"ha_mode"`
	Units  []UnitFile `json:"units"`
}

// UnitFile is one physical firewall unit.
type UnitFile struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

// TunnelFile is one Remote OB tunnel interface (V1 traffic.tunnels).
type TunnelFile struct {
	Name      string `json:"name"`
	Service   string `json:"service,omitempty"`
	Target    string `json:"target"`
	Interface string `json:"interface"`
	// ConfiguredISP is a label only, never a measured egress.
	ConfiguredISP string `json:"configured_isp,omitempty"`
	// RemoteTarget is an optional ICMP target name (gateways[]) for the
	// remote side; its reachability is a separate fact.
	RemoteTarget string `json:"remote_target,omitempty"`
}

// VLANFile is one business VLAN SVI (V1 traffic.business_vlans).
type VLANFile struct {
	Name string `json:"name"`
	// Purpose: player, production, media, server, ob or other.
	Purpose string `json:"purpose"`
	Target  string `json:"target"`
	VLAN    int    `json:"vlan"`
}

// GatewayFile is one ICMP target. Kind selects the V1 Blackbox job.
type GatewayFile struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Address string `json:"address"`
	// Key marks a key target of the health summary (default true except
	// for remote targets).
	Key *bool `json:"key,omitempty"`
}

// ResourceFile is one device whose resources V1 collects
// (infra-switch-resources and infra-switch-snmp: Cisco only).
type ResourceFile struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Vendor  string `json:"vendor"`
}

// ICMPFile configures ICMP quality (B2-R04). The thresholds mirror the
// V1 settings BIGSCREEN_PING_QUALITY_LOSS_PCT / _RTT_MS (V1 .env.example
// ships 5 and 50); they are never assumed: without them quality is
// Unknown. Intervals override the V1 job intervals (ISP 1 s, AP 5 s,
// other 2 s) when the deployment changed them.
type ICMPFile struct {
	LossPct   *float64                   `json:"loss_pct,omitempty"`
	RTTMs     *float64                   `json:"rtt_ms,omitempty"`
	Intervals map[string]config.Duration `json:"intervals,omitempty"`
}

// WirelessFile configures the wireless summary (B2-R05). The controller
// scope is explicit: the unpoller exporter address (instance label of the
// unifi job) and the UniFi sites of this Workspace; only AP addresses
// inside APRanges are trusted. A (controller, site) pair belongs to one
// Workspace. PublishTargets writes the AP ICMP target list to the
// Workspace's own file in the application's controlled target directory
// (infra_ap_target_dir): no path is configured here.
type WirelessFile struct {
	Enabled               bool     `json:"enabled"`
	Controller            string   `json:"controller,omitempty"`
	Sites                 []string `json:"sites,omitempty"`
	APRanges              []string `json:"ap_ranges,omitempty"`
	PublishTargets        bool     `json:"publish_targets,omitempty"`
	LabelContractVerified bool     `json:"label_contract_verified,omitempty"`
}

// Wireless is the validated wireless section.
type Wireless struct {
	Enabled               bool
	Controller            string
	Sites                 []string
	APRanges              []netip.Prefix
	PublishTargets        bool
	LabelContractVerified bool
}

// ICMPConfig is the validated ICMP section.
type ICMPConfig struct {
	Quality   ICMPQuality
	Intervals map[string]time.Duration
}

// Gateway kinds and their V1 ICMP jobs (prometheus-gen-config.sh).
var gatewayJobs = map[string]string{
	"core": "infra-core-ping", "distribution": "infra-dist-ping", "stage": "infra-dist-ping",
	"firewall_vip": "infra-fw-ping", "firewall_unit": "infra-fw-unit-ping", "isp_gateway": "infra-isp-ping",
	"server": "infra-srv-ping", "remote": "custom-ping",
}

// icmpJobs are the ICMP jobs (gateway kinds and AP).
var icmpJobs = func() map[string]bool {
	m := map[string]bool{APPingJob: true}
	for _, j := range gatewayJobs {
		m[j] = true
	}
	return m
}()

var vlanPurposes = map[string]bool{"player": true, "production": true, "media": true, "server": true, "ob": true, "other": true}

var interfacePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._/-]{0,62}$`)

// sitePattern bounds UniFi site names (selector values are escaped).
var sitePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,63}$`)

// controllerPattern is the unpoller exporter address (host:port or IPv4).
var controllerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}(:[0-9]{1,5})?$`)

// MaxAPRanges bounds the AP address ranges of one Workspace.
const MaxAPRanges = 32

// Config is a validated Workspace configuration.
type Config struct {
	WorkspaceID            string
	ISP                    ISPConfig
	Firewall               *Firewall
	Tunnels                []Tunnel
	VLANs                  []VLAN
	Gateways               []Gateway
	Resources              []Resource
	Wireless               Wireless
	ICMP                   ICMPConfig
	FirewallScrapeInterval time.Duration
	SwitchIfmibInterval    time.Duration
}

// ISPConfig is the validated ISP section.
type ISPConfig struct {
	AutoDiscovery    bool
	DiscoveryTargets []string
	WANKeywords      []string
	Lines            []ISPLineFile
	Capacity         []CapacityFile
	DiscoveryMaxAge  time.Duration
}

// Firewall is the validated firewall section.
type Firewall struct {
	Name   string
	VIP    string
	HAMode string
	Units  []UnitFile
}

// Tunnel is a validated tunnel.
type Tunnel struct {
	ID string
	TunnelFile
}

// VLAN is a validated business VLAN.
type VLAN struct {
	ID        string
	Interface string // VlanN
	VLANFile
}

// Gateway is a validated ICMP target.
type Gateway struct {
	ID  string
	Job string
	Key bool
	GatewayFile
}

// Resource is a validated resource target.
type Resource struct {
	ID string
	ResourceFile
}

// Plan is a validated configuration file.
type Plan struct {
	Workspaces []Config
}

// DefaultWANKeywords is the V1 WAN_IF_FILTER default.
var DefaultWANKeywords = []string{"telecom", "telcom", "unicom", "isp", "wan"}

func validName(s string) bool {
	if s == "" || len(s) > MaxNameLength {
		return false
	}
	for _, r := range s {
		if r < 32 || r == 127 {
			return false
		}
	}
	return true
}

func ipv4(s string) (string, bool) {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil || !a.Is4() {
		return "", false
	}
	return a.String(), true
}

// ParseFile reads and validates an infrastructure configuration file.
func ParseFile(r io.Reader) (Plan, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxFileBytes+1))
	if err != nil {
		return Plan{}, err
	}
	if len(raw) > maxFileBytes {
		return Plan{}, errors.New("infra file is too large")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var f File
	if err := dec.Decode(&f); err != nil {
		return Plan{}, fmt.Errorf("infra file: %w", err)
	}
	var plan Plan
	seen := map[string]bool{}
	for _, w := range f.Workspaces {
		if w.ID == "" || seen[w.ID] {
			return Plan{}, errors.New("workspace_id missing or repeated")
		}
		seen[w.ID] = true
		c, err := Validate(w)
		if err != nil {
			return Plan{}, fmt.Errorf("workspace %s: %w", w.ID, err)
		}
		plan.Workspaces = append(plan.Workspaces, c)
	}
	sort.Slice(plan.Workspaces, func(i, j int) bool { return plan.Workspaces[i].WorkspaceID < plan.Workspaces[j].WorkspaceID })
	return plan, nil
}

// Validate checks one Workspace configuration.
func Validate(w WorkspaceFile) (Config, error) {
	c := Config{WorkspaceID: w.ID, FirewallScrapeInterval: w.FirewallScrapeInterval.D(), SwitchIfmibInterval: w.SwitchIfmibInterval.D()}
	if c.FirewallScrapeInterval == 0 {
		c.FirewallScrapeInterval = 10 * time.Second
	}
	if c.SwitchIfmibInterval == 0 {
		c.SwitchIfmibInterval = 30 * time.Second
	}
	for _, d := range []time.Duration{c.FirewallScrapeInterval, c.SwitchIfmibInterval} {
		if d < time.Second || d > 5*time.Minute || d%time.Second != 0 {
			return c, errors.New("scrape intervals must be whole seconds between 1s and 5m")
		}
	}
	if err := c.validateISP(w.ISP); err != nil {
		return c, err
	}
	if w.Firewall != nil {
		fw := &Firewall{Name: w.Firewall.Name, HAMode: w.Firewall.HAMode}
		if fw.Name == "" {
			fw.Name = "firewall"
		}
		if !validName(fw.Name) {
			return c, errors.New("invalid firewall name")
		}
		switch fw.HAMode {
		case "active_standby", "active_active", "none":
		default:
			return c, errors.New("firewall ha_mode must be active_standby, active_active or none")
		}
		if w.Firewall.VIP != "" {
			v, ok := ipv4(w.Firewall.VIP)
			if !ok {
				return c, errors.New("firewall vip must be IPv4")
			}
			fw.VIP = v
		}
		if len(w.Firewall.Units) == 0 || len(w.Firewall.Units) > MaxUnits {
			return c, fmt.Errorf("firewall needs 1..%d units", MaxUnits)
		}
		if fw.HAMode == "none" && len(w.Firewall.Units) != 1 {
			return c, errors.New("ha_mode none needs exactly one unit")
		}
		if fw.HAMode != "none" && len(w.Firewall.Units) < 2 {
			return c, errors.New("an HA pair needs at least two units")
		}
		seen := map[string]bool{}
		for _, u := range w.Firewall.Units {
			a, ok := ipv4(u.Address)
			if !ok || !validName(u.Name) || seen[a] || a == fw.VIP {
				return c, errors.New("firewall units need a name and a distinct IPv4 address (not the VIP)")
			}
			seen[a] = true
			fw.Units = append(fw.Units, UnitFile{Name: u.Name, Address: a})
		}
		c.Firewall = fw
	}
	if len(w.Tunnels) > MaxTrafficItems || len(w.BusinessVLANs) > MaxTrafficItems {
		return c, fmt.Errorf("tunnels and business_vlans are limited to %d each", MaxTrafficItems)
	}
	seenIf := map[string]bool{}
	for _, t := range w.Tunnels {
		target, ok := ipv4(t.Target)
		if !ok || !validName(t.Name) || !interfacePattern.MatchString(t.Interface) {
			return c, fmt.Errorf("tunnel %q: name, IPv4 target and interface name are required", t.Name)
		}
		if t.Service != "" && !validName(t.Service) || t.ConfiguredISP != "" && !validName(t.ConfiguredISP) {
			return c, fmt.Errorf("tunnel %q: invalid service or configured ISP label", t.Name)
		}
		key := target + "|" + strings.ToLower(t.Interface)
		if seenIf[key] {
			return c, errors.New("duplicate tunnel interface mapping")
		}
		seenIf[key] = true
		t.Target = target
		c.Tunnels = append(c.Tunnels, Tunnel{ID: "tunnel:" + key, TunnelFile: t})
	}
	seenIf = map[string]bool{}
	for _, v := range w.BusinessVLANs {
		target, ok := ipv4(v.Target)
		if !ok || !validName(v.Name) || v.VLAN < 1 || v.VLAN > 4094 || !vlanPurposes[v.Purpose] {
			return c, fmt.Errorf("business VLAN %q: name, purpose, IPv4 target and VLAN 1..4094 are required", v.Name)
		}
		key := fmt.Sprintf("%s|vlan%d", target, v.VLAN)
		if seenIf[key] {
			return c, errors.New("duplicate business VLAN mapping")
		}
		seenIf[key] = true
		v.Target = target
		c.VLANs = append(c.VLANs, VLAN{ID: "svi:" + key, Interface: fmt.Sprintf("Vlan%d", v.VLAN), VLANFile: v})
	}
	if len(w.Gateways) > MaxGateways || len(w.Resources) > MaxResources {
		return c, errors.New("too many gateways or resources")
	}
	seenGW := map[string]bool{}
	names := map[string]bool{}
	for _, g := range w.Gateways {
		a, ok := ipv4(g.Address)
		job := gatewayJobs[g.Kind]
		if !ok || !validName(g.Name) || job == "" {
			return c, fmt.Errorf("gateway %q: name, known kind and IPv4 address are required", g.Name)
		}
		key := g.Kind + "|" + a
		if seenGW[key] || names[g.Name] {
			return c, fmt.Errorf("gateway %q repeated", g.Name)
		}
		seenGW[key], names[g.Name] = true, true
		g.Address = a
		isKey := g.Kind != "remote"
		if g.Key != nil {
			isKey = *g.Key
		}
		c.Gateways = append(c.Gateways, Gateway{ID: "icmp:" + key, Job: job, Key: isKey, GatewayFile: g})
	}
	for _, t := range c.Tunnels {
		if t.RemoteTarget != "" && !names[t.RemoteTarget] {
			return c, fmt.Errorf("tunnel %q: remote_target names no gateway", t.Name)
		}
	}
	seenRes := map[string]bool{}
	for _, r := range w.Resources {
		a, ok := ipv4(r.Address)
		if !ok || !validName(r.Name) || seenRes[a] || r.Vendor == "" {
			return c, fmt.Errorf("resource %q: name, vendor and a distinct IPv4 address are required", r.Name)
		}
		seenRes[a] = true
		r.Address = a
		r.Vendor = strings.ToLower(strings.TrimSpace(r.Vendor))
		c.Resources = append(c.Resources, Resource{ID: "res:" + a, ResourceFile: r})
	}
	if w.Wireless != nil && w.Wireless.Enabled {
		wl := Wireless{
			Enabled:               true,
			Controller:            strings.TrimSpace(w.Wireless.Controller),
			PublishTargets:        w.Wireless.PublishTargets,
			LabelContractVerified: w.Wireless.LabelContractVerified,
		}
		if !controllerPattern.MatchString(wl.Controller) {
			return c, errors.New("wireless needs the controller exporter address (instance of the unifi job)")
		}
		if len(w.Wireless.Sites) == 0 || len(w.Wireless.Sites) > 16 {
			return c, errors.New("wireless needs 1..16 sites")
		}
		seen := map[string]bool{}
		for _, site := range w.Wireless.Sites {
			if !sitePattern.MatchString(site) || seen[site] {
				return c, errors.New("wireless sites must be distinct site names")
			}
			seen[site] = true
			wl.Sites = append(wl.Sites, site)
		}
		sort.Strings(wl.Sites)
		if len(w.Wireless.APRanges) == 0 || len(w.Wireless.APRanges) > MaxAPRanges {
			return c, fmt.Errorf("wireless needs 1..%d ap_ranges", MaxAPRanges)
		}
		for _, r := range w.Wireless.APRanges {
			p, err := netip.ParsePrefix(strings.TrimSpace(r))
			if err != nil || !p.Addr().Is4() || p.Bits() < 8 || p.Masked() != p {
				return c, errors.New("wireless ap_ranges must be IPv4 networks (prefix /8 or longer, host bits zero)")
			}
			wl.APRanges = append(wl.APRanges, p)
		}
		c.Wireless = wl
	}
	if w.ICMP != nil {
		for _, v := range []*float64{w.ICMP.LossPct} {
			if v != nil && !(*v > 0 && *v <= 100) {
				return c, errors.New("icmp loss_pct must be in (0, 100]")
			}
		}
		if v := w.ICMP.RTTMs; v != nil && !(*v > 0 && *v <= 60000) {
			return c, errors.New("icmp rtt_ms must be in (0, 60000]")
		}
		c.ICMP.Quality = ICMPQuality{LossPct: w.ICMP.LossPct, RTTMs: w.ICMP.RTTMs}
		if len(w.ICMP.Intervals) > 0 {
			c.ICMP.Intervals = map[string]time.Duration{}
		}
		for job, d := range w.ICMP.Intervals {
			if !icmpJobs[job] || d.D() < time.Second || d.D() > time.Minute || d.D()%time.Second != 0 {
				return c, errors.New("icmp intervals name a known ICMP job and a whole number of seconds 1s..1m")
			}
			c.ICMP.Intervals[job] = d.D()
		}
	}
	return c, nil
}

func (c *Config) validateISP(f ISPFile) error {
	isp := ISPConfig{AutoDiscovery: f.AutoDiscovery, DiscoveryMaxAge: f.DiscoveryMaxAge.D()}
	if isp.DiscoveryMaxAge == 0 {
		isp.DiscoveryMaxAge = 30 * time.Minute
	}
	if isp.DiscoveryMaxAge < time.Minute || isp.DiscoveryMaxAge > 24*time.Hour {
		return errors.New("isp discovery_max_age must be 1m..24h")
	}
	if f.AutoDiscovery && len(f.DiscoveryTargets) == 0 {
		return errors.New("isp auto_discovery needs discovery_targets")
	}
	for _, t := range f.DiscoveryTargets {
		a, ok := ipv4(t)
		if !ok {
			return errors.New("isp discovery targets must be IPv4")
		}
		isp.DiscoveryTargets = append(isp.DiscoveryTargets, a)
	}
	for _, k := range f.WANKeywords {
		k = strings.ToLower(strings.TrimSpace(k))
		if k != "" {
			isp.WANKeywords = append(isp.WANKeywords, k)
		}
	}
	if len(isp.WANKeywords) == 0 {
		isp.WANKeywords = DefaultWANKeywords
	}
	if len(f.Lines) > MaxISPLines {
		return fmt.Errorf("at most %d manual ISP lines", MaxISPLines)
	}
	fixed := map[string]bool{}
	for _, l := range f.Lines {
		if !validName(strings.TrimSpace(l.Name)) {
			return errors.New("ISP line names are required")
		}
		l.Name = strings.TrimSpace(l.Name)
		switch l.Role {
		case "", "active", "standby", "independent":
		default:
			return fmt.Errorf("ISP %q: role must be active, standby or independent", l.Name)
		}
		if l.MetricTarget != "" || l.MetricIfIndex != 0 {
			a, ok := ipv4(l.MetricTarget)
			if !ok || l.MetricIfIndex <= 0 || l.MetricIfIndex > 1<<31-1 {
				return fmt.Errorf("ISP %q: metric_target must be IPv4 and metric_ifindex positive", l.Name)
			}
			l.MetricTarget = a
			key := lineID(a, l.MetricIfIndex)
			if fixed[key] {
				return fmt.Errorf("ISP %q: the same target and ifIndex is configured twice", l.Name)
			}
			fixed[key] = true
		}
		for _, p := range []*string{&l.Gateway, &l.WANIP} {
			if *p != "" {
				a, ok := ipv4(*p)
				if !ok {
					return fmt.Errorf("ISP %q: gateway and wan_ip must be IPv4", l.Name)
				}
				*p = a
			}
		}
		isp.Lines = append(isp.Lines, l)
	}
	for _, cap := range f.Capacity {
		if !validName(cap.ISP) || cap.Source == "" || !validName(cap.Source) {
			return errors.New("ISP capacity needs isp and source")
		}
		for _, v := range []*float64{cap.DownMbps, cap.UpMbps} {
			if v != nil && !(*v > 0 && *v <= 1e6) {
				return fmt.Errorf("ISP %q capacity must be within (0, 1e6] Mbps", cap.ISP)
			}
		}
		isp.Capacity = append(isp.Capacity, cap)
	}
	c.ISP = isp
	return nil
}

// lineID is the language-neutral ID of a WAN line: the V1 canonical
// metric_target + metric_ifindex.
func lineID(target string, ifIndex int) string { return fmt.Sprintf("wan:%s#%d", target, ifIndex) }
