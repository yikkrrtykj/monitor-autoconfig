package ping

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

// StandaloneInfraJobs lists the six infrastructure ICMP Blackbox jobs written
// to Prometheus file_sd in Standalone deployments (E-R01). AP ICMP targets
// (infra-ap-ping), player targets (player-ping), and custom targets
// (custom-ping) are explicitly excluded so AP auto-publication stays OFF and
// player/custom domains remain cleanly separated.
var StandaloneInfraJobs = []string{
	"infra-core-ping",
	"infra-dist-ping",
	"infra-fw-ping",
	"infra-fw-unit-ping",
	"infra-isp-ping",
	"infra-srv-ping",
}

var standaloneInfraJobSet = func() map[string]bool {
	m := make(map[string]bool, len(StandaloneInfraJobs))
	for _, j := range StandaloneInfraJobs {
		m[j] = true
	}
	return m
}()

var v1InfraOverlapDirs = []string{"/etc/prometheus/targets/custom", "/etc/prometheus/targets/topology", "/var/lib/docker/volumes"}

// InfraTargetDir is a controlled directory where Standalone Monitor V2 writes
// per-Workspace infrastructure ICMP file_sd JSON files for Blackbox scraping.
type InfraTargetDir struct{ dir string }

// OpenInfraTargetDir resolves symlinks and ensures dir is safe and non-overlapping
// with V1 target directories.
func OpenInfraTargetDir(dir string) (InfraTargetDir, error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return InfraTargetDir{}, errors.New("infra ping target dir must be an absolute path")
	}
	if strings.Contains(dir, "librenms+grafana") {
		return InfraTargetDir{}, errors.New("infra ping target dir must not be inside librenms+grafana")
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return InfraTargetDir{}, fmt.Errorf("infra ping target dir: %w", err)
	}
	st, err := os.Stat(real)
	if err != nil || !st.IsDir() {
		return InfraTargetDir{}, errors.New("infra ping target dir is not a directory")
	}
	for _, v1 := range v1InfraOverlapDirs {
		if r, err := filepath.EvalSymlinks(v1); err == nil {
			v1 = r
		}
		if within(real, v1) || within(v1, real) {
			return InfraTargetDir{}, errors.New("infra ping target dir must not overlap a V1 directory")
		}
	}
	return InfraTargetDir{dir: real}, nil
}

// FilePath returns the controlled file_sd JSON path for (job, workspace).
func (d InfraTargetDir) FilePath(job, ws string) string {
	h := sha256.Sum256([]byte(ws))
	return filepath.Join(d.dir, fmt.Sprintf("v2-%s-%s.json", job, hex.EncodeToString(h[:8])))
}

type infraFileSDGroup struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

// RenderInfraFileSD renders deterministic Prometheus file_sd JSON for targets
// in one Standalone infra job. Non-infra jobs (including infra-ap-ping,
// player-ping, and custom-ping) are filtered out.
func RenderInfraFileSD(ws, job string, targets []TargetFile) ([]byte, error) {
	if !standaloneInfraJobSet[job] {
		return nil, fmt.Errorf("job %q is not an allowed standalone infra ping job", job)
	}
	type item struct {
		addr string
		name string
	}
	seen := map[string]bool{}
	var items []item
	for _, t := range targets {
		if t.Job != job || t.Address == "" {
			continue
		}
		if seen[t.Address] {
			continue
		}
		seen[t.Address] = true
		name := t.Name
		if name == "" {
			name = t.Address
		}
		items = append(items, item{addr: t.Address, name: name})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].name != items[j].name {
			return items[i].name < items[j].name
		}
		return items[i].addr < items[j].addr
	})
	groups := make([]infraFileSDGroup, 0, len(items))
	for _, it := range items {
		groups = append(groups, infraFileSDGroup{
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

// Sync atomically writes file_sd target files for all active Workspaces'
// Standalone infra ICMP jobs, refuses infra-ap-ping, and removes stale/orphan
// managed files for Workspaces or jobs that are no longer active.
func (d InfraTargetDir) Sync(cfgs []Config) error {
	keep := map[string]bool{}
	var errs []error
	for _, cfg := range cfgs {
		for _, job := range StandaloneInfraJobs {
			var filtered []TargetFile
			for _, t := range cfg.Targets {
				if t.Job == job {
					filtered = append(filtered, t)
				}
			}
			path := d.FilePath(job, cfg.WorkspaceID)
			name := filepath.Base(path)
			if len(filtered) == 0 {
				if err := removeManagedFile(path); err != nil {
					errs = append(errs, err)
				}
				continue
			}
			keep[name] = true
			body, err := RenderInfraFileSD(cfg.WorkspaceID, job, filtered)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if err := writeAtomicRegular(d.dir, path, body); err != nil {
				errs = append(errs, err)
			}
		}
	}
	// Prune orphan files belonging to disabled/deleted Workspaces or removed jobs.
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	removed := false
	for _, e := range entries {
		name := e.Name()
		if !isManagedInfraFileName(name) || keep[name] {
			continue
		}
		path := filepath.Join(d.dir, name)
		if err := removeManagedFile(path); err != nil {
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

func isManagedInfraFileName(name string) bool {
	for _, job := range StandaloneInfraJobs {
		prefix := "v2-" + job + "-"
		const suffix = ".json"
		if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, suffix) && len(name) == len(prefix)+16+len(suffix) {
			hexPart := name[len(prefix) : len(name)-len(suffix)]
			if isHex16(hexPart) {
				return true
			}
		}
	}
	return false
}

func isHex16(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func writeAtomicRegular(dir, path string, body []byte) error {
	if st, err := os.Lstat(path); err == nil && !st.Mode().IsRegular() {
		return fmt.Errorf("infra targets: existing path %s is not a regular file", filepath.Base(path))
	}
	tmp, err := os.CreateTemp(dir, ".v2-infra-*.tmp")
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

func removeManagedFile(path string) error {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("infra targets: existing path %s is not a regular file", filepath.Base(path))
	}
	return os.Remove(path)
}
