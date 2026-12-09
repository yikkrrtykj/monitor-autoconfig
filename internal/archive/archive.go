// Package archive writes, verifies and restore-drills a single-Workspace
// archive (V2.0-E E4; MIGRATION-ROLLBACK "归档与切换", SECURITY-CONTRACT
// "备份与归档可信来源").
//
// Scope: only rows whose workspace_id is the archived Workspace (and its
// workspaces row) are exported, from one read snapshot; instance tables
// (principals, role bindings, sessions, Kiosk tokens, preferences, audit
// anchors, backups, schema bookkeeping) and derived caches (snapshots) are
// never part of it. The Workspace's audit rows are exported as evidence
// only (the hash chain belongs to the instance). Every row is re-checked
// for scope when written and again when verified.
//
// Secrets: every {"$secret": ...} value is replaced by {"$secret":
// {"stripped": true}} before encryption; credentials are re-entered after
// a restore.
//
// Metrics: Prometheus TSDB data is shared by every Workspace and cannot be
// proven to belong to one, so a Workspace archive never contains it
// (components.metrics.included=false with the reason); metric history stays
// under Prometheus retention and is never cleaned by V2.
//
// Format (directory, files 0600): data.enc (AES-256-GCM frames of JSON
// lines, key derived from the backup keyring), manifest.json, manifest.sig
// (HMAC of the manifest with the active backup key) and SHA256SUMS.
package archive

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/backupkey"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Format is the manifest format identifier.
const Format = "monitor-v2-workspace-archive/1"

// Completeness classification.
const (
	CompletenessComplete = "complete"
	CompletenessPartial  = "partial"
)

// Bounds.
const (
	FrameBytes    = 1 << 20
	MaxPlainBytes = 2 << 30
	maxFrameBytes = FrameBytes + 64<<10
)

// File names.
const (
	DataFile     = "data.enc"
	MetricsFile  = "tsdb.tar.gz.enc"
	ManifestFile = "manifest.json"
	SigFile      = "manifest.sig"
	SumsFile     = "SHA256SUMS"
)

// instanceTables are never part of a Workspace archive.
var instanceTables = map[string]bool{
	"principals": true, "role_bindings": true, "sessions": true, "kiosk_tokens": true, "principal_preferences": true,
	"audit_anchors": true, "backups": true, "schema_migrations": true, "snapshots": true, "workspace_archives": true,
}

// evidenceTables are exported for reading only and never restored.
var evidenceTables = map[string]bool{"audit_log": true}

// Errors (codes).
var (
	ErrActive         = errors.New("archive_workspace_active")
	ErrScope          = errors.New("archive_scope_violation")
	ErrScopeUnproven  = errors.New("archive_metrics_scope_unproven")
	ErrMetricsMissing = errors.New("archive_metrics_missing")
	ErrIntegrity      = errors.New("archive_integrity")
	ErrUntrusted      = errors.New("archive_signature_untrusted")
	ErrTooLarge       = errors.New("archive_too_large")
	ErrTargetExist    = errors.New("archive_restore_target_exists")
)

// TableInfo is one exported table's facts.
type TableInfo struct {
	Rows     int64  `json:"rows"`
	SHA256   string `json:"sha256"`
	Evidence bool   `json:"evidence,omitempty"`
}

// Manifest describes one archive.
type Manifest struct {
	Format              string               `json:"format"`
	ArchiveID           string               `json:"archive_id"`
	WorkspaceID         string               `json:"workspace_id"`
	WorkspaceName       string               `json:"workspace_name"`
	LifecycleState      string               `json:"lifecycle_state"`
	LifecycleGeneration int64                `json:"lifecycle_generation"`
	SchemaVersion       int                  `json:"schema_version"`
	Completeness        string               `json:"completeness"`
	CreatedAt           string               `json:"created_at"`
	CreatedBy           string               `json:"created_by"`
	KeyID               string               `json:"key_id"`
	Salt                string               `json:"salt"`
	Frames              int                  `json:"frames"`
	PlainBytes          int64                `json:"plain_bytes"`
	PlainSHA256         string               `json:"plain_sha256"`
	DataSHA256          string               `json:"data_sha256"`
	Tables              map[string]TableInfo `json:"tables"`
	Components          Components           `json:"components"`
	SecretsStripped     int                  `json:"secrets_stripped"`
}

// Components states what the archive contains.
type Components struct {
	SQLite  string         `json:"sqlite"` // included
	Audit   string         `json:"audit"`  // evidence_only
	Secrets string         `json:"secrets"`
	Metrics MetricsArchive `json:"metrics"`
}

// MetricsArchive records whether Prometheus TSDB history was bundled.
type MetricsArchive struct {
	Included     bool             `json:"included"`
	Reason       string           `json:"reason,omitempty"`
	Mode         string           `json:"mode,omitempty"`
	File         string           `json:"file,omitempty"`
	Frames       int              `json:"frames,omitempty"`
	PlainBytes   int64            `json:"plain_bytes,omitempty"`
	PlainSHA256  string           `json:"plain_sha256,omitempty"`
	DataSHA256   string           `json:"data_sha256,omitempty"`
	SnapshotName string           `json:"snapshot_name,omitempty"`
	RangeStart   string           `json:"range_start,omitempty"`
	RangeEnd     string           `json:"range_end,omitempty"`
	SeriesCounts map[string]int64 `json:"series_counts,omitempty"`
	// Evidence is recomputed on the restored copy by a drill (exact match).
	Evidence *TSDBEvidence `json:"evidence,omitempty"`
}

type line struct {
	T string         `json:"t"`
	R map[string]any `json:"r"`
}

// Options of Create.
type Options struct {
	Actor string
	Now   time.Time
	// AllowActive permits archiving an active Workspace (a snapshot while
	// it runs); it never makes the archive count for cleanup eligibility.
	AllowActive       bool
	DeployMode        string
	PrometheusURL     string
	PrometheusDataDir string
	RequireComplete   bool
}

// Create writes the archive of ws into a new directory under outDir and
// returns its manifest and path.
func Create(ctx context.Context, store *storage.Store, keys *backupkey.Keyring, ws, outDir string, opt Options) (Manifest, string, error) {
	if opt.Now.IsZero() {
		opt.Now = time.Now()
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return Manifest{}, "", err
	}
	m := Manifest{
		Format: Format, ArchiveID: newID(), WorkspaceID: ws, Completeness: CompletenessPartial,
		CreatedAt: timefmt.Format(opt.Now), CreatedBy: opt.Actor,
		Tables: map[string]TableInfo{}, KeyID: keys.ActiveID(),
		Components: Components{
			SQLite: "included", Audit: "evidence_only", Secrets: "stripped",
			Metrics: MetricsArchive{Included: false, Reason: "tsdb_shared_scope_unprovable"},
		},
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return Manifest{}, "", err
	}
	m.Salt = hex.EncodeToString(salt)
	key, err := keys.DeriveKey(m.KeyID, salt, "workspace-archive/"+m.ArchiveID)
	if err != nil {
		return Manifest{}, "", err
	}
	tmp, err := os.MkdirTemp(outDir, ".tmp-"+m.ArchiveID+"-")
	if err != nil {
		return Manifest{}, "", err
	}
	done := false
	defer func() {
		if !done {
			_ = os.RemoveAll(tmp)
		}
	}()
	f, err := os.OpenFile(filepath.Join(tmp, DataFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return Manifest{}, "", err
	}
	fw := &frameWriter{w: f, key: key, id: m.ArchiveID, plain: sha256.New(), data: sha256.New()}
	otherWorkspaces := 0
	err = store.Read(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT w.name, l.state, l.generation FROM workspaces w JOIN workspace_lifecycle l ON l.workspace_id=w.id WHERE w.id=?`, ws).
			Scan(&m.WorkspaceName, &m.LifecycleState, &m.LifecycleGeneration); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("workspace %q not found", ws)
			}
			return err
		}
		if m.LifecycleState == "active" && !opt.AllowActive {
			return ErrActive
		}
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM workspaces w JOIN workspace_lifecycle l ON l.workspace_id=w.id WHERE w.id<>? AND l.state<>'template'`, ws).
			Scan(&otherWorkspaces); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&m.SchemaVersion); err != nil {
			return err
		}
		tables, err := scopedTables(ctx, tx)
		if err != nil {
			return err
		}
		for _, t := range append([]string{"workspaces"}, tables...) {
			info, n, err := exportTable(ctx, tx, fw, t, ws)
			if err != nil {
				return fmt.Errorf("%s: %w", t, err)
			}
			info.Evidence = evidenceTables[t]
			m.Tables[t] = info
			m.SecretsStripped += n
		}
		return nil
	})
	if err == nil {
		err = fw.flush()
	}
	if cerr := f.Sync(); err == nil {
		err = cerr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Manifest{}, "", err
	}
	m.Frames, m.PlainBytes = fw.frames, fw.total
	m.PlainSHA256, m.DataSHA256 = hex.EncodeToString(fw.plain.Sum(nil)), hex.EncodeToString(fw.data.Sum(nil))

	if opt.PrometheusURL != "" || opt.RequireComplete {
		ma, terr := attachStandaloneTSDB(ctx, keys, m.KeyID, ws, m.ArchiveID, salt, otherWorkspaces, tmp, opt)
		if terr != nil {
			if opt.RequireComplete {
				return Manifest{}, "", terr
			}
			m.Completeness = CompletenessPartial
			m.Components.Metrics = MetricsArchive{Included: false, Reason: scopeReason(terr)}
		} else {
			m.Completeness = CompletenessComplete
			m.Components.Metrics = ma
		}
	}

	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return Manifest{}, "", err
	}
	kid, mac, err := keys.Sign(raw)
	if err != nil {
		return Manifest{}, "", err
	}
	if err := writeFile(filepath.Join(tmp, ManifestFile), raw); err != nil {
		return Manifest{}, "", err
	}
	if err := writeFile(filepath.Join(tmp, SigFile), []byte(kid+":"+mac+"\n")); err != nil {
		return Manifest{}, "", err
	}
	var extra []string
	if m.Components.Metrics.Included {
		extra = append(extra, MetricsFile)
	}
	sums, err := sumFiles(tmp, extra...)
	if err != nil {
		return Manifest{}, "", err
	}
	if err := writeFile(filepath.Join(tmp, SumsFile), sums); err != nil {
		return Manifest{}, "", err
	}
	final := filepath.Join(outDir, fmt.Sprintf("%s-%s", ws, m.ArchiveID))
	if err := os.Rename(tmp, final); err != nil {
		return Manifest{}, "", err
	}
	done = true
	if d, err := os.Open(outDir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return m, final, nil
}

// scopedTables lists the tables with a workspace_id column (sorted),
// except instance tables and the workspaces table itself.
func scopedTables(ctx context.Context, tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.name FROM sqlite_master m WHERE m.type='table' AND m.name NOT LIKE 'sqlite_%'
		AND EXISTS (SELECT 1 FROM pragma_table_info(m.name) p WHERE p.name='workspace_id') ORDER BY m.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		if !instanceTables[n] && n != "workspaces" {
			out = append(out, n)
		}
	}
	return out, rows.Err()
}

func exportTable(ctx context.Context, tx *sql.Tx, fw *frameWriter, table, ws string) (TableInfo, int, error) {
	col := "workspace_id"
	if table == "workspaces" {
		col = "id"
	}
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`SELECT * FROM %q WHERE %q=? ORDER BY rowid`, table, col), ws)
	if err != nil {
		return TableInfo{}, 0, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return TableInfo{}, 0, err
	}
	h := sha256.New()
	var info TableInfo
	stripped := 0
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return TableInfo{}, 0, err
		}
		r := make(map[string]any, len(cols))
		for i, c := range cols {
			v, n := encodeValue(vals[i])
			stripped += n
			r[c] = v
		}
		if r[col] != ws {
			return TableInfo{}, 0, ErrScope
		}
		raw, err := json.Marshal(line{T: table, R: r})
		if err != nil {
			return TableInfo{}, 0, err
		}
		raw = append(raw, '\n')
		h.Write(raw)
		if err := fw.write(raw); err != nil {
			return TableInfo{}, 0, err
		}
		info.Rows++
	}
	info.SHA256 = hex.EncodeToString(h.Sum(nil))
	return info, stripped, rows.Err()
}

// encodeValue converts a scanned SQLite value to JSON (blobs tagged) and
// strips secrets from JSON text.
func encodeValue(v any) (any, int) {
	switch x := v.(type) {
	case []byte:
		return map[string]any{"$b64": base64.StdEncoding.EncodeToString(x)}, 0
	case string:
		if strings.Contains(x, `"$secret"`) {
			if s, n, ok := stripSecrets(x); ok {
				return s, n
			}
		}
		return x, 0
	}
	return v, 0
}

func decodeValue(v any) any {
	if m, ok := v.(map[string]any); ok {
		if b, ok := m["$b64"].(string); ok && len(m) == 1 {
			raw, _ := base64.StdEncoding.DecodeString(b)
			return raw
		}
	}
	if n, ok := v.(json.Number); ok {
		if i, err := n.Int64(); err == nil {
			return i
		}
		f, _ := n.Float64()
		return f
	}
	return v
}

// stripSecrets replaces every {"$secret": ...} object in JSON text.
func stripSecrets(text string) (string, int, bool) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", 0, false
	}
	n := 0
	var walk func(any) any
	walk = func(x any) any {
		switch t := x.(type) {
		case map[string]any:
			if _, ok := t["$secret"]; ok {
				n++
				return map[string]any{"$secret": map[string]any{"stripped": true}}
			}
			for k, c := range t {
				t[k] = walk(c)
			}
		case []any:
			for i := range t {
				t[i] = walk(t[i])
			}
		}
		return x
	}
	v = walk(v)
	raw, err := json.Marshal(v)
	if err != nil {
		return "", 0, false
	}
	return string(raw), n, true
}

// sealedPresent reports whether JSON text holds a {"$secret": ...} value
// other than the stripped marker (or is unparsable while mentioning one).
func sealedPresent(text string) bool {
	var v any
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		return true
	}
	var walk func(any) bool
	walk = func(x any) bool {
		switch t := x.(type) {
		case map[string]any:
			if sv, ok := t["$secret"]; ok {
				m, ok := sv.(map[string]any)
				return len(t) != 1 || !ok || len(m) != 1 || m["stripped"] != true
			}
			for _, c := range t {
				if walk(c) {
					return true
				}
			}
		case []any:
			for _, c := range t {
				if walk(c) {
					return true
				}
			}
		}
		return false
	}
	return walk(v)
}

// frameWriter encrypts JSON lines in frames: [u32 length][12-byte nonce]
// [ciphertext]; the AAD binds the archive id and the frame index.
type frameWriter struct {
	w           io.Writer
	key         []byte
	id          string
	buf         bytes.Buffer
	frames      int
	total       int64
	plain, data hashWriter
}

type hashWriter interface {
	io.Writer
	Sum([]byte) []byte
}

func (f *frameWriter) write(p []byte) error {
	f.total += int64(len(p))
	if f.total > MaxPlainBytes {
		return ErrTooLarge
	}
	f.plain.Write(p)
	f.buf.Write(p)
	if f.buf.Len() >= FrameBytes {
		return f.flush()
	}
	return nil
}

func (f *frameWriter) flush() error {
	if f.buf.Len() == 0 {
		return nil
	}
	gcm, err := newGCM(f.key)
	if err != nil {
		return err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	ct := gcm.Seal(nil, nonce, f.buf.Bytes(), aad(f.id, f.frames))
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(nonce)+len(ct)))
	for _, b := range [][]byte{hdr[:], nonce, ct} {
		if _, err := f.w.Write(b); err != nil {
			return err
		}
		f.data.Write(b)
	}
	f.frames++
	f.buf.Reset()
	return nil
}

func aad(id string, i int) []byte { return []byte(fmt.Sprintf("%s|%d", id, i)) }

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Report is the result of Verify.
type Report struct {
	Manifest Manifest         `json:"manifest"`
	Rows     map[string]int64 `json:"rows"`
	Checks   []string         `json:"checks"`
}

// Verify checks the archive in dir: manifest signature, file sums, frame
// authentication, TSDB snapshot integrity (when included), plaintext digests,
// per-table counts and digests, scope of every row and that no sealed secret
// is present. each, when set, is called for every row (restore).
func Verify(dir string, keys *backupkey.Keyring, each func(table string, row map[string]any) error) (Report, error) {
	var rep Report
	raw, err := readBounded(filepath.Join(dir, ManifestFile), 1<<20)
	if err != nil {
		return rep, err
	}
	sig, err := readBounded(filepath.Join(dir, SigFile), 4096)
	if err != nil {
		return rep, err
	}
	kid, mac, ok := strings.Cut(strings.TrimSpace(string(sig)), ":")
	if !ok || keys.Verify(kid, raw, mac) != nil {
		return rep, ErrUntrusted
	}
	rep.Checks = append(rep.Checks, "manifest_signature")
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil || m.Format != Format || m.KeyID != kid {
		return rep, ErrIntegrity
	}
	rep.Manifest = m
	var extra []string
	if m.Components.Metrics.Included {
		extra = append(extra, MetricsFile)
	}
	if err := checkSums(dir, extra...); err != nil {
		return rep, err
	}
	rep.Checks = append(rep.Checks, "sha256sums")
	if m.Components.Metrics.Included {
		if err := verifyTSDBFile(dir, m, keys, ""); err != nil {
			return rep, err
		}
		rep.Checks = append(rep.Checks, "metrics_tsdb_authenticated")
	} else if m.Completeness != "" && m.Completeness != CompletenessPartial {
		return rep, ErrIntegrity
	}
	salt, err := hex.DecodeString(m.Salt)
	if err != nil {
		return rep, ErrIntegrity
	}
	key, err := keys.DeriveKey(m.KeyID, salt, "workspace-archive/"+m.ArchiveID)
	if err != nil {
		return rep, ErrUntrusted
	}
	gcm, err := newGCM(key)
	if err != nil {
		return rep, err
	}
	f, err := os.Open(filepath.Join(dir, DataFile))
	if err != nil {
		return rep, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	plain := sha256.New()
	tableHash := map[string]hashWriter{}
	rep.Rows = map[string]int64{}
	var total int64
	frames := 0
	var pending []byte
	handle := func(l []byte) error {
		var ln line
		dec := json.NewDecoder(bytes.NewReader(l))
		dec.UseNumber()
		if err := dec.Decode(&ln); err != nil {
			return ErrIntegrity
		}
		info, ok := m.Tables[ln.T]
		if !ok || instanceTables[ln.T] {
			return ErrScope
		}
		col := "workspace_id"
		if ln.T == "workspaces" {
			col = "id"
		}
		if ln.R[col] != m.WorkspaceID {
			return ErrScope
		}
		_ = info
		for _, v := range ln.R {
			if t, ok := v.(string); ok && strings.Contains(t, `"$secret"`) && sealedPresent(t) {
				return ErrIntegrity
			}
		}
		h, ok := tableHash[ln.T]
		if !ok {
			h = sha256.New()
			tableHash[ln.T] = h
		}
		h.Write(l)
		rep.Rows[ln.T]++
		if each != nil {
			for k, v := range ln.R {
				ln.R[k] = decodeValue(v)
			}
			return each(ln.T, ln.R)
		}
		return nil
	}
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return rep, ErrIntegrity
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if n < uint32(gcm.NonceSize()) || n > maxFrameBytes {
			return rep, ErrIntegrity
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return rep, ErrIntegrity
		}
		pt, err := gcm.Open(nil, buf[:gcm.NonceSize()], buf[gcm.NonceSize():], aad(m.ArchiveID, frames))
		if err != nil {
			return rep, ErrIntegrity
		}
		frames++
		total += int64(len(pt))
		if total > MaxPlainBytes {
			return rep, ErrTooLarge
		}
		plain.Write(pt)
		pending = append(pending, pt...)
		for {
			i := bytes.IndexByte(pending, '\n')
			if i < 0 {
				break
			}
			if err := handle(pending[:i+1]); err != nil {
				return rep, err
			}
			pending = pending[i+1:]
		}
	}
	if len(pending) != 0 || frames != m.Frames || total != m.PlainBytes || hex.EncodeToString(plain.Sum(nil)) != m.PlainSHA256 {
		return rep, ErrIntegrity
	}
	for t, info := range m.Tables {
		h := tableHash[t]
		sum := hex.EncodeToString(sha256.New().Sum(nil))
		if h != nil {
			sum = hex.EncodeToString(h.Sum(nil))
		}
		if rep.Rows[t] != info.Rows || sum != info.SHA256 {
			return rep, ErrIntegrity
		}
	}
	rep.Checks = append(rep.Checks, "frames_authenticated", "plaintext_digest", "table_digests", "row_scope", "secrets_absent")
	if !m.Components.Metrics.Included {
		rep.Checks = append(rep.Checks, "metrics_excluded")
	}
	return rep, nil
}

// DrillResult is the outcome of a restore drill.
type DrillResult struct {
	Target          string           `json:"target"`
	Completeness    string           `json:"completeness"`
	Restored        map[string]int64 `json:"restored"`
	Evidence        map[string]int64 `json:"evidence_only"`
	MetricsRestored bool             `json:"metrics_restored"`
	MetricsQueries  map[string]int64 `json:"metrics_queries,omitempty"`
	Checks          []string         `json:"checks"`
}

// DrillOptions configures optional Prometheus TSDB restore-drill verification.
type DrillOptions struct {
	PrometheusBin    string
	MetricsTargetDir string
	// ExtractOnly restores the TSDB files without starting Prometheus. Such a
	// drill never verifies time-series content, so it fails unless asked for
	// explicitly (tests of the file path only).
	ExtractOnly bool
}

// ErrMetricsMismatch: the restored TSDB does not reproduce the archived
// evidence (time range, per-job series or sample counts, attribution).
var ErrMetricsMismatch = errors.New("archive_metrics_mismatch")

// ErrMetricsDrillNeedsPrometheus: a complete archive was drilled without a
// Prometheus binary, so its time series were never queried.
var ErrMetricsDrillNeedsPrometheus = errors.New("archive_metrics_drill_requires_prometheus")

// RestoreDrill verifies the archive and restores it into a new isolated
// database at target (which must not exist): the active database is never
// touched. Foreign keys are checked at commit and integrity afterwards.
func RestoreDrill(ctx context.Context, dir string, keys *backupkey.Keyring, target string) (DrillResult, error) {
	return RestoreDrillWithOptions(ctx, dir, keys, target, DrillOptions{})
}

// RestoreDrillWithOptions restores SQLite and, for Complete Standalone
// archives, extracts and optionally queries the TSDB snapshot via an isolated
// temporary Prometheus process.
func RestoreDrillWithOptions(ctx context.Context, dir string, keys *backupkey.Keyring, target string, opt DrillOptions) (DrillResult, error) {
	res := DrillResult{Target: target, Restored: map[string]int64{}, Evidence: map[string]int64{}}
	if _, err := os.Lstat(target); err == nil {
		return res, ErrTargetExist
	}
	rep, err := Verify(dir, keys, nil)
	if err != nil {
		return res, err
	}
	res.Completeness = rep.Manifest.Completeness
	if res.Completeness == "" {
		res.Completeness = CompletenessPartial
	}
	store, err := storage.Open(ctx, target, storage.Options{ReadConnections: 1})
	if err != nil {
		if store != nil {
			store.Close()
		}
		return res, err
	}
	defer store.Close()
	err = store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys=ON`); err != nil {
			return err
		}
		_, err := Verify(dir, keys, func(table string, row map[string]any) error {
			if evidenceTables[table] {
				res.Evidence[table]++
				return nil
			}
			cols := make([]string, 0, len(row))
			for c := range row {
				cols = append(cols, c)
			}
			sort.Strings(cols)
			args := make([]any, len(cols))
			quoted := make([]string, len(cols))
			for i, c := range cols {
				args[i], quoted[i] = row[c], fmt.Sprintf("%q", c)
			}
			q := fmt.Sprintf(`INSERT OR REPLACE INTO %q (%s) VALUES (%s)`, table, strings.Join(quoted, ","), strings.TrimSuffix(strings.Repeat("?,", len(cols)), ","))
			if _, err := tx.ExecContext(ctx, q, args...); err != nil {
				return fmt.Errorf("%s: %w", table, err)
			}
			res.Restored[table]++
			return nil
		})
		return err
	})
	if err != nil {
		return res, err
	}
	res.Checks = append(res.Checks, "verified", "foreign_keys")
	var ok string
	if err := store.Reader().QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		return res, ErrIntegrity
	}
	res.Checks = append(res.Checks, "integrity_check")
	if rep.Manifest.Components.Metrics.Included {
		mchecks, queries, merr := drillTSDB(ctx, dir, rep.Manifest, keys, opt)
		if merr != nil {
			return res, merr
		}
		res.MetricsRestored = true
		res.MetricsQueries = queries
		res.Checks = append(res.Checks, mchecks...)
	}
	return res, nil
}

func writeFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func readBounded(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > max {
		return nil, ErrIntegrity
	}
	return raw, nil
}

func fileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sumFiles(dir string, extra ...string) ([]byte, error) {
	files := append([]string{DataFile, ManifestFile, SigFile}, extra...)
	var b bytes.Buffer
	for _, n := range files {
		s, err := fileSum(filepath.Join(dir, n))
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&b, "%s  %s\n", s, n)
	}
	return b.Bytes(), nil
}

// checkSums compares SHA256SUMS with the expected manifest file list.
func checkSums(dir string, extra ...string) error {
	raw, err := readBounded(filepath.Join(dir, SumsFile), 8192)
	if err != nil {
		return err
	}
	want, err := sumFiles(dir, extra...)
	if err != nil {
		return ErrIntegrity
	}
	if !bytes.Equal(raw, want) {
		return ErrIntegrity
	}
	return nil
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return time.Now().UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b[:])
}
