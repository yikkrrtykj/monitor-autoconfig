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
// __meta_workspace_id is relabelled into workspace_id by the Standalone
// Prometheus (archive scope evidence); V1-visible labels are unchanged.
func FileSD(ws string, ts []PublishTarget) ([]byte, error) {
	sort.Slice(ts, func(i, j int) bool { return ts[i].ID < ts[j].ID })
	type group struct {
		Targets []string          `json:"targets"`
		Labels  map[string]string `json:"labels"`
	}
	out := make([]group, 0, len(ts))
	for _, t := range ts {
		out = append(out, group{Targets: []string{t.IP}, Labels: map[string]string{
			"custom_id": t.ID, "display_name": t.Name, "custom_group": t.Group,
			"__meta_workspace_id":                      ws,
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
	PublishDone         = "published"
	PublishRevoked      = "revoked"
	PublishRevokeFailed = "revoke_failed"
	PublishNotWritten   = "not_written"            // the previous file is intact
	PublishUnconfirmed  = "durability_unconfirmed" // renamed or removed; directory sync failed
	PublishDisabled     = "disabled"
	PublishFenced       = "fenced" // a newer configuration superseded this one
)

// Prometheus consumption verdicts for published custom target files.
const (
	PromConsumedConfirmed = "confirmed"
	PromConsumedPending   = "pending"
	PromConsumedUnknown   = "unknown"
	PromConsumedDisabled  = "disabled"
)

// PublicationStatus separates resolution acceptance, file publication,
// durability confirmation, Prometheus consumption, and retry state.
type PublicationStatus struct {
	State                string `json:"state"`
	ResolutionAccepted   bool   `json:"resolution_accepted"`
	FilePublished        bool   `json:"file_published"`
	DurabilityConfirmed  bool   `json:"durability_confirmed"`
	PrometheusConsumed   string `json:"prometheus_consumed"`
	NewGenerationSampled bool   `json:"new_generation_sampled"`
	RetryPending         bool   `json:"retry_pending"`
	LastError            string `json:"last_error,omitempty"`
	LastAttemptAt        string `json:"last_attempt_at,omitempty"`
	LastSuccessAt        string `json:"last_success_at,omitempty"`
	FileDigest           string `json:"file_digest,omitempty"`
}

func bodyDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// Exists reports whether the Workspace's controlled custom target file
// currently exists on disk.
func (d TargetDir) Exists(ws string) (bool, error) {
	_, err := os.Lstat(d.Path(ws))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// Remove deletes the Workspace's controlled custom target file and syncs the
// parent directory. Missing files return PublishRevoked with nil error.
func (d TargetDir) Remove(ws string) (string, error) {
	path := d.Path(ws)
	if st, err := os.Lstat(path); err == nil {
		if !st.Mode().IsRegular() {
			return PublishRevokeFailed, errors.New("custom targets: existing path is not a regular file")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		return PublishRevoked, nil
	} else {
		return PublishRevokeFailed, fmt.Errorf("custom targets: stat: %w", err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return PublishRevokeFailed, fmt.Errorf("custom targets: remove: %w", err)
	}
	dh, err := os.Open(d.dir)
	if err != nil {
		return PublishUnconfirmed, err
	}
	defer dh.Close()
	if err := dh.Sync(); err != nil {
		return PublishUnconfirmed, err
	}
	return PublishRevoked, nil
}

func isManagedFileName(name string) bool {
	const prefix, suffix = "v2-custom-ping-", ".json"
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

// RevokeOrphans removes any managed v2-custom-ping-*.json file whose workspace
// is not in keepWS (e.g. removed before a restart), syncing the directory once.
func (d TargetDir) RevokeOrphans(keepWS []string) map[string]error {
	keepNames := make(map[string]bool, len(keepWS))
	for _, ws := range keepWS {
		keepNames[filepath.Base(d.Path(ws))] = true
	}
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return map[string]error{"dir": err}
	}
	errs := map[string]error{}
	removedAny := false
	for _, e := range entries {
		name := e.Name()
		if !isManagedFileName(name) || keepNames[name] {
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
			errs[name] = errors.New("custom targets: orphan is not a regular file")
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

// Publish atomically replaces the Workspace's file (temporary file in the
// same directory, fsync, rename, directory fsync).
func (d TargetDir) Publish(ws string, ts []PublishTarget) (string, error) {
	path := d.Path(ws)
	if st, err := os.Lstat(path); err == nil && !st.Mode().IsRegular() {
		return PublishNotWritten, errors.New("custom targets: existing path is not a regular file")
	}
	body, err := FileSD(ws, ts)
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
