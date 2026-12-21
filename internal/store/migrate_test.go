package store

import (
	"sync"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/testdb"
	"github.com/vibak-mutant/vedasila/migrations"
)

func TestPgInitialMigrationConcurrent(t *testing.T) {
	pool := testdb.NewPool(t)
	ctx := t.Context()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := RunMigrations(ctx, pool, 8); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	var version, rows int
	if err := pool.QueryRow(ctx, "SELECT max(version),count(*) FROM vedasila_schema_migrations").Scan(&version, &rows); err != nil || version != 1 || rows != 1 {
		t.Fatalf("schema history: %d entries, version %d, %v", rows, version, err)
	}
	// An already migrated installation must still follow a dimension switch.
	if err := RunMigrations(ctx, pool, 16); err != nil {
		t.Fatal(err)
	}
	var matching int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_attribute
 WHERE attrelid IN ('chunks'::regclass, 'chunk_embeddings'::regclass, 'document_headings'::regclass)
 AND attname='embedding' AND atttypmod=16`).Scan(&matching); err != nil || matching != 3 {
		t.Fatalf("vector columns: %d, %v", matching, err)
	}
}

func TestPgRejectFutureSchemaBeforeDimensionChange(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	mustInsert(t, s, "sample", doc("guide.md", "sha", "body", 1))
	if _, err := s.pool.Exec(ctx, "INSERT INTO vedasila_schema_migrations(version) VALUES (2)"); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(ctx, s.pool, testVectorDim+1); err == nil {
		t.Fatal("accepted future schema")
	}
	if countRows(t, s, "chunks") != 1 {
		t.Fatal("modified newer schema")
	}
}

func TestPgInitialMigrationFailureRollsBack(t *testing.T) {
	pool := testdb.NewPool(t)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, "CREATE TABLE source_poll_receipts (incompatible int)"); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(ctx, pool, 8); err == nil {
		t.Fatal("incompatible schema accepted")
	}
	var clean bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('chunks') IS NULL AND to_regclass('vedasila_schema_migrations') IS NULL`).Scan(&clean); err != nil || !clean {
		t.Fatalf("partial migration: %v", err)
	}
	if _, err := pool.Exec(ctx, "DROP TABLE source_poll_receipts"); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(ctx, pool, 8); err != nil {
		t.Fatal(err)
	}
}

func TestPgInitialDownRequiresEmptyInstallation(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	if _, err := s.pool.Exec(ctx, migrations.InitialDown); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(ctx, s.pool, testVectorDim); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, s, "sample", doc("guide.md", "sha", "body", 1))
	if _, err := s.pool.Exec(ctx, migrations.InitialDown); err == nil {
		t.Fatal("removed populated installation")
	}
	if countRows(t, s, "chunks") != 1 || countRows(t, s, "vedasila_schema_migrations") != 1 {
		t.Fatal("changed populated installation")
	}
}
