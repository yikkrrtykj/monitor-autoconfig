// Package storage owns the SQLite WAL database: connection policy, versioned
// migrations, transactions, checkpoints, integrity checks and backups.
//
// Policy (DATA-MODEL.md "SQLite 持久性", ADR 003):
//   - journal_mode=WAL, a single write connection, bounded busy_timeout and a
//     cancellable write budget;
//   - foreign_keys=ON and synchronous=FULL on every connection. Each new
//     connection is verified by the connector before database/sql may use it,
//     so a pool that reconnects can never silently lose the policy;
//   - read connections are query_only.
package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
	sqlite "modernc.org/sqlite"
)

// SQLite primary result codes used by callers.
const (
	CodeBusy   = 5
	CodeFull   = 13
	CodeLocked = 6
)

// Options control the connection policy.
type Options struct {
	BusyTimeout     time.Duration
	WriteTimeout    time.Duration
	ReadConnections int
	// Synchronous is FULL (default, required for durable records) or NORMAL
	// (isolated throughput comparison only).
	Synchronous string
	// ReadIdleConnections limits idle readers; tests set -1 to force reconnects.
	ReadIdleConnections int

	// MaxBackupBytes bounds the in-memory deep check of a backup (default
	// 256 MiB). Backup creation and restore stream and are not limited by it.
	MaxBackupBytes int64

	// RequireCurrentSchema refuses to create or migrate the database: the
	// file must exist with exactly this binary's schema. Commands that run
	// alongside a server use it so they never change the schema.
	RequireCurrentSchema bool

	// JournalSizeLimit bounds the WAL file kept after a reset (default
	// DefaultJournalSizeLimit).
	JournalSizeLimit int64

	// readOnlyDB is set internally when the schema is newer than this binary:
	// the file is opened with mode=ro and never modified.
	readOnlyDB bool
}

func (o Options) withDefaults() Options {
	if o.BusyTimeout <= 0 {
		o.BusyTimeout = 2 * time.Second
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = 5 * time.Second
	}
	if o.ReadConnections <= 0 {
		o.ReadConnections = 4
	}
	if o.Synchronous == "" {
		o.Synchronous = "FULL"
	}
	if o.JournalSizeLimit <= 0 {
		o.JournalSizeLimit = DefaultJournalSizeLimit
	}
	if o.MaxBackupBytes <= 0 {
		o.MaxBackupBytes = DefaultMaxBackupBytes
	}
	if o.ReadIdleConnections < 0 {
		o.ReadIdleConnections = 0
	} else if o.ReadIdleConnections == 0 {
		o.ReadIdleConnections = o.ReadConnections
	}
	return o
}

// Store is an open database.
type Store struct {
	path     string
	opts     Options
	writer   *sql.DB
	reader   *sql.DB
	readOnly bool
	// Counters of connections created and verified, per role.
	writerConnects atomic.Int64
	readerConnects atomic.Int64
	// Committed and failed write transactions (observable evidence that
	// read paths never write).
	writeCommits  atomic.Int64
	writeFailures atomic.Int64
	// Labelled operation counters (R-04): application-level evidence of which
	// component touched the database (session reads, authorisation lookups,
	// snapshot computation and persistence...).
	opsMu sync.Mutex
	ops   map[string]int64
	// B0-2: open read transactions and WAL maintenance state.
	reads         readTracker
	wal           walState
	maintConnects atomic.Int64
}

func (s *Store) driver() *sqlite.Driver { return &sqlite.Driver{} }

// Note counts one database operation of the given label.
func (s *Store) Note(label string) {
	s.opsMu.Lock()
	if s.ops == nil {
		s.ops = map[string]int64{}
	}
	s.ops[label]++
	s.opsMu.Unlock()
}

// OpCounts returns a copy of the labelled operation counters.
func (s *Store) OpCounts() map[string]int64 {
	s.opsMu.Lock()
	defer s.opsMu.Unlock()
	out := make(map[string]int64, len(s.ops))
	for k, v := range s.ops {
		out[k] = v
	}
	return out
}

type role string

const (
	roleWriter role = "writer"
	roleReader role = "reader"
	// roleMaintenance is the dedicated checkpoint connection (B0-2): it
	// runs no statements but wal_checkpoint, never waits (busy_timeout 0)
	// and is query_only.
	roleMaintenance role = "maintenance"
)

// synchronous numeric values reported by PRAGMA synchronous.
var synchronousValue = map[string]int{"OFF": 0, "NORMAL": 1, "FULL": 2, "EXTRA": 3}

type connector struct {
	dsn    string
	role   role
	opts   Options
	driver *sqlite.Driver
	count  *atomic.Int64
}

func (c *connector) Driver() driver.Driver { return c.driver }

// Connect opens a connection and refuses it unless every PRAGMA matches policy.
func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	if err := verifyDriverConn(ctx, conn, c.role, c.opts); err != nil {
		_ = conn.Close()
		return nil, err
	}
	c.count.Add(1)
	return conn, nil
}

func pragmaInt(ctx context.Context, conn driver.Conn, name string) (string, error) {
	queryer, ok := conn.(driver.QueryerContext)
	if !ok {
		return "", errors.New("sqlite connection does not support queries")
	}
	rows, err := queryer.QueryContext(ctx, "PRAGMA "+name, nil)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	values := make([]driver.Value, len(rows.Columns()))
	if err := rows.Next(values); err != nil {
		if errors.Is(err, io.EOF) {
			return "", fmt.Errorf("PRAGMA %s returned no row", name)
		}
		return "", err
	}
	return fmt.Sprint(values[0]), nil
}

func verifyDriverConn(ctx context.Context, conn driver.Conn, r role, opts Options) error {
	expect := map[string]string{
		"foreign_keys": "1",
		"busy_timeout": strconv.FormatInt(opts.BusyTimeout.Milliseconds(), 10),
		"synchronous":  strconv.Itoa(synchronousValue[opts.Synchronous]),
		"journal_mode": "wal",
	}
	switch r {
	case roleWriter:
		// No checkpoint ever runs in the commit path (B0-2).
		expect["wal_autocheckpoint"] = "0"
		expect["journal_size_limit"] = strconv.FormatInt(opts.JournalSizeLimit, 10)
	case roleMaintenance:
		expect["busy_timeout"] = "0"
		expect["journal_size_limit"] = strconv.FormatInt(opts.JournalSizeLimit, 10)
	}
	if opts.readOnlyDB {
		// A newer database is inspected as it is; its journal mode is not ours to change.
		delete(expect, "journal_mode")
		delete(expect, "synchronous")
	}
	if r == roleWriter {
		expect["query_only"] = "0"
	} else {
		expect["query_only"] = "1"
	}
	for name, want := range expect {
		got, err := pragmaInt(ctx, conn, name)
		if err != nil {
			return fmt.Errorf("verify %s PRAGMA %s: %w", r, name, err)
		}
		if strings.ToLower(got) != want {
			return fmt.Errorf("%s connection PRAGMA %s=%s, want %s", r, name, got, want)
		}
	}
	return nil
}

func buildDSN(path string, r role, opts Options) string {
	q := url.Values{}
	busy := opts.BusyTimeout.Milliseconds()
	if r == roleMaintenance {
		busy = 0
	}
	q.Add("_pragma", "busy_timeout("+strconv.FormatInt(busy, 10)+")")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous("+opts.Synchronous+")")
	switch r {
	case roleWriter:
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "wal_autocheckpoint(0)")
		q.Add("_pragma", "journal_size_limit("+strconv.FormatInt(opts.JournalSizeLimit, 10)+")")
		q.Set("_txlock", "immediate")
	case roleMaintenance:
		q.Add("_pragma", "query_only(1)")
		q.Add("_pragma", "journal_size_limit("+strconv.FormatInt(opts.JournalSizeLimit, 10)+")")
	default:
		q.Add("_pragma", "query_only(1)")
	}
	if opts.readOnlyDB {
		q.Set("mode", "ro")
		return "file:" + path + "?" + q.Encode()
	}
	return path + "?" + q.Encode()
}

// probeSchemaVersion reads user_version through a read-only connection so a
// database this binary must not modify is never touched by the writer DSN.
func probeSchemaVersion(ctx context.Context, path string) (int, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var version int
	err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	return version, err
}

// SchemaStatus describes the read-only SQLite schema compatibility state
// inspected without creating files or opening a writer/WAL connection.
type SchemaStatus struct {
	Path           string `json:"path"`
	Exists         bool   `json:"exists"`
	SchemaVersion  int    `json:"schema_version"`
	BinarySchema   int    `json:"binary_schema"`
	Compatible     bool   `json:"compatible"`
	NeedsMigration bool   `json:"needs_migration"`
	SchemaTooNew   bool   `json:"schema_too_new"`
}

// InspectSchema checks the database file schema version read-only. When the
// database file does not exist it returns Exists=false without creating files.
func InspectSchema(ctx context.Context, path string) (SchemaStatus, error) {
	if strings.ContainsAny(path, "?#") || !filepath.IsAbs(path) {
		return SchemaStatus{}, errors.New("database path must be absolute and must not contain ? or #")
	}
	latest := LatestSchemaVersion()
	st := SchemaStatus{
		Path:           path,
		Exists:         false,
		BinarySchema:   latest,
		Compatible:     true,
		NeedsMigration: true,
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return st, nil
		}
		return SchemaStatus{}, err
	}
	if info.IsDir() {
		return SchemaStatus{}, errors.New("database path points to a directory")
	}
	v, err := probeSchemaVersion(ctx, path)
	if err != nil {
		return SchemaStatus{}, fmt.Errorf("inspect database schema: %w", err)
	}
	st.Exists = true
	st.SchemaVersion = v
	st.SchemaTooNew = v > latest
	st.NeedsMigration = v < latest
	st.Compatible = v <= latest
	return st, nil
}

// Open opens (creating if needed) the database, applies pending migrations and
// verifies policy. A database whose schema is newer than this binary opens
// read-only and reports CodeSchemaTooNew from every write.
func Open(ctx context.Context, path string, opts Options) (*Store, error) {
	opts = opts.withDefaults()
	if _, ok := synchronousValue[opts.Synchronous]; !ok || opts.Synchronous == "OFF" {
		return nil, fmt.Errorf("unsupported synchronous mode %q", opts.Synchronous)
	}
	if strings.ContainsAny(path, "?#") || !filepath.IsAbs(path) {
		return nil, errors.New("database path must be absolute and must not contain ? or #")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}
	if _, err := os.Stat(path); err == nil {
		version, err := probeSchemaVersion(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("inspect database schema: %w", err)
		}
		if version > LatestSchemaVersion() {
			return openReadOnly(ctx, path, opts)
		}
		if opts.RequireCurrentSchema && version != LatestSchemaVersion() {
			return nil, apperr.New(apperr.CodeUnavailable, fmt.Sprintf(
				"database schema %d is older than this binary (%d); run `monitor migrate` with the server stopped", version, LatestSchemaVersion()))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	} else if opts.RequireCurrentSchema {
		return nil, apperr.New(apperr.CodeUnavailable, "database does not exist; run `monitor migrate` first")
	}
	s := &Store{path: path, opts: opts}
	s.writer = sql.OpenDB(&connector{dsn: buildDSN(path, roleWriter, opts), role: roleWriter, opts: opts,
		driver: &sqlite.Driver{}, count: &s.writerConnects})
	s.writer.SetMaxOpenConns(1)
	s.writer.SetMaxIdleConns(1)
	if err := s.writer.PingContext(ctx); err != nil {
		_ = s.writer.Close()
		return nil, fmt.Errorf("open write connection: %w", err)
	}
	if err := s.migrate(ctx); err != nil {
		if !apperr.Is(err, apperr.CodeSchemaTooNew) {
			_ = s.writer.Close()
			return nil, err
		}
		s.readOnly = true
	}
	s.reader = sql.OpenDB(&connector{dsn: buildDSN(path, roleReader, opts), role: roleReader, opts: opts,
		driver: &sqlite.Driver{}, count: &s.readerConnects})
	s.reader.SetMaxOpenConns(opts.ReadConnections)
	s.reader.SetMaxIdleConns(opts.ReadIdleConnections)
	if opts.ReadIdleConnections == 0 {
		s.reader.SetMaxIdleConns(0)
	}
	if err := s.reader.PingContext(ctx); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("open read connection: %w", err)
	}
	if s.readOnly {
		return s, apperr.New(apperr.CodeSchemaTooNew, "database schema is newer than this binary; writes are disabled")
	}
	return s, nil
}

// openReadOnly serves a database whose schema is newer than this binary:
// reads only, no writer connection, the file opened with mode=ro.
func openReadOnly(ctx context.Context, path string, opts Options) (*Store, error) {
	opts.readOnlyDB = true
	s := &Store{path: path, opts: opts, readOnly: true}
	s.reader = sql.OpenDB(&connector{dsn: buildDSN(path, roleReader, opts), role: roleReader, opts: opts,
		driver: &sqlite.Driver{}, count: &s.readerConnects})
	s.reader.SetMaxOpenConns(opts.ReadConnections)
	if err := s.reader.PingContext(ctx); err != nil {
		_ = s.reader.Close()
		return nil, fmt.Errorf("open read-only connection: %w", err)
	}
	return s, apperr.New(apperr.CodeSchemaTooNew, "database schema is newer than this binary; opened read-only")
}

// Close releases every connection.
func (s *Store) Close() error {
	var errs []error
	s.wal.mu.Lock()
	if s.wal.maintDB != nil {
		errs = append(errs, s.wal.maintDB.Close())
		s.wal.maintDB = nil
	}
	s.wal.mu.Unlock()
	if s.reader != nil {
		errs = append(errs, s.reader.Close())
	}
	if s.writer != nil {
		errs = append(errs, s.writer.Close())
	}
	return errors.Join(errs...)
}

// MaxBackupBytes is the configured bound for the in-memory deep check.
func (s *Store) MaxBackupBytes() int64 { return s.opts.MaxBackupBytes }

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

// ReadOnly reports whether writes are disabled because the schema is too new.
func (s *Store) ReadOnly() bool { return s.readOnly }

// ConnectionCounts returns how many writer and reader connections passed
// policy verification since open.
func (s *Store) ConnectionCounts() (writer, reader int64) {
	return s.writerConnects.Load(), s.readerConnects.Load()
}

// Reader returns the query_only pool for read repositories.
func (s *Store) Reader() *sql.DB { return s.reader }

// Write runs fn in one IMMEDIATE transaction on the single writer within the
// configured write budget. fn must not retain tx.
func (s *Store) Write(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if s.readOnly {
		return apperr.New(apperr.CodeSchemaTooNew, "writes disabled: database schema is newer than this binary")
	}
	ctx, cancel := context.WithTimeout(ctx, s.opts.WriteTimeout)
	defer cancel()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		s.writeFailures.Add(1)
		return classify("begin write", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		s.writeFailures.Add(1)
		return err
	}
	if err := tx.Commit(); err != nil {
		s.writeFailures.Add(1)
		return classify("commit", err)
	}
	s.writeCommits.Add(1)
	return nil
}

// WriteCounts returns committed and failed write transactions since open.
func (s *Store) WriteCounts() (committed, failed int64) {
	return s.writeCommits.Load(), s.writeFailures.Load()
}

// BumpState advances the Workspace state revision inside tx. Every change
// that can alter a snapshot must call it in the same transaction.
func BumpState(ctx context.Context, tx *sql.Tx, ws string, now time.Time) (int64, error) {
	var revision int64
	err := tx.QueryRowContext(ctx, `INSERT INTO workspace_state (workspace_id, revision, updated_at) VALUES (?, 1, ?)
		ON CONFLICT (workspace_id) DO UPDATE SET revision = revision + 1, updated_at = excluded.updated_at
		RETURNING revision`, ws, timefmt.Format(now)).Scan(&revision)
	return revision, err
}

// Read runs fn in a read transaction (a consistent snapshot).
func (s *Store) Read(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return classify("begin read", err)
	}
	defer s.reads.begin("read")()
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// SQLiteCode returns the primary SQLite result code in err, or 0.
func SQLiteCode(err error) int {
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		return sqliteErr.Code() & 0xff
	}
	return 0
}

func classify(op string, err error) error {
	switch SQLiteCode(err) {
	case CodeBusy, CodeLocked:
		return apperr.Wrap(apperr.CodeUnavailable, "database busy", fmt.Errorf("%s: %w", op, err))
	case CodeFull:
		return apperr.Wrap(apperr.CodeUnavailable, "database or disk is full", fmt.Errorf("%s: %w", op, err))
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return apperr.Wrap(apperr.CodeUnavailable, "database operation cancelled or timed out", err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// CheckpointResult reports PRAGMA wal_checkpoint output.
type CheckpointResult struct {
	Busy         bool
	LogFrames    int
	Checkpointed int
}

// Checkpoint runs a WAL checkpoint in mode PASSIVE, FULL, RESTART or TRUNCATE.
func (s *Store) Checkpoint(ctx context.Context, mode string) (CheckpointResult, error) {
	switch mode {
	case "PASSIVE", "FULL", "RESTART", "TRUNCATE":
	default:
		return CheckpointResult{}, fmt.Errorf("invalid checkpoint mode %q", mode)
	}
	if s.writer == nil {
		return CheckpointResult{}, apperr.New(apperr.CodeSchemaTooNew, "checkpoint disabled on a read-only database")
	}
	var busy, log, done int
	err := s.writer.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+mode+")").Scan(&busy, &log, &done)
	if err != nil {
		return CheckpointResult{}, classify("checkpoint", err)
	}
	return CheckpointResult{Busy: busy != 0, LogFrames: log, Checkpointed: done}, nil
}

// Stats is the storage self-observation used by System Health.
type Stats struct {
	SchemaVersion int   `json:"schema_version"`
	WALBytes      int64 `json:"wal_bytes"`
	DBBytes       int64 `json:"db_bytes"`
	PageCount     int   `json:"page_count"`
	FreePages     int   `json:"free_pages"`
	ReadOnly      bool  `json:"read_only"`
}

// Stats returns file sizes and page counts.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	st := Stats{ReadOnly: s.readOnly}
	if err := s.reader.QueryRowContext(ctx, "PRAGMA user_version").Scan(&st.SchemaVersion); err != nil {
		return st, err
	}
	if err := s.reader.QueryRowContext(ctx, "PRAGMA page_count").Scan(&st.PageCount); err != nil {
		return st, err
	}
	if err := s.reader.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&st.FreePages); err != nil {
		return st, err
	}
	if info, err := os.Stat(s.path); err == nil {
		st.DBBytes = info.Size()
	}
	if info, err := os.Stat(s.path + "-wal"); err == nil {
		st.WALBytes = info.Size()
	}
	return st, nil
}

// IntegrityCheck runs integrity_check and foreign_key_check.
func (s *Store) IntegrityCheck(ctx context.Context) error {
	return integrityCheck(ctx, s.reader)
}

func integrityCheck(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return err
	}
	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			return err
		}
		if line != "ok" {
			problems = append(problems, line)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	fk, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	defer fk.Close()
	for fk.Next() {
		var table, parent string
		var rowid, index sql.NullInt64
		if err := fk.Scan(&table, &rowid, &parent, &index); err != nil {
			return err
		}
		problems = append(problems, fmt.Sprintf("foreign key violation in %s -> %s", table, parent))
	}
	if err := fk.Err(); err != nil {
		return err
	}
	if len(problems) > 0 {
		return apperr.New(apperr.CodeIntegrity, strings.Join(problems, "; "))
	}
	return nil
}
