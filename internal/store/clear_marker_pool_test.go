package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The record is written on the connection which holds the lock of the catalog:
// a pool with one connection is enough, and waiting for it ends with the context.
func TestPgConfirmRebuiltNeedsOneConnection(t *testing.T) {
	_, pool := newPgCatalog(t)
	config := pool.Config().Copy()
	config.MaxConns, config.MinConns = 1, 0
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	single, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(single.Close)
	catalog, index := NewPgCatalog(single), NewPgvectorStore(single)
	confirm := func(ctx context.Context, cleared int64, accepted bool) error {
		return catalog.ConfirmRebuilt(ctx, cleared, func(Catalog) bool { return accepted }, index)
	}
	state := func(wantCleared, wantRebuilt int64) {
		t.Helper()
		cleared, rebuilt, err := index.ClearState(ctx)
		if err != nil || cleared != wantCleared || rebuilt != wantRebuilt {
			t.Fatalf("state %d %d %v, want %d %d", cleared, rebuilt, err, wantCleared, wantRebuilt)
		}
	}
	for range 2 {
		if err := index.Clear(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		cleared  int64
		accepted bool
	}{{1, true}, {2, false}} {
		if err := confirm(ctx, step.cleared, step.accepted); err != nil {
			t.Fatal(err)
		}
		state(2, 0)
	}
	if err := confirm(ctx, 2, true); err != nil {
		t.Fatal(err)
	}
	state(2, 2)

	busy, err := single.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	short, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	err = confirm(short, 2, true)
	busy.Release()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("with the pool exhausted: %v", err)
	}
}
