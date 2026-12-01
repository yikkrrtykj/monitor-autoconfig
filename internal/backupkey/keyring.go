// Package backupkey manages instance keys that authenticate backup manifests.
//
// SHA-256 sums only detect accidental corruption: anyone able to edit an
// archive can recompute them. Manifests are therefore authenticated with
// HMAC-SHA256 under an instance key stored outside the database, readable only
// by the service user. Rotating changes the active key id; older keys stay
// verify-only until revoked, after which backups signed by them are refused.
package backupkey

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const keyBytes = 32

// ErrUntrusted is returned for any manifest that cannot be authenticated.
var ErrUntrusted = errors.New("backup manifest is not authenticated by a trusted key")

// Keyring holds the active signing key id and the revocation list.
type Keyring struct {
	dir     string
	active  string
	revoked map[string]bool
}

// Open checks dir and creates the active key on first use. A missing
// directory is created with mode 0700; an existing one must be a real
// directory (not a symlink) owned by this user with no group or other
// permissions, or Open refuses: permissions are never silently changed
// (SECURITY-CONTRACT, C-02).
func Open(dir, active string, revoked []string) (*Keyring, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("key directory must be absolute")
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create key directory: %w", err)
	}
	if err := checkPrivateDir(dir); err != nil {
		return nil, err
	}
	k := &Keyring{dir: dir, active: active, revoked: map[string]bool{}}
	for _, kid := range revoked {
		k.revoked[kid] = true
	}
	if k.revoked[active] {
		return nil, errors.New("active backup key is revoked")
	}
	if _, err := k.load(active); errors.Is(err, os.ErrNotExist) {
		if err := k.generate(active); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return k, nil
}

// OpenExisting opens an existing key directory for verification only
// (disaster recovery, R-07): it never creates the directory or a key, and
// cannot sign. The same directory and key file checks as Open apply.
func OpenExisting(dir string, revoked []string) (*Keyring, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("key directory must be absolute")
	}
	if err := checkPrivateDir(dir); err != nil {
		return nil, fmt.Errorf("backup key directory unavailable: %w", err)
	}
	k := &Keyring{dir: dir, revoked: map[string]bool{}}
	for _, kid := range revoked {
		k.revoked[kid] = true
	}
	return k, nil
}

// ActiveID returns the signing key id.
func (k *Keyring) ActiveID() string { return k.active }

func (k *Keyring) path(kid string) string { return filepath.Join(k.dir, kid+".key") }

func (k *Keyring) generate(kid string) error {
	secret := make([]byte, keyBytes)
	if _, err := rand.Read(secret); err != nil {
		return err
	}
	file, err := os.OpenFile(k.path(kid), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create backup key: %w", err)
	}
	if _, err := file.WriteString(hex.EncodeToString(secret) + "\n"); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func (k *Keyring) load(kid string) ([]byte, error) {
	info, err := os.Lstat(k.path(kid))
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("backup key %s must be a regular file (not a symlink)", kid)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("backup key %s must not be readable by group or others", kid)
	}
	if err := checkOwner(info); err != nil {
		return nil, fmt.Errorf("backup key %s: %w", kid, err)
	}
	raw, err := os.ReadFile(k.path(kid))
	if err != nil {
		return nil, err
	}
	secret, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(secret) != keyBytes {
		return nil, fmt.Errorf("backup key %s is malformed", kid)
	}
	return secret, nil
}

// Sign returns the active key id and the hex HMAC of data.
func (k *Keyring) Sign(data []byte) (string, string, error) {
	if k.active == "" {
		return "", "", errors.New("verification-only keyring cannot sign")
	}
	secret, err := k.load(k.active)
	if err != nil {
		return "", "", err
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(data)
	return k.active, hex.EncodeToString(mac.Sum(nil)), nil
}

// Verify authenticates data against a hex HMAC made by key kid.
func (k *Keyring) Verify(kid string, data []byte, macHex string) error {
	if kid == "" || strings.ContainsAny(kid, `/\.`) || k.revoked[kid] {
		return ErrUntrusted
	}
	secret, err := k.load(kid)
	if err != nil {
		return ErrUntrusted
	}
	want, err := hex.DecodeString(macHex)
	if err != nil {
		return ErrUntrusted
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(data)
	if !hmac.Equal(mac.Sum(nil), want) {
		return ErrUntrusted
	}
	return nil
}

// DeriveKey returns a 32-byte key for purpose, derived with HKDF-SHA256 from
// key kid and salt. Revoked or missing keys derive nothing.
func (k *Keyring) DeriveKey(kid string, salt []byte, purpose string) ([]byte, error) {
	if kid == "" || strings.ContainsAny(kid, `/\.`) || k.revoked[kid] {
		return nil, ErrUntrusted
	}
	secret, err := k.load(kid)
	if err != nil {
		return nil, ErrUntrusted
	}
	return hkdf.Key(sha256.New, secret, salt, purpose, 32)
}

// checkPrivateDir refuses anything but a directory owned by this user with
// mode 0700 or stricter.
func checkPrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("key directory %s must be a directory, not a symlink or file", dir)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("key directory %s has mode %04o; it must not be accessible by group or others (fix with chmod 0700; it is not changed automatically)",
			dir, info.Mode().Perm())
	}
	if err := checkOwner(info); err != nil {
		return fmt.Errorf("key directory %s: %w", dir, err)
	}
	return nil
}
