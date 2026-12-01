// Package recoverylog keeps a durable record of disaster-recovery commands
// (backup-verify, backup-restore) that does not depend on the active
// database (R-07): the audit log lives in that database, which may be
// missing, corrupt or on an old schema exactly when a restore is needed.
//
// The log is one JSON object per line in <data_dir>/recovery/recovery.log
// (directory 0700, file 0600). Each line carries the SHA-256 of the
// previous line, so removal or modification of an inner line is detected
// by Verify. Like the audit chain it has no key: it does not resist an
// attacker who can rewrite the whole file.
package recoverylog

import (
	"bufio"
	"context"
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

	"github.com/yikkrrtykj/monitor-autoconfig/internal/flock"
)

// Genesis is the previous-hash value of the first line.
const Genesis = "genesis"

// FileName is the log file inside the recovery directory.
const FileName = "recovery.log"

// Phases of one recovery operation. A "started" record is written before
// the operation does anything; "finished" carries the outcome. An
// operation with a started record and no finished one did not complete
// its bookkeeping (killed, or the final record failed): its outcome must be
// checked by hand (for a restore: does the target exist?).
const (
	PhaseStarted  = "started"
	PhaseFinished = "finished"
)

// Record is one recovery log line.
type Record struct {
	At           string `json:"at"`
	OpID         string `json:"op_id"`
	Phase        string `json:"phase"`
	Command      string `json:"command"`
	BackupDir    string `json:"backup_dir"`
	BackupID     string `json:"backup_id,omitempty"`
	PlainSHA256  string `json:"plain_sha256,omitempty"`
	KeyID        string `json:"key_id,omitempty"`
	Target       string `json:"target,omitempty"`
	Verification string `json:"verification,omitempty"`
	Outcome      string `json:"outcome,omitempty"` // success or failure (finished only)
	Error        string `json:"error,omitempty"`
	Audit        string `json:"audit,omitempty"` // written, or why not (finished only)
	UID          int    `json:"uid"`
	Prev         string `json:"prev"`
}

// Append adds rec to the log in dir, chaining it to the last line, and
// syncs file and directory.
func Append(ctx context.Context, dir string, rec Record) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("recovery log directory must be a real directory")
	}
	lock, err := flock.Acquire(ctx, filepath.Join(dir, ".lock"), true, 10*time.Second)
	if err != nil {
		return fmt.Errorf("lock recovery log: %w", err)
	}
	defer lock.Release()
	path := filepath.Join(dir, FileName)
	prev, err := lastLineHash(path)
	if err != nil {
		return err
	}
	rec.Prev = prev
	rec.UID = os.Getuid()
	if rec.At == "" {
		rec.At = time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func hashLine(line string) string {
	sum := sha256.Sum256([]byte(line))
	return hex.EncodeToString(sum[:])
}

func lastLineHash(path string) (string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return Genesis, nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	const tail = 64 << 10
	start := max(int64(0), info.Size()-tail)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return "", err
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	last := lines[len(lines)-1]
	if last == "" {
		return Genesis, nil
	}
	return hashLine(last), nil
}

// Verify checks the chain of the log in dir and returns its records.
func Verify(dir string) ([]Record, error) {
	f, err := os.Open(filepath.Join(dir, FileName))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Record
	prev := Genesis
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for n := 1; scanner.Scan(); n++ {
		line := scanner.Text()
		var rec Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return out, fmt.Errorf("recovery log line %d is malformed", n)
		}
		if rec.Prev != prev {
			return out, fmt.Errorf("recovery log chain broken at line %d", n)
		}
		prev = hashLine(line)
		out = append(out, rec)
	}
	return out, scanner.Err()
}

// Unfinished returns the started records that have no finished record.
func Unfinished(records []Record) []Record {
	done := map[string]bool{}
	for _, r := range records {
		if r.Phase == PhaseFinished {
			done[r.OpID] = true
		}
	}
	var out []Record
	for _, r := range records {
		if r.Phase == PhaseStarted && !done[r.OpID] {
			out = append(out, r)
		}
	}
	return out
}
