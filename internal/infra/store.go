package infra

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// MaxInventoryBytes bounds the stored inventory document.
const MaxInventoryBytes = 1 << 20

// InventoryStore persists the ISP inventory (migration 0011).
type InventoryStore struct{ Store *storage.Store }

// Load returns the stored inventory of ws (empty when none).
func (s InventoryStore) Load(ctx context.Context, ws string) (Inventory, error) {
	var inv Inventory
	err := s.Store.Read(ctx, func(tx *sql.Tx) error {
		var gen int64
		var body string
		err := tx.QueryRowContext(ctx, `SELECT generation, body FROM infra_wan_inventory WHERE workspace_id = ?`, ws).Scan(&gen, &body)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(body) > MaxInventoryBytes {
			return fmt.Errorf("infra inventory of %s exceeds %d bytes", ws, MaxInventoryBytes)
		}
		if err := json.Unmarshal([]byte(body), &inv); err != nil {
			return fmt.Errorf("infra inventory of %s: %w", ws, err)
		}
		inv.Generation = gen
		return nil
	})
	return inv, err
}

// Save stores inv when its content differs from the stored document and
// returns the stored generation. The generation advances by one per
// change; a document that changed concurrently (another generation
// stored) is refused, never overwritten.
func (s InventoryStore) Save(ctx context.Context, ws string, inv Inventory, now time.Time) (int64, bool, error) {
	cmp := inv
	cmp.Generation = 0
	body, err := json.Marshal(cmp)
	if err != nil {
		return 0, false, err
	}
	if len(body) > MaxInventoryBytes {
		return 0, false, fmt.Errorf("infra inventory exceeds %d bytes", MaxInventoryBytes)
	}
	// Unchanged content (the normal refresh) is decided in a read
	// transaction: no write transaction, no WAL frame.
	var cur int64
	var old string
	err = s.Store.Read(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT generation, body FROM infra_wan_inventory WHERE workspace_id = ?`, ws).Scan(&cur, &old)
		if errors.Is(err, sql.ErrNoRows) {
			cur, old = 0, ""
			return nil
		}
		return err
	})
	if err != nil {
		return 0, false, err
	}
	if cur > 0 && cur == inv.Generation && old == string(body) {
		return cur, false, nil
	}
	var gen int64
	changed := false
	err = s.Store.Write(ctx, func(tx *sql.Tx) error {
		var cur int64
		var old string
		err := tx.QueryRowContext(ctx, `SELECT generation, body FROM infra_wan_inventory WHERE workspace_id = ?`, ws).Scan(&cur, &old)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case cur != inv.Generation:
			return fmt.Errorf("infra inventory of %s changed concurrently (stored %d, base %d)", ws, cur, inv.Generation)
		case old == string(body):
			gen = cur
			return nil
		}
		gen = cur + 1
		changed = true
		_, err = tx.ExecContext(ctx, `INSERT INTO infra_wan_inventory (workspace_id, generation, body, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT(workspace_id) DO UPDATE SET generation = excluded.generation, body = excluded.body, updated_at = excluded.updated_at`,
			ws, gen, string(body), timefmt.Format(now))
		return err
	})
	return gen, changed, err
}
