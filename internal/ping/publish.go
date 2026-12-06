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
	"strconv"
	"strings"
)

// V1 owns these target directories; the V2 custom target directory never
// is, contains or lies inside one of them, so no configuration can
// overwrite a V1 file (custom_targets.json, the topology files).
var v1TargetDirs = []string{"/etc/prometheus/targets/custom", "/etc/prometheus/targets/topology"}

// TargetDir is a resolved, controlled custom Ping target directory.
type TargetDir struct{ dir string }

// OpenTargetDir resolves and checks dir.
func OpenTargetDir(dir string) (TargetDir, error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return TargetDir{}, errors.New("custom ping target dir must be an absolute path")
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return TargetDir{}, fmt.Errorf("custom ping target dir: %w", err)
	}
	st, err := os.Stat(real)
	if err != nil || !st.IsDir() {
		return TargetDir{}, errors.New("custom ping target dir is not a directory")
	}
	for _, v1 := range v1TargetDirs {
		if r, err := filepath.EvalSymlinks(v1); err == nil {
			v1 = r
		}
		if within(real, v1) || within(v1, real) {
			return TargetDir{}, errors.New("custom ping target dir must not overlap a V1 target directory")
		}
	}
	return TargetDir{dir: real}, nil
}

func within(p, base string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Path is the Workspace's own file (name derived from the Workspace ID).
func (d TargetDir) Path(ws string) string {
	h := sha256.Sum256([]byte(ws))
	return filepath.Join(d.dir, "v2-custom-ping-"+hex.EncodeToString(h[:8])+".json")
}

// PublishTarget is one target of the file (V1 custom_targets.json shape).
type PublishTarget struct {
	ID, Name, Group, IP string
	Revision            int64
	Generation          int64 // 0 for IPv4 targets
}

// FileSD renders the targets as Prometheus file_sd (V1 labels), sorted.
func FileSD(ts []PublishTarget) ([]byte, error) {
	sort.Slice(ts, func(i, j int) bool { return ts[i].ID < ts[j].ID })
	type group struct {
		Targets []string          `json:"targets"`
		Labels  map[string]string `json:"labels"`
	}
	out := make([]group, 0, len(ts))
	for _, t := range ts {
		out = append(out, group{Targets: []string{t.IP}, Labels: map[string]string{
			"custom_id": t.ID, "display_name": t.Name, "custom_group": t.Group,
			"__meta_custom_ping_revision":              strconv.FormatInt(t.Revision, 10),
			"__meta_custom_ping_resolution_generation": strconv.FormatInt(t.Generation, 10),
		}})
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// Publish outcomes.
const (
	PublishDone        = "published"
	PublishNotWritten  = "not_written"            // the previous file is intact
	PublishUnconfirmed = "durability_unconfirmed" // renamed; directory sync failed
	PublishDisabled    = "disabled"
	PublishFenced      = "fenced" // a newer configuration superseded this one
)

// Publish atomically replaces the Workspace's file (temporary file in the
// same directory, fsync, rename, directory fsync).
func (d TargetDir) Publish(ws string, ts []PublishTarget) (string, error) {
	path := d.Path(ws)
	if st, err := os.Lstat(path); err == nil && !st.Mode().IsRegular() {
		return PublishNotWritten, errors.New("custom targets: existing path is not a regular file")
	}
	body, err := FileSD(ts)
	if err != nil {
		return PublishNotWritten, err
	}
	f, err := os.CreateTemp(d.dir, ".v2-custom-ping-*.tmp")
	if err != nil {
		return PublishNotWritten, fmt.Errorf("custom targets: create: %w", err)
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
		return PublishNotWritten, fmt.Errorf("custom targets: write: %w", err)
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return PublishNotWritten, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return PublishNotWritten, fmt.Errorf("custom targets: sync: %w", err)
	}
	if err := f.Close(); err != nil {
		return PublishNotWritten, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return PublishNotWritten, fmt.Errorf("custom targets: rename: %w", err)
	}
	renamed = true
	dh, err := os.Open(d.dir)
	if err != nil {
		return PublishUnconfirmed, err
	}
	defer dh.Close()
	if err := dh.Sync(); err != nil {
		return PublishUnconfirmed, err
	}
	return PublishDone, nil
}
