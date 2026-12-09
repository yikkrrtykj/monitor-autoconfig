package infra

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// StandaloneSNMPJobs lists the Prometheus SNMP Exporter jobs published to
// file_sd in Standalone deployments (E-R01).
var StandaloneSNMPJobs = []string{
	WANJob,       // "firewall-snmp"
	WANUptimeJob, // "infra-fw-snmp"
	HAJob,        // "infra-fw-ha-snmp"
	PortJob,      // "infra-switch-ifmib"
	UptimeJob,    // "infra-switch-snmp"
	"infra-switch-resources",
}

var v1SNMPOverlapDirs = []string{"/etc/prometheus/targets/custom", "/etc/prometheus/targets/topology", "/var/lib/docker/volumes"}

// SNMPTargetDir is a controlled directory where Standalone Monitor V2 writes
// per-Workspace SNMP Exporter file_sd JSON files.
type SNMPTargetDir struct{ dir string }

// OpenSNMPTargetDir resolves symlinks and validates dir does not overlap V1 dirs.
func OpenSNMPTargetDir(dir string) (SNMPTargetDir, error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return SNMPTargetDir{}, errors.New("infra snmp target dir must be an absolute path")
	}
	if strings.Contains(dir, "librenms+grafana") {
		return SNMPTargetDir{}, errors.New("infra snmp target dir must not be inside librenms+grafana")
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return SNMPTargetDir{}, fmt.Errorf("infra snmp target dir: %w", err)
	}
	st, err := os.Stat(real)
	if err != nil || !st.IsDir() {
		return SNMPTargetDir{}, errors.New("infra snmp target dir is not a directory")
	}
	for _, v1 := range v1SNMPOverlapDirs {
		if r, err := filepath.EvalSymlinks(v1); err == nil {
			v1 = r
		}
		if within(real, v1) || within(v1, real) {
			return SNMPTargetDir{}, errors.New("infra snmp target dir must not overlap a V1 directory")
		}
	}
	return SNMPTargetDir{dir: real}, nil
}

// FilePath returns the controlled file_sd JSON path for (job, workspace).
func (d SNMPTargetDir) FilePath(job, ws string) string {
	h := sha256.Sum256([]byte(ws))
	return filepath.Join(d.dir, fmt.Sprintf("v2-%s-%s.json", job, hex.EncodeToString(h[:8])))
}

type snmpFileSDTarget struct {
	addr string
	name string
}

type snmpFileSDGroup struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

func extractSNMPJobTargets(c Config) map[string][]snmpFileSDTarget {
	out := map[string]map[string]string{}
	add := func(job, addr, name string) {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			return
		}
		m := out[job]
		if m == nil {
			m = map[string]string{}
			out[job] = m
		}
		if m[addr] == "" {
			if name == "" {
				name = addr
			}
			m[addr] = name
		}
	}

	if c.Firewall != nil {
		fwName := c.Firewall.Name
		if c.Firewall.VIP != "" {
			add(WANJob, c.Firewall.VIP, fwName)
			add(WANUptimeJob, c.Firewall.VIP, fwName)
		}
		for _, u := range c.Firewall.Units {
			name := u.Name
			if name == "" {
				name = fwName
			}
			add(WANJob, u.Address, name)
			add(WANUptimeJob, u.Address, name)
			add(HAJob, u.Address, name)
		}
	}
	for _, dt := range c.ISP.DiscoveryTargets {
		add(WANJob, dt, dt)
		add(WANUptimeJob, dt, dt)
	}
	for _, l := range c.ISP.Lines {
		if l.MetricTarget != "" {
			add(WANJob, l.MetricTarget, l.Name)
			add(WANUptimeJob, l.MetricTarget, l.Name)
		}
	}
	for _, t := range c.Tunnels {
		add(WANJob, t.Target, t.Name)
		add(WANUptimeJob, t.Target, t.Name)
	}
	for _, v := range c.VLANs {
		add(PortJob, v.Target, v.Name)
		add(UptimeJob, v.Target, v.Name)
	}
	for _, r := range c.Resources {
		add("infra-switch-resources", r.Address, r.Name)
		add(UptimeJob, r.Address, r.Name)
	}
	for _, g := range c.Gateways {
		switch g.Kind {
		case "core", "distribution", "stage":
			add(UptimeJob, g.Address, g.Name)
		}
	}

	res := make(map[string][]snmpFileSDTarget, len(out))
	for job, m := range out {
		items := make([]snmpFileSDTarget, 0, len(m))
		for addr, name := range m {
			items = append(items, snmpFileSDTarget{addr: addr, name: name})
		}
		sort.Slice(items, func(i, j int) bool {
			if items[i].name != items[j].name {
				return items[i].name < items[j].name
			}
			return items[i].addr < items[j].addr
		})
		res[job] = items
	}
	return res
}

func renderSNMPFileSD(ws string, items []snmpFileSDTarget) ([]byte, error) {
	groups := make([]snmpFileSDGroup, 0, len(items))
	for _, it := range items {
		groups = append(groups, snmpFileSDGroup{
			Targets: []string{it.addr},
			Labels: map[string]string{
				"display_name":        it.name,
				"__meta_workspace_id": ws,
			},
		})
	}
	b, err := json.MarshalIndent(groups, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// Sync atomically writes file_sd SNMP target files for all active Workspaces and
// removes stale/orphan files for deactivated Workspaces or cleared jobs.
func (d SNMPTargetDir) Sync(cfgs []Config) error {
	keep := map[string]bool{}
	var errs []error
	for _, cfg := range cfgs {
		byJob := extractSNMPJobTargets(cfg)
		for _, job := range StandaloneSNMPJobs {
			items := byJob[job]
			path := d.FilePath(job, cfg.WorkspaceID)
			if len(items) == 0 {
				if err := removeSNMPFile(path); err != nil {
					errs = append(errs, err)
				}
				continue
			}
			keep[filepath.Base(path)] = true
			body, err := renderSNMPFileSD(cfg.WorkspaceID, items)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if err := writeAtomicSNMPFile(d.dir, path, body); err != nil {
				errs = append(errs, err)
			}
		}
	}

	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	removed := false
	for _, e := range entries {
		name := e.Name()
		if !isManagedSNMPFileName(name) || keep[name] {
			continue
		}
		if err := removeSNMPFile(filepath.Join(d.dir, name)); err != nil {
			errs = append(errs, err)
		} else {
			removed = true
		}
	}
	if removed {
		if dh, err := os.Open(d.dir); err == nil {
			_ = dh.Sync()
			_ = dh.Close()
		}
	}
	return errors.Join(errs...)
}

func isManagedSNMPFileName(name string) bool {
	for _, job := range StandaloneSNMPJobs {
		prefix := "v2-" + job + "-"
		const suffix = ".json"
		if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, suffix) && len(name) == len(prefix)+16+len(suffix) {
			hexPart := name[len(prefix) : len(name)-len(suffix)]
			if len(hexPart) == 16 && strings.Trim(hexPart, "0123456789abcdef") == "" {
				return true
			}
		}
	}
	return false
}

func writeAtomicSNMPFile(dir, path string, body []byte) error {
	if st, err := os.Lstat(path); err == nil && !st.Mode().IsRegular() {
		return fmt.Errorf("snmp targets: existing path %s is not a regular file", filepath.Base(path))
	}
	tmp, err := os.CreateTemp(dir, ".v2-snmp-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(body); err != nil {
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	dh, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer dh.Close()
	return dh.Sync()
}

func removeSNMPFile(path string) error {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("snmp targets: existing path %s is not a regular file", filepath.Base(path))
	}
	return os.Remove(path)
}
