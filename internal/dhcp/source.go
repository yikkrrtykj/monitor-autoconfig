package dhcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Source kinds.
const (
	KindCiscoSSH    = "cisco_ssh"
	KindCiscoTelnet = "cisco_telnet"
	KindKea         = "kea"
)

// Config is one Workspace's DHCP source with its opened secrets.
type Config struct {
	Kind                string
	Address             string // Cisco core switch management IP or host
	Port                int    // SSH port (default 22) or Telnet port (default 23)
	URL                 string // Kea Control Agent URL
	Credentials         Credentials
	SSHHostKey          string // Trusted OpenSSH public key or SHA256:... fingerprint
	SSHLegacyAlgorithms bool   // Explicit per-device opt-in for legacy Cisco IOS SSH algorithms
	RefreshSeconds      int
}

func isValidCiscoHost(raw string) bool {
	host := strings.TrimSpace(raw)
	if host == "" || len(host) > 253 {
		return false
	}
	if a, err := netip.ParseAddr(host); err == nil {
		return a.IsValid()
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > 253 {
		return false
	}
	labels := strings.Split(host, ".")
	for _, lbl := range labels {
		if len(lbl) == 0 || len(lbl) > 63 {
			return false
		}
		if lbl[0] == '-' || lbl[len(lbl)-1] == '-' {
			return false
		}
		for i := 0; i < len(lbl); i++ {
			c := lbl[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}

// Validate checks a configuration (without secrets) the way pre-flight
// reports it: a stable code per problem.
func Validate(kind, address string, port int, rawURL, username string, refresh int) []string {
	return ValidateConfig(Config{
		Kind:           kind,
		Address:        address,
		Port:           port,
		URL:            rawURL,
		Credentials:    Credentials{Username: username},
		RefreshSeconds: refresh,
	})
}

// ValidateConfig checks a full DHCP configuration (without password secrets)
// the way pre-flight reports it: a stable code per problem.
func ValidateConfig(cfg Config) []string {
	var out []string
	switch cfg.Kind {
	case "":
		return nil
	case KindCiscoSSH:
		if !isValidCiscoHost(cfg.Address) {
			out = append(out, "dhcp_address_invalid")
		}
		if cfg.Port != 0 && (cfg.Port < 1 || cfg.Port > 65535) {
			out = append(out, "dhcp_port_invalid")
		}
		if strings.TrimSpace(cfg.Credentials.Username) == "" {
			out = append(out, ErrNoUsername)
		} else if !ValidCredential(cfg.Credentials.Username) || len(cfg.Credentials.Username) > 128 {
			out = append(out, "dhcp_username_invalid")
		}
		if strings.TrimSpace(cfg.SSHHostKey) != "" && !ValidateSSHHostKey(cfg.SSHHostKey) {
			out = append(out, "dhcp_host_key_invalid")
		}
	case KindCiscoTelnet:
		if a, err := netip.ParseAddr(cfg.Address); err != nil || !a.Is4() {
			out = append(out, "dhcp_address_invalid")
		}
		if cfg.Port != 0 && (cfg.Port < 1 || cfg.Port > 65535) {
			out = append(out, "dhcp_port_invalid")
		}
		if !ValidCredential(cfg.Credentials.Username) || len(cfg.Credentials.Username) > 128 {
			out = append(out, "dhcp_username_invalid")
		}
	case KindKea:
		u, err := url.Parse(cfg.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			out = append(out, "dhcp_url_invalid")
		}
		if !ValidCredential(cfg.Credentials.Username) || len(cfg.Credentials.Username) > 128 {
			out = append(out, "dhcp_username_invalid")
		}
	default:
		out = append(out, "dhcp_kind_unknown")
	}
	if cfg.RefreshSeconds != 0 && (cfg.RefreshSeconds < MinIntervalSeconds || cfg.RefreshSeconds > 3600) {
		out = append(out, "dhcp_refresh_invalid")
	}
	return out
}

// Dashboard is the pool view of one read.
type Dashboard struct {
	Kind       string      `json:"kind"`
	Pools      []Pool      `json:"pools"`
	Conflicts  []string    `json:"conflicts"`
	Statistics *Statistics `json:"statistics"`
	Summary    Summary     `json:"summary"`
	Warnings   []string    `json:"warnings"`
}

// Summary totals the pools (V1 summary).
type Summary struct {
	PoolCount     int     `json:"pool_count"`
	Total         int     `json:"total"`
	Leased        int     `json:"leased"`
	Excluded      int     `json:"excluded"`
	Available     int     `json:"available"`
	Utilization   float64 `json:"utilization"`
	ConflictCount int     `json:"conflict_count"`
	Attention     int     `json:"attention"`
}

func summarize(pools []Pool, conflicts []string) Summary {
	s := Summary{PoolCount: len(pools), ConflictCount: len(conflicts)}
	declined := 0
	for _, p := range pools {
		s.Total += p.Total
		s.Leased += p.Leased
		s.Excluded += p.Excluded
		declined += p.Declined
		if p.Level != LevelGood {
			s.Attention++
		}
	}
	usable := s.Total - s.Excluded
	if usable < 0 {
		usable = 0
	}
	s.Available = usable - s.Leased - declined
	if s.Available < 0 {
		s.Available = 0
	}
	if usable > 0 {
		s.Utilization = round1(float64(s.Leased) / float64(usable) * 100)
	}
	return s
}

// Leases is the operator-requested lease and neighbour view.
type Leases struct {
	Bindings   []Binding `json:"bindings"`
	ARP        []Binding `json:"arp"`
	ARPWarning string    `json:"arp_warning,omitempty"`
}

// TestResult is a login test.
type TestResult struct {
	Login              bool   `json:"login"`
	Privileged         bool   `json:"privileged"`
	PrivilegeLevel     *int   `json:"privilege_level"`
	LatencyMs          int64  `json:"latency_ms"`
	HostKeyFingerprint string `json:"host_key_fingerprint,omitempty"`
}

// Reader reads one DHCP server.
type Reader interface {
	Dashboard(ctx context.Context) (Dashboard, error)
	Leases(ctx context.Context) (Leases, error)
	Test(ctx context.Context) (TestResult, error)
}

// Dialer opens TCP connections (tests replace it).
type Dialer func(ctx context.Context, network, addr string) (net.Conn, error)

// cisco reads a Cisco IOS/IOS-XE DHCP server over SSH or Telnet using the
// unified CLI prompt, enable, paging and parser logic.
type cisco struct {
	cfg  Config
	dial Dialer
	step time.Duration
}

func (c cisco) open(ctx context.Context) (*cliSession, error) {
	switch c.cfg.Kind {
	case KindCiscoSSH:
		return openSSHSession(ctx, c.dial, c.cfg, c.step)
	case KindCiscoTelnet:
		return openTelnetSession(ctx, c.dial, c.cfg, c.step)
	default:
		return nil, fail(ErrNotConfigured, fmt.Sprint(c.cfg.Kind))
	}
}

func (c cisco) Dashboard(ctx context.Context) (Dashboard, error) {
	s, err := c.open(ctx)
	if err != nil {
		return Dashboard{}, err
	}
	defer s.close()
	if _, err := s.command("terminal length 0"); err != nil {
		return Dashboard{}, err
	}
	poolOut, err := s.command("show ip dhcp pool")
	if err != nil {
		return Dashboard{}, err
	}
	if unsupported.MatchString(poolOut) {
		return Dashboard{}, fail(ErrUnsupported, "show ip dhcp pool")
	}
	d := Dashboard{Kind: c.cfg.Kind, Warnings: []string{}}
	optional := map[string]string{}
	for _, kv := range [][2]string{{"conflicts", "show ip dhcp conflict"}, {"statistics", "show ip dhcp server statistics"},
		{"excluded", "show running-config | include ^ip dhcp excluded-address"}} {
		out, err := s.command(kv[1])
		if err != nil {
			return Dashboard{}, err
		}
		if unsupported.MatchString(out) {
			d.Warnings = append(d.Warnings, "unsupported:"+kv[1])
			out = ""
		}
		optional[kv[0]] = out
	}
	d.Pools = ParseCiscoPools(poolOut)
	d.Conflicts = ParseCiscoConflicts(optional["conflicts"])
	st := ParseCiscoStatistics(optional["statistics"])
	d.Statistics = &st
	AttachPoolAddresses(d.Pools, ParseCiscoExcluded(optional["excluded"]), d.Conflicts)
	d.Summary = summarize(d.Pools, d.Conflicts)
	return d, nil
}

func (c cisco) Leases(ctx context.Context) (Leases, error) {
	s, err := c.open(ctx)
	if err != nil {
		return Leases{}, err
	}
	defer s.close()
	if _, err := s.command("terminal length 0"); err != nil {
		return Leases{}, err
	}
	out, err := s.command("show ip dhcp binding")
	if err != nil {
		return Leases{}, err
	}
	if unsupported.MatchString(out) {
		return Leases{}, fail(ErrUnsupported, "show ip dhcp binding")
	}
	l := Leases{Bindings: ParseCiscoBindings(out), ARP: []Binding{}}
	arp, err := s.command("show ip arp")
	if err != nil {
		return Leases{}, err
	}
	if unsupported.MatchString(arp) {
		if arp, err = s.command("show arp"); err != nil {
			return Leases{}, err
		}
	}
	if unsupported.MatchString(arp) {
		l.ARPWarning = "arp_unsupported"
	} else {
		l.ARP = ParseCiscoARP(arp)
	}
	return l, nil
}

func (c cisco) Test(ctx context.Context) (TestResult, error) {
	start := time.Now()
	s, err := c.open(ctx)
	if err != nil {
		return TestResult{}, err
	}
	defer s.close()
	out, err := s.command("show privilege")
	if err != nil {
		return TestResult{}, err
	}
	r := TestResult{Login: true, LatencyMs: time.Since(start).Milliseconds()}
	if c.cfg.Kind == KindCiscoSSH {
		r.HostKeyFingerprint = CanonicalHostKeyFingerprint(c.cfg.SSHHostKey)
	}
	if n, ok := privilege(out); ok {
		r.PrivilegeLevel, r.Privileged = &n, n == 15
	}
	return r, nil
}

// kea reads a Kea DHCPv4 server through its Control Agent.
type kea struct {
	cfg    Config
	client *http.Client
}

// maxKeaResponse bounds one Control Agent response.
const maxKeaResponse = 16 << 20

func (k kea) call(ctx context.Context, command string, out any) error {
	body, _ := json.Marshal(map[string]any{"command": command, "service": []string{"dhcp4"}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, k.cfg.URL, bytes.NewReader(body))
	if err != nil {
		return fail(ErrSource, "request")
	}
	req.Header.Set("Content-Type", "application/json")
	if k.cfg.Credentials.Username != "" || k.cfg.Credentials.Password != "" {
		req.SetBasicAuth(k.cfg.Credentials.Username, k.cfg.Credentials.Password)
	}
	resp, err := k.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fail(ErrTimeout, command)
		}
		return fail(ErrConnect, command)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fail(ErrLoginRejected, command)
	}
	if resp.StatusCode != http.StatusOK {
		return errorf(ErrSource, "%s: HTTP %d", command, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxKeaResponse+1))
	if err != nil {
		return fail(ErrConnect, command)
	}
	if len(raw) > maxKeaResponse {
		return fail(ErrTooLarge, command)
	}
	// The agent answers an array with one entry per service.
	var answers []struct {
		Result    int             `json:"result"`
		Text      string          `json:"text"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &answers); err != nil || len(answers) == 0 {
		return errorf(ErrSource, "%s: malformed response", command)
	}
	switch answers[0].Result {
	case 0:
	case 2:
		return fail(ErrUnsupported, command)
	case 3:
		// "empty": no data (for example no leases).
		return json.Unmarshal([]byte("{}"), out)
	default:
		return errorf(ErrSource, "%s: result %d", command, answers[0].Result)
	}
	if len(answers[0].Arguments) == 0 {
		return json.Unmarshal([]byte("{}"), out)
	}
	if err := json.Unmarshal(answers[0].Arguments, out); err != nil {
		return errorf(ErrSource, "%s: malformed arguments", command)
	}
	return nil
}

var keaPoolRange = regexp.MustCompile(`^\s*(\d{1,3}(?:\.\d{1,3}){3})\s*-\s*(\d{1,3}(?:\.\d{1,3}){3})\s*$`)

type keaSubnet struct {
	ID     int    `json:"id"`
	Subnet string `json:"subnet"`
	Pools  []struct {
		Pool string `json:"pool"`
	} `json:"pools"`
	UserContext map[string]any `json:"user-context"`
}

func (s keaSubnet) name() string {
	if s.UserContext != nil {
		if n, ok := s.UserContext["name"].(string); ok && strings.TrimSpace(n) != "" {
			return strings.TrimSpace(n)
		}
	}
	return s.Subnet
}

// poolRange returns the range of the subnet's pools: "a - b" for one
// pool (V1 form), the outer bounds otherwise.
func poolRange(s keaSubnet) string {
	var lo, hi uint32
	found := false
	for _, p := range s.Pools {
		r := strings.TrimSpace(p.Pool)
		var a, b uint32
		if m := keaPoolRange.FindStringSubmatch(r); m != nil {
			x, err1 := netip.ParseAddr(m[1])
			y, err2 := netip.ParseAddr(m[2])
			if err1 != nil || err2 != nil || !x.Is4() || !y.Is4() {
				continue
			}
			a, b = u32(x), u32(y)
		} else if pfx, err := netip.ParsePrefix(r); err == nil && pfx.Addr().Is4() {
			pfx = pfx.Masked()
			a = u32(pfx.Addr())
			b = a | (uint32(1)<<(32-pfx.Bits()) - 1)
		} else {
			continue
		}
		if !found || a < lo {
			lo = a
		}
		if !found || b > hi {
			hi = b
		}
		found = true
	}
	if !found {
		return ""
	}
	return fromU32(lo).String() + " - " + fromU32(hi).String()
}

func (k kea) Dashboard(ctx context.Context) (Dashboard, error) {
	var cfg struct {
		Dhcp4 struct {
			Subnet4 []keaSubnet `json:"subnet4"`
		} `json:"Dhcp4"`
	}
	if err := k.call(ctx, "config-get", &cfg); err != nil {
		return Dashboard{}, err
	}
	var stats struct {
		ResultSet struct {
			Columns []string        `json:"columns"`
			Rows    [][]json.Number `json:"rows"`
		} `json:"result-set"`
	}
	d := Dashboard{Kind: KindKea, Warnings: []string{}, Conflicts: []string{}}
	statErr := k.call(ctx, "stat-lease4-get", &stats)
	if statErr != nil && CodeOf(statErr) != ErrUnsupported {
		return Dashboard{}, statErr
	}
	if statErr != nil {
		d.Warnings = append(d.Warnings, "unsupported:stat-lease4-get")
	}
	col := map[string]int{}
	for i, c := range stats.ResultSet.Columns {
		col[c] = i
	}
	byID := map[int][]json.Number{}
	for _, r := range stats.ResultSet.Rows {
		if i, ok := col["subnet-id"]; ok && i < len(r) {
			if id, err := r[i].Int64(); err == nil {
				byID[int(id)] = r
			}
		}
	}
	get := func(r []json.Number, name string) int {
		i, ok := col[name]
		if !ok || i >= len(r) {
			return 0
		}
		v, err := r[i].Int64()
		if err != nil || v < 0 {
			return 0
		}
		if v > 1<<31 {
			v = 1 << 31
		}
		return int(v)
	}
	for _, s := range cfg.Dhcp4.Subnet4 {
		p := Pool{Name: s.name(), Subnet: s.Subnet, Range: poolRange(s)}
		if r, ok := byID[s.ID]; ok {
			p.Total, p.Leased, p.Declined = get(r, "total-addresses"), get(r, "assigned-addresses"), get(r, "declined-addresses")
		}
		finish(&p)
		d.Pools = append(d.Pools, p)
	}
	if d.Pools == nil {
		d.Pools = []Pool{}
	}
	sort.SliceStable(d.Pools, func(i, j int) bool { return d.Pools[i].Range < d.Pools[j].Range })
	d.Summary = summarize(d.Pools, d.Conflicts)
	return d, nil
}

func (k kea) Leases(ctx context.Context) (Leases, error) {
	var res struct {
		Leases []struct {
			IP       string `json:"ip-address"`
			HW       string `json:"hw-address"`
			Hostname string `json:"hostname"`
			State    int    `json:"state"`
			CLTT     int64  `json:"cltt"`
			ValidLft int64  `json:"valid-lft"`
		} `json:"leases"`
	}
	if err := k.call(ctx, "lease4-get-all", &res); err != nil {
		return Leases{}, err
	}
	l := Leases{Bindings: []Binding{}, ARP: []Binding{}, ARPWarning: "arp_not_available_from_kea"}
	seen := map[string]bool{}
	for _, x := range res.Leases {
		a, err := netip.ParseAddr(x.IP)
		if err != nil || !a.Is4() || seen[a.String()] || x.State != 0 {
			continue // state 0 = default (assigned); declined/expired are not in use
		}
		seen[a.String()] = true
		detail := strings.TrimSpace(x.HW)
		if x.Hostname != "" {
			detail += " " + strings.TrimSpace(x.Hostname)
		}
		if x.CLTT > 0 && x.ValidLft > 0 {
			detail += " expires " + time.Unix(x.CLTT+x.ValidLft, 0).UTC().Format(time.RFC3339)
		}
		if len(detail) > 512 {
			detail = detail[:512]
		}
		l.Bindings = append(l.Bindings, Binding{IP: a.String(), Detail: strings.TrimSpace(detail)})
		if len(l.Bindings) >= MaxBindings {
			break
		}
	}
	return l, nil
}

func (k kea) Test(ctx context.Context) (TestResult, error) {
	start := time.Now()
	var v map[string]any
	if err := k.call(ctx, "version-get", &v); err != nil {
		return TestResult{}, err
	}
	return TestResult{Login: true, Privileged: true, LatencyMs: time.Since(start).Milliseconds()}, nil
}

// NewReader returns the reader of cfg.
func NewReader(cfg Config, dial Dialer, step time.Duration) (Reader, error) {
	switch cfg.Kind {
	case KindCiscoSSH, KindCiscoTelnet:
		return cisco{cfg: cfg, dial: dial, step: step}, nil
	case KindKea:
		tr := &http.Transport{Proxy: nil, ResponseHeaderTimeout: step, MaxResponseHeaderBytes: 64 << 10}
		if dial != nil {
			tr.DialContext = dial
		}
		return kea{cfg: cfg, client: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
	}
	return nil, fail(ErrNotConfigured, fmt.Sprint(cfg.Kind))
}
