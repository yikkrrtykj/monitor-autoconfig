package infra

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// AP target files (B2-R05). Every Workspace publishes to its own file in
// one controlled directory (the application's infra_ap_target_dir): the
// file name is derived from the Workspace ID, so no configuration can
// name another Workspace's or the V1 generator's file. The directory is
// resolved once (symbolic links followed) and must not be, contain or
// lie inside the V1 topology target directory, so no alias reaches a
// file V1 owns. A path that exists but is not a regular file (a link, a
// directory) is never written through.

// TargetDir is a resolved, controlled AP target directory.
type TargetDir struct{ dir string }

// maxTargetFileBytes bounds a target file read back at start.
const maxTargetFileBytes = 4 << 20

// OpenTargetDir resolves and checks dir.
func OpenTargetDir(dir string) (TargetDir, error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return TargetDir{}, errors.New("ap target dir must be an absolute path")
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return TargetDir{}, fmt.Errorf("ap target dir: %w", err)
	}
	st, err := os.Stat(real)
	if err != nil || !st.IsDir() {
		return TargetDir{}, errors.New("ap target dir is not a directory")
	}
	v1 := V1APTargetDir
	if r, err := filepath.EvalSymlinks(v1); err == nil {
		v1 = r
	}
	if within(real, v1) || within(v1, real) {
		return TargetDir{}, errors.New("ap target dir must not overlap the V1 topology target directory")
	}
	return TargetDir{dir: real}, nil
}

// within reports whether p is base or inside it.
func within(p, base string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Path is the Workspace's own target file.
func (d TargetDir) Path(ws string) string {
	h := sha256.Sum256([]byte(ws))
	return filepath.Join(d.dir, "ap-targets-"+hex.EncodeToString(h[:8])+".json")
}

// Exists reports whether the Workspace's target file exists in d.
func (d TargetDir) Exists(ws string) bool {
	if d.dir == "" || ws == "" {
		return false
	}
	fi, err := os.Lstat(d.Path(ws))
	return err == nil && fi.Mode().IsRegular()
}

// Publish results.
const (
	PublishDone        = "published"
	PublishNotWritten  = "not_written"            // failed before the rename: the previous file is intact
	PublishUnconfirmed = "durability_unconfirmed" // renamed, the directory sync failed: visible, may not survive a crash
)

// Publish atomically replaces the Workspace's file with set (temporary
// file in the same directory, fsync, rename, directory fsync).
func (d TargetDir) Publish(ws string, set APTargetSet) (string, error) {
	path := d.Path(ws)
	if st, err := os.Lstat(path); err == nil && !st.Mode().IsRegular() {
		return PublishNotWritten, errors.New("ap targets: existing path is not a regular file")
	}
	body, err := FileSD(set)
	if err != nil {
		return PublishNotWritten, err
	}
	f, err := os.CreateTemp(d.dir, ".ap-targets-*.tmp")
	if err != nil {
		return PublishNotWritten, fmt.Errorf("ap targets: create: %w", err)
	}
	tmp := f.Name()
	renamed := false
	defer func() {
		if !renamed {
			os.Remove(tmp)
		}
	}()
	if _, err := f.Write(body); err != nil {
		f.Close()
		return PublishNotWritten, fmt.Errorf("ap targets: write: %w", err)
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return PublishNotWritten, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return PublishNotWritten, fmt.Errorf("ap targets: sync: %w", err)
	}
	if err := f.Close(); err != nil {
		return PublishNotWritten, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return PublishNotWritten, fmt.Errorf("ap targets: rename: %w", err)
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

// Recover reads the Workspace's file left by a previous run. The targets
// are held (state stale, last success = the file's modification time),
// never current: the next successful controller read replaces them; once
// older than APTargetMaxStale they are expired.
func (d TargetDir) Recover(ws string, now time.Time) (APTargetSet, bool) {
	path := d.Path(ws)
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxTargetFileBytes {
		return APTargetSet{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return APTargetSet{}, false
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, maxTargetFileBytes))
	if err != nil {
		return APTargetSet{}, false
	}
	var groups []struct {
		Targets []string `json:"targets"`
	}
	if err := json.Unmarshal(body, &groups); err != nil {
		return APTargetSet{}, false
	}
	set := APTargetSet{Targets: []APTarget{}, Excluded: map[string]int{}, State: "stale", SourceError: "recovered_after_restart",
		LastSuccess: stamp(st.ModTime().UTC()), PublishedAt: stamp(st.ModTime().UTC())}
	for _, g := range groups {
		for _, t := range g.Targets {
			if ip, ok := ipv4(t); ok {
				set.Targets = append(set.Targets, APTarget{IP: ip, MAC: "recovered:" + ip})
			}
		}
	}
	if now.Sub(st.ModTime()) > APTargetMaxStale {
		set.State = "expired"
	}
	return set, true
}
