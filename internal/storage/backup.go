package storage

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/flock"
	sqlite "modernc.org/sqlite"
)

// BackupFormat identifies an instance-level SQLite backup. It is not a
// single-Workspace Archive and never contains TSDB data (SECURITY-CONTRACT).
const BackupFormat = "monitor-v2-instance-sqlite-backup"

const (
	backupDBName       = "monitor.db.enc"
	encryptionScheme   = "AES-256-GCM/64KiB-chunks/HKDF-SHA256"
	backupManifestName = "manifest.json"
	backupMACName      = "manifest.hmac"
	backupSumsName     = "SHA256SUMS"
	maxManifestBytes   = 64 << 10
	// DefaultMaxBackupBytes bounds the in-memory plaintext copy.
	DefaultMaxBackupBytes = 256 << 20
)

var backupIDPattern = regexp.MustCompile(`^\d{8}T\d{6}Z-[0-9a-f]{8}$`)

// Signer authenticates backup manifests (implemented by backupkey.Keyring).
type Signer interface {
	ActiveID() string
	Sign(data []byte) (keyID, mac string, err error)
	Verify(keyID string, data []byte, mac string) error
	DeriveKey(keyID string, salt []byte, purpose string) ([]byte, error)
}

// BackupManifest describes one backup.
type BackupManifest struct {
	Format        string `json:"format"`
	FormatVersion int    `json:"format_version"`
	Scope         string `json:"scope"`
	ID            string `json:"id"`
	CreatedAt     string `json:"created_at"`
	SchemaVersion int    `json:"schema_version"`
	DBFile        string `json:"db_file"`
	DBSHA256      string `json:"db_sha256"` // ciphertext
	DBBytes       int64  `json:"db_bytes"`  // ciphertext
	PlainSHA256   string `json:"plain_sha256"`
	PlainBytes    int64  `json:"plain_bytes"`
	Encryption    string `json:"encryption"`
	KeyID         string `json:"key_id"`
}

// BackupLockWait bounds how long a backup, verification or restore waits for
// another one on the same backup directory to finish.
var BackupLockWait = 30 * time.Second

const (
	backupLockName = ".backup.lock"
	stagingPrefix  = ".staging-"
)

// lockBackupRoot serialises every operation that creates, verifies, restores
// or cleans backups under root, across processes (R-02, and the resource
// bound of F-04: at most one plaintext copy per backup directory at a time).
func lockBackupRoot(ctx context.Context, root string, wait time.Duration) (*flock.Lock, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	l, err := flock.Acquire(ctx, filepath.Join(root, backupLockName), true, wait)
	if errors.Is(err, flock.ErrBusy) {
		return nil, apperr.Wrap(apperr.CodeUnavailable, "another backup operation is running on this backup directory", err)
	}
	return l, err
}

// Backup takes a consistent online copy of the database into memory with
// the SQLite backup API (one pinned read snapshot, committed WAL content
// included, the writer is not held), checks it in memory, and writes only the
// encrypted form. No plaintext database file is ever created.
//
// Commit protocol (R-02): the whole operation holds the backup directory
// lock; files are written into a staging directory (.staging-<id>) that is
// verified and then atomically renamed to <id>. A directory named <id> is
// therefore always complete; staging directories are only ever removed by a
// holder of the lock, so no concurrent command can delete a backup in
// progress. A crash leaves only a staging directory (ciphertext, never
// valid), removed by the next lock holder.
func (s *Store) Backup(ctx context.Context, root string, signer Signer, now time.Time) (BackupManifest, string, error) {
	if s.readOnly {
		return BackupManifest{}, "", apperr.New(apperr.CodeSchemaTooNew, "backup disabled while schema is newer than binary")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	lock, err := lockBackupRoot(ctx, root, BackupLockWait)
	if err != nil {
		return BackupManifest{}, "", err
	}
	defer lock.Release()
	if _, err := cleanupLocked(root); err != nil {
		return BackupManifest{}, "", fmt.Errorf("clean incomplete backups: %w", err)
	}
	plain, schema, err := s.copyToMemory(ctx)
	if err != nil {
		return BackupManifest{}, "", err
	}
	id, err := newBackupID(now)
	if err != nil {
		clear(plain)
		return BackupManifest{}, "", err
	}
	staging := filepath.Join(root, stagingPrefix+id)
	if err := os.Mkdir(staging, 0o700); err != nil {
		clear(plain)
		return BackupManifest{}, "", fmt.Errorf("create backup staging directory: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(staging)
		}
	}()
	manifest, keyID, err := writeBackupFiles(staging, id, plain, schema, signer, now)
	// The plaintext is released before verification decrypts its own copy,
	// so two full plaintext copies never coexist across the two phases.
	clear(plain)
	plain = nil
	if err != nil {
		return BackupManifest{}, "", err
	}
	if backupTestHook != nil {
		backupTestHook("staged")
	}
	if _, err := verifyLocked(ctx, staging, signer, s.opts.MaxBackupBytes); err != nil {
		return BackupManifest{}, "", fmt.Errorf("post-write verification: %w", err)
	}
	dir := filepath.Join(root, id)
	if err := os.Rename(staging, dir); err != nil {
		return BackupManifest{}, "", fmt.Errorf("commit backup: %w", err)
	}
	committed = true
	if err := syncDir(root); err != nil {
		return BackupManifest{}, "", err
	}
	err = s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO backups (id, path, created_at, schema_version, db_sha256, key_id, verified_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, id, dir, manifest.CreatedAt, schema, manifest.DBSHA256, keyID,
			time.Now().UTC().Format(time.RFC3339Nano))
		return err
	})
	if err != nil {
		// The committed backup stays valid on disk; only registration failed.
		return manifest, dir, err
	}
	return manifest, dir, nil
}

// writeBackupFiles encrypts plain into dir and writes the manifest, checksum
// and (last) the authentication file.
func writeBackupFiles(dir, id string, plain []byte, schema int, signer Signer, now time.Time) (BackupManifest, string, error) {
	plainSum := sha256.Sum256(plain)
	key, err := signer.DeriveKey(signer.ActiveID(), []byte(id), encPurpose)
	if err != nil {
		return BackupManifest{}, "", fmt.Errorf("derive backup key: %w", err)
	}
	dbPath := filepath.Join(dir, backupDBName)
	if err := writeEncrypted(dbPath, plain, id, key); err != nil {
		return BackupManifest{}, "", fmt.Errorf("encrypt backup: %w", err)
	}
	digest, size, err := fileSHA256(dbPath)
	if err != nil {
		return BackupManifest{}, "", err
	}
	manifest := BackupManifest{Format: BackupFormat, FormatVersion: 1, Scope: "instance", ID: id,
		CreatedAt: now.UTC().Format(time.RFC3339Nano), SchemaVersion: schema, DBFile: backupDBName,
		DBSHA256: digest, DBBytes: size, PlainSHA256: hex.EncodeToString(plainSum[:]), PlainBytes: int64(len(plain)),
		Encryption: encryptionScheme}
	raw, keyID, mac, err := signManifest(&manifest, signer)
	if err != nil {
		return BackupManifest{}, "", err
	}
	if err := writeFileSync(filepath.Join(dir, backupManifestName), raw); err != nil {
		return BackupManifest{}, "", err
	}
	sums := fmt.Sprintf("%s  %s\n", digest, backupDBName)
	if err := writeFileSync(filepath.Join(dir, backupSumsName), []byte(sums)); err != nil {
		return BackupManifest{}, "", err
	}
	if err := writeFileSync(filepath.Join(dir, backupMACName), []byte(keyID+" "+mac+"\n")); err != nil {
		return BackupManifest{}, "", err
	}
	return manifest, keyID, syncDir(dir)
}

type backupConn interface {
	NewBackup(dstURI string) (*sqlite.Backup, error)
}

type serializer interface {
	Serialize() ([]byte, error)
}

type deserializer interface {
	Deserialize(buf []byte) error
}

// backupTestHook, when set by tests, is called at named points: "pinned"
// inside the pinned read snapshot after the size check and before the copy;
// "staged" after the staging directory is fully written, before it is
// verified and committed.
var backupTestHook func(stage string)

// copyToMemory copies the live database into an in-memory database through
// the online backup API. One explicit read transaction on the source
// connection pins the snapshot: the page count is read and checked against
// MaxBackupBytes inside it, and the copy runs inside the same snapshot, so
// the copied size can never exceed what was checked even while other
// connections keep writing (F-04). Allocation therefore stays bounded by the
// checked size; nothing is copied when the database is over the bound.
//
// Peak memory: the in-memory database and its serialised form coexist
// briefly (about 2x the database size); the in-memory database is closed
// before the caller encrypts.
func (s *Store) copyToMemory(ctx context.Context) ([]byte, int, error) {
	conn, err := s.reader.Conn(ctx)
	if err != nil {
		return nil, 0, classify("backup source", err)
	}
	defer conn.Close()
	var plain []byte
	var schema int
	err = conn.Raw(func(dc any) error {
		src, ok := dc.(backupConn)
		if !ok {
			return errors.New("sqlite driver does not support online backup")
		}
		exec, ok := dc.(driver.ExecerContext)
		if !ok {
			return errors.New("sqlite driver cannot execute statements")
		}
		if _, err := exec.ExecContext(ctx, "BEGIN", nil); err != nil {
			return err
		}
		defer exec.ExecContext(context.WithoutCancel(ctx), "ROLLBACK", nil)
		size, err := pinnedSize(ctx, dc)
		if err != nil {
			return err
		}
		if size > s.opts.MaxBackupBytes {
			return apperr.New(apperr.CodeUnavailable, fmt.Sprintf(
				"database (%d bytes) exceeds backup_max_bytes (%d); refusing rather than staging plaintext on disk",
				size, s.opts.MaxBackupBytes))
		}
		if backupTestHook != nil {
			backupTestHook("pinned")
		}
		bk, err := src.NewBackup(":memory:")
		if err != nil {
			return err
		}
		if _, err := bk.Step(-1); err != nil {
			bk.Finish()
			return err
		}
		dst, err := bk.Commit()
		if err != nil {
			return err
		}
		defer dst.Close()
		if schema, err = checkDriverConn(ctx, dst); err != nil {
			return fmt.Errorf("in-memory copy failed verification: %w", err)
		}
		ser, ok := dst.(serializer)
		if !ok {
			return errors.New("sqlite driver does not support serialisation")
		}
		plain, err = ser.Serialize()
		if err != nil {
			return err
		}
		if got := int64(len(plain)); got != size {
			// Cannot happen inside one snapshot; refuse rather than trust it.
			clear(plain)
			plain = nil
			return apperr.New(apperr.CodeIntegrity, fmt.Sprintf("backup copy size %d differs from pinned snapshot size %d", got, size))
		}
		if len(plain) >= 100 {
			// The page header still carries the source's WAL file format
			// (bytes 18-19 = 2). Mark the copy as a rollback-journal database
			// so it can be deserialised in memory and opened anywhere; the
			// store switches a restored file back to WAL when it opens it.
			plain[18], plain[19] = 1, 1
		}
		return nil
	})
	if err != nil {
		return nil, 0, classify("online backup", err)
	}
	return plain, schema, nil
}

// pinnedSize reads page_count * page_size inside the open read transaction.
func pinnedSize(ctx context.Context, dc any) (int64, error) {
	q, ok := dc.(driver.QueryerContext)
	if !ok {
		return 0, errors.New("sqlite driver cannot query")
	}
	read := func(stmt string) (int64, error) {
		rows, err := q.QueryContext(ctx, stmt, nil)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		values := make([]driver.Value, 1)
		if err := rows.Next(values); err != nil {
			return 0, err
		}
		n, ok := values[0].(int64)
		if !ok {
			return 0, fmt.Errorf("%s: unexpected %T", stmt, values[0])
		}
		return n, nil
	}
	pages, err := read("PRAGMA page_count")
	if err != nil {
		return 0, err
	}
	pageSize, err := read("PRAGMA page_size")
	if err != nil {
		return 0, err
	}
	return pages * pageSize, nil
}

func signManifest(m *BackupManifest, signer Signer) ([]byte, string, string, error) {
	// key_id is part of the signed content so a manifest cannot be re-labelled.
	m.KeyID = signer.ActiveID()
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, "", "", err
	}
	raw = append(raw, '\n')
	keyID, mac, err := signer.Sign(raw)
	if err != nil {
		return nil, "", "", err
	}
	if keyID != m.KeyID {
		return nil, "", "", errors.New("backup signing key changed during backup")
	}
	return raw, keyID, mac, nil
}

// VerifyBackup authenticates the manifest, checks the ciphertext hash and
// size, decrypts into memory (bounded by maxBytes) and checks integrity,
// foreign keys and schema version on an in-memory database.
//
// lockRoot is the backup directory whose lock serialises plaintext-holding
// operations (normally the configured backup directory); "" skips locking.
func VerifyBackup(ctx context.Context, dir string, signer Signer, maxBytes int64, lockRoot string) (BackupManifest, error) {
	if lockRoot != "" {
		lock, err := lockBackupRoot(ctx, lockRoot, BackupLockWait)
		if err != nil {
			return BackupManifest{}, err
		}
		defer lock.Release()
	}
	return verifyLocked(ctx, dir, signer, maxBytes)
}

func verifyLocked(ctx context.Context, dir string, signer Signer, maxBytes int64) (BackupManifest, error) {
	m, plain, err := openBackup(ctx, dir, signer, maxBytes)
	clear(plain)
	return m, err
}

func openBackup(ctx context.Context, dir string, signer Signer, maxBytes int64) (BackupManifest, []byte, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBackupBytes
	}
	raw, err := readBounded(filepath.Join(dir, backupManifestName), maxManifestBytes)
	if err != nil {
		return BackupManifest{}, nil, apperr.Wrap(apperr.CodeIntegrity, "backup manifest unreadable", err)
	}
	macLine, err := readBounded(filepath.Join(dir, backupMACName), 256)
	if err != nil {
		return BackupManifest{}, nil, apperr.Wrap(apperr.CodeIntegrity, "backup authentication missing (incomplete backup)", err)
	}
	var keyID, mac string
	if _, err := fmt.Sscanf(string(macLine), "%s %s", &keyID, &mac); err != nil {
		return BackupManifest{}, nil, apperr.Wrap(apperr.CodeIntegrity, "backup authentication malformed", err)
	}
	if err := signer.Verify(keyID, raw, mac); err != nil {
		return BackupManifest{}, nil, apperr.Wrap(apperr.CodeIntegrity, "backup manifest authentication failed", err)
	}
	var m BackupManifest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&m); err != nil {
		return BackupManifest{}, nil, apperr.Wrap(apperr.CodeIntegrity, "backup manifest malformed", err)
	}
	if m.Format != BackupFormat || m.FormatVersion != 1 || m.Scope != "instance" || m.DBFile != backupDBName ||
		m.KeyID != keyID || m.Encryption != encryptionScheme || len(m.PlainSHA256) != 64 || m.PlainBytes <= 0 {
		return BackupManifest{}, nil, apperr.New(apperr.CodeIntegrity, "unsupported backup manifest")
	}
	if m.SchemaVersion < 1 || m.SchemaVersion > LatestSchemaVersion() {
		return BackupManifest{}, nil, apperr.New(apperr.CodeSchemaTooNew, "backup schema version is not supported by this binary")
	}
	if m.PlainBytes > maxBytes {
		return BackupManifest{}, nil, apperr.New(apperr.CodeUnavailable, "backup is larger than backup_max_bytes")
	}
	dbPath := filepath.Join(dir, backupDBName)
	digest, size, err := fileSHA256(dbPath)
	if err != nil {
		return BackupManifest{}, nil, apperr.Wrap(apperr.CodeIntegrity, "backup database unreadable", err)
	}
	if digest != m.DBSHA256 || size != m.DBBytes {
		return BackupManifest{}, nil, apperr.New(apperr.CodeIntegrity, "backup database does not match its manifest")
	}
	key, err := signer.DeriveKey(m.KeyID, []byte(m.ID), encPurpose)
	if err != nil {
		return BackupManifest{}, nil, apperr.Wrap(apperr.CodeIntegrity, "backup key unavailable or revoked", err)
	}
	file, err := os.Open(dbPath)
	if err != nil {
		return BackupManifest{}, nil, err
	}
	plain, err := decryptBytes(bufio.NewReader(file), m.ID, key, m.PlainBytes)
	file.Close()
	if err != nil {
		return BackupManifest{}, nil, apperr.Wrap(apperr.CodeIntegrity, "backup decryption failed", err)
	}
	sum := sha256.Sum256(plain)
	if hex.EncodeToString(sum[:]) != m.PlainSHA256 || int64(len(plain)) != m.PlainBytes {
		clear(plain)
		return BackupManifest{}, nil, apperr.New(apperr.CodeIntegrity, "decrypted backup does not match its manifest")
	}
	schema, err := verifyInMemory(ctx, plain)
	if err != nil {
		clear(plain)
		return BackupManifest{}, nil, apperr.Wrap(apperr.CodeIntegrity, "backup database failed verification", err)
	}
	if schema != m.SchemaVersion {
		clear(plain)
		return BackupManifest{}, nil, apperr.New(apperr.CodeIntegrity, "backup schema version does not match manifest")
	}
	return m, plain, nil
}

// RestoreIsolated restores a verified backup to target, a path that must not
// exist. It never touches the active database; promoting the restored copy is
// an explicit, separately authorised step. The plaintext is written only to
// the restore target (which is a database file by definition).
func RestoreIsolated(ctx context.Context, dir, target string, signer Signer, maxBytes int64, lockRoot string) (BackupManifest, error) {
	if !filepath.IsAbs(target) {
		return BackupManifest{}, apperr.New(apperr.CodeBadRequest, "restore target must be absolute")
	}
	for _, path := range []string{target, target + "-wal", target + "-shm"} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return BackupManifest{}, apperr.New(apperr.CodeConflict, "restore target (or a leftover "+filepath.Base(path)+") already exists")
		}
	}
	if lockRoot != "" {
		lock, err := lockBackupRoot(ctx, lockRoot, BackupLockWait)
		if err != nil {
			return BackupManifest{}, err
		}
		defer lock.Release()
	}
	m, plain, err := openBackup(ctx, dir, signer, maxBytes)
	defer clear(plain)
	if err != nil {
		return BackupManifest{}, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return BackupManifest{}, err
	}
	// Unique temporary name (O_EXCL), then a hard link to the target: the
	// link fails if the target appeared meanwhile, so a concurrent restore
	// can never overwrite another one.
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return BackupManifest{}, err
	}
	temp := target + ".restoring-" + hex.EncodeToString(suffix)
	if err := writeFileSync(temp, plain); err != nil {
		_ = os.Remove(temp)
		return BackupManifest{}, err
	}
	defer os.Remove(temp)
	if err := os.Link(temp, target); err != nil {
		if errors.Is(err, os.ErrExist) {
			return BackupManifest{}, apperr.New(apperr.CodeConflict, "restore target appeared during restore")
		}
		return BackupManifest{}, err
	}
	if err := os.Remove(temp); err != nil {
		return BackupManifest{}, err
	}
	if err := syncDir(filepath.Dir(target)); err != nil {
		return BackupManifest{}, err
	}
	return m, nil
}

// CleanupIncompleteBackups removes, under the backup directory lock,
// staging directories left by crashed backups, legacy backup directories
// without an authentication file, and plaintext residue of releases before
// the in-memory backup path. If a backup operation currently holds the lock,
// nothing is touched and flock.ErrBusy is returned (R-02). This is ordinary
// deletion, not secure erasure of the storage medium.
func CleanupIncompleteBackups(ctx context.Context, root string) ([]string, error) {
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	lock, err := lockBackupRoot(ctx, root, 0)
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	return cleanupLocked(root)
}

func cleanupLocked(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		staging := strings.HasPrefix(entry.Name(), stagingPrefix)
		if !staging && !backupIDPattern.MatchString(entry.Name()) {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			// Never follow: an unexpected link or file with a backup name is
			// removed itself, not its target.
			if err := os.Remove(path); err != nil {
				return removed, err
			}
			removed = append(removed, path)
			continue
		}
		if staging {
			if err := os.RemoveAll(path); err != nil {
				return removed, err
			}
			removed = append(removed, path)
			continue
		}
		files, err := os.ReadDir(path)
		if err != nil {
			return removed, err
		}
		for _, f := range files {
			if strings.HasPrefix(f.Name(), ".plain.db") || strings.HasPrefix(f.Name(), ".verify-") {
				p := filepath.Join(path, f.Name())
				if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
					return removed, err
				}
				removed = append(removed, p)
			}
		}
		if _, err := os.Lstat(filepath.Join(path, backupMACName)); errors.Is(err, os.ErrNotExist) {
			// Legacy layout (backups were written in place before R-02).
			if err := os.RemoveAll(path); err != nil {
				return removed, err
			}
			removed = append(removed, path)
		}
	}
	return removed, nil
}

// checkDriverConn runs integrity and foreign key checks on a raw driver
// connection and returns its schema version.
func checkDriverConn(ctx context.Context, dc driver.Conn) (int, error) {
	q, ok := dc.(driver.QueryerContext)
	if !ok {
		return 0, errors.New("connection cannot query")
	}
	query := func(stmt string) ([][]driver.Value, error) {
		rows, err := q.QueryContext(ctx, stmt, nil)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out [][]driver.Value
		for {
			values := make([]driver.Value, len(rows.Columns()))
			if err := rows.Next(values); err != nil {
				if errors.Is(err, io.EOF) {
					return out, nil
				}
				return nil, err
			}
			out = append(out, values)
		}
	}
	rows, err := query("PRAGMA integrity_check")
	if err != nil {
		return 0, err
	}
	if len(rows) != 1 || fmt.Sprint(rows[0][0]) != "ok" {
		return 0, apperr.New(apperr.CodeIntegrity, fmt.Sprintf("integrity_check: %v", rows))
	}
	rows, err = query("PRAGMA foreign_key_check")
	if err != nil {
		return 0, err
	}
	if len(rows) != 0 {
		return 0, apperr.New(apperr.CodeIntegrity, "foreign key violations in backup")
	}
	rows, err = query("PRAGMA user_version")
	if err != nil || len(rows) != 1 {
		return 0, fmt.Errorf("read user_version: %w", err)
	}
	var version int
	fmt.Sscan(fmt.Sprint(rows[0][0]), &version)
	return version, nil
}

// verifyInMemory loads plain into a private in-memory database and checks it.
func verifyInMemory(ctx context.Context, plain []byte) (int, error) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	var schema int
	err = conn.Raw(func(dc any) error {
		des, ok := dc.(deserializer)
		if !ok {
			return errors.New("sqlite driver does not support deserialisation")
		}
		if err := des.Deserialize(plain); err != nil {
			return err
		}
		var err error
		schema, err = checkDriverConn(ctx, dc.(driver.Conn))
		return err
	})
	return schema, err
}

func writeEncrypted(path string, plain []byte, id string, key []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(file, 1<<20)
	if err := encryptBytes(w, plain, id, key); err != nil {
		file.Close()
		return err
	}
	if err := w.Flush(); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func newBackupID(now time.Time) (string, error) {
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return "", err
	}
	return now.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(suffix), nil
}

func readBounded(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", filepath.Base(path), limit)
	}
	return raw, nil
}

func fileSHA256(path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hash.Sum(nil)), size, nil
}

func writeFileSync(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
