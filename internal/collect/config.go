// Package collect is the V2 collection runtime (B1): it turns the
// operator's collection file into scheduled tasks, runs the SNMP
// collector, and delivers results through B0 intake, the link intake and
// the bounded FDB cache. Collection is off unless explicitly enabled, and
// it only ever polls addresses the file lists inside its own allowlist.
package collect

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/config"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
)

// Period bounds and defaults (COLLECTION-CONTRACT "采集周期分级"). V1 polls
// sysUpTime every 600 s and LibreNMS treats FDB older than 900 s as stale;
// inventory is not a metric and is never polled at 5 s or 15 s.
const (
	MinPeriod              = 60 * time.Second
	DefaultInventoryPeriod = 300 * time.Second
	DefaultFDBPeriod       = 300 * time.Second
	DefaultARPPeriod       = 300 * time.Second
	MaxTargetsPerWorkspace = 2000
	maxFileBytes           = 4 << 20
)

// File is the collection configuration file.
type File struct {
	Workspaces []WorkspaceFile `json:"workspaces"`
}

// WorkspaceFile configures one Workspace's collection.
type WorkspaceFile struct {
	ID string `json:"workspace_id"`
	// AllowedCIDRs: every target must lie inside one of them.
	AllowedCIDRs []string                 `json:"allowed_cidrs"`
	Credentials  map[string]CredentialRef `json:"credentials"`
	Targets      []TargetFile             `json:"targets"`
}

// CredentialRef names where a community is kept; the file never holds it.
type CredentialRef struct {
	Version       string `json:"version"`
	CommunityEnv  string `json:"community_env,omitempty"`
	CommunityFile string `json:"community_file,omitempty"`
}

// TargetFile is one polled device.
type TargetFile struct {
	Address         string          `json:"address"`
	Port            int             `json:"port,omitempty"`
	Kind            string          `json:"kind"`
	Role            string          `json:"role"`
	Credential      string          `json:"credential"`
	Capabilities    []string        `json:"capabilities"`
	InventoryPeriod config.Duration `json:"inventory_period,omitempty"`
	FDBPeriod       config.Duration `json:"fdb_period,omitempty"`
	ARPPeriod       config.Duration `json:"arp_period,omitempty"`
}

// Target is a validated target.
type Target struct {
	Address         netip.Addr
	Port            uint16
	Kind, Role      string
	Credential      snmp.Credentials
	CredentialName  string
	Capabilities    map[string]bool
	InventoryPeriod time.Duration
	FDBPeriod       time.Duration
	ARPPeriod       time.Duration
}

// Workspace is a validated Workspace plan.
type Workspace struct {
	ID      string
	Targets []Target
}

// Plan is a validated collection file.
type Plan struct {
	Workspaces []Workspace
}

// Env abstracts the process environment and credential files (tests).
type Env struct {
	Getenv   func(string) string
	ReadFile func(string) ([]byte, error)
	Stat     func(string) (os.FileInfo, error)
}

// OSEnv is the real environment.
func OSEnv() Env { return Env{Getenv: os.Getenv, ReadFile: os.ReadFile, Stat: os.Stat} }

// ParseFile reads and validates a collection file. Credentials are
// resolved into memory; errors never contain a community.
func ParseFile(r io.Reader, env Env) (Plan, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxFileBytes+1))
	if err != nil {
		return Plan{}, err
	}
	if len(raw) > maxFileBytes {
		return Plan{}, errors.New("collection file is too large")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var f File
	if err := dec.Decode(&f); err != nil {
		return Plan{}, fmt.Errorf("collection file: %w", err)
	}
	var plan Plan
	seenWS := map[string]bool{}
	for _, w := range f.Workspaces {
		if w.ID == "" || seenWS[w.ID] {
			return Plan{}, fmt.Errorf("workspace_id missing or repeated")
		}
		seenWS[w.ID] = true
		ws, err := validateWorkspace(w, env)
		if err != nil {
			return Plan{}, fmt.Errorf("workspace %s: %w", w.ID, err)
		}
		plan.Workspaces = append(plan.Workspaces, ws)
	}
	sort.Slice(plan.Workspaces, func(i, j int) bool { return plan.Workspaces[i].ID < plan.Workspaces[j].ID })
	if err := plan.Validate(); err != nil {
		return Plan{}, err
	}
	return plan, nil
}

// Validate checks rules that span Workspaces. One collector reaches an
// address as one network endpoint, so a target listed in several
// Workspaces (duplicated configuration, different credentials or roles,
// overlapping scopes) would be one physical device polled once per
// Workspace with conflicting settings. B1 does not share polls across
// Workspaces: such a plan is rejected as a whole (B1-R resources).
// Errors name addresses and Workspaces only, never credentials.
func (p Plan) Validate() error {
	owner := map[netip.Addr]string{}
	seenWS := map[string]bool{}
	for _, w := range p.Workspaces {
		if w.ID == "" || seenWS[w.ID] {
			return errors.New("workspace_id missing or repeated")
		}
		seenWS[w.ID] = true
		for _, t := range w.Targets {
			if prev, ok := owner[t.Address]; ok {
				if prev == w.ID {
					return fmt.Errorf("workspace %s: target %s is listed twice", w.ID, t.Address)
				}
				return fmt.Errorf("target %s is configured in Workspaces %s and %s; a target is polled for one Workspace only", t.Address, prev, w.ID)
			}
			owner[t.Address] = w.ID
		}
	}
	return nil
}

func resolveCredential(name string, ref CredentialRef, env Env) (snmp.Credentials, error) {
	cred := snmp.Credentials{Version: ref.Version}
	switch {
	case ref.CommunityEnv != "" && ref.CommunityFile != "":
		return cred, fmt.Errorf("credential %s: set community_env or community_file, not both", name)
	case ref.CommunityEnv != "":
		cred.Community = env.Getenv(ref.CommunityEnv)
		if cred.Community == "" {
			return cred, fmt.Errorf("credential %s: environment variable %s is empty", name, ref.CommunityEnv)
		}
	case ref.CommunityFile != "":
		info, err := env.Stat(ref.CommunityFile)
		if err != nil {
			return cred, fmt.Errorf("credential %s: community file unreadable", name)
		}
		if info.Mode().Perm()&0o077 != 0 {
			return cred, fmt.Errorf("credential %s: community file must not be readable by group or others", name)
		}
		raw, err := env.ReadFile(ref.CommunityFile)
		if err != nil {
			return cred, fmt.Errorf("credential %s: community file unreadable", name)
		}
		cred.Community = strings.TrimRight(string(raw), "\r\n")
	default:
		return cred, fmt.Errorf("credential %s: community_env or community_file is required", name)
	}
	if err := cred.Validate(); err != nil {
		return cred, fmt.Errorf("credential %s: %w", name, err)
	}
	return cred, nil
}

func validateWorkspace(w WorkspaceFile, env Env) (Workspace, error) {
	var prefixes []netip.Prefix
	for _, c := range w.AllowedCIDRs {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return Workspace{}, fmt.Errorf("allowed CIDR %q is invalid", c)
		}
		prefixes = append(prefixes, p.Masked())
	}
	if len(prefixes) == 0 {
		return Workspace{}, errors.New("allowed_cidrs is required")
	}
	creds := map[string]snmp.Credentials{}
	for name, ref := range w.Credentials {
		c, err := resolveCredential(name, ref, env)
		if err != nil {
			return Workspace{}, err
		}
		creds[name] = c
	}
	if len(w.Targets) > MaxTargetsPerWorkspace {
		return Workspace{}, fmt.Errorf("more than %d targets", MaxTargetsPerWorkspace)
	}
	ws := Workspace{ID: w.ID}
	seen := map[netip.Addr]bool{}
	for _, t := range w.Targets {
		addr, err := netip.ParseAddr(t.Address)
		if err != nil || addr.Zone() != "" {
			return Workspace{}, fmt.Errorf("target %q: invalid address", t.Address)
		}
		addr = addr.Unmap()
		if addr.IsMulticast() || addr.IsUnspecified() || addr == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
			return Workspace{}, fmt.Errorf("target %s: not a unicast address", addr)
		}
		inside := false
		for _, p := range prefixes {
			if p.Contains(addr) {
				inside = true
			}
		}
		if !inside {
			return Workspace{}, fmt.Errorf("target %s is outside allowed_cidrs", addr)
		}
		if seen[addr] {
			return Workspace{}, fmt.Errorf("target %s is listed twice", addr)
		}
		seen[addr] = true
		cred, ok := creds[t.Credential]
		if !ok {
			return Workspace{}, fmt.Errorf("target %s: unknown credential %q", addr, t.Credential)
		}
		caps, err := snmp.ParseCapabilities(t.Capabilities)
		if err != nil {
			return Workspace{}, fmt.Errorf("target %s: %w", addr, err)
		}
		port := t.Port
		if port == 0 {
			port = 161
		}
		if port < 1 || port > 65535 {
			return Workspace{}, fmt.Errorf("target %s: invalid port", addr)
		}
		tgt := Target{Address: addr, Port: uint16(port), Kind: t.Kind, Role: t.Role, Credential: cred, CredentialName: t.Credential,
			Capabilities: caps, InventoryPeriod: t.InventoryPeriod.D(), FDBPeriod: t.FDBPeriod.D(), ARPPeriod: t.ARPPeriod.D()}
		if tgt.InventoryPeriod == 0 {
			tgt.InventoryPeriod = DefaultInventoryPeriod
		}
		if tgt.FDBPeriod == 0 {
			tgt.FDBPeriod = DefaultFDBPeriod
		}
		if tgt.ARPPeriod == 0 {
			tgt.ARPPeriod = DefaultARPPeriod
		}
		if tgt.InventoryPeriod < MinPeriod || tgt.FDBPeriod < MinPeriod || tgt.ARPPeriod < MinPeriod ||
			tgt.InventoryPeriod > 24*time.Hour || tgt.FDBPeriod > 24*time.Hour || tgt.ARPPeriod > 24*time.Hour {
			return Workspace{}, fmt.Errorf("target %s: periods must be between %s and 24h", addr, MinPeriod)
		}
		switch t.Kind {
		case "switch", "router", "firewall", "server", "ap", "unknown":
		default:
			return Workspace{}, fmt.Errorf("target %s: invalid kind", addr)
		}
		switch t.Role {
		case "core", "firewall", "stage", "access", "server", "ap", "other":
		default:
			return Workspace{}, fmt.Errorf("target %s: invalid role", addr)
		}
		ws.Targets = append(ws.Targets, tgt)
	}
	sort.Slice(ws.Targets, func(i, j int) bool { return ws.Targets[i].Address.Less(ws.Targets[j].Address) })
	return ws, nil
}

// ValidateWorkspace validates one Workspace collection section (V2.0-C
// configuration aggregate). Credential references are resolved only to
// check they exist; nothing is written.
func ValidateWorkspace(w WorkspaceFile, env Env) (Workspace, error) {
	return validateWorkspace(w, env)
}
