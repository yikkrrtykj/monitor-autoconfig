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
	// DomainAt is when each domain's requests were evaluated.
	DomainAt map[string]time.Time
}

// SourceStatus is the collection quality of one domain.
type SourceStatus struct {
	State       string `json:"state"` // ok, error, partial, unconfigured
	Error       string `json:"error,omitempty"`
	LastSuccess string `json:"last_success,omitempty"`
	// SourceAt is when the domain's requests were evaluated (domains
	// refresh at their own cadence, B2-R06).
	SourceAt string `json:"source_at,omitempty"`
}

// Monitoring confidence of a domain or of the whole summary.
const (
	ConfidenceComplete = "complete"
	ConfidencePartial  = "partial"
	ConfidenceNone     = "none"
)

// DomainHealth is one domain's verdict. Health (State) and monitoring
// confidence are separate facts (B2-R04): State says what the trusted
// evidence shows (healthy, degraded, down, or unknown when nothing is
// known); Confidence says how much of the domain that evidence covers.
type DomainHealth struct {
	Domain     string `json:"domain"`
	State      string `json:"state"`
	Confidence string `json:"confidence"`
	Reason     string `json:"reason,omitempty"`
	// Key domains take part in the overall verdict.
	Key bool `json:"key"`
	// SourceAt is the evaluation instant of the domain's data; ValidUntil
	// when its verdict expires (a read after it reports the domain stale
	// without any I/O).
	SourceAt   string `json:"source_at,omitempty"`
	ValidUntil string `json:"valid_until,omitempty"`
	// Unverified lists facts of the domain no trusted source covers (for
	// example a tunnel's SA state): never reported healthy.
	Unverified []string `json:"unverified,omitempty"`
}

// Summary is the health summary of a snapshot body: per-domain verdicts
// and counts. The overall verdict (state, all_good, monitoring
// confidence) is evaluated at read time from the domains' validity
// (Verdict), so a served body never contradicts it.
type Summary struct {
	Domains   []DomainHealth `json:"domains"`
	ISPOnline int            `json:"isp_online"`
	// ISPTotal counts configured or discovered logical lines (counted,
	// unbound, ambiguous or without a trusted binding alike).
	ISPTotal   int `json:"isp_total"`
	ISPCounted int `json:"isp_counted"`
	// Infrastructure denominator: key gateway targets (never APs or
	// players).
	InfraTotal   int      `json:"infra_total"`
	InfraUp      int      `json:"infra_up"`
	InfraDown    int      `json:"infra_down"`
	InfraUnknown int      `json:"infra_unknown"`
	Anomalies    []string `json:"device_anomalies"`
	APAnomalies  int      `json:"ap_anomalies"`
	// Build-time verdict (in-process; the served verdict is Verdict at
	// read time).
	State      string `json:"-"`
	AllGood    bool   `json:"-"`
	Confidence string `json:"-"`
}

// Verdict is the overall verdict at one instant.
type Verdict struct {
	// State: down or degraded when a key domain shows that fault;
	// healthy only when every key domain is healthy; unknown otherwise
	// (unconfigured when no key domain exists). Stale domains count as
	// unknown.
	State string `json:"state"`
	// Confidence: complete only when every key domain is complete and
	// valid; none when no key domain has any trusted evidence.
	Confidence string `json:"monitoring_confidence"`
	// AllGood: healthy with complete confidence and nothing expired.
	AllGood bool     `json:"all_good"`
	Expired []string `json:"expired_domains"`
}

// Evaluate computes the verdict of domains at now (pure, no I/O).
func Evaluate(domains []DomainHealth, now time.Time) Verdict {
	v := Verdict{Expired: []string{}}
	keys, healthy, complete, none := 0, 0, 0, 0
	down, degraded := false, false
	for _, d := range domains {
		if !d.Key {
			continue
		}
		keys++
		state, conf := d.State, d.Confidence
		if d.ValidUntil != "" && now.After(parseStamp(d.ValidUntil)) {
			v.Expired = append(v.Expired, d.Domain)
			state, conf = Stale, ConfidenceNone
		}
		switch state {
		case Down:
			down = true
		case Degraded:
			degraded = true
		case Healthy:
			healthy++
		}
		switch conf {
		case ConfidenceComplete:
			complete++
		case ConfidenceNone, "":
			none++
		}
	}
	switch {
	case keys == 0:
		v.State, v.Confidence = Unconfigured, ConfidenceNone
		return v
	case down:
		v.State = Down
	case degraded:
		v.State = Degraded
	case healthy == keys:
		v.State = Healthy
	default:
		v.State = Unknown
	}
	switch {
	case complete == keys:
		v.Confidence = ConfidenceComplete
	case none == keys:
		v.Confidence = ConfidenceNone
	default:
		v.Confidence = ConfidencePartial
	}
	v.AllGood = v.State == Healthy && v.Confidence == ConfidenceComplete && len(v.Expired) == 0
	return v
}

// Snapshot is the immutable infrastructure projection of one Workspace.
type Snapshot struct {
	Schema      int    `json:"schema"`
	WorkspaceID string `json:"workspace_id"`
	// ConfigGeneration is the configuration generation the snapshot was
	// computed for (B2-R06); Scope names the background principal's scope.
	ConfigGeneration int64  `json:"config_generation"`
	Scope            string `json:"scope"`
	Sequence         int64  `json:"sequence"`
	// BuiltAt is when computation finished; SourceAt the newest instant
	// the Prometheus requests were evaluated (each domain has its own,
	// Sources[d].SourceAt); BuildMillis the refresh's fetch+compute time.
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
	// Bindings is the attribution of the device subjects, re-read after
	// the requests (B2-R01); Scopes the target scope of non-device
	// addresses ("ok" or the reason).
	Bindings         Bindings
	Scopes           map[string]string
	Generation       int64
	WirelessConflict bool
}

// Domain cadences (B2-R06): each domain is requested at its own period
// and its verdict is valid for three periods. ICMP follows the 1-5 s
// Blackbox jobs; WAN and tunnels the 10 s firewall scrape; SVIs the 30 s
// switch IF-MIB scrape; HA, resources and the controller change slowly.
// No production scrape interval changes.
var domainCadence = map[string]time.Duration{
	"gateway": 5 * time.Second, "wan": 10 * time.Second, DomainRemoteOB: 10 * time.Second,
	DomainBusinessVLAN: 30 * time.Second, "ha": 30 * time.Second, "resource": 30 * time.Second, "wireless": 30 * time.Second,
}

// Domains lists every domain in a fixed order.
var Domains = []string{"wan", "ha", DomainRemoteOB, DomainBusinessVLAN, "gateway", "resource", "wireless"}

// Cadence returns the refresh period of a domain.
func Cadence(domain string) time.Duration { return domainCadence[domain] }

// Subjects returns the attribution subjects of every device metric of a
// configuration: WAN interfaces (target + ifIndex), tunnel and SVI
// interfaces (target + interface names), HA units and resource devices.
func Subjects(cfg Config, inv Inventory) []Subject {
	out := WANSubjects(inv.Lines)
	for _, l := range cfg.ISP.Lines {
		if l.MetricTarget != "" {
			out = append(out, Subject{Key: lineID(l.MetricTarget, l.MetricIfIndex), Address: l.MetricTarget, IfIndex: l.MetricIfIndex})
		}
	}
	for _, it := range append(tunnelItems(cfg.Tunnels), vlanItems(cfg.VLANs)...) {
		out = append(out, Subject{Key: it.ID, Address: it.Target, PortNames: it.Names})
	}
	if cfg.Firewall != nil {
		for _, u := range cfg.Firewall.Units {
			out = append(out, Subject{Key: haKey(u.Address), Address: u.Address})
		}
	}
	for _, r := range cfg.Resources {
		out = append(out, Subject{Key: r.ID, Address: r.Address})
	}
	seen := map[string]bool{}
	uniq := out[:0]
	for _, s := range out {
		if !seen[s.Key] {
			seen[s.Key] = true
			uniq = append(uniq, s)
		}
	}
	return uniq
}

func haKey(addr string) string { return "ha:" + addr }

// TargetAddresses are the non-device target addresses whose scope is
// checked (ICMP targets and AP addresses).
func TargetAddresses(cfg Config, inv Inventory, aps APTargetSet) []string {
	var out []string
	for _, t := range GatewayTargets(cfg.Gateways, inv.Lines) {
		out = append(out, t.Address)
	}
	for _, t := range aps.Targets {
		out = append(out, t.IP)
	}
	return uniqueStrings(out)
}

// ScopeTargets marks each target with its scope verdict.
func ScopeTargets(ts []GatewayTarget, scopes map[string]string) []GatewayTarget {
	out := make([]GatewayTarget, len(ts))
	for i, t := range ts {
		t.Scope = "ok"
		if v, ok := scopes[t.Job+"|"+t.Address]; ok {
			t.Scope = v
		}
		out[i] = t
	}
	return out
}

// DomainQueries returns the fixed request set of each domain for cfg /
// inv (targets outside their scope are not requested).
func DomainQueries(cfg Config, inv Inventory, aps APTargetSet, scopes map[string]string) map[string][]Query {
	qs := map[string][]Query{}
	qs["wan"] = WANQueries(inv.Lines)
	if q, ok := HAQuery(cfg.Firewall); ok {
		qs["ha"] = []Query{q}
	}
	qs[DomainRemoteOB] = BCQueries(DomainRemoteOB, tunnelItems(cfg.Tunnels))
	qs[DomainBusinessVLAN] = BCQueries(DomainBusinessVLAN, vlanItems(cfg.VLANs))
	gws := GatewayTargets(cfg.Gateways, inv.Lines)
	if cfg.Wireless.Enabled {
		gws = append(gws, APGatewayTargets(aps)...)
		qs["wireless"] = WirelessQueries(cfg.Wireless)
	}
	qs["gateway"] = GatewayQueries(ScopeTargets(gws, scopes))
	qs["resource"] = ResourceQueries(cfg.Resources)
	for d, q := range qs {
		if len(q) == 0 {
			delete(qs, d)
		}
	}
	return qs
}

// Queries returns every request of a refresh (all domains).
func Queries(cfg Config, inv Inventory, aps APTargetSet) []Query {
	var out []Query
	qs := DomainQueries(cfg, inv, aps, nil)
	for _, d := range Domains {
		out = append(out, qs[d]...)
	}
	return out
}

func (f Fetched) at(domain string) time.Time {
	if t, ok := f.DomainAt[domain]; ok && !t.IsZero() {
		return t
	}
	return f.At
}

// Build computes the snapshot. It performs no I/O.
func Build(in BuildInput, now time.Time) *Snapshot {
	f := in.Fetched
	cfg := in.Config
	s := &Snapshot{Schema: SnapshotSchema, WorkspaceID: cfg.WorkspaceID, ConfigGeneration: in.Generation, Scope: "workspace:" + cfg.WorkspaceID,
		Sequence: in.Sequence, SourceAt: stamp(f.At), Requests: f.Requests, Sources: map[string]SourceStatus{}, Discovery: in.Inventory.Discovery,
		HistoryLen: len(in.Inventory.History)}
	if s.Discovery == nil {
		s.Discovery = []TargetDiscovery{}
	}
	evalNow := func(d string) time.Time {
		at := f.at(d)
		if now.Before(at) {
			return at
		}
		return now
	}
	b := in.Bindings
	s.WAN = ComputeWAN(in.Inventory.Lines, f.Series["wan"], f.Errors["wan"], b, cfg.FirewallScrapeInterval, f.at("wan"), evalNow("wan"))
	gws := ScopeTargets(GatewayTargets(cfg.Gateways, in.Inventory.Lines), in.Scopes)
	apTargets := ScopeTargets(APGatewayTargets(in.APTargets), in.Scopes)
	all := gws
	if cfg.Wireless.Enabled {
		all = append(append([]GatewayTarget{}, gws...), apTargets...)
	}
	gat := f.at("gateway")
	icmp := ComputeGateways(all, f.Series["gateway"], f.ByJob, cfg.ICMP.Quality, cfg.ICMP.Intervals, gat)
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
	haSeries := f.Series["ha"]
	haAt := f.at("ha")
	var haCurOK []bool
	if cfg.Firewall != nil {
		haCurOK = make([]bool, len(cfg.Firewall.Units))
		var kept []Series
		if b.Active {
			for i, u := range cfg.Firewall.Units {
				k, _, ok := filterCurrentAttributed(pick(haSeries, map[string]string{"target_ip": u.Address}), b.Get(haKey(u.Address)), haAt)
				haCurOK[i] = ok
				kept = append(kept, k...)
			}
		} else {
			for _, u := range cfg.Firewall.Units {
				for _, x := range pick(haSeries, map[string]string{"target_ip": u.Address}) {
					kept = append(kept, Series{Labels: x.Labels})
				}
			}
		}
		haSeries = kept
	}
	s.HA = ComputeHA(cfg.Firewall, haSeries, f.Errors["ha"], ReachabilityOf(infraICMP, "infra-fw-ping", "infra-fw-unit-ping"), in.PreviousActive, evalNow("ha"))
	if cfg.Firewall != nil {
		for i, u := range s.HA.Units {
			if s.HA.Units[i].HAQuality == "missing" {
				if !b.Active && f.Errors["ha"] == "" {
					s.HA.Units[i].HAQuality = "workspace_inactive"
				} else if bb := b.Get(haKey(u.Address)); bb.State != BindingBound || !haCurOK[i] {
					s.HA.Units[i].HAQuality = "no_device_binding"
				}
			}
		}
	}
	for _, l := range s.WAN.Lines {
		if cfg.Firewall != nil && l.Counted() && l.MetricTarget == cfg.Firewall.VIP {
			s.HA.WANLines = append(s.HA.WANLines, l.ID)
		}
	}
	s.RemoteOB = ComputeBC(DomainRemoteOB, tunnelItems(cfg.Tunnels), f.Series[DomainRemoteOB], f.Errors[DomainRemoteOB], b, cfg.FirewallScrapeInterval, f.at(DomainRemoteOB), evalNow(DomainRemoteOB))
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
	s.VLANs = ComputeBC(DomainBusinessVLAN, vlanItems(cfg.VLANs), f.Series[DomainBusinessVLAN], f.Errors[DomainBusinessVLAN], b, cfg.SwitchIfmibInterval, f.at(DomainBusinessVLAN), evalNow(DomainBusinessVLAN))
	var resSeries []Series
	resAt := f.at("resource")
	byTarget := map[string][]Series{}
	for _, x := range f.Series["resource"] {
		byTarget[x.Labels["target_ip"]] = append(byTarget[x.Labels["target_ip"]], x)
	}
	resSegs := make([]Seg, len(cfg.Resources))
	resCurOK := make([]bool, len(cfg.Resources))
	for i, r := range cfg.Resources {
		if b.Active {
			kept, seg, ok := filterCurrentAttributed(byTarget[r.Address], b.Get(r.ID), resAt)
			resSegs[i], resCurOK[i] = seg, ok
			resSeries = append(resSeries, kept...)
		} else {
			for _, x := range byTarget[r.Address] {
				resSeries = append(resSeries, Series{Labels: x.Labels})
			}
		}
	}
	s.Resources = ComputeResources(cfg.Resources, resSeries, f.ByJob, resAt)
	for i, r := range cfg.Resources {
		if i < len(s.Resources) {
			if !b.Active {
				s.Resources[i].Binding = BindingInactive
				continue
			}
			bb := b.Get(r.ID)
			switch {
			case bb.State != BindingBound:
				s.Resources[i].Binding = bb.State
			case !resCurOK[i]:
				s.Resources[i].Binding = "not_current"
			default:
				s.Resources[i].DeviceID = resSegs[i].DeviceID
			}
		}
	}
	s.Wireless = ComputeWireless(cfg.Wireless.Enabled, in.APTargets, f.Series["wireless"], f.Errors["wireless"], apICMP, f.at("wireless"))
	if cfg.Wireless.Enabled && in.WirelessConflict {
		s.Wireless.State = "scope_conflict"
	}
	newest := time.Time{}
	for _, d := range Domains {
		st := SourceStatus{State: "ok", LastSuccess: in.LastSuccess[d]}
		if t := f.DomainAt[d]; !t.IsZero() {
			st.SourceAt = stamp(t)
			if t.After(newest) {
				newest = t
			}
		}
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
	if !newest.IsZero() {
		s.SourceAt = stamp(newest)
	}
	s.Summary = summarize(cfg, s, in.Inventory, f, b)
	s.BuiltAt = stamp(now)
	v := Evaluate(s.Summary.Domains, now)
	s.Summary.State, s.Summary.AllGood, s.Summary.Confidence = v.State, v.AllGood, v.Confidence
	return s
}

// relevantLine: a logical, non-historical line that is not a member
// view (configured, discovered, unbound or ambiguous alike).
func relevantLine(l WANLine) bool {
	return l.State != LineHistorical && l.Observation == ObservationLogical && l.DuplicateOf == ""
}

func clampValid(cur, cand time.Time) time.Time {
	if cand.IsZero() {
		return cur
	}
	if cur.IsZero() || cand.Before(cur) {
		return cand
	}
	return cur
}

func clampSampleAge(cur time.Time, s *string, maxAge time.Duration) time.Time {
	if s == nil || *s == "" || maxAge <= 0 {
		return cur
	}
	ts := parseStamp(*s)
	if ts.IsZero() {
		return cur
	}
	return clampValid(cur, ts.Add(maxAge))
}

func summarize(cfg Config, s *Snapshot, inv Inventory, f Fetched, b Bindings) Summary {
	sum := Summary{Anomalies: []string{}}
	gw := map[string]GatewayResult{}
	for _, g := range s.Gateways {
		if g.Kind == "isp_gateway" {
			gw[g.Address] = g
		}
	}
	domainValidUntil := func(dom string, t time.Time) time.Time {
		if t.IsZero() {
			return time.Time{}
		}
		vu := t.Add(3 * Cadence(dom))
		if !b.Active {
			return clampValid(vu, t)
		}
		switch dom {
		case "wan":
			wanMaxAge := wanRules(cfg.FirewallScrapeInterval).MaxAge
			for _, l := range s.WAN.Lines {
				if !relevantLine(l) {
					continue
				}
				vu = clampSampleAge(vu, l.In.SampleAt, wanMaxAge)
				vu = clampSampleAge(vu, l.Out.SampleAt, wanMaxAge)
				vu = clampValid(vu, b.Get(l.ID).ValidUntil(t))
				if l.Gateway != "" {
					if g, has := gw[l.Gateway]; has {
						if gt := f.DomainAt["gateway"]; !gt.IsZero() {
							vu = clampValid(vu, gt.Add(3*Cadence("gateway")))
						}
						vu = clampSampleAge(vu, g.SampleAt, FreshAge(jobInterval(g.Job, cfg.ICMP.Intervals)))
					}
				}
			}
			if cfg.ISP.AutoDiscovery && cfg.ISP.DiscoveryMaxAge > 0 {
				for _, td := range inv.Discovery {
					if ls := parseStamp(td.LastSuccess); !ls.IsZero() {
						vu = clampValid(vu, ls.Add(cfg.ISP.DiscoveryMaxAge))
					}
				}
			}
		case "ha":
			for _, u := range s.HA.Units {
				vu = clampSampleAge(vu, u.HASampleAt, HAFreshSeconds*time.Second)
				vu = clampValid(vu, b.Get(haKey(u.Address)).ValidUntil(t))
			}
			if s.HA.VIP != "" {
				if gt := f.DomainAt["gateway"]; !gt.IsZero() {
					vu = clampValid(vu, gt.Add(3*Cadence("gateway")))
				}
				if s.HA.VIPReach.SampleAt != nil {
					vipJob := "infra-fw-ping"
					for _, g := range s.Gateways {
						if g.Address == s.HA.VIP && (g.Job == "infra-fw-ping" || g.Job == "infra-fw-unit-ping") {
							vipJob = g.Job
							if g.Job == "infra-fw-ping" {
								break
							}
						}
					}
					vu = clampSampleAge(vu, s.HA.VIPReach.SampleAt, FreshAge(jobInterval(vipJob, cfg.ICMP.Intervals)))
				}
			}
		case DomainRemoteOB:
			maxAge := bcJobs[DomainRemoteOB].maxAge
			for _, it := range s.RemoteOB.Items {
				vu = clampSampleAge(vu, it.RX.SampleAt, maxAge)
				vu = clampSampleAge(vu, it.TX.SampleAt, maxAge)
				vu = clampSampleAge(vu, it.InterfaceSampleAt, maxAge)
				vu = clampValid(vu, b.Get(it.ID).ValidUntil(t))
			}
		case DomainBusinessVLAN:
			maxAge := bcJobs[DomainBusinessVLAN].maxAge
			for _, it := range s.VLANs.Items {
				vu = clampSampleAge(vu, it.RX.SampleAt, maxAge)
				vu = clampSampleAge(vu, it.TX.SampleAt, maxAge)
				vu = clampSampleAge(vu, it.InterfaceSampleAt, maxAge)
				vu = clampValid(vu, b.Get(it.ID).ValidUntil(t))
			}
		case "gateway":
			for _, g := range s.Gateways {
				if !g.Key {
					continue
				}
				vu = clampSampleAge(vu, g.SampleAt, FreshAge(jobInterval(g.Job, cfg.ICMP.Intervals)))
			}
		case "resource":
			for _, d := range s.Resources {
				vu = clampSampleAge(vu, d.CPUPercent.SampleAt, resourceAge)
				vu = clampSampleAge(vu, d.MemoryUsedFraction.SampleAt, resourceAge)
				vu = clampSampleAge(vu, d.UptimeSeconds.SampleAt, uptimeAge)
				vu = clampValid(vu, b.Get(d.ID).ValidUntil(t))
			}
		case "wireless":
			if ups := pick(f.Series["wireless"], map[string]string{"__name__": "up", "job": WirelessJob}); len(ups) == 1 {
				if u, ok := latest(ups[0].Samples); ok {
					vu = clampValid(vu, u.At.Add(apInfoAge))
				}
			}
			if ls := parseStamp(s.Wireless.Targets.LastSuccess); !ls.IsZero() {
				vu = clampValid(vu, ls.Add(APTargetMaxStale))
			}
			if s.Wireless.State == "scope_conflict" {
				vu = clampValid(vu, t)
			}
		}
		return vu
	}
	add := func(d DomainHealth) {
		if t := f.DomainAt[d.Domain]; !t.IsZero() && d.State != Unconfigured {
			d.SourceAt = stamp(t)
			d.ValidUntil = stamp(domainValidUntil(d.Domain, t))
		}
		sum.Domains = append(sum.Domains, d)
	}
	// ISP / WAN. Health: a fault fact of a line (its gateway down or
	// degraded). Confidence: every relevant line has a trusted, valid,
	// continuity-confirmed rate (an unbound, ambiguous or unattributed
	// configured line makes it partial: never All Good).
	relevant, ok, okConfirmed, faults, downLines := 0, 0, 0, 0, 0
	for _, l := range s.WAN.Lines {
		if !relevantLine(l) {
			continue
		}
		relevant++
		if l.Counted() {
			sum.ISPCounted++
		}
		if l.Quality == "ok" {
			ok++
			if l.In.Continuity == "confirmed" && l.Out.Continuity == "confirmed" {
				okConfirmed++
			}
		}
		if g, has := gw[l.Gateway]; has && l.Gateway != "" {
			switch g.State {
			case "up":
				sum.ISPOnline++
			case Degraded:
				sum.ISPOnline++
				faults++
			case Down:
				faults++
				downLines++
				sum.Anomalies = append(sum.Anomalies, "isp_gateway_down:"+l.ID)
			}
		}
	}
	sum.ISPTotal = relevant
	wan := DomainHealth{Domain: "wan", Key: true}
	switch {
	case relevant == 0 && !cfg.ISP.AutoDiscovery && len(cfg.ISP.Lines) == 0:
		wan.State, wan.Confidence, wan.Key = Unconfigured, ConfidenceNone, false
	case relevant == 0 && neverDiscovered(inv):
		wan.State, wan.Confidence, wan.Reason = Pending, ConfidenceNone, "discovery_pending"
	case relevant == 0:
		wan.State, wan.Confidence, wan.Reason = Unknown, ConfidenceNone, "no_lines"
	default:
		switch {
		case downLines == relevant:
			wan.State = Down
		case faults > 0:
			wan.State = Degraded
		case ok > 0 || sum.ISPOnline > 0:
			wan.State = Healthy
		default:
			wan.State = Unknown
		}
		switch {
		case s.WAN.Error != "":
			wan.Confidence, wan.Reason = ConfidenceNone, "source_error"
			if wan.State == Healthy {
				wan.State = Unknown
			}
		case okConfirmed == relevant && s.WAN.Total.Ambiguous == 0:
			wan.Confidence = ConfidenceComplete
		case ok == 0:
			wan.Confidence, wan.Reason = ConfidenceNone, "no_trusted_rate"
		default:
			wan.Confidence, wan.Reason = ConfidencePartial, "lines_without_trusted_rate"
			if ok == relevant {
				wan.Reason = "continuity_unverified"
			}
		}
	}
	add(wan)
	// HA: role, redundancy, VIP reachability are separate facts.
	ha := DomainHealth{Domain: "ha", Key: true, Confidence: ConfidenceComplete}
	switch {
	case s.HA.State == "unconfigured":
		ha.State, ha.Confidence, ha.Key = Unconfigured, ConfidenceNone, false
	case s.HA.VIP != "" && s.HA.VIPReach.State == Down:
		ha.State, ha.Reason = Down, "vip_unreachable"
	case s.HA.Status == "no_active":
		ha.State, ha.Reason = Down, s.HA.Status
	case s.HA.Status == "dual_active_suspected" || s.HA.Status == "standby_faulty" || s.HA.Status == "mode_mismatch":
		// Two masters is a split-brain finding, not a proven outage.
		ha.State, ha.Reason = Degraded, s.HA.Status
	case s.HA.Status == "normal" || s.HA.Status == "single_unit":
		ha.State = Healthy
	default:
		ha.State, ha.Reason = Unknown, s.HA.Status
	}
	if ha.Key {
		switch {
		case s.HA.Error != "":
			ha.Confidence = ConfidenceNone
		case !s.HA.CollectionOK:
			ha.Confidence = ConfidencePartial
			if ha.Reason == "" {
				ha.Reason = "unit_roles_unknown"
			}
		case s.HA.VIP != "" && s.HA.VIPReach.State != "up" && s.HA.VIPReach.State != Down:
			ha.Confidence = ConfidencePartial
			if ha.Reason == "" {
				ha.Reason = "vip_reachability_unknown"
			}
		}
		if ha.State == Healthy && ha.Confidence != ConfidenceComplete && s.HA.Status != "normal" && s.HA.Status != "single_unit" {
			ha.State = Unknown
		}
	}
	if s.HA.RoleSwitched {
		sum.Anomalies = append(sum.Anomalies, "ha_role_switched")
	}
	sum.Anomalies = append(sum.Anomalies, s.HA.Notes...)
	add(ha)
	bc := func(domain string, r BCResult) {
		d := DomainHealth{Domain: domain, Key: true}
		switch {
		case r.State == "unconfigured":
			d.State, d.Confidence, d.Key = Unconfigured, ConfidenceNone, false
			add(d)
			return
		case r.State == "error":
			d.State, d.Confidence, d.Reason = Unknown, ConfidenceNone, "source_error"
			add(d)
			return
		}
		up, down, trusted := 0, 0, 0
		for _, it := range r.Items {
			switch it.InterfaceStatus {
			case "down":
				down++
				sum.Anomalies = append(sum.Anomalies, domain+"_down:"+it.ID)
			case "up":
				up++
			}
			if it.InterfaceStatus != "unknown" && it.TrafficValidity == "valid" && it.RX.Continuity == "confirmed" && it.TX.Continuity == "confirmed" {
				trusted++
			}
		}
		switch {
		case down == len(r.Items):
			d.State = Down
		case down > 0:
			d.State, d.Reason = Degraded, "interfaces_down"
		case up == len(r.Items):
			d.State = Healthy
		default:
			d.State, d.Reason = Unknown, "items_without_valid_data"
		}
		switch {
		case trusted == len(r.Items):
			d.Confidence = ConfidenceComplete
		case trusted == 0 && up+down == 0:
			d.Confidence = ConfidenceNone
		default:
			d.Confidence = ConfidencePartial
		}
		if domain == DomainRemoteOB {
			// Interface up is not SA up: no trusted SA metric exists.
			d.Unverified = []string{"sa_status", "egress_isp"}
		}
		add(d)
	}
	bc(DomainRemoteOB, s.RemoteOB)
	bc(DomainBusinessVLAN, s.VLANs)
	// Gateways: key targets form the infrastructure denominator (never
	// APs or players).
	keyN, known, degraded := 0, 0, 0
	for _, g := range s.Gateways {
		if !g.Key {
			continue
		}
		keyN++
		switch g.State {
		case "up":
			sum.InfraUp++
		case Degraded:
			sum.InfraUp++
			degraded++
		case Down:
			sum.InfraDown++
			sum.Anomalies = append(sum.Anomalies, "gateway_down:"+g.ID)
		default:
			sum.InfraUnknown++
		}
		if (g.Reachability == "up" && g.Quality != Unknown) || g.Reachability == Down {
			known++
		}
	}
	sum.InfraTotal = keyN
	gwd := DomainHealth{Domain: "gateway", Key: true}
	switch {
	case keyN == 0:
		gwd.State, gwd.Confidence, gwd.Key = Unconfigured, ConfidenceNone, false
	default:
		switch {
		case sum.InfraDown == keyN:
			gwd.State = Down
		case sum.InfraDown > 0 || degraded > 0:
			gwd.State = Degraded
		case sum.InfraUp == keyN:
			gwd.State = Healthy
		default:
			gwd.State, gwd.Reason = Unknown, "targets_without_valid_samples"
		}
		switch {
		case known == keyN:
			gwd.Confidence = ConfidenceComplete
		case known == 0 && sum.InfraUp+sum.InfraDown == 0:
			gwd.Confidence = ConfidenceNone
		default:
			gwd.Confidence = ConfidencePartial
			if gwd.Reason == "" {
				gwd.Reason = "quality_or_reachability_unknown"
			}
		}
	}
	add(gwd)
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
		add(DomainHealth{Domain: "resource", State: Unconfigured, Confidence: ConfidenceNone})
	} else {
		st := resourceState(s.Resources)
		conf := ConfidenceComplete
		if st != Healthy {
			conf = ConfidencePartial
		}
		add(DomainHealth{Domain: "resource", State: st, Confidence: conf})
	}
	if !cfg.Wireless.Enabled {
		add(DomainHealth{Domain: "wireless", State: Unconfigured, Confidence: ConfidenceNone})
	} else {
		unverified := []string{"ap_controller_state"}
		conf := ConfidenceComplete
		if !cfg.Wireless.LabelContractVerified {
			unverified = append(unverified, "unpoller_label_contract")
			conf = ConfidencePartial
		}
		w := DomainHealth{Domain: "wireless", State: Healthy, Confidence: conf, Unverified: unverified}
		switch {
		case s.Wireless.State == "scope_conflict":
			w.State, w.Confidence, w.Reason = Unknown, ConfidenceNone, "scope_conflict"
		case s.Wireless.State == "error" || s.Wireless.Controller.Scrape != "up":
			w.State, w.Confidence = Unknown, ConfidenceNone
		case s.Wireless.Targets.State != "current" && s.Wireless.Targets.State != "empty":
			w.State, w.Confidence, w.Reason = Unknown, ConfidencePartial, "targets_"+s.Wireless.Targets.State
		case s.Wireless.ICMP.Down > 0:
			w.State = Degraded
		}
		add(w)
	}
	sort.Strings(sum.Anomalies)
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
