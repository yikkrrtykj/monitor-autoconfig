package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type diskManifest struct {
	Completeness string `json:"completeness"`
	Components   struct {
		Metrics struct {
			Included bool   `json:"included"`
			File     string `json:"file"`
		} `json:"metrics"`
	} `json:"components"`
}

// inspectArchiveDisk verifies on-disk archive existence, manifest digest bind,
// SHA256SUMS integrity, and completeness/metrics presence for cleanup gate.
// It returns "" when the archive passes disk checks as complete, or a blocker
// code (archive_file_missing, archive_tampered, archive_metrics_missing).
func inspectArchiveDisk(dir, expectedManifestSHA256 string, expectedComplete, expectedMetrics bool) string {
	if strings.TrimSpace(dir) == "" {
		return "archive_file_missing"
	}
	info, err := os.Stat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "archive_file_missing"
		}
		return "archive_tampered"
	}
	if !info.IsDir() {
		return "archive_tampered"
	}

	required := []string{"data.enc", "manifest.json", "manifest.sig", "SHA256SUMS"}
	for _, name := range required {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "archive_file_missing"
			}
			return "archive_tampered"
		}
	}

	mraw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil || len(mraw) > 1<<20 {
		return "archive_tampered"
	}
	msum := sha256.Sum256(mraw)
	if hex.EncodeToString(msum[:]) != expectedManifestSHA256 {
		return "archive_tampered"
	}

	var dm diskManifest
	if err := json.Unmarshal(mraw, &dm); err != nil {
		return "archive_tampered"
	}
	if (dm.Completeness == "complete") != expectedComplete || dm.Components.Metrics.Included != expectedMetrics {
		return "archive_tampered"
	}

	expectedFiles := map[string]bool{
		"data.enc":      true,
		"manifest.json": true,
		"manifest.sig":  true,
	}
	if expectedMetrics {
		mf := dm.Components.Metrics.File
		if mf == "" || mf == "." || mf == ".." || strings.ContainsAny(mf, `/\`) {
			return "archive_tampered"
		}
		if _, err := os.Stat(filepath.Join(dir, mf)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "archive_file_missing"
			}
			return "archive_tampered"
		}
		expectedFiles[mf] = true
	}

	sraw, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil || len(sraw) > 8192 {
		return "archive_tampered"
	}
	lines := strings.Split(strings.TrimSpace(string(sraw)), "\n")
	if len(lines) != len(expectedFiles) {
		return "archive_tampered"
	}
	seen := map[string]bool{}
	for _, ln := range lines {
		parts := strings.SplitN(ln, "  ", 2)
		if len(parts) != 2 || len(parts[0]) != 64 || !expectedFiles[parts[1]] || seen[parts[1]] {
			return "archive_tampered"
		}
		seen[parts[1]] = true
		actual, err := sha256File(filepath.Join(dir, parts[1]))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "archive_file_missing"
			}
			return "archive_tampered"
		}
		if actual != parts[0] {
			return "archive_tampered"
		}
	}
	if !expectedComplete || !expectedMetrics {
		return "archive_metrics_missing"
	}
	return ""
}

func sha256File(path string) (string, error) {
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
