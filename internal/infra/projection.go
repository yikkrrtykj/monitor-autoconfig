package infra

import (
	"sort"
	"time"
)

// Domain health states (language-neutral IDs).
const (
	Healthy      = "healthy"
	Degraded     = "degraded"
	Down         = "down"
	Unknown      = "unknown"
	Stale        = "stale"
	Pending      = "pending"
	Unconfigured = "unconfigured"
	Historical   = "historical"
)

// SnapshotSchema is the version of the infra snapshot body.
const SnapshotSchema = 1

// Fetched is the raw result of one refresh's requests, by domain.
type Fetched struct {
	At       time.Time
	Series   map[string][]Series
	Errors   map[string]string
	ByJob    map[string]string // gateway / resource request errors by job
	Requests int
}

// SourceStatus is the collection quality of one domain.
type SourceStatus struct {
	State       string `json:"state"` // ok, error, unconfigured
	Error       string `json:"error,omitempty"`
	LastSuccess string `json:"last_success,omitempty"`
}

// DomainHealth is one domain's verdict.
type DomainHealth struct {
	Domain string `json:"domain"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// Key domains take part in the overall verdict.
	Key bool `json:"key"`
}

// Summary is the health summary.
type Summary struct {
	// State: healthy only when every key domain is healthy (all key
	// targets fresh, trusted and normal).
	State   string         `json:"state"`
	AllGood bool           `json:"all_good"`
	Domains []DomainHealth `json:"domains"`
	// Confidence: complete (every key source ok), partial, none.
	Confidence string `json:"monitoring_confidence"`
	ISPOnline  int    `json:"isp_online"`
	ISPTotal   int    `json:"isp_total"`
	// Infrastructure denominator: key gateway targets (never APs or
	// players).
	InfraTotal   int      `json:"infra_total"`
	InfraUp      int      `json:"infra_up"`
	InfraDown    int      `json:"infra_down"`
	InfraUnknown int      `json:"infra_unknown"`
	Anomalies    []string `json:"device_anomalies"`
	APAnomalies  int      `json:"ap_anomalies"`
}

// Snapshot is the immutable infrastructure projection of one Workspace.
type Snapshot struct {
	Schema      int    `json:"schema"`
	WorkspaceID string `json:"workspace_id"`
	Sequence    int64  `json:"sequence"`
	// BuiltAt is when computation finished; SourceAt the instant the
	// Prometheus requests were evaluated; BuildMillis the refresh's
	// fetch+compute time.
	BuiltAt     string  `json:"built_at"`
	SourceAt    string  `json:"source_at"`
	BuildMillis float64 `json:"build_ms"`
	// FetchMillis is the Prometheus part of BuildMillis, ComputeMillis
	// the computation and serialisation.
	FetchMillis   float64                 `json:"fetch_ms"`
	ComputeMillis float64                 `json:"compute_ms"`
	Requests      int                     `json:"prometheus_requests"`
	Summary       Summary                 `json:"summary"`
	WAN           WANResult               `json:"wan"`
	HA            HAResult                `json:"ha"`
	RemoteOB      BCResult                `json:"remote_ob"`
	VLANs         BCResult                `json:"business_vlans"`
	Gateways      []GatewayResult         `json:"gateways"`
	Resources     []DeviceResources       `json:"resources"`
	Wireless      WirelessSummary         `json:"wireless"`
	Discovery     []TargetDiscovery       `json:"discovery"`
	Sources       map[string]SourceStatus `json:"sources"`
	HistoryLen    int                     `json:"history_lines"`
}

// BuildInput is everything one projection needs.
type BuildInput struct {
	Config         Config
	Inventory      Inventory
	Fetched        Fetched
	APTargets      APTargetSet
	PreviousActive string
	LastSuccess    map[string]string
	Sequence       int64
}

// Queries returns the fixed request set of a refresh for cfg / inv.
func Queries(cfg Config, inv Inventory, aps APTargetSet) []Query {
	var qs []Query
	if q, ok := WANQuery(inv.Lines); ok {
		qs = append(qs, q)
	}
	if q, ok := HAQuery(cfg.Firewall); ok {
		qs = append(qs, q)
	}
	qs = append(qs, BCQueries(DomainRemoteOB, tunnelItems(cfg.Tunnels))...)
	qs = append(qs, BCQueries(DomainBusinessVLAN, vlanItems(cfg.VLANs))...)
	gws := GatewayTargets(cfg.Gateways, inv.Lines)
	if cfg.Wireless.Enabled {
		gws = append(gws, APGatewayTargets(aps)...)
		qs = append(qs, WirelessQueries()...)
	}
	qs = append(qs, GatewayQueries(gws)...)
	qs = append(qs, ResourceQueries(cfg.Resources)...)
	return qs
}

// Build computes the snapshot. It performs no I/O.
func Build(in BuildInput, now time.Time) *Snapshot {
	f := in.Fetched
	cfg := in.Config
	s := &Snapshot{Schema: SnapshotSchema, WorkspaceID: cfg.WorkspaceID, Sequence: in.Sequence, SourceAt: stamp(f.At),
		Requests: f.Requests, Sources: map[string]SourceStatus{}, Discovery: in.Inventory.Discovery, HistoryLen: len(in.Inventory.History)}
	if s.Discovery == nil {
		s.Discovery = []TargetDiscovery{}
	}
	at := f.At
	s.WAN = ComputeWAN(in.Inventory.Lines, f.Series["wan"], f.Errors["wan"], cfg.FirewallScrapeInterval, at, at)
	gws := GatewayTargets(cfg.Gateways, in.Inventory.Lines)
	apTargets := APGatewayTargets(in.APTargets)
	all := gws
	if cfg.Wireless.Enabled {
		all = append(append([]GatewayTarget{}, gws...), apTargets...)
	}
	icmp := ComputeGateways(all, f.Series["gateway"], f.ByJob, at)
	var infraICMP, apICMP []GatewayResult
	for _, r := range icmp {
		if r.Job == APPingJob {
			apICMP = append(apICMP, r)
		} else {
			infraICMP = append(infraICMP, r)
		}
	}
	if infraICMP == nil {
		infraICMP = []GatewayResult{}
	}
	s.Gateways = infraICMP
	s.HA = ComputeHA(cfg.Firewall, f.Series["ha"], f.Errors["ha"], ReachabilityOf(infraICMP, "infra-fw-ping", "infra-fw-unit-ping"), in.PreviousActive, at)
	for _, l := range s.WAN.Lines {
		if cfg.Firewall != nil && l.Counted() && l.MetricTarget == cfg.Firewall.VIP {
			s.HA.WANLines = append(s.HA.WANLines, l.ID)
		}
	}
	s.RemoteOB = ComputeBC(DomainRemoteOB, tunnelItems(cfg.Tunnels), f.Series[DomainRemoteOB], f.Errors[DomainRemoteOB], cfg.FirewallScrapeInterval, at, at)
	remote := ReachabilityOf(infraICMP, "custom-ping")
	byName := map[string]string{}
	for _, g := range cfg.Gateways {
		byName[g.Name] = g.Address
	}
	for i, it := range s.RemoteOB.Items {
		if it.RemoteTarget != "" {
			s.RemoteOB.Items[i].RemoteReachability = reachOf(remote, byName[it.RemoteTarget]).State
		}
	}
	s.VLANs = ComputeBC(DomainBusinessVLAN, vlanItems(cfg.VLANs), f.Series[DomainBusinessVLAN], f.Errors[DomainBusinessVLAN], cfg.SwitchIfmibInterval, at, at)
	s.Resources = ComputeResources(cfg.Resources, f.Series["resource"], f.ByJob, at)
	s.Wireless = ComputeWireless(cfg.Wireless.Enabled, in.APTargets, f.Series["wireless"], f.Errors["wireless"], apICMP, at)
	for _, d := range []string{"wan", "ha", DomainRemoteOB, DomainBusinessVLAN, "gateway", "resource", "wireless"} {
		st := SourceStatus{State: "ok", LastSuccess: in.LastSuccess[d]}
		if e := f.Errors[d]; e != "" {
			st.State, st.Error = "error", e
			if d == "gateway" || d == "resource" {
				st.State = "partial"
			}
		} else if _, asked := f.Series[d]; !asked {
			st.State = "unconfigured"
		}
		s.Sources[d] = st
	}
	s.Summary = summarize(cfg, s, in.Inventory)
	s.BuiltAt = stamp(now)
	return s
}

func summarize(cfg Config, s *Snapshot, inv Inventory) Summary {
	sum := Summary{Anomalies: []string{}}
	add := func(domain, state, reason string, key bool) {
		sum.Domains = append(sum.Domains, DomainHealth{Domain: domain, State: state, Reason: reason, Key: key})
	}
	// ISP / WAN.
	counted, ok := 0, 0
	for _, l := range s.WAN.Lines {
		if !l.Counted() {
			continue
		}
		counted++
		if l.Quality == "ok" {
			ok++
		}
	}
	sum.ISPTotal = counted
	// ISP online: a counted line whose gateway answers ICMP. The gateway
	// answering does not prove the public route.
	gw := map[string]string{}
	for _, g := range s.Gateways {
		if g.Kind == "isp_gateway" {
			gw[g.Address] = g.State
		}
	}
	for _, l := range s.WAN.Lines {
		if l.Counted() && (gw[l.Gateway] == "up" || gw[l.Gateway] == "lossy") {
			sum.ISPOnline++
		}
	}
	switch {
	case counted == 0 && !cfg.ISP.AutoDiscovery && len(cfg.ISP.Lines) == 0:
		add("wan", Unconfigured, "", false)
	case counted == 0 && neverDiscovered(inv):
		add("wan", Pending, "discovery_pending", true)
	case s.WAN.Error != "":
		add("wan", Unknown, "source_error", true)
	case counted == 0:
		add("wan", Unknown, "no_counted_lines", true)
	case ok == counted:
		add("wan", Healthy, "", true)
	case allQuality(s.WAN.Lines, "stale"):
		add("wan", Stale, "", true)
	default:
		add("wan", Degraded, "lines_without_valid_rate", true)
	}
	// HA.
	switch {
	case s.HA.State == "unconfigured":
		add("ha", Unconfigured, "", false)
	case s.HA.Status == "normal" || s.HA.Status == "single_unit":
		add("ha", Healthy, "", true)
	case s.HA.Status == "standby_faulty":
		add("ha", Degraded, s.HA.Status, true)
	case s.HA.Status == "no_active" || s.HA.Status == "dual_active_suspected":
		add("ha", Down, s.HA.Status, true)
	default:
		add("ha", Unknown, s.HA.Status, true)
	}
	if s.HA.RoleSwitched {
		sum.Anomalies = append(sum.Anomalies, "ha_role_switched")
	}
	sum.Anomalies = append(sum.Anomalies, s.HA.Notes...)
	bc := func(domain string, r BCResult) {
		switch {
		case r.State == "unconfigured":
			add(domain, Unconfigured, "", false)
			return
		case r.State == "error":
			add(domain, Unknown, "source_error", true)
			return
		}
		up, down, stale := 0, 0, 0
		for _, it := range r.Items {
			switch {
			case it.InterfaceStatus == "down":
				down++
				sum.Anomalies = append(sum.Anomalies, domain+"_down:"+it.ID)
			case it.TrafficValidity == "stale":
				stale++
			case it.InterfaceStatus == "up" && it.TrafficValidity == "valid":
				up++
			}
		}
		switch {
		case up == len(r.Items):
			add(domain, Healthy, "", true)
		case down == len(r.Items):
			add(domain, Down, "", true)
		case stale == len(r.Items):
			add(domain, Stale, "", true)
		case down > 0:
			add(domain, Degraded, "interfaces_down", true)
		default:
			add(domain, Unknown, "items_without_valid_data", true)
		}
	}
	bc(DomainRemoteOB, s.RemoteOB)
	bc(DomainBusinessVLAN, s.VLANs)
	// Gateways: key targets form the infrastructure denominator.
	keyN := 0
	for _, g := range s.Gateways {
		if !g.Key {
			continue
		}
		keyN++
		switch g.State {
		case "up", "lossy":
			sum.InfraUp++
		case "down":
			sum.InfraDown++
			sum.Anomalies = append(sum.Anomalies, "gateway_down:"+g.ID)
		default:
			sum.InfraUnknown++
		}
	}
	sum.InfraTotal = keyN
	switch {
	case keyN == 0:
		add("gateway", Unconfigured, "", false)
	case sum.InfraUp == keyN && noLossy(s.Gateways):
		add("gateway", Healthy, "", true)
	case sum.InfraDown == keyN:
		add("gateway", Down, "", true)
	case sum.InfraDown > 0 || sum.InfraUp == keyN:
		add("gateway", Degraded, "", true)
	default:
		add("gateway", Unknown, "targets_without_valid_samples", true)
	}
	// Resources: anomalies only (not a key domain; Unsupported is not bad).
	for _, d := range s.Resources {
		if d.CPUPercent.Value != nil && *d.CPUPercent.Value >= 90 {
			sum.Anomalies = append(sum.Anomalies, "cpu_high:"+d.ID)
		}
		if d.MemoryUsedFraction.Value != nil && *d.MemoryUsedFraction.Value >= 0.9 {
			sum.Anomalies = append(sum.Anomalies, "memory_high:"+d.ID)
		}
		if d.ErrorPorts.Value != nil && *d.ErrorPorts.Value > 0 {
			sum.Anomalies = append(sum.Anomalies, "interface_errors:"+d.ID)
		}
	}
	sum.APAnomalies = s.Wireless.ICMP.Down
	if len(s.Resources) == 0 {
		add("resource", Unconfigured, "", false)
	} else {
		add("resource", resourceState(s.Resources), "", false)
	}
	if !cfg.Wireless.Enabled {
		add("wireless", Unconfigured, "", false)
	} else {
		st := Healthy
		switch {
		case s.Wireless.State == "error" || s.Wireless.Controller.Scrape != "up":
			st = Unknown
		case s.Wireless.ICMP.Down > 0:
			st = Degraded
		}
		add("wireless", st, "", false)
	}
	sort.Strings(sum.Anomalies)
	// Overall: worst key domain; healthy only when all key domains are.
	keys, healthy, complete := 0, 0, 0
	worst := Healthy
	rank := map[string]int{Healthy: 0, Degraded: 1, Pending: 2, Stale: 3, Unknown: 4, Down: 5}
	for _, d := range sum.Domains {
		if !d.Key {
			continue
		}
		keys++
		if d.State == Healthy {
			healthy++
		}
		if d.State == Healthy || d.State == Degraded || d.State == Down {
			complete++
		}
		if rank[d.State] > rank[worst] {
			worst = d.State
		}
	}
	switch {
	case keys == 0:
		sum.State, sum.Confidence = Unconfigured, "none"
	default:
		sum.State = worst
		sum.AllGood = healthy == keys
		sum.Confidence = map[bool]string{true: "complete", false: "partial"}[complete == keys]
		if complete == 0 {
			sum.Confidence = "none"
		}
	}
	return sum
}

func neverDiscovered(inv Inventory) bool {
	for _, d := range inv.Discovery {
		if d.LastSuccess != "" {
			return false
		}
	}
	return true
}

func allQuality(ls []WANLine, q string) bool {
	n := 0
	for _, l := range ls {
		if l.Counted() {
			if l.Quality != q {
				return false
			}
			n++
		}
	}
	return n > 0
}

func noLossy(gs []GatewayResult) bool {
	for _, g := range gs {
		if g.Key && g.State == "lossy" {
			return false
		}
	}
	return true
}

func resourceState(rs []DeviceResources) string {
	known := 0
	for _, d := range rs {
		if d.CPUPercent.State == "ok" || d.CPUPercent.State == "unsupported" {
			known++
		}
	}
	if known == len(rs) {
		return Healthy
	}
	return Unknown
}
