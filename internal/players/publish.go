package players

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
)

var v1PlayerOverlapDirs = []string{"/etc/prometheus/targets/custom", "/etc/prometheus/targets/topology"}

// TargetDir is a controlled per-Workspace Prometheus file_sd directory for player-ping targets only.
type TargetDir struct{ dir string }

// OpenTargetDir resolves symlinks and validates that dir is safe and does not overlap V1 target directories.
func OpenTargetDir(dir string) (TargetDir, error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return TargetDir{}, errors.New("player target dir must be an absolute path")
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return TargetDir{}, fmt.Errorf("player target dir: %w", err)
	}
	st, err := os.Stat(real)
	if err != nil || !st.IsDir() {
		return TargetDir{}, errors.New("player target dir is not a directory")
	}
	for _, v1 := range v1PlayerOverlapDirs {
		if r, err := filepath.EvalSymlinks(v1); err == nil {
			v1 = r
		}
		if withinDir(real, v1) || withinDir(v1, real) {
			return TargetDir{}, errors.New("player target dir must not overlap a V1 target directory")
		}
	}
	return TargetDir{dir: real}, nil
}

func withinDir(p, base string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Path returns the Workspace's controlled file_sd file path.
func (d TargetDir) Path(ws string) string {
	h := sha256.Sum256([]byte(ws))
	return filepath.Join(d.dir, "v2-player-ping-"+hex.EncodeToString(h[:8])+".json")
}

// PublicationStatus reports the last controlled player target file publication result.
type PublicationStatus struct {
	State               string `json:"state"`
	FilePublished       bool   `json:"file_published"`
	DurabilityConfirmed bool   `json:"durability_confirmed"`
	TargetsCount        int    `json:"targets_count"`
	LastError           string `json:"last_error,omitempty"`
	LastAttemptAt       string `json:"last_attempt_at,omitempty"`
	LastSuccessAt       string `json:"last_success_at,omitempty"`
	FileDigest          string `json:"file_digest,omitempty"`
}

// FileSD renders validated player-ping targets only (never AP targets) as deterministic file_sd JSON.
func FileSD(ws string, ts []ping.Target) ([]byte, error) {
	var filtered []ping.Target
	for _, t := range ts {
		if t.Job != infra.PlayerPingJob || t.Category != ping.CategoryPlayer || t.Address == "" {
			continue
		}
		filtered = append(filtered, t)
	}
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Team != filtered[j].Team {
			return filtered[i].Team < filtered[j].Team
		}
		if filtered[i].Seat != filtered[j].Seat {
			return filtered[i].Seat < filtered[j].Seat
		}
		if filtered[i].Network != filtered[j].Network {
			return filtered[i].Network < filtered[j].Network
		}
		return filtered[i].Address < filtered[j].Address
	})
	type group struct {
		Targets []string          `json:"targets"`
		Labels  map[string]string `json:"labels"`
	}
	out := make([]group, 0, len(filtered))
	for _, t := range filtered {
		out = append(out, group{
			Targets: []string{t.Address},
			Labels: map[string]string{
				"job":                 infra.PlayerPingJob,
				"team":                strconv.Itoa(t.Team),
				"seat":                strconv.Itoa(t.Seat),
				"network":             t.Network,
				"__meta_workspace_id": ws,
			},
		})
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// Publish atomically replaces ws's player target file (or removes it when empty).
func (d TargetDir) Publish(ws string, ts []ping.Target) (string, string, error) {
	var count int
	for _, t := range ts {
		if t.Job == infra.PlayerPingJob && t.Category == ping.CategoryPlayer && t.Address != "" {
			count++
		}
	}
	if count == 0 {
		st, err := d.Remove(ws)
		return st, "", err
	}
	path := d.Path(ws)
	if st, err := os.Lstat(path); err == nil && !st.Mode().IsRegular() {
		return ping.PublishNotWritten, "", errors.New("player targets: existing path is not a regular file")
	}
	body, err := FileSD(ws, ts)
	if err != nil {
		return ping.PublishNotWritten, "", err
	}
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])

	f, err := os.CreateTemp(d.dir, ".v2-player-ping-*.tmp")
	if err != nil {
		return ping.PublishNotWritten, "", fmt.Errorf("player targets: create: %w", err)
	}
	tmp := f.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return ping.PublishNotWritten, "", fmt.Errorf("player targets: write: %w", err)
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return ping.PublishNotWritten, "", err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return ping.PublishNotWritten, "", fmt.Errorf("player targets: sync: %w", err)
	}
	if err := f.Close(); err != nil {
		return ping.PublishNotWritten, "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		return ping.PublishNotWritten, "", fmt.Errorf("player targets: rename: %w", err)
	}
	renamed = true
	dh, err := os.Open(d.dir)
	if err != nil {
		return ping.PublishUnconfirmed, digest, err
	}
	defer dh.Close()
	if err := dh.Sync(); err != nil {
		return ping.PublishUnconfirmed, digest, err
	}
	return ping.PublishDone, digest, nil
}

// Remove deletes ws's controlled player target file and fsyncs the directory.
func (d TargetDir) Remove(ws string) (string, error) {
	path := d.Path(ws)
	if st, err := os.Lstat(path); err == nil {
		if !st.Mode().IsRegular() {
			return ping.PublishRevokeFailed, errors.New("player targets: existing path is not a regular file")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		return ping.PublishRevoked, nil
	} else {
		return ping.PublishRevokeFailed, fmt.Errorf("player targets: stat: %w", err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ping.PublishRevokeFailed, fmt.Errorf("player targets: remove: %w", err)
	}
	dh, err := os.Open(d.dir)
	if err != nil {
		return ping.PublishUnconfirmed, err
	}
	defer dh.Close()
	if err := dh.Sync(); err != nil {
		return ping.PublishUnconfirmed, err
	}
	return ping.PublishRevoked, nil
}

func isManagedPlayerFileName(name string) bool {
	const prefix, suffix = "v2-player-ping-", ".json"
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) || len(name) != len(prefix)+16+len(suffix) {
		return false
	}
	hexPart := name[len(prefix) : len(name)-len(suffix)]
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// RevokeOrphans removes any managed player target file whose workspace is no longer in keepWS.
func (d TargetDir) RevokeOrphans(keepWS []string) map[string]error {
	keep := make(map[string]bool, len(keepWS))
	for _, ws := range keepWS {
		keep[filepath.Base(d.Path(ws))] = true
	}
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return map[string]error{"dir": err}
	}
	errs := map[string]error{}
	removedAny := false
	for _, e := range entries {
		name := e.Name()
		if !isManagedPlayerFileName(name) || keep[name] {
			continue
		}
		path := filepath.Join(d.dir, name)
		st, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs[name] = err
			continue
		}
		if !st.Mode().IsRegular() {
			errs[name] = errors.New("player targets: orphan is not a regular file")
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs[name] = err
			continue
		}
		removedAny = true
	}
	if removedAny {
		if dh, err := os.Open(d.dir); err != nil {
			errs["dir_sync"] = err
		} else {
			if err := dh.Sync(); err != nil {
				errs["dir_sync"] = err
			}
			_ = dh.Close()
		}
	}
	return errs
}
