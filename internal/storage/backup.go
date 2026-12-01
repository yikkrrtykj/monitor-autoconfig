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

// Backup takes a consistent online copy of the database into memory with
// the SQLite backup API (one read transaction, committed WAL content
// included, the writer is not held), checks it in memory, and writes only the
// encrypted form. No plaintext database file is ever created. The copy is
// bounded by MaxBackupBytes; a larger database is refused instead of falling
// back to disk staging. The backup is registered only after it re-verifies.
func (s *Store) Backup(ctx context.Context, root string, signer Signer, now time.Time) (BackupManifest, string, error) {
	if s.readOnly {
		return BackupManifest{}, "", apperr.New(apperr.CodeSchemaTooNew, "backup disabled while schema is newer than binary")
	}
	if _, err := CleanupIncompleteBackups(root); err != nil {
		return BackupManifest{}, "", fmt.Errorf("clean incomplete backups: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	plain, schema, err := s.copyToMemory(ctx)
	if err != nil {
		return BackupManifest{}, "", err
	}
	defer clear(plain)
	id, err := newBackupID(now)
	if err != nil {
		return BackupManifest{}, "", err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return BackupManifest{}, "", err
	}
	dir := filepath.Join(root, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return BackupManifest{}, "", fmt.Errorf("create backup directory: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(dir)
		}
	}()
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
	// The authentication file is written last: a directory without it is an
	// incomplete backup that VerifyBackup rejects and cleanup removes.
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
	if err := syncDir(dir); err != nil {
		return BackupManifest{}, "", err
	}
	if _, err := VerifyBackup(ctx, dir, signer, s.opts.MaxBackupBytes); err != nil {
		return BackupManifest{}, "", fmt.Errorf("post-write verification: %w", err)
	}
	err = s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO backups (id, path, created_at, schema_version, db_sha256, key_id, verified_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, id, dir, manifest.CreatedAt, schema, digest, keyID,
			time.Now().UTC().Format(time.RFC3339Nano))
		return err
	})
	if err != nil {
		return BackupManifest{}, "", err
	}
	cleanup = false
	return manifest, dir, nil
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

// copyToMemory copies the live database into an in-memory database through
// the online backup API in a single step (one consistent read snapshot),
// verifies it and serialises it.
func (s *Store) copyToMemory(ctx context.Context) ([]byte, int, error) {
	var pages, pageSize int64
	if err := s.reader.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages); err != nil {
		return nil, 0, err
	}
	if err := s.reader.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return nil, 0, err
	}
	if pages*pageSize > s.opts.MaxBackupBytes {
		return nil, 0, apperr.New(apperr.CodeUnavailable, fmt.Sprintf(
			"database (%d bytes) exceeds backup_max_bytes (%d); refusing rather than staging plaintext on disk",
			pages*pageSize, s.opts.MaxBackupBytes))
	}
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
		if err == nil && len(plain) >= 100 {
			// The page header still carries the source's WAL file format
			// (bytes 18-19 = 2). Mark the copy as a rollback-journal database
			// so it can be deserialised in memory and opened anywhere; the
			// store switches a restored file back to WAL when it opens it.
			plain[18], plain[19] = 1, 1
		}
		return err
	})
	if err != nil {
		return nil, 0, classify("online backup", err)
	}
	if int64(len(plain)) > s.opts.MaxBackupBytes {
		clear(plain)
		return nil, 0, apperr.New(apperr.CodeUnavailable, "database grew beyond backup_max_bytes during backup")
	}
	return plain, schema, nil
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
func VerifyBackup(ctx context.Context, dir string, signer Signer, maxBytes int64) (BackupManifest, error) {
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
func RestoreIsolated(ctx context.Context, dir, target string, signer Signer, maxBytes int64) (BackupManifest, error) {
	if !filepath.IsAbs(target) {
		return BackupManifest{}, apperr.New(apperr.CodeBadRequest, "restore target must be absolute")
	}
	temp := target + ".restoring"
	for _, path := range []string{target, target + "-wal", target + "-shm", temp} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return BackupManifest{}, apperr.New(apperr.CodeConflict, "restore target (or a leftover "+filepath.Base(path)+") already exists")
		}
	}
	m, plain, err := openBackup(ctx, dir, signer, maxBytes)
	defer clear(plain)
	if err != nil {
		return BackupManifest{}, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return BackupManifest{}, err
	}
	if err := writeFileSync(temp, plain); err != nil {
		_ = os.Remove(temp)
		return BackupManifest{}, err
	}
	if err := os.Rename(temp, target); err != nil {
		_ = os.Remove(temp)
		return BackupManifest{}, err
	}
	if err := syncDir(filepath.Dir(target)); err != nil {
		return BackupManifest{}, err
	}
	return m, nil
}

// CleanupIncompleteBackups removes backup directories under root that have
// no authentication file (an interrupted backup holds only ciphertext and is
// never valid) and plaintext residue left by releases before the in-memory
// backup path (.plain.db*, .verify-*.db). It returns the removed paths. This
// is ordinary deletion, not secure erasure of the storage medium.
func CleanupIncompleteBackups(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, entry := range entries {
		if !entry.IsDir() || !backupIDPattern.MatchString(entry.Name()) {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			return removed, err
		}
		for _, f := range files {
			if strings.HasPrefix(f.Name(), ".plain.db") || strings.HasPrefix(f.Name(), ".verify-") {
				path := filepath.Join(dir, f.Name())
				if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
					return removed, err
				}
				removed = append(removed, path)
			}
		}
		if _, err := os.Lstat(filepath.Join(dir, backupMACName)); errors.Is(err, os.ErrNotExist) {
			if err := os.RemoveAll(dir); err != nil {
				return removed, err
			}
			removed = append(removed, dir)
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
