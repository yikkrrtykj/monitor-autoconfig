package backupkey

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// C-02: directory and key file permissions are checked independently and
// never changed silently.
func TestKeyDirectoryAndFilePermissions(t *testing.T) {
	base := t.TempDir()
	// Missing directory: created 0700.
	fresh := filepath.Join(base, "fresh")
	if _, err := Open(fresh, "k1", nil); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(fresh); info.Mode().Perm() != 0o700 {
		t.Fatalf("new key directory mode %04o", info.Mode().Perm())
	}
	// Existing permissive directory: refused and left unchanged.
	loose := filepath.Join(base, "loose")
	os.Mkdir(loose, 0o755)
	os.Chmod(loose, 0o755)
	if _, err := Open(loose, "k1", nil); err == nil || !strings.Contains(err.Error(), "must not be accessible") {
		t.Fatalf("permissive key directory must be refused: %v", err)
	}
	if info, _ := os.Stat(loose); info.Mode().Perm() != 0o755 {
		t.Fatalf("permissions changed silently to %04o", info.Mode().Perm())
	}
	if entries, _ := os.ReadDir(loose); len(entries) != 0 {
		t.Fatal("a key was written into a refused directory")
	}
	// Symlinked directory: refused.
	link := filepath.Join(base, "link")
	os.Symlink(fresh, link)
	if _, err := Open(link, "k1", nil); err == nil || !strings.Contains(err.Error(), "not a symlink") {
		t.Fatalf("symlinked key directory must be refused: %v", err)
	}
	// A file in place of the directory: refused.
	file := filepath.Join(base, "file")
	os.WriteFile(file, nil, 0o600)
	if _, err := Open(file, "k1", nil); err == nil {
		t.Fatal("a file in place of the key directory must be refused")
	}
	// Private directory, permissive key file: refused (file check is separate).
	os.Chmod(filepath.Join(fresh, "k1.key"), 0o644)
	if _, err := Open(fresh, "k1", nil); err == nil || !strings.Contains(err.Error(), "must not be readable") {
		t.Fatalf("permissive key file must be refused: %v", err)
	}
	os.Chmod(filepath.Join(fresh, "k1.key"), 0o600)
	// Symlinked key file: refused.
	other := filepath.Join(base, "other")
	os.Mkdir(other, 0o700)
	if _, err := Open(other, "k2", nil); err != nil {
		t.Fatal(err)
	}
	os.Rename(filepath.Join(other, "k2.key"), filepath.Join(base, "stolen.key"))
	os.Symlink(filepath.Join(base, "stolen.key"), filepath.Join(other, "k2.key"))
	if _, err := Open(other, "k2", nil); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("symlinked key file must be refused: %v", err)
	}
	// Errors never contain key material.
	raw, _ := os.ReadFile(filepath.Join(fresh, "k1.key"))
	if _, err := Open(loose, "k1", nil); err != nil && strings.Contains(err.Error(), strings.TrimSpace(string(raw))) {
		t.Fatal("error leaks key material")
	}
}
