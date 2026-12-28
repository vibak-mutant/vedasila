package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vibak-mutant/vedasila/migrations"
)

// advisoryLockNamespace is the first key of every two-key advisory lock
// VedaSila takes ("mkb" in ASCII), so its locks cannot collide with other
// applications sharing the database. The second key is hashtext() of a
// purpose string: 'migrations' or 'index:<repo>'.
const advisoryLockNamespace int32 = 0x6d6b62

// RunMigrations uses the same advisory lock key as earlier releases. The
// transaction includes the version record and releases both the lock and
// lock_timeout even when PostgreSQL rejects a statement during bootstrap.
func RunMigrations(ctx context.Context, pool *pgxpool.Pool, vectorDim int) error {
	initial, err := migrations.InitialUp(vectorDim)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1::int4, hashtext('migrations'))", advisoryLockNamespace); err != nil {
			return fmt.Errorf("acquire migrations advisory lock: %w", err)
		}
		if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '30s'"); err != nil {
			return fmt.Errorf("set lock timeout: %w", err)
		}
		var tracked bool
		if err := tx.QueryRow(ctx, "SELECT to_regclass('vedasila_schema_migrations') IS NOT NULL").Scan(&tracked); err != nil {
			return fmt.Errorf("check migration history: %w", err)
		}
		var version int
		if tracked {
			if err := tx.QueryRow(ctx, `SELECT COALESCE(max(version),0) FROM vedasila_schema_migrations`).Scan(&version); err != nil {
				return fmt.Errorf("read schema version: %w", err)
			}
		}
		switch version {
		case 0:
			// The idempotent bootstrap also adopts existing unversioned databases.
		case 1:
			// A legacy binary can change the vector dimension without updating
			// migration history. Check the actual columns, even on empty tables.
			var compatible bool
			if err := tx.QueryRow(ctx, `SELECT count(*) = 3 FROM pg_attribute
      WHERE attrelid IN (to_regclass('chunks'), to_regclass('chunk_embeddings'), to_regclass('document_headings'))
        AND attname='embedding' AND atttypmod=$1`, vectorDim).Scan(&compatible); err != nil {
				return fmt.Errorf("check vector dimensions: %w", err)
			}
			if compatible {
				return migrateSourceBindings(ctx, tx)
			}
		default:
			return fmt.Errorf("unsupported schema version %d", version)
		}
		if _, err := tx.Exec(ctx, initial); err != nil {
			return fmt.Errorf("apply initial schema: %w", err)
		}
		return migrateSourceBindings(ctx, tx)
	})
}

// migrateSourceBindings adds the table outside the versioned schema, so that
// earlier releases still start on the database. With the table in place no
// privilege to create one is needed.
func migrateSourceBindings(ctx context.Context, tx pgx.Tx) error {
	var exists bool
	if err := tx.QueryRow(ctx, "SELECT to_regclass('source_bindings') IS NOT NULL").Scan(&exists); err != nil {
		return fmt.Errorf("check source bindings schema: %w", err)
	}
	if exists {
		return nil
	}
	if _, err := tx.Exec(ctx, migrations.SourceBindingsUp); err != nil {
		return fmt.Errorf("apply source bindings schema: %w", err)
	}
	return nil
}

// CheckAndResetCacheOnModelChange resets every table that holds vectors when
// the embedding model or dimension differs from the one recorded in
// embedding_cache_meta, and records the new values. Vectors of different
// models are not comparable even at the same dimension, so a model change is
// a full re-embed by definition: chunks, document_headings,
// chunk_embeddings and indexed_empty_files are truncated in one transaction.
//
// Returns true when the reset happened. The caller does not need to trigger
// anything: with chunks empty, GetTracking returns no paths, so the regular
// initial index cycle (StartPolling) re-embeds every Git file and the
// whole Atlas model. Until it finishes, search returns nothing and store.Len
// is 0, so /readyz stays 503.
//
// The check runs under the same advisory lock as RunMigrations (transaction
// scope), so two starting pods cannot both decide to reset.
func CheckAndResetCacheOnModelChange(ctx context.Context, pool *pgxpool.Pool, model string, dim int) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin meta tx: %w", err)
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()

	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1::int4, hashtext('migrations'))", advisoryLockNamespace); err != nil {
		return false, fmt.Errorf("acquire migrations advisory lock: %w", err)
	}

	var prevModel, prevDim string
	// Distinguish "no row yet" (legitimate first-run) from real failures
	// (connection drop, permission error). A swallowed error would silently
	// trigger a destructive reset on every transient outage.
	err = tx.QueryRow(ctx,
		`SELECT
		    COALESCE((SELECT value FROM embedding_cache_meta WHERE key='model'), ''),
		    COALESCE((SELECT value FROM embedding_cache_meta WHERE key='dim'), '')`,
	).Scan(&prevModel, &prevDim)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("read embedding_cache_meta: %w", err)
	}

	want := fmt.Sprintf("%d", dim)
	if prevModel == model && prevDim == want {
		return false, nil
	}

	if _, err := tx.Exec(ctx, "TRUNCATE chunks, document_headings, heading_file_versions, chunk_embeddings, indexed_empty_files, atlas_documents, git_chunk_stage"); err != nil {
		return false, fmt.Errorf("truncate vector tables: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO embedding_cache_meta (key, value) VALUES ('model', $1), ('dim', $2)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
		model, want); err != nil {
		return false, fmt.Errorf("write meta: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit meta tx: %w", err)
	}
	return true, nil
}
