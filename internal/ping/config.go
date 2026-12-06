package ping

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
	"unicode"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/config"
)

// Bounds of the Ping configuration.
const (
	MaxConfiguredTargets = 1000
	MaxNameLength        = 96
	MaxStageTerms        = 16
	MaxCIDRs             = 64
	MaxNameservers       = 4
)

// V1 quality defaults (bigscreen/ping/model.js policy: loss 5 %, RTT
// 50 ms when BIGSCREEN_PING_QUALITY_* are unset or invalid).
const (
	V1DefaultLossPct = 5.0
	V1DefaultRTTMs   = 50.0
)

// TargetFile is one configured infrastructure ICMP target.
type TargetFile struct {
	ID      string `json:"id,omitempty"`
	Job     string `json:"job"`
	Address string `json:"address"`
	Name    string `json:"name,omitempty"`
}

// CustomFile configures custom Ping targets (B3-2).
type CustomFile struct {
	Enabled bool `json:"enabled"`
	// AllowedCIDRs bounds every custom address (V1
	// CUSTOM_PING_ALLOWED_CIDRS); empty allows any address outside the
	// blocked ranges.
	AllowedCIDRs []string `json:"allowed_cidrs,omitempty"`
	// ReservedCIDRs are the player networks: never a custom target (V1
	// PLAYER_SUBNETS, reported as a duplicate of the player network).
	ReservedCIDRs []string `json:"reserved_cidrs,omitempty"`
	// Nameservers are the resolvers DNS targets use (IPv4:port). Empty
	// disables DNS resolution (DNS targets stay pending).
	Nameservers []string `json:"nameservers,omitempty"`
	// Publish writes the V2 custom target file (off by default: V1 owns
	// the production custom-ping scrape until the cut-over).
	Publish bool `json:"publish,omitempty"`
}

// WorkspaceFile is the Ping section of one Workspace.
type WorkspaceFile struct {
	Targets    []TargetFile               `json:"targets"`
	StageTerms []string                   `json:"stage_terms,omitempty"`
	LossPct    *float64                   `json:"loss_pct,omitempty"`
	RTTMs      *float64                   `json:"rtt_ms,omitempty"`
	Intervals  map[string]config.Duration `json:"intervals,omitempty"`
	Custom     CustomFile                 `json:"custom"`
	// Players and Topology are owned by their domains (B3-5, B3-6); the
	// Ping file only carries them, bounded by MaxFileBytes.
	Players  json.RawMessage `json:"players,omitempty"`
	Topology json.RawMessage `json:"topology,omitempty"`
}

// Config is the validated Ping configuration of one Workspace.
type Config struct {
	WorkspaceID    string
	Targets        []TargetFile
	StageTerms     []string
	LossPct, RTTMs float64
	// ThresholdSource: configured or v1_default.
	ThresholdSource string
	Intervals       map[string]time.Duration
	Custom          CustomConfig
	// Players / Topology: the raw sections, validated by their domains.
	Players, Topology json.RawMessage
}

// CustomConfig is the validated custom Ping configuration.
type CustomConfig struct {
	Enabled       bool
	AllowedCIDRs  []netip.Prefix
	ReservedCIDRs []netip.Prefix
	Nameservers   []netip.AddrPort
	Publish       bool
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

// ValidName reports a bounded display name without control characters.
func ValidName(s string) bool {
	if s == "" || len(s) > MaxNameLength*4 || strings.TrimSpace(s) != s {
		return false
	}
	n := 0
	for _, r := range s {
		n++
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return false
		}
	}
	return n <= MaxNameLength
}

// ParseIPv4 accepts canonical dotted-quad IPv4 text only.
func ParseIPv4(s string) (netip.Addr, error) {
	a, err := netip.ParseAddr(s)
	if err != nil || !a.Is4() || a.String() != s {
		return netip.Addr{}, fmt.Errorf("invalid IPv4 address")
	}
	return a, nil
}

func prefixes(in []string, field string) ([]netip.Prefix, error) {
	if len(in) > MaxCIDRs {
		return nil, fmt.Errorf("%s: at most %d entries", field, MaxCIDRs)
	}
	var out []netip.Prefix
	for _, c := range in {
		p, err := netip.ParsePrefix(c)
		if err != nil || !p.Addr().Is4() || p.Masked() != p {
			return nil, fmt.Errorf("%s: invalid IPv4 CIDR", field)
		}
		out = append(out, p)
	}
	return out, nil
}

// Validate turns a Workspace section into a Config.
func Validate(ws string, f WorkspaceFile) (Config, error) {
	c := Config{WorkspaceID: ws, LossPct: V1DefaultLossPct, RTTMs: V1DefaultRTTMs,
		ThresholdSource: "v1_default", Intervals: map[string]time.Duration{}, Players: f.Players, Topology: f.Topology}
	if len(f.Targets) > MaxConfiguredTargets {
		return c, fmt.Errorf("at most %d ping targets", MaxConfiguredTargets)
	}
	seen := map[string]bool{}
	seenID := map[string]bool{}
	for _, t := range f.Targets {
		j, ok := JobByName(t.Job)
		if !ok || j.Category == CategoryPlayer || j.Category == CategoryCustom {
			return c, fmt.Errorf("target job %q is not a configurable infrastructure ICMP job", t.Job)
		}
		if _, err := ParseIPv4(t.Address); err != nil {
			return c, fmt.Errorf("target %s: %w", t.Job, err)
		}
		if t.Name != "" && !ValidName(t.Name) {
			return c, errors.New("target name is invalid")
		}
		if t.ID == "" {
			t.ID = t.Job + ":" + t.Address
		}
		if !idPattern.MatchString(t.ID) || seenID[t.ID] {
			return c, errors.New("target id is invalid or repeated")
		}
		key := t.Job + "|" + t.Address
		if seen[key] {
			return c, fmt.Errorf("target %s %s is repeated", t.Job, t.Address)
		}
		seen[key], seenID[t.ID] = true, true
		c.Targets = append(c.Targets, t)
	}
	if len(f.StageTerms) > MaxStageTerms {
		return c, errors.New("too many stage terms")
	}
	c.StageTerms = DefaultStageTerms
	if f.StageTerms != nil {
		c.StageTerms = nil
		for _, t := range f.StageTerms {
			t = strings.TrimSpace(strings.ToLower(t))
			if t != "" && len(t) <= 64 {
				c.StageTerms = append(c.StageTerms, t)
			}
		}
	}
	// V1 policy: a threshold outside its valid range falls back to the
	// default (loss 0 < x <= 100, RTT > 0); V2 rejects it instead of
	// silently replacing an operator value.
	if f.LossPct != nil || f.RTTMs != nil {
		if f.LossPct == nil || f.RTTMs == nil || !(*f.LossPct > 0 && *f.LossPct <= 100) || !(*f.RTTMs > 0 && *f.RTTMs < 1e6) {
			return c, errors.New("loss_pct (0..100] and rtt_ms (> 0) must both be set")
		}
		c.LossPct, c.RTTMs, c.ThresholdSource = *f.LossPct, *f.RTTMs, "configured"
	}
	for job, d := range f.Intervals {
		if _, ok := JobByName(job); !ok || d.D() < time.Second || d.D() > 5*time.Minute {
			return c, fmt.Errorf("interval of %q is invalid", job)
		}
		c.Intervals[job] = d.D()
	}
	var err error
	c.Custom.Enabled, c.Custom.Publish = f.Custom.Enabled, f.Custom.Publish
	if c.Custom.AllowedCIDRs, err = prefixes(f.Custom.AllowedCIDRs, "custom.allowed_cidrs"); err != nil {
		return c, err
	}
	if c.Custom.ReservedCIDRs, err = prefixes(f.Custom.ReservedCIDRs, "custom.reserved_cidrs"); err != nil {
		return c, err
	}
	if len(f.Custom.Nameservers) > MaxNameservers {
		return c, errors.New("too many nameservers")
	}
	for _, n := range f.Custom.Nameservers {
		ap, err := netip.ParseAddrPort(n)
		if err != nil || !ap.Addr().Is4() || ap.Port() == 0 {
			return c, errors.New("custom.nameservers: invalid IPv4:port")
		}
		c.Custom.Nameservers = append(c.Custom.Nameservers, ap)
	}
	return c, nil
}

// MaxFileBytes bounds the monitor file.
const MaxFileBytes = 4 << 20

// File is the monitor configuration file: one section per Workspace.
type File struct {
	Workspaces map[string]WorkspaceFile `json:"workspaces"`
}

// ParseFile reads and validates a monitor file. Unknown fields, trailing
// data and invalid sections reject the whole file (the current plan is
// kept by the caller).
func ParseFile(r io.Reader) ([]Config, error) {
	dec := json.NewDecoder(io.LimitReader(r, MaxFileBytes+1))
	dec.DisallowUnknownFields()
	var f File
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("monitor file: %w", err)
	}
	if dec.More() {
		return nil, errors.New("monitor file: trailing data")
	}
	if len(f.Workspaces) > 64 {
		return nil, errors.New("monitor file: too many workspaces")
	}
	ids := make([]string, 0, len(f.Workspaces))
	for id := range f.Workspaces {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]Config, 0, len(ids))
	for _, id := range ids {
		if !idPattern.MatchString(id) {
			return nil, errors.New("monitor file: invalid workspace id")
		}
		c, err := Validate(id, f.Workspaces[id])
		if err != nil {
			return nil, fmt.Errorf("monitor file: workspace %s: %w", id, err)
		}
		out = append(out, c)
	}
	return out, nil
}

// PolicyDigest returns a canonical digest of a Workspace's custom address
// policy and configured infrastructure targets for DNS commit fencing.
func PolicyDigest(c Config) string {
	var b strings.Builder
	b.WriteString(c.WorkspaceID)
	b.WriteString("|e=")
	if c.Custom.Enabled {
		b.WriteByte('1')
	} else {
		b.WriteByte('0')
	}
	b.WriteString("|p=")
	if c.Custom.Publish {
		b.WriteByte('1')
	} else {
		b.WriteByte('0')
	}
	for _, x := range c.Custom.AllowedCIDRs {
		b.WriteString("|a:" + x.String())
	}
	for _, x := range c.Custom.ReservedCIDRs {
		b.WriteString("|r:" + x.String())
	}
	for _, x := range c.Custom.Nameservers {
		b.WriteString("|n:" + x.String())
	}
	for _, t := range c.Targets {
		b.WriteString("|t:" + t.ID + "," + t.Job + "," + t.Address)
	}
	return b.String()
}
