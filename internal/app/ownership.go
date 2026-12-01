package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/flock"
)

// Mode is how a process uses the data directory (R-01). Ownership is taken
// before any side effect on the directory (backup cleanup, database
// creation or migration, key directory checks).
//
//   - ModeServe: the single server. Exclusive instance lock (a second server
//     is refused immediately); may migrate the schema, then shares it.
//   - ModeMigrate: changes the schema. Requires that no server or other
//     command uses the database; never runs alongside a server.
//   - ModeOnline: maintenance commands that run alongside a server (users,
//     grants, workspaces, imports, fixtures, backups). They share the
//     current schema and never create or migrate the database.
type Mode int

const (
	ModeServe Mode = iota + 1
	ModeMigrate
	ModeOnline
)

// OwnershipWait bounds how long a command waits for a conflicting short
// operation (another command, a starting server) to finish.
var OwnershipWait = 10 * time.Second

const (
	instanceLockName = ".instance.lock" // held exclusively by the server
	schemaLockName   = ".schema.lock"   // shared by users of the schema, exclusive to change it
	gateLockName     = ".schema-gate.lock"
)

// ErrServerRunning reports that another server owns the data directory.
var ErrServerRunning = errors.New("another monitor server is serving this data directory")

type ownership struct {
	instance, schema, gate *flock.Lock
}

func lockPath(dir, name string) string { return filepath.Join(dir, name) }

// acquire takes the locks for mode. For ModeServe the gate stays held until
// settle so the exclusive-to-shared conversion of the schema lock after a
// migration cannot be interleaved with another schema change.
func acquire(ctx context.Context, dataDir string, mode Mode) (*ownership, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	o := &ownership{}
	fail := func(err error) (*ownership, error) {
		o.release()
		return nil, err
	}
	var err error
	if mode == ModeServe {
		if o.instance, err = flock.Acquire(ctx, lockPath(dataDir, instanceLockName), true, 0); err != nil {
			if errors.Is(err, flock.ErrBusy) {
				return fail(ErrServerRunning)
			}
			return fail(err)
		}
	}
	if o.gate, err = flock.Acquire(ctx, lockPath(dataDir, gateLockName), true, OwnershipWait); err != nil {
		return fail(fmt.Errorf("wait for schema gate: %w", err))
	}
	exclusive := mode == ModeServe || mode == ModeMigrate
	if o.schema, err = flock.Acquire(ctx, lockPath(dataDir, schemaLockName), exclusive, OwnershipWait); err != nil {
		if errors.Is(err, flock.ErrBusy) && mode == ModeMigrate {
			return fail(errors.New("the database is in use (server or maintenance command running); stop the server before migrating"))
		}
		return fail(fmt.Errorf("acquire schema lock: %w", err))
	}
	if mode == ModeOnline {
		o.gate.Release()
		o.gate = nil
	}
	return o, nil
}

// settle is called by the server once the schema is current: it shares the
// schema lock (so online commands may run) and opens the gate.
func (o *ownership) settle() error {
	if o == nil || o.gate == nil {
		return nil
	}
	if err := o.schema.Shared(); err != nil {
		return err
	}
	o.gate.Release()
	o.gate = nil
	return nil
}

func (o *ownership) release() {
	if o == nil {
		return
	}
	o.gate.Release()
	o.schema.Release()
	o.instance.Release()
}
