package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
)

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
	Encryption    string `json:"encryption"`
	KeyID         string `json:"key_id"`
}

// Backup writes a consistent VACUUM INTO copy to a new directory under root,
// verifies it can be opened with integrity, schema version and a matching
// hash, authenticates the manifest and only then registers it as usable.
func (s *Store) Backup(ctx context.Context, root string, signer Signer, now time.Time) (BackupManifest, string, error) {
	if s.readOnly {
		return BackupManifest{}, "", apperr.New(apperr.CodeSchemaTooNew, "backup disabled while schema is newer than binary")
	}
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
	plainPath := filepath.Join(dir, ".plain.db")
	dbPath := filepath.Join(dir, backupDBName)
	defer os.Remove(plainPath)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if _, err := s.writer.ExecContext(ctx, "VACUUM INTO ?", plainPath); err != nil {
		return BackupManifest{}, "", classify("vacuum into", err)
	}
	schema, err := verifyDatabaseFile(ctx, plainPath)
	if err != nil {
		return BackupManifest{}, "", fmt.Errorf("verify fresh backup: %w", err)
	}
	plainDigest, _, err := fileSHA256(plainPath)
	if err != nil {
		return BackupManifest{}, "", err
	}
	// Backups carry credential hashes: only the encrypted copy is kept.
	key, err := signer.DeriveKey(signer.ActiveID(), []byte(id), encPurpose)
	if err != nil {
		return BackupManifest{}, "", fmt.Errorf("derive backup key: %w", err)
	}
	if err := encryptFile(plainPath, dbPath, id, key); err != nil {
		return BackupManifest{}, "", fmt.Errorf("encrypt backup: %w", err)
	}
	if err := os.Remove(plainPath); err != nil {
		return BackupManifest{}, "", err
	}
	digest, size, err := fileSHA256(dbPath)
	if err != nil {
		return BackupManifest{}, "", err
	}
	manifest := BackupManifest{Format: BackupFormat, FormatVersion: 1, Scope: "instance", ID: id,
		CreatedAt: now.UTC().Format(time.RFC3339Nano), SchemaVersion: schema, DBFile: backupDBName,
		DBSHA256: digest, DBBytes: size, PlainSHA256: plainDigest, Encryption: encryptionScheme}
	raw, keyID, mac, err := signManifest(&manifest, signer)
	if err != nil {
		return BackupManifest{}, "", err
	}
	if err := writeFileSync(filepath.Join(dir, backupManifestName), raw); err != nil {
		return BackupManifest{}, "", err
	}
	if err := writeFileSync(filepath.Join(dir, backupMACName), []byte(keyID+" "+mac+"\n")); err != nil {
		return BackupManifest{}, "", err
	}
	sums := fmt.Sprintf("%s  %s\n", digest, backupDBName)
	if err := writeFileSync(filepath.Join(dir, backupSumsName), []byte(sums)); err != nil {
		return BackupManifest{}, "", err
	}
	if err := syncDir(dir); err != nil {
		return BackupManifest{}, "", err
	}
	// Re-verify exactly as a restore would before registering the backup.
	if _, err := VerifyBackup(ctx, dir, signer); err != nil {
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

// VerifyBackup authenticates the manifest, checks the database hash and size,
// and opens the copy to check integrity and schema version.
func VerifyBackup(ctx context.Context, dir string, signer Signer) (BackupManifest, error) {
	raw, err := readBounded(filepath.Join(dir, backupManifestName), maxManifestBytes)
	if err != nil {
		return BackupManifest{}, apperr.Wrap(apperr.CodeIntegrity, "backup manifest unreadable", err)
	}
	macLine, err := readBounded(filepath.Join(dir, backupMACName), 256)
	if err != nil {
		return BackupManifest{}, apperr.Wrap(apperr.CodeIntegrity, "backup authentication missing", err)
	}
	var keyID, mac string
	if _, err := fmt.Sscanf(string(macLine), "%s %s", &keyID, &mac); err != nil {
		return BackupManifest{}, apperr.Wrap(apperr.CodeIntegrity, "backup authentication malformed", err)
	}
	if err := signer.Verify(keyID, raw, mac); err != nil {
		return BackupManifest{}, apperr.Wrap(apperr.CodeIntegrity, "backup manifest authentication failed", err)
	}
	var m BackupManifest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&m); err != nil {
		return BackupManifest{}, apperr.Wrap(apperr.CodeIntegrity, "backup manifest malformed", err)
	}
	if m.Format != BackupFormat || m.FormatVersion != 1 || m.Scope != "instance" || m.DBFile != backupDBName ||
		m.KeyID != keyID || m.Encryption != encryptionScheme || len(m.PlainSHA256) != 64 {
		return BackupManifest{}, apperr.New(apperr.CodeIntegrity, "unsupported backup manifest")
	}
	if m.SchemaVersion < 1 || m.SchemaVersion > LatestSchemaVersion() {
		return BackupManifest{}, apperr.New(apperr.CodeSchemaTooNew, "backup schema version is not supported by this binary")
	}
	dbPath := filepath.Join(dir, backupDBName)
	digest, size, err := fileSHA256(dbPath)
	if err != nil {
		return BackupManifest{}, apperr.Wrap(apperr.CodeIntegrity, "backup database unreadable", err)
	}
	if digest != m.DBSHA256 || size != m.DBBytes {
		return BackupManifest{}, apperr.New(apperr.CodeIntegrity, "backup database does not match its manifest")
	}
	plain, err := os.CreateTemp(dir, ".verify-*.db")
	if err != nil {
		return BackupManifest{}, err
	}
	plainPath := plain.Name()
	plain.Close()
	os.Remove(plainPath)
	defer os.Remove(plainPath)
	if err := decryptBackup(dbPath, plainPath, m, signer); err != nil {
		return BackupManifest{}, err
	}
	schema, err := verifyDatabaseFile(ctx, plainPath)
	if err != nil {
		return BackupManifest{}, apperr.Wrap(apperr.CodeIntegrity, "backup database failed verification", err)
	}
	if schema != m.SchemaVersion {
		return BackupManifest{}, apperr.New(apperr.CodeIntegrity, "backup schema version does not match manifest")
	}
	return m, nil
}

// RestoreIsolated restores a verified backup to target, a path that must not
// exist. It never touches the active database; promoting the restored copy is
// an explicit, separately authorised step.
func RestoreIsolated(ctx context.Context, dir, target string, signer Signer) (BackupManifest, error) {
	m, err := VerifyBackup(ctx, dir, signer)
	if err != nil {
		return BackupManifest{}, err
	}
	if !filepath.IsAbs(target) {
		return BackupManifest{}, apperr.New(apperr.CodeBadRequest, "restore target must be absolute")
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if _, err := os.Lstat(target + suffix); !errors.Is(err, os.ErrNotExist) {
			return BackupManifest{}, apperr.New(apperr.CodeConflict, "restore target already exists")
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return BackupManifest{}, err
	}
	temp := target + ".restoring"
	if err := decryptBackup(filepath.Join(dir, backupDBName), temp, m, signer); err != nil {
		return BackupManifest{}, err
	}
	digest, _, err := fileSHA256(temp)
	if err != nil || digest != m.PlainSHA256 {
		_ = os.Remove(temp)
		return BackupManifest{}, apperr.New(apperr.CodeIntegrity, "restored copy does not match backup")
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

// decryptBackup decrypts with the manifest's key and checks the plaintext hash.
func decryptBackup(src, dst string, m BackupManifest, signer Signer) error {
	key, err := signer.DeriveKey(m.KeyID, []byte(m.ID), encPurpose)
	if err != nil {
		return apperr.Wrap(apperr.CodeIntegrity, "backup key unavailable or revoked", err)
	}
	if err := decryptFile(src, dst, m.ID, key); err != nil {
		return apperr.Wrap(apperr.CodeIntegrity, "backup decryption failed", err)
	}
	digest, _, err := fileSHA256(dst)
	if err != nil || digest != m.PlainSHA256 {
		os.Remove(dst)
		return apperr.New(apperr.CodeIntegrity, "decrypted backup does not match its manifest")
	}
	return nil
}

func verifyDatabaseFile(ctx context.Context, path string) (int, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=query_only(1)")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := integrityCheck(ctx, db); err != nil {
		return 0, err
	}
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, err
	}
	return version, nil
}

var _ = sqlite.Driver{} // registers the "sqlite" database/sql driver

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
