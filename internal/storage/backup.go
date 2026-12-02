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
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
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
	// DefaultMaxBackupBytes bounds the in-memory deep check of a backup.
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
	id, err := newBackupID(now)
	if err != nil {
		return BackupManifest{}, "", err
	}
	staging := filepath.Join(root, stagingPrefix+id)
	if err := os.Mkdir(staging, 0o700); err != nil {
		return BackupManifest{}, "", fmt.Errorf("create backup staging directory: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(staging)
		}
	}()
	key, err := signer.DeriveKey(signer.ActiveID(), []byte(id), encPurpose)
	if err != nil {
		return BackupManifest{}, "", fmt.Errorf("derive backup key: %w", err)
	}
	dbPath := filepath.Join(staging, backupDBName)
	plainSum, plainBytes, schema, err := s.streamSnapshot(ctx, dbPath, id, key)
	if err != nil {
		return BackupManifest{}, "", err
	}
	manifest, keyID, err := writeBackupManifest(staging, id, plainSum, plainBytes, schema, signer, now)
	if err != nil {
		return BackupManifest{}, "", err
	}
	if backupTestHook != nil {
		backupTestHook("staged")
	}
	// Post-write verification streams: authenticated decryption of every
	// chunk must reproduce exactly the bytes whose integrity was checked in
	// the pinned snapshot (same SHA-256 and length).
	if _, err := verifyStreaming(staging, signer); err != nil {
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
			timefmt.Format(time.Now()))
		return err
	})
	if err != nil {
		// The committed backup stays valid on disk; only registration failed.
		return manifest, dir, err
	}
	return manifest, dir, nil
}

// writeBackupManifest writes the manifest, checksum and (last) the
// authentication file for the encrypted database already in dir.
func writeBackupManifest(dir, id, plainSum string, plainBytes int64, schema int, signer Signer, now time.Time) (BackupManifest, string, error) {
	digest, size, err := fileSHA256(filepath.Join(dir, backupDBName))
	if err != nil {
		return BackupManifest{}, "", err
	}
	manifest := BackupManifest{Format: BackupFormat, FormatVersion: 1, Scope: "instance", ID: id,
		CreatedAt: timefmt.Format(now), SchemaVersion: schema, DBFile: backupDBName,
		DBSHA256: digest, DBBytes: size, PlainSHA256: plainSum, PlainBytes: plainBytes,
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

type deserializer interface {
	Deserialize(buf []byte) error
}

// backupTestHook, when set by tests, is called at named points: "pinned"
// inside the pinned read snapshot after the size check and before any page
// is read; "staged" after the staging directory is fully written, before it
// is verified and committed.
var backupTestHook func(stage string)

// streamSnapshot writes the encrypted backup of the live database to path
// (F-04). One explicit read transaction on a reader connection pins a
// snapshot (committed WAL content included, the writer is not held). Inside
// it integrity_check,
// foreign_key_check and the schema version run on that very snapshot, and
// its pages are read in order from sqlite_dbpage and streamed through the
// chunked encryptor. No plaintext database is ever materialised: memory use
// is one 64 KiB chunk plus SQLite's page cache, independent of the database
// size. It returns the plaintext SHA-256, length and schema version.
func (s *Store) streamSnapshot(ctx context.Context, path, id string, key []byte) (string, int64, int, error) {
	conn, err := s.reader.Conn(ctx)
	if err != nil {
		return "", 0, 0, classify("backup source", err)
	}
	defer conn.Close()
	var sum string
	var size int64
	var schema int
	err = conn.Raw(func(dc any) error {
		exec, ok := dc.(driver.ExecerContext)
		q, ok2 := dc.(driver.QueryerContext)
		if !ok || !ok2 {
			return errors.New("sqlite driver cannot execute statements")
		}
		if _, err := exec.ExecContext(ctx, "BEGIN", nil); err != nil {
			return err
		}
		defer exec.ExecContext(context.WithoutCancel(ctx), "ROLLBACK", nil)
		defer s.TrackRead("backup")()
		pages, pageSize, err := pinnedPages(ctx, q)
		if err != nil {
			return err
		}
		size = pages * pageSize
		if backupTestHook != nil {
			backupTestHook("pinned")
		}
		if schema, err = checkDriverConn(ctx, dc.(driver.Conn)); err != nil {
			return fmt.Errorf("database failed verification before backup: %w", err)
		}
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		defer file.Close()
		buffered := bufio.NewWriterSize(file, 1<<20)
		enc, err := newEncryptWriter(buffered, id, key, size)
		if err != nil {
			return err
		}
		hash := sha256.New()
		rows, err := q.QueryContext(ctx, "SELECT pgno, data FROM sqlite_dbpage ORDER BY pgno", nil)
		if err != nil {
			return fmt.Errorf("read database pages: %w", err)
		}
		defer rows.Close()
		values := make([]driver.Value, 2)
		var next int64 = 1
		for {
			if err := rows.Next(values); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				return err
			}
			pgno, _ := values[0].(int64)
			page, _ := values[1].([]byte)
			if pgno != next || int64(len(page)) != pageSize {
				return apperr.New(apperr.CodeIntegrity, fmt.Sprintf("unexpected page %d (%d bytes) in pinned snapshot", pgno, len(page)))
			}
			if pgno == 1 && len(page) >= 100 {
				// The header carries the WAL file format (bytes 18-19 = 2);
				// the backup is a rollback-journal file so it opens anywhere.
				// The store switches a restored file back to WAL on open.
				page = append([]byte(nil), page...)
				page[18], page[19] = 1, 1
			}
			hash.Write(page)
			if _, err := enc.Write(page); err != nil {
				return err
			}
			next++
		}
		if next-1 != pages {
			return apperr.New(apperr.CodeIntegrity, fmt.Sprintf("pinned snapshot yielded %d of %d pages", next-1, pages))
		}
		if err := enc.Close(); err != nil {
			return err
		}
		if err := buffered.Flush(); err != nil {
			return err
		}
		if err := file.Sync(); err != nil {
			return err
		}
		sum = hex.EncodeToString(hash.Sum(nil))
		return file.Close()
	})
	if err != nil {
		return "", 0, 0, classify("online backup", err)
	}
	return sum, size, schema, nil
}

// pinnedPages reads page_count and page_size inside the open transaction.
func pinnedPages(ctx context.Context, q driver.QueryerContext) (int64, int64, error) {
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
		return 0, 0, err
	}
	pageSize, err := read("PRAGMA page_size")
	return pages, pageSize, err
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

// loadManifest authenticates the manifest, checks the ciphertext hash and
// size, and derives the decryption key. Nothing is decrypted.
func loadManifest(dir string, signer Signer) (BackupManifest, []byte, error) {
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
	digest, size, err := fileSHA256(filepath.Join(dir, backupDBName))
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
	return m, key, nil
}

// decryptTo streams the authenticated plaintext of the backup in dir to
// sink and checks it against the manifest's SHA-256 and length.
func decryptTo(dir string, m BackupManifest, key []byte, sink func([]byte) error) error {
	file, err := os.Open(filepath.Join(dir, backupDBName))
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	total, err := decryptStream(bufio.NewReader(file), m.ID, key, m.PlainBytes, func(p []byte) error {
		hash.Write(p)
		return sink(p)
	})
	if err != nil {
		return apperr.Wrap(apperr.CodeIntegrity, "backup decryption failed", err)
	}
	if hex.EncodeToString(hash.Sum(nil)) != m.PlainSHA256 || total != m.PlainBytes {
		return apperr.New(apperr.CodeIntegrity, "decrypted backup does not match its manifest")
	}
	return nil
}

// verifyStreaming authenticates every chunk and checks the plaintext hash
// and length against the authenticated manifest, holding one chunk at a
// time. It is the post-write check of Backup: the plaintext hash was taken
// from the pinned snapshot whose integrity was checked.
func verifyStreaming(dir string, signer Signer) (BackupManifest, error) {
	m, key, err := loadManifest(dir, signer)
	if err != nil {
		return BackupManifest{}, err
	}
	return m, decryptTo(dir, m, key, func([]byte) error { return nil })
}

// openBackup decrypts the backup into memory and checks integrity, foreign
// keys and schema on an in-memory database (the deep check of
// backup-verify). Peak memory is about twice the database size, so it is
// refused above maxBytes (backup_max_bytes); larger backups are still
// verified by streaming authentication and checked as a database on
// restore. The backup directory lock serialises such checks.
func openBackup(ctx context.Context, dir string, signer Signer, maxBytes int64) (BackupManifest, []byte, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBackupBytes
	}
	m, key, err := loadManifest(dir, signer)
	if err != nil {
		return BackupManifest{}, nil, err
	}
	if m.PlainBytes > maxBytes {
		return BackupManifest{}, nil, apperr.New(apperr.CodeUnavailable, fmt.Sprintf(
			"backup (%d bytes) is larger than backup_max_bytes (%d) for an in-memory deep check; its authenticity was verified by streaming and backup-restore checks it as a database on disk",
			m.PlainBytes, maxBytes))
	}
	plain := make([]byte, 0, m.PlainBytes)
	if err := decryptTo(dir, m, key, func(p []byte) error { plain = append(plain, p...); return nil }); err != nil {
		clear(plain)
		return BackupManifest{}, nil, err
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

// hasDotDotComponent reports whether path, taken as given (not cleaned),
// has a standalone ".." component.
func hasDotDotComponent(path string) bool {
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		if part == ".." {
			return true
		}
	}
	return false
}

// RestoreIsolated restores a verified backup to target, a path that must not
// exist. It never touches the active database; promoting the restored copy is
// an explicit, separately authorised step. The plaintext is written only to
// the restore target (which is a database file by definition).
//
// guard, if not nil, decides whether target is an acceptable path; it is
// called before any work and again immediately before the target is
// linked into place, so a path swapped to an alias meanwhile is caught.
func RestoreIsolated(ctx context.Context, dir, target string, signer Signer, maxBytes int64, lockRoot string, guard func(string) error) (BackupManifest, error) {
	if !filepath.IsAbs(target) {
		return BackupManifest{}, apperr.New(apperr.CodeBadRequest, "restore target must be absolute")
	}
	// The target is later opened through a SQLite file: URI; characters
	// with URI meaning would make that check open a different file.
	if strings.ContainsAny(target, "?#%") {
		return BackupManifest{}, apperr.New(apperr.CodeBadRequest, "restore target must not contain ?, # or %")
	}
	// A ".." component is resolved by the kernel after any symlink before
	// it, whereas lexical cleaning drops it together with that symlink, so
	// the checked path and the written path could differ.
	if hasDotDotComponent(target) {
		return BackupManifest{}, apperr.New(apperr.CodeBadRequest, "restore target must not contain .. path components")
	}
	if guard != nil {
		if err := guard(target); err != nil {
			return BackupManifest{}, err
		}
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
	m, key, err := loadManifest(dir, signer)
	if err != nil {
		return BackupManifest{}, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return BackupManifest{}, err
	}
	// Stream the authenticated plaintext into a unique temporary file
	// (O_EXCL never follows a link), check that file as a database, then
	// hard-link it to the target: the link fails if the target appeared
	// meanwhile, so a concurrent restore can never overwrite another one.
	// Memory use is one chunk, whatever the database size.
	// Plaintext left by a restore that was killed is removed first; a
	// temporary still locked by a running restore is left alone.
	if _, err := CleanupRestoreResidue(target); err != nil {
		return BackupManifest{}, err
	}
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return BackupManifest{}, err
	}
	temp := target + restoringInfix + hex.EncodeToString(suffix)
	file, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return BackupManifest{}, err
	}
	defer os.Remove(temp)
	// The temporary is locked while it exists, so a concurrent cleanup can
	// tell a live restore from a killed one.
	if err := flock.TryLockFile(file); err != nil {
		file.Close()
		return BackupManifest{}, fmt.Errorf("lock restore temporary: %w", err)
	}
	buffered := bufio.NewWriterSize(file, 1<<20)
	if err := decryptTo(dir, m, key, func(p []byte) error { _, err := buffered.Write(p); return err }); err != nil {
		file.Close()
		return BackupManifest{}, err
	}

	if err := buffered.Flush(); err != nil {
		file.Close()
		return BackupManifest{}, err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return BackupManifest{}, err
	}
	if restoreTestHook != nil {
		restoreTestHook("written")
	}
	// Keep the locked descriptor open until the temporary is gone.
	defer file.Close()
	schema, err := checkDatabaseFile(ctx, temp)
	if err != nil {
		return BackupManifest{}, apperr.Wrap(apperr.CodeIntegrity, "restored database failed verification", err)
	}
	if schema != m.SchemaVersion {
		return BackupManifest{}, apperr.New(apperr.CodeIntegrity, "backup schema version does not match manifest")
	}
	if guard != nil {
		if err := guard(target); err != nil {
			return BackupManifest{}, err
		}
	}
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

const restoringInfix = ".restoring-"

// restoreTestHook, when set by tests, is called with "written" after the
// plaintext temporary is complete and before it is checked and linked.
var restoreTestHook func(stage string)

// CleanupRestoreResidue removes plaintext temporaries of killed restores
// next to target (<target>.restoring-*). A temporary is removed only if
// its lock can be taken, i.e. no running restore holds it; symlinks and
// non-regular files are never followed. It returns the removed paths.
func CleanupRestoreResidue(target string) ([]string, error) {
	dir, base := filepath.Dir(target), filepath.Base(target)+restoringInfix
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), base) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if !entry.Type().IsRegular() {
			if err := os.Remove(path); err != nil {
				return removed, err
			}
			removed = append(removed, path)
			continue
		}
		f, err := os.OpenFile(path, os.O_RDWR|syscallNoFollow, 0)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return removed, err
		}
		if err := flock.TryLockFile(f); err != nil {
			f.Close()
			if errors.Is(err, flock.ErrBusy) {
				continue // a running restore
			}
			return removed, err
		}
		err = os.Remove(path)
		f.Close()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		removed = append(removed, path)
	}
	return removed, nil
}

// Verification modes of backup-verify (R-07 / F-04).
const (
	VerifyStreaming = "streaming_authenticated" // every chunk authenticated, plaintext hash and length match the authenticated manifest; constant memory
	VerifyDeep      = "deep_sqlite"             // additionally integrity, foreign key and schema checks on an in-memory copy; about 2x the database in memory
)

// VerifyBackupMode verifies dir. mode is "stream", "deep" or "auto" (deep
// when the backup fits backup_max_bytes, otherwise streaming). It returns
// the verification actually performed.
func VerifyBackupMode(ctx context.Context, dir string, signer Signer, maxBytes int64, lockRoot, mode string) (BackupManifest, string, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBackupBytes
	}
	if lockRoot != "" {
		lock, err := lockBackupRoot(ctx, lockRoot, BackupLockWait)
		if err != nil {
			return BackupManifest{}, "", err
		}
		defer lock.Release()
	}
	switch mode {
	case "stream":
		m, err := verifyStreaming(dir, signer)
		return m, VerifyStreaming, err
	case "deep":
		m, err := verifyLocked(ctx, dir, signer, maxBytes)
		return m, VerifyDeep, err
	case "auto", "":
		m, err := verifyStreaming(dir, signer)
		if err != nil || m.PlainBytes > maxBytes {
			return m, VerifyStreaming, err
		}
		m, err = verifyLocked(ctx, dir, signer, maxBytes)
		return m, VerifyDeep, err
	}
	return BackupManifest{}, "", apperr.New(apperr.CodeBadRequest, "verify mode must be auto, stream or deep")
}

// checkDatabaseFile runs integrity, foreign key and schema checks on a
// database file opened read-only.
func checkDatabaseFile(ctx context.Context, path string) (int, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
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
		var err error
		schema, err = checkDriverConn(ctx, dc.(driver.Conn))
		return err
	})
	return schema, err
}
