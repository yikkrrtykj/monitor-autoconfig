package infra

import (
	"context"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

func TestInventoryStoreRealSQLite(t *testing.T) {
	s := testutil.Store(t)
	testutil.Workspace(t, s, "ws")
	st := InventoryStore{Store: s}
	ctx := context.Background()
	inv, err := st.Load(ctx, "ws")
	if err != nil || inv.Generation != 0 || len(inv.Lines) != 0 {
		t.Fatalf("empty load %+v %v", inv, err)
	}
	inv = Reconcile(baseConfig(), discover(Inventory{}, "192.0.2.1", end, true, nil, "", dline("192.0.2.1", 1, "电信", "100.64.1.2", "100.64.1.1")), end)
	gen, changed, err := st.Save(ctx, "ws", inv, end)
	if err != nil || gen != 1 || !changed {
		t.Fatalf("first save %d %v %v", gen, changed, err)
	}
	committed, _ := s.WriteCounts()
	inv.Generation = gen
	if gen, changed, err = st.Save(ctx, "ws", inv, end); err != nil || gen != 1 || changed {
		t.Fatalf("unchanged save %d %v %v", gen, changed, err)
	}
	// A stale base generation is refused, never overwritten.
	old := inv
	old.Generation = 0
	old.Lines = nil
	if _, _, err := st.Save(ctx, "ws", old, end); err == nil {
		t.Fatal("stale base overwrote the inventory")
	}
	got, err := st.Load(ctx, "ws")
	if err != nil || got.Generation != 1 || len(got.Lines) != 1 || got.Discovery[0].LastSuccess == "" {
		t.Fatalf("reload %+v %v", got, err)
	}
	after, _ := s.WriteCounts()
	if after-committed > 1 {
		t.Fatalf("unchanged inventory wrote rows: %d commits", after-committed)
	}
	// Unknown Workspace: the foreign key refuses the row.
	if _, _, err := st.Save(ctx, "nope", inv, end); err == nil {
		t.Fatal("inventory stored for an unknown workspace")
	}
}
