package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvector "github.com/pgvector/pgvector-go"
	pgxvec "github.com/pgvector/pgvector-go/pgx"
)

// poolEfSearch is the session default of hnsw.ef_search set in AfterConnect.
// Search raises it per transaction when the vector leg asks for more rows.
const poolEfSearch = 200

// maxEfSearch is pgvector's upper bound for hnsw.ef_search.
const maxEfSearch = 1000

// PgvectorStore implements VectorStore using PostgreSQL with pgvector.
type PgvectorStore struct {
	pool *pgxpool.Pool

	// Embedding model/dim tags written into chunk_embeddings rows. Either
	// pinned by PinEmbeddingModel or read once from embedding_cache_meta.
	metaMu     sync.Mutex
	metaLoaded bool
	metaPinned bool
	metaModel  string
	metaDim    int

	sources atomic.Pointer[[]SourceBinding] // what PinSources set, nil without Workspaces
}

// execer is the subset of pgxpool.Pool / pgx.Tx used by helpers that must
// run either standalone or inside a caller's transaction.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// rowQuerier is the QueryRow subset shared by pgx.Conn, pgx.Tx and the pool.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// checkPinnedModel returns ErrEmbeddingModelChanged when this store was
// pinned (PinEmbeddingModel) and embedding_cache_meta now names another
// model/dim — a newer instance switched models and reset the index, so
// vectors of this instance's model must not be written or produced. No-op
// without a pin. Vector generation writers use inModelTx to keep the
// validated model current until their transaction ends.
func (s *PgvectorStore) checkPinnedModel(ctx context.Context, q rowQuerier) error {
	s.metaMu.Lock()
	pinned, pinnedModel, pinnedDim := s.metaPinned, s.metaModel, s.metaDim
	s.metaMu.Unlock()
	if !pinned {
		return nil
	}
	var dbModel, dbDim string
	if err := q.QueryRow(ctx,
		`SELECT
		    COALESCE((SELECT value FROM embedding_cache_meta WHERE key='model'), ''),
		    COALESCE((SELECT value FROM embedding_cache_meta WHERE key='dim'), '')`,
	).Scan(&dbModel, &dbDim); err != nil {
		return fmt.Errorf("read embedding_cache_meta: %w", err)
	}
	if dbModel != pinnedModel || dbDim != fmt.Sprintf("%d", pinnedDim) {
		return fmt.Errorf("%w: database has %s/%s, instance pinned %s/%d",
			ErrEmbeddingModelChanged, dbModel, dbDim, pinnedModel, pinnedDim)
	}
	return nil
}

// sortedHashes returns the raw bytes of hashes in ascending order. Every
// statement that locks several chunk_embeddings rows takes the locks in
// content_hash order, so two transactions touching overlapping hashes
// (concurrent Insert/Delete/lookup batches, GC, Clear) cannot deadlock.
func sortedHashes(hashes []ContentHash) [][]byte {
	out := make([][]byte, len(hashes))
	for i := range hashes {
		h := hashes[i]
		out[i] = h[:]
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i], out[j]) < 0 })
	return out
}

// NewPgvectorPool creates a pgxpool.Pool with pgvector types registered.
// ensureVectorExtension creates the pgvector extension if it is missing.
func ensureVectorExtension(ctx context.Context, cc *pgx.ConnConfig) error {
	conn, err := pgx.ConnectConfig(ctx, cc.Copy())
	if err != nil {
		return fmt.Errorf("connect to create vector extension: %w", err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS vector"); err != nil {
		return fmt.Errorf("create vector extension: %w", err)
	}
	return nil
}

func NewPgvectorPool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	// AfterConnect registers the vector type, which fails on a database
	// where the extension does not exist yet — RunMigrations, which creates
	// it, needs a pool first. Create it once over a plain connection.
	if err := ensureVectorExtension(ctx, config.ConnConfig); err != nil {
		return nil, err
	}
	return newVectorPool(ctx, config)
}

// NewReadOnlyVectorPool opens a pre-indexed benchmark corpus without running DDL.
func NewReadOnlyVectorPool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, errors.New("invalid benchmark database configuration")
	}
	config.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	return newVectorPool(ctx, config)
}

func newVectorPool(ctx context.Context, config *pgxpool.Config) (*pgxpool.Pool, error) {
	config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if err := pgxvec.RegisterTypes(ctx, conn); err != nil {
			return fmt.Errorf("register pgvector types: %w", err)
		}
		// Raise HNSW ef_search for higher recall. Default 40 misses valid
		// neighbours, so short queries like "dns" produce empty result
		// sets. Search raises it further per transaction when its vector
		// leg needs more than poolEfSearch rows (see Search).
		if _, err := conn.Exec(ctx, fmt.Sprintf("SET hnsw.ef_search = %d", poolEfSearch)); err != nil {
			return fmt.Errorf("set hnsw.ef_search: %w", err)
		}
		// pgvector >= 0.8: keep scanning the HNSW graph until
		// LIMIT rows survive the WHERE filter (repo = ANY(...), embedding IS
		// NOT NULL) instead of stopping after ef_search candidates.
		// relaxed_order may return neighbours slightly out of distance
		// order; every caller re-ranks the candidate set afterwards.
		if _, err := conn.Exec(ctx, "SET hnsw.iterative_scan = relaxed_order"); err != nil {
			return fmt.Errorf("set hnsw.iterative_scan: %w", err)
		}
		return nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	return pool, nil
}

// NewPgvectorStore creates a new PgvectorStore.
func NewPgvectorStore(pool *pgxpool.Pool) *PgvectorStore {
	return &PgvectorStore{pool: pool}
}

// PinEmbeddingModel records the embedding model and dimension this process
// embeds with (call it right after CheckAndResetCacheOnModelChange with the
// same values). It has two effects:
//   - chunk_embeddings rows are tagged with these values without reading
//     embedding_cache_meta;
//   - TryLockRepo refuses with ErrEmbeddingModelChanged when the database
//     has since been switched to another model by a newer instance, so an
//     old pod still running during a RollingUpdate does not re-fill the
//     freshly truncated index with vectors of the old model.
//
// Without a pin both effects fall back: meta is read once lazily and no
// model check is made.
func (s *PgvectorStore) PinEmbeddingModel(model string, dim int) {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	s.metaModel, s.metaDim = model, dim
	s.metaLoaded, s.metaPinned = true, true
}

// TryLockRepo takes the cross-process indexing lock of repo: a session-level
// pg_try_advisory_lock held on a dedicated connection opened outside the pool
// (pgx.ConnectConfig with the pool's connection settings) until release is
// called. Holding a pool connection for the whole run would let the number of
// concurrently indexed repos exhaust MaxConns and deadlock the inserts.
// release unlocks and closes the connection.
func (s *PgvectorStore) TryLockRepo(ctx context.Context, repo string) (func(), bool, error) {
	_, release, acquired, err := s.tryLockRepo(ctx, repo)
	return release, acquired, err
}

func (s *PgvectorStore) tryLockRepo(ctx context.Context, repo string) (*pgx.Conn, func(), bool, error) {
	conn, err := pgx.ConnectConfig(ctx, s.pool.Config().ConnConfig.Copy())
	if err != nil {
		return nil, nil, false, fmt.Errorf("connect for repo lock: %w", err)
	}
	closeConn := func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}
	var acquired bool
	if err := conn.QueryRow(ctx,
		"SELECT pg_try_advisory_lock($1::int4, hashtext('index:' || $2))",
		advisoryLockNamespace, repo,
	).Scan(&acquired); err != nil {
		closeConn()
		return nil, nil, false, fmt.Errorf("try repo advisory lock: %w", err)
	}
	if !acquired {
		closeConn()
		return nil, nil, false, nil
	}

	var once sync.Once
	release := func() {
		once.Do(func() {
			if conn.IsClosed() {
				return
			}
			unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := conn.Exec(unlockCtx,
				"SELECT pg_advisory_unlock($1::int4, hashtext('index:' || $2))",
				advisoryLockNamespace, repo,
			); err != nil {
				// Closing the session below releases the lock anyway.
				slog.Warn("release repo advisory lock failed, closing connection", "repo", repo, "error", err)
			}
			closeConn()
		})
	}

	if err := s.checkPinnedModel(ctx, conn); err != nil {
		release()
		return nil, nil, false, err
	}
	return conn, release, true, nil
}

func (s *PgvectorStore) Insert(ctx context.Context, repo string, docs []Document) error {
	if len(docs) == 0 {
		return nil
	}
	return s.inSourceTx(ctx, "insert", repo, func(tx pgx.Tx) error {
		if err := s.checkPinnedModel(ctx, tx); err != nil {
			return err
		}
		return insertChunks(ctx, tx, repo, docs)
	})
}

func chunkBatch(table string, repo string, docs []Document) *pgx.Batch {
	query := `INSERT INTO ` + pgx.Identifier{table}.Sanitize() + `
		(repo, path, filename, hash, text, embed_text, embedding, content_hash, section_meta)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (repo, path, hash, content_hash) DO NOTHING`
	batch := &pgx.Batch{}
	for _, d := range docs {
		ch := d.ContentHash
		embedText := d.EmbedText
		if embedText == "" {
			embedText = d.Text
		}
		batch.Queue(query,
			repo, d.Path, d.Filename, d.Hash, d.Text, embedText, pgvector.NewVector(d.Vector), ch[:], d.SectionMeta,
		)
	}
	return batch
}

func insertChunks(ctx context.Context, tx pgx.Tx, repo string, docs []Document) error {
	br := tx.SendBatch(ctx, chunkBatch("chunks", repo, docs))
	// Track which docs were actually inserted (vs collided). incref must
	// only count real inserts, otherwise refcount drifts upward on every
	// reindex and never lets the GC reclaim cache rows.
	inserted := make([]bool, len(docs))
	for i := range docs {
		ct, err := br.Exec()
		if err != nil {
			_ = br.Close()
			return fmt.Errorf("insert chunk: %w", err)
		}
		inserted[i] = ct.RowsAffected() > 0
	}
	if err := br.Close(); err != nil {
		return fmt.Errorf("close batch: %w", err)
	}

	// Bump refcount on cache rows in the same transaction so Insert+IncRef is
	// atomic. Rows without a matching cache entry (e.g. legacy chunks with
	// NULL content_hash) are silently ignored.
	counts := make(map[ContentHash]int, len(docs))
	for i, d := range docs {
		if !inserted[i] {
			continue
		}
		var zero ContentHash
		if d.ContentHash == zero {
			continue
		}
		counts[d.ContentHash]++
	}
	if len(counts) > 0 {
		keys := make([]ContentHash, 0, len(counts))
		for h := range counts {
			keys = append(keys, h)
		}
		hashes := sortedHashes(keys)
		deltas := make([]int32, len(hashes))
		for i, raw := range hashes {
			var h ContentHash
			copy(h[:], raw)
			deltas[i] = int32(counts[h])
		}
		// Lock the cache rows in content_hash order first (see sortedHashes).
		if _, err := tx.Exec(ctx,
			`WITH locked AS (
			     SELECT content_hash FROM chunk_embeddings
			     WHERE content_hash = ANY($1::bytea[])
			     ORDER BY content_hash
			     FOR UPDATE
			 )
			 UPDATE chunk_embeddings ce
			 SET refcount = ce.refcount + d.delta,
			     last_used_at = now()
			 FROM unnest($1::bytea[], $2::int4[]) AS d(content_hash, delta), locked l
			 WHERE ce.content_hash = d.content_hash AND l.content_hash = d.content_hash`,
			hashes, deltas,
		); err != nil {
			return fmt.Errorf("incref cache: %w", err)
		}
	}

	return nil
}

// ErrHeadingPublication identifies failures in heading writes of compound operations.
var ErrHeadingPublication = errors.New("publish heading structure")

// ReplaceAtlas switches chunks, cache references and headings at one commit.
// The indexer holds the repo lock for the entire fetch and publication.
func (s *PgvectorStore) ReplaceAtlas(ctx context.Context, repo string, docs []Document, headings []HeadingRow) error {
	return s.replaceAtlas(ctx, repo, docs, headings, "", nil)
}

func (s *PgvectorStore) replaceAtlas(ctx context.Context, repo string, docs []Document, headings []HeadingRow, source string, rendered map[string]string) error {
	if err := validateAtlasGeneration(docs); err != nil {
		return err
	}
	var removedHeadings int64
	err := s.inModelTx(ctx, "publish Atlas", func(tx pgx.Tx) error {
		if err := s.checkBinding(ctx, tx, repo); err != nil {
			return err
		}
		// Acquire the union in one order before incrementing the new and
		// decrementing the old generation, including hashes shared with Git sources.
		hashes := make([][]byte, len(docs))
		for i := range docs {
			hashes[i] = docs[i].ContentHash[:]
		}
		if _, err := tx.Exec(ctx, `SELECT e.content_hash FROM chunk_embeddings e
			JOIN (SELECT unnest($1::bytea[]) AS content_hash
			      UNION SELECT content_hash FROM chunks WHERE repo = $2) h USING (content_hash)
			ORDER BY e.content_hash FOR UPDATE OF e`, hashes, repo); err != nil {
			return fmt.Errorf("lock Atlas cache references: %w", err)
		}
		if err := insertChunks(ctx, tx, repo, docs); err != nil {
			return err
		}
		if err := decRefForCondition(ctx, tx, "repo = $1 AND hash <> $2", repo, docs[0].Hash); err != nil {
			return fmt.Errorf("retire previous Atlas generation: %w", err)
		}
		if _, err := tx.Exec(ctx, "DELETE FROM indexed_empty_files WHERE repo = $1", repo); err != nil {
			return fmt.Errorf("clear Atlas empty markers: %w", err)
		}
		removed, err := tx.Exec(ctx, "DELETE FROM document_headings WHERE repo = $1", repo)
		if err != nil {
			return fmt.Errorf("%w: retire previous Atlas headings: %w", ErrHeadingPublication, err)
		}
		removedHeadings = removed.RowsAffected()
		if err := insertHeadings(ctx, tx, repo, "", headings); err != nil {
			return fmt.Errorf("%w: %w", ErrHeadingPublication, err)
		}
		if rendered == nil {
			if _, err := tx.Exec(ctx, "DELETE FROM atlas_documents WHERE repo=$1", repo); err != nil {
				return fmt.Errorf("retire Atlas documents: %w", err)
			}
		} else if _, err := tx.Exec(ctx, `INSERT INTO atlas_documents (repo, source, generation, document_count, documents)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (repo) DO UPDATE SET source=EXCLUDED.source, generation=EXCLUDED.generation,
				document_count=EXCLUDED.document_count, documents=EXCLUDED.documents`,
			repo, source, docs[0].Hash, len(rendered), rendered); err != nil {
			return fmt.Errorf("publish Atlas documents: %w", err)
		}
		return nil
	})
	return markHeadingCommitError(err, removedHeadings > 0 || len(headings) > 0)
}

// decRefForCondition deletes chunks matching the given condition and
// decrements cache refcount for the removed rows in one atomic statement.
// The caller supplies a WHERE-fragment and its arguments; db is the pool or
// the caller's transaction.
func decRefForCondition(ctx context.Context, db execer, whereSQL string, args ...any) error {
	// Cache rows are locked in content_hash order before the update (see
	// sortedHashes); UPDATE ... FROM alone locks in join order.
	q := `WITH removed AS (
	        DELETE FROM chunks WHERE ` + whereSQL + ` RETURNING content_hash
	      ),
	      grouped AS (
	        SELECT content_hash, COUNT(*)::int AS n
	        FROM removed
	        WHERE content_hash IS NOT NULL
	        GROUP BY content_hash
	      ),
	      locked AS (
	        SELECT content_hash FROM chunk_embeddings
	        WHERE content_hash IN (SELECT content_hash FROM grouped)
	        ORDER BY content_hash
	        FOR UPDATE
	      )
	      UPDATE chunk_embeddings ce
	      SET refcount = ce.refcount - g.n,
	          last_used_at = now()
	      FROM grouped g
	      JOIN locked l ON l.content_hash = g.content_hash
	      WHERE ce.content_hash = g.content_hash`
	_, err := db.Exec(ctx, q, args...)
	return err
}

type commitError struct {
	operation string
	cause     error
}

func (e *commitError) Error() string { return "commit " + e.operation + " tx: " + e.cause.Error() }
func (e *commitError) Unwrap() error { return e.cause }

func markHeadingCommitError(err error, headingsChanged bool) error {
	var commit *commitError
	if headingsChanged && errors.As(err, &commit) {
		return fmt.Errorf("%w: %w", ErrHeadingPublication, err)
	}
	return err
}

func (s *PgvectorStore) inTx(ctx context.Context, what string, fn func(tx pgx.Tx) error) error {
	return s.inTxWithOptions(ctx, what, pgx.TxOptions{}, fn)
}

// inModelTx serializes a vector generation write against a model reset. The
// model check must get a fresh snapshot after acquiring the advisory lock,
// even if the connection defaults to repeatable read.
func (s *PgvectorStore) inModelTx(ctx context.Context, what string, fn func(tx pgx.Tx) error) error {
	return s.inTxWithOptions(ctx, what, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared($1::int4, hashtext('migrations'))`, advisoryLockNamespace); err != nil {
			return fmt.Errorf("acquire shared migrations advisory lock: %w", err)
		}
		if err := s.checkPinnedModel(ctx, tx); err != nil {
			return err
		}
		return fn(tx)
	})
}

// Rollback after a failed fn uses a separate context so cancellation cannot
// leak the transaction.
func (s *PgvectorStore) inTxWithOptions(ctx context.Context, what string, options pgx.TxOptions, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.BeginTx(ctx, options)
	if err != nil {
		return fmt.Errorf("begin %s tx: %w", what, err)
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return &commitError{operation: what, cause: err}
	}
	return nil
}

func (s *PgvectorStore) Delete(ctx context.Context, repo string, path string) error {
	var headingsChanged bool
	err := s.inSourceTx(ctx, "delete path", repo, func(tx pgx.Tx) error {
		if err := decRefForCondition(ctx, tx, "repo = $1 AND path = $2", repo, path); err != nil {
			return fmt.Errorf("delete chunks: %w", err)
		}
		removed, err := tx.Exec(ctx, "DELETE FROM document_headings WHERE repo = $1 AND path = $2", repo, path)
		if err != nil {
			return fmt.Errorf("%w: delete headings: %w", ErrHeadingPublication, err)
		}
		versions, err := tx.Exec(ctx, "DELETE FROM heading_file_versions WHERE repo = $1 AND path = $2", repo, path)
		if err != nil {
			return fmt.Errorf("%w: delete heading version: %w", ErrHeadingPublication, err)
		}
		headingsChanged = removed.RowsAffected() > 0 || versions.RowsAffected() > 0
		if _, err := tx.Exec(ctx, "DELETE FROM indexed_empty_files WHERE repo = $1 AND path = $2", repo, path); err != nil {
			return fmt.Errorf("delete empty-file marker: %w", err)
		}
		return nil
	})
	return markHeadingCommitError(err, headingsChanged)
}

func (s *PgvectorStore) DeleteGeneration(ctx context.Context, repo, hash string) error {
	return s.inSourceTx(ctx, "delete generation", repo, func(tx pgx.Tx) error {
		if err := decRefForCondition(ctx, tx, "repo = $1 AND hash = $2", repo, hash); err != nil {
			return fmt.Errorf("delete chunks of generation: %w", err)
		}
		return nil
	})
}

func (s *PgvectorStore) DeleteExceptHash(ctx context.Context, repo, keepHash string) error {
	return s.inSourceTx(ctx, "delete former generations", repo, func(tx pgx.Tx) error {
		if err := decRefForCondition(ctx, tx, "repo = $1 AND hash != $2", repo, keepHash); err != nil {
			return fmt.Errorf("delete chunks except hash: %w", err)
		}
		return nil
	})
}

func (s *PgvectorStore) MarkFileEmpty(ctx context.Context, repo, path, blobSHA string) error {
	var removedHeadings int64
	err := s.inSourceTx(ctx, "mark file empty", repo, func(tx pgx.Tx) error {
		if err := decRefForCondition(ctx, tx, "repo = $1 AND path = $2", repo, path); err != nil {
			return fmt.Errorf("delete chunks: %w", err)
		}
		removed, err := tx.Exec(ctx, "DELETE FROM document_headings WHERE repo = $1 AND path = $2", repo, path)
		if err != nil {
			return fmt.Errorf("%w: delete headings: %w", ErrHeadingPublication, err)
		}
		removedHeadings = removed.RowsAffected()
		if _, err := tx.Exec(ctx,
			`INSERT INTO indexed_empty_files (repo, path, blob_sha) VALUES ($1, $2, $3)
			 ON CONFLICT (repo, path) DO UPDATE SET blob_sha = EXCLUDED.blob_sha, indexed_at = now()`,
			repo, path, blobSHA,
		); err != nil {
			return fmt.Errorf("upsert empty-file marker: %w", err)
		}
		return nil
	})
	return markHeadingCommitError(err, removedHeadings > 0)
}

func (s *PgvectorStore) DeleteRepo(ctx context.Context, repo string) error {
	return s.inSourceTx(ctx, "delete repo", repo, func(tx pgx.Tx) error { return deleteRepoRows(ctx, tx, repo) })
}

func deleteRepoRows(ctx context.Context, tx pgx.Tx, repo string) error {
	if err := decRefForCondition(ctx, tx, "repo = $1", repo); err != nil {
		return fmt.Errorf("delete repo chunks: %w", err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM document_headings WHERE repo = $1", repo); err != nil {
		return fmt.Errorf("delete repo headings: %w", err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM heading_file_versions WHERE repo = $1", repo); err != nil {
		return fmt.Errorf("delete repo heading versions: %w", err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM indexed_empty_files WHERE repo = $1", repo); err != nil {
		return fmt.Errorf("delete repo empty-file markers: %w", err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM atlas_documents WHERE repo=$1", repo); err != nil {
		return fmt.Errorf("delete repo Atlas documents: %w", err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM git_chunk_stage WHERE repo=$1", repo); err != nil {
		return fmt.Errorf("delete repo staged Git chunks: %w", err)
	}
	return nil
}

// GetCachedEmbeddings looks up cached vectors by their content hashes and
// refreshes last_used_at of every hit in the same statement, so GC cannot
// reclaim a row (refcount 0, idle) between this lookup and the Insert that
// takes a reference on it. Only rows tagged with this process's model/dim
// (cacheMeta) count as hits, so vectors of another model are never reused.
// Returns a map of found entries; misses are absent.
func (s *PgvectorStore) GetCachedEmbeddings(ctx context.Context, hashes []ContentHash) (map[ContentHash][]float32, error) {
	if len(hashes) == 0 {
		return map[ContentHash][]float32{}, nil
	}
	model, dim, err := s.cacheMeta(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx,
		`WITH locked AS (
		     SELECT content_hash FROM chunk_embeddings
		     WHERE content_hash = ANY($1::bytea[]) AND model = $2 AND dim = $3
		     ORDER BY content_hash
		     FOR UPDATE
		 )
		 UPDATE chunk_embeddings ce SET last_used_at = now()
		 FROM locked l
		 WHERE ce.content_hash = l.content_hash
		 RETURNING ce.content_hash, ce.embedding`,
		sortedHashes(hashes), model, dim,
	)
	if err != nil {
		return nil, fmt.Errorf("query cache: %w", err)
	}
	defer rows.Close()

	out := make(map[ContentHash][]float32, len(hashes))
	for rows.Next() {
		var raw []byte
		var vec pgvector.Vector
		if err := rows.Scan(&raw, &vec); err != nil {
			return nil, fmt.Errorf("scan cache row: %w", err)
		}
		if len(raw) != 32 {
			continue
		}
		var ch ContentHash
		copy(ch[:], raw)
		out[ch] = vec.Slice()
	}
	return out, rows.Err()
}

// PutCachedEmbeddings inserts new cache rows. Refcount stays at 0 — the caller
// must register ownership via Insert, which performs the IncRef atomically.
// An existing row of the same model/dim only gets last_used_at refreshed; a
// row tagged with another model/dim (left behind by a model switch) is
// overwritten with this vector and tag. A pinned store refuses with
// ErrEmbeddingModelChanged when the database moved to another model, so an
// old instance cannot overwrite rows of the new one. Rows are written in
// content_hash order (see sortedHashes).
func (s *PgvectorStore) PutCachedEmbeddings(ctx context.Context, entries []CachedEmbedding) error {
	if len(entries) == 0 {
		return nil
	}
	model, dim, err := s.cacheMeta(ctx)
	if err != nil {
		return err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin put cache tx: %w", err)
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()
	if err := s.checkPinnedModel(ctx, tx); err != nil {
		return err
	}

	sorted := append([]CachedEmbedding(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool {
		return bytes.Compare(sorted[i].ContentHash[:], sorted[j].ContentHash[:]) < 0
	})
	batch := &pgx.Batch{}
	for _, e := range sorted {
		ch := e.ContentHash
		batch.Queue(
			`INSERT INTO chunk_embeddings (content_hash, embedding, model, dim)
			 VALUES ($1, $2, $3, $4)
			 ON CONFLICT (content_hash) DO UPDATE SET
			     last_used_at = now(),
			     embedding = CASE WHEN chunk_embeddings.model = EXCLUDED.model AND chunk_embeddings.dim = EXCLUDED.dim
			                      THEN chunk_embeddings.embedding ELSE EXCLUDED.embedding END,
			     model = EXCLUDED.model,
			     dim = EXCLUDED.dim`,
			ch[:], pgvector.NewVector(e.Vector), model, dim,
		)
	}
	br := tx.SendBatch(ctx, batch)
	for range sorted {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			return fmt.Errorf("put cache row: %w", err)
		}
	}
	if err := br.Close(); err != nil {
		return fmt.Errorf("close put cache batch: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit put cache tx: %w", err)
	}
	return nil
}

// cacheMeta returns the model/dim tags for chunk_embeddings rows: the pinned
// values (PinEmbeddingModel) or embedding_cache_meta read once per process —
// model and dim do not change while the process runs. Empty/zero when the
// meta rows are missing (CheckAndResetCacheOnModelChange writes them at
// startup, so that only happens in tests).
func (s *PgvectorStore) cacheMeta(ctx context.Context) (string, int, error) {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.metaLoaded {
		return s.metaModel, s.metaDim, nil
	}
	var model, dimStr string
	err := s.pool.QueryRow(ctx,
		`SELECT
		    COALESCE((SELECT value FROM embedding_cache_meta WHERE key='model'), ''),
		    COALESCE((SELECT value FROM embedding_cache_meta WHERE key='dim'), '0')`,
	).Scan(&model, &dimStr)
	if err != nil {
		return "", 0, fmt.Errorf("read cache meta: %w", err)
	}
	dim := 0
	// The value is written by CheckAndResetCacheOnModelChange from an int;
	// a non-numeric value leaves dim at 0, which only affects the dim tag.
	_, _ = fmt.Sscanf(dimStr, "%d", &dim)
	s.metaModel, s.metaDim, s.metaLoaded = model, dim, true
	return model, dim, nil
}

// GCCacheExpired first recomputes chunk_embeddings.refcount from the actual
// chunk references, then removes cache rows whose refcount is zero and that
// have been idle for at least idleFor. Returns the number of deleted rows.
//
// The recount repairs drift of the incremental refcount (a failed
// best-effort PutCachedEmbeddings means Insert finds no row to increment, a
// later decrement then goes negative). It runs in the GC transaction; an
// Insert committing concurrently can be undercounted by its own rows until
// the next run, which at worst lets an idle row be collected early — chunks
// keep their own vector, only cache efficiency is affected.
func (s *PgvectorStore) GCCacheExpired(ctx context.Context, idleFor time.Duration) (int, error) {
	secs := int(idleFor.Seconds())
	if secs <= 0 {
		secs = 0
	}
	var deleted int
	err := s.inTx(ctx, "gc cache", func(tx pgx.Tx) error {
		// Lock every cache row in content_hash order first (see sortedHashes).
		if _, err := tx.Exec(ctx, "SELECT 1 FROM chunk_embeddings ORDER BY content_hash FOR UPDATE"); err != nil {
			return fmt.Errorf("lock cache rows: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE chunk_embeddings ce
			 SET refcount = r.n
			 FROM (
			     SELECT e.content_hash, COALESCE(c.n, 0) AS n
			     FROM chunk_embeddings e
			     LEFT JOIN (
			         SELECT content_hash, COUNT(*)::int AS n
			         FROM chunks
			         WHERE content_hash IS NOT NULL
			         GROUP BY content_hash
			     ) c ON c.content_hash = e.content_hash
			 ) r
			 WHERE ce.content_hash = r.content_hash
			   AND ce.refcount IS DISTINCT FROM r.n`,
		); err != nil {
			return fmt.Errorf("recount cache refcount: %w", err)
		}
		ct, err := tx.Exec(ctx,
			`DELETE FROM chunk_embeddings
			 WHERE refcount <= 0
			   AND last_used_at < now() - make_interval(secs => $1)`,
			secs,
		)
		if err != nil {
			return fmt.Errorf("gc cache: %w", err)
		}
		deleted = int(ct.RowsAffected())
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// CacheStats returns row count and approximate bytes occupied by the cache.
func (s *PgvectorStore) CacheStats(ctx context.Context) (int, int64, error) {
	var rows int
	var bytes int64
	err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*)::int, COALESCE(pg_total_relation_size('chunk_embeddings'), 0)
		 FROM chunk_embeddings`,
	).Scan(&rows, &bytes)
	if err != nil {
		return 0, 0, fmt.Errorf("cache stats: %w", err)
	}
	return rows, bytes, nil
}

// searchSQL is the hybrid chunk query. %[1]s defines the scoped vector
// candidate CTE; %[2]s supplies the same predicate for lexical candidates.
//
// Hybrid search: UNION vector neighbours (HNSW) and FTS matches. Either path
// alone has failure modes — HNSW recall is poor for short/common tokens
// ("dns", "ollama") on large collections, FTS misses semantic paraphrases —
// so candidates come from both and are re-ranked by combined score.
//
// Combined score: vec_score (cosine similarity, 1 - cosine distance) + 0.5
// when the chunk is among the FTS candidates. Pure FTS rows (no vector hit)
// get vec_score=0, so they only surface when HNSW missed them.
//
// fts_candidates takes the best $3*5 matches by ts_rank_cd over the stored
// generated column chunks.fts (GIN index idx_chunks_fts), so neither the
// match nor the ranking recomputes a tsvector per row; the FTS flag travels
// through the CTEs via bool_or. A vector candidate that matches FTS but ranks
// below the FTS top $3*5 gets no bonus.
const searchSQL = `WITH %[1]s,
vec_candidates AS (
    SELECT id, 1 - distance AS vec_score FROM nearest
),
q AS (
    SELECT plainto_tsquery('english', $2) || plainto_tsquery('russian', $2) AS tsq
),
fts_candidates AS (
    SELECT c.id
    FROM chunks c, q
    WHERE c.fts @@ q.tsq
      %[2]s
    ORDER BY ts_rank_cd(c.fts, q.tsq) DESC
    LIMIT $3 * 5
),
combined AS (
    SELECT id, MAX(vec_score) AS vec_score, bool_or(fts_hit) AS fts_hit
    FROM (
        SELECT id, vec_score, false AS fts_hit FROM vec_candidates
        UNION ALL
        SELECT id, 0::float8, true FROM fts_candidates
    ) u
    GROUP BY id
)
SELECT c.repo, c.path, c.filename, c.text, c.hash, c.section_meta,
    cb.vec_score + CASE WHEN cb.fts_hit THEN 0.5 ELSE 0 END AS score
FROM combined cb
JOIN chunks c ON c.id = cb.id
ORDER BY score DESC
LIMIT $3`

// Search runs the hybrid query inside a transaction so the HNSW scan can be
// given ef_search >= the vector leg's LIMIT (k*5): with the session default
// poolEfSearch and k above 40 the scan would return fewer candidates than
// asked for. set_config(..., true) is transaction-local, like SET LOCAL
// (which does not accept bind parameters).
func (s *PgvectorStore) Search(ctx context.Context, vec []float32, k int, filter SearchFilter, queryText string) ([]SearchResult, error) {
	if k <= 0 {
		return nil, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin search tx: %w", err)
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()

	if ef := min(max(poolEfSearch, k*5), maxEfSearch); ef != poolEfSearch {
		if _, err := tx.Exec(ctx, "SELECT set_config('hnsw.ef_search', $1, true)", fmt.Sprintf("%d", ef)); err != nil {
			return nil, fmt.Errorf("set hnsw.ef_search: %w", err)
		}
	}

	where, verified, args := s.bound(filter).chunkPredicate(pgvector.NewVector(vec), queryText, k)
	nearest := filter.nearestCTEs("chunks", "id", where, verified, "$3 * 5")
	rows, err := tx.Query(ctx, fmt.Sprintf(searchSQL, nearest, where+verified), args...)
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}
	defer rows.Close()

	var results []SearchResult
	for rows.Next() {
		var r SearchResult
		if err := rows.Scan(&r.Repo, &r.Path, &r.Filename, &r.Text, &r.Hash, &r.SectionMeta, &r.Score); err != nil {
			return nil, fmt.Errorf("scan result: %w", err)
		}
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search rows: %w", err)
	}
	rows.Close()
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit search tx: %w", err)
	}
	return results, nil
}

// HasSearchableIndex probes without altering a database that might still
// need its first migration. Only a compatible, populated index skips the
// embedder startup gate.
func HasSearchableIndex(ctx context.Context, pool *pgxpool.Pool, model string, dim int) (bool, error) {
	var ok bool
	err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM chunks) AND
        EXISTS(SELECT FROM embedding_cache_meta WHERE key='model' AND value=$1) AND
        EXISTS(SELECT FROM embedding_cache_meta WHERE key='dim' AND value=$2)`, model, fmt.Sprint(dim)).Scan(&ok)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
		return false, nil
	}
	return ok, err
}

// SearchFullText uses the existing GIN index. Prefer documents containing all
// query terms, then rank partial matches so prose questions can still find evidence.
func (s *PgvectorStore) SearchFullText(ctx context.Context, query string, k int, filter SearchFilter) ([]SearchResult, error) {
	return s.lexicalSearch(ctx, query, k, filter, false)
}
func (s *PgvectorStore) SearchFullTextSections(ctx context.Context, query string, k int, filter SearchFilter) ([]SearchResult, error) {
	return s.lexicalSearch(ctx, query, k, filter, true)
}
func (s *PgvectorStore) lexicalSearch(ctx context.Context, query string, k int, filter SearchFilter, sections bool) ([]SearchResult, error) {
	if k <= 0 {
		return nil, nil
	}
	const sql = `WITH terms AS (
        SELECT unnest(tsvector_to_array(to_tsvector('english',$1) || to_tsvector('russian',$1))) AS term
    ), q AS (
        SELECT string_agg(array_to_tsvector(ARRAY[term])::text,' | ')::tsquery AS any_term,
               plainto_tsquery('english',$1) || plainto_tsquery('russian',$1) AS all_terms FROM terms
    ), best AS (
        SELECT DISTINCT ON (%[1]s) repo,path,filename,text,hash,section_meta,id,
               (fts @@ all_terms)::int + ts_rank(fts,any_term,32) AS score
        FROM chunks CROSS JOIN q WHERE fts @@ any_term %[2]s
        ORDER BY %[1]s,score DESC,id
    ) SELECT repo,path,filename,text,hash,section_meta,score FROM best ORDER BY score DESC,repo,path,id LIMIT $2`
	group := "repo,path"
	if sections {
		group += ",section_meta"
	}
	where, verified, args := s.bound(filter).chunkPredicate(query, k)
	rows, err := s.pool.Query(ctx, fmt.Sprintf(sql, group, where+verified), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var results []SearchResult
	for rows.Next() {
		var r SearchResult
		if err := rows.Scan(&r.Repo, &r.Path, &r.Filename, &r.Text, &r.Hash, &r.SectionMeta, &r.Score); err != nil {
			return nil, err
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

// Clear empties the index in one transaction. chunk_embeddings rows are
// kept (the next reindex hits them) but lose every reference: refcount 0 and
// a fresh last_used_at, so GC reclaims those not re-referenced within its
// retention window instead of keeping them forever.
// Poll confirmations describe the source corpus and survive index rebuilds.
func (s *PgvectorStore) Clear(ctx context.Context) error {
	return s.inTx(ctx, "clear", func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "TRUNCATE chunks, document_headings, heading_file_versions, indexed_empty_files, atlas_documents, git_chunk_stage"); err != nil {
			return fmt.Errorf("truncate index tables: %w", err)
		}
		if _, err := tx.Exec(ctx, "SELECT 1 FROM chunk_embeddings ORDER BY content_hash FOR UPDATE"); err != nil {
			return fmt.Errorf("lock cache rows: %w", err)
		}
		if _, err := tx.Exec(ctx, "UPDATE chunk_embeddings SET refcount = 0, last_used_at = now()"); err != nil {
			return fmt.Errorf("reset cache refcount: %w", err)
		}
		// With the rows gone, for every instance which shares them.
		if _, err := tx.Exec(ctx, countClear); err != nil {
			return fmt.Errorf("count clear: %w", err)
		}
		return nil
	})
}

func (s *PgvectorStore) Len(ctx context.Context) (int, error) {
	var count int
	err := s.pool.QueryRow(ctx, "SELECT count(*) FROM chunks").Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count chunks: %w", err)
	}
	return count, nil
}

// GetTracking derives tracking from chunks.hash (written atomically with
// the chunks by Insert) and indexed_empty_files. A path with chunks of more
// than one generation, or present in both sources, maps to "".
func (s *PgvectorStore) GetTracking(ctx context.Context, repo string) (map[string]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT path, CASE WHEN COUNT(DISTINCT hash) = 1 THEN MIN(hash) ELSE '' END
		 FROM chunks
		 WHERE repo = $1 AND hash <> ''
		 GROUP BY path
		 UNION ALL
		 SELECT path, blob_sha FROM indexed_empty_files WHERE repo = $1`,
		repo)
	if err != nil {
		return nil, fmt.Errorf("get tracking: %w", err)
	}
	defer rows.Close()

	tracking := make(map[string]string)
	for rows.Next() {
		var path, hash string
		if err := rows.Scan(&path, &hash); err != nil {
			return nil, fmt.Errorf("scan tracking: %w", err)
		}
		if _, dup := tracking[path]; dup {
			tracking[path] = ""
			continue
		}
		tracking[path] = TrackingVersion(hash)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tracking: %w", err)
	}
	return tracking, nil
}

// ListPaths returns all distinct file paths for a repo.
// If repo is empty, returns paths across all repos.
func (s *PgvectorStore) ListPaths(ctx context.Context, repo string) ([]string, error) {
	where, args := "true", []any(nil)
	if repo != "" {
		where, args = "repo = $1", []any{repo}
	}
	condition, args := s.boundCondition(args...)
	rows, err := s.pool.Query(ctx, "SELECT DISTINCT path FROM chunks WHERE "+where+condition+" ORDER BY path", args...)
	if err != nil {
		return nil, fmt.Errorf("list paths: %w", err)
	}
	defer rows.Close()

	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("scan path: %w", err)
		}
		paths = append(paths, p)
	}
	return paths, rows.Err()
}

// RegexScan returns chunks matching a regex pattern, optionally filtered by repo.
func (s *PgvectorStore) RegexScan(ctx context.Context, pattern string, filter SearchFilter, limit int) ([]SearchResult, error) {
	if len(pattern) > 500 {
		return nil, fmt.Errorf("regex pattern too long (max 500 chars)")
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx for regex scan: %w", err)
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()

	// Guard against catastrophic regex backtracking (ReDoS).
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '5000'"); err != nil {
		return nil, fmt.Errorf("set statement_timeout: %w", err)
	}

	where, verified, args := s.bound(filter).chunkPredicate(pattern, limit)
	rows, err := tx.Query(ctx, `SELECT repo, path, filename,
				substring(text from $1) as match,
				1.0 AS score
			 FROM chunks
			 WHERE text ~ $1`+where+verified+`
			 ORDER BY repo, path
			 LIMIT $2`, args...)
	if err != nil {
		return nil, fmt.Errorf("regex scan: %w", err)
	}
	defer rows.Close()

	var results []SearchResult
	for rows.Next() {
		var r SearchResult
		var match *string
		if err := rows.Scan(&r.Repo, &r.Path, &r.Filename, &match, &r.Score); err != nil {
			return nil, fmt.Errorf("scan result: %w", err)
		}
		if match != nil {
			r.Text = *match
		}
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("regex scan rows: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit regex scan tx: %w", err)
	}
	return results, nil
}

// ============================================================================
// Heading index
// ============================================================================

// escapeLike escapes the three metacharacters meaningful in PostgreSQL LIKE
// patterns when using `ESCAPE '\'`. Used by ListHeadingsByPrefix so a path
// fragment containing `_` or `%` is treated literally.
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// TruncateHeadings removes all rows from document_headings.
func (s *PgvectorStore) TruncateHeadings(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, "TRUNCATE document_headings, heading_file_versions"); err != nil {
		return fmt.Errorf("truncate document_headings: %w", err)
	}
	return nil
}

// DeleteHeadingsForPath removes all heading rows for (repo, path).
func (s *PgvectorStore) DeleteHeadingsForPath(ctx context.Context, repo, path string) error {
	return s.inSourceTx(ctx, "delete headings for path", repo, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM document_headings WHERE repo = $1 AND path = $2", repo, path); err != nil {
			return fmt.Errorf("delete headings for path: %w", err)
		}
		return nil
	})
}

// DeleteHeadingsForRepo removes all heading rows for a repo.
func (s *PgvectorStore) DeleteHeadingsForRepo(ctx context.Context, repo string) error {
	return s.inSourceTx(ctx, "delete headings for repo", repo, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM document_headings WHERE repo = $1", repo); err != nil {
			return fmt.Errorf("delete headings for repo: %w", err)
		}
		return nil
	})
}

// DeleteHeadingsExceptPaths removes heading rows of repo whose path is not
// in keepPaths.
func (s *PgvectorStore) DeleteHeadingsExceptPaths(ctx context.Context, repo string, keepPaths []string) error {
	if keepPaths == nil {
		keepPaths = []string{}
	}
	return s.inSourceTx(ctx, "delete headings except paths", repo, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			"DELETE FROM document_headings WHERE repo = $1 AND NOT (path = ANY($2::text[]))",
			repo, keepPaths,
		); err != nil {
			return fmt.Errorf("delete headings except paths: %w", err)
		}
		return nil
	})
}

// CountHeadings returns total heading rows and pending (embedding IS NULL) count.
// Empty repo means aggregate across all repos.
func (s *PgvectorStore) CountHeadings(ctx context.Context, repo string) (int, int, error) {
	var total, pending int
	if repo == "" {
		err := s.pool.QueryRow(ctx,
			`SELECT
			    COUNT(*)::int,
			    COUNT(*) FILTER (WHERE embedding IS NULL)::int
			 FROM document_headings`,
		).Scan(&total, &pending)
		if err != nil {
			return 0, 0, fmt.Errorf("count headings: %w", err)
		}
		return total, pending, nil
	}
	err := s.pool.QueryRow(ctx,
		`SELECT
		    COUNT(*)::int,
		    COUNT(*) FILTER (WHERE embedding IS NULL)::int
		 FROM document_headings
		 WHERE repo = $1`,
		repo,
	).Scan(&total, &pending)
	if err != nil {
		return 0, 0, fmt.Errorf("count headings: %w", err)
	}
	return total, pending, nil
}

// HeadingIndexStats returns total/distinct-files/pending/oldest-pending-age in
// a single query. Empty repo means aggregate across all repos.
func (s *PgvectorStore) HeadingIndexStats(ctx context.Context, repo string) (HeadingIndexStats, error) {
	var stats HeadingIndexStats
	// COALESCE(EXTRACT(EPOCH FROM ...), 0)::float8 keeps the scan target a
	// concrete type even when no pending rows exist (MIN returns NULL).
	baseSQL := fmt.Sprintf(`SELECT
	    COUNT(*)::int                                                         AS total_rows,
	    COUNT(DISTINCT path)::int                                             AS distinct_files,
	    COUNT(*) FILTER (WHERE embedding IS NULL AND attempts < %[1]d)::int   AS pending,
	    COUNT(*) FILTER (WHERE embedding IS NULL AND attempts >= %[1]d)::int  AS exhausted,
	    COALESCE(EXTRACT(EPOCH FROM (NOW() - MIN(inserted_at)
	        FILTER (WHERE embedding IS NULL AND attempts < %[1]d))), 0)::float8 AS oldest_pending_secs
	 FROM document_headings`, HeadingMaxEmbedAttempts)

	var oldestSecs float64
	var err error
	if repo == "" {
		err = s.pool.QueryRow(ctx, baseSQL).Scan(
			&stats.TotalRows, &stats.DistinctFiles, &stats.Pending, &stats.Exhausted, &oldestSecs,
		)
	} else {
		err = s.pool.QueryRow(ctx, baseSQL+" WHERE repo = $1", repo).Scan(
			&stats.TotalRows, &stats.DistinctFiles, &stats.Pending, &stats.Exhausted, &oldestSecs,
		)
	}
	if err != nil {
		return HeadingIndexStats{}, fmt.Errorf("heading index stats: %w", err)
	}
	stats.OldestPendingAge = time.Duration(oldestSecs * float64(time.Second))
	return stats, nil
}

// GetHeadingByPath returns a single heading by exact heading_path within
// (repo, path). Returns (nil, nil) when no row matches.
// Reads omit the embedding column.
func (s *PgvectorStore) GetHeadingByPath(ctx context.Context, repo, path, headingPath string) (*HeadingRow, error) {
	var h HeadingRow
	condition, args := s.boundCondition(repo, path, headingPath)
	err := s.pool.QueryRow(ctx,
		`SELECT repo, path, line_start, line_end, level, title, heading_path, inserted_at
		 FROM document_headings
		 WHERE repo = $1 AND path = $2 AND heading_path = $3`+condition+`
		 LIMIT 1`,
		args...,
	).Scan(
		&h.Repo, &h.Path, &h.LineStart, &h.LineEnd,
		&h.Level, &h.Title, &h.HeadingPath, &h.InsertedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get heading by path: %w", err)
	}
	return &h, nil
}

// ListHeadingsForFile returns headings for a single file ordered by line_start.
// maxDepth=0 means no level filter. Reads omit the embedding column.
func (s *PgvectorStore) ListHeadingsForFile(ctx context.Context, repo, exactPath string, maxDepth int) ([]HeadingRow, error) {
	return s.listHeadingsForFile(ctx, repo, exactPath, maxDepth, nil)
}

func (s *PgvectorStore) ListCurrentHeadingsForFile(ctx context.Context, repo, exactPath string, maxDepth, parserVersion int) ([]HeadingRow, error) {
	return s.listHeadingsForFile(ctx, repo, exactPath, maxDepth, &parserVersion)
}

func (s *PgvectorStore) listHeadingsForFile(ctx context.Context, repo, exactPath string, maxDepth int, parserVersion *int) ([]HeadingRow, error) {
	// A previous replica can rewrite the same number of headings at the
	// same blob SHA. Read the marker and rows together. Validate the full
	// count before applying the caller's depth filter. Version zero is a
	// real rollback format, not a request to skip version checks.
	query := `SELECT repo, path, line_start, line_end, level, title, heading_path, inserted_at
		 FROM document_headings
		 WHERE repo = $1 AND path = $2
		   AND ($3::int = 0 OR level <= $3)`
	args := []any{repo, exactPath, maxDepth}
	if parserVersion != nil {
		args = append(args, *parserVersion)
		query += ` AND EXISTS (
		     SELECT FROM heading_file_versions v
		     WHERE v.repo = $1 AND v.path = $2 AND v.parser_version = $4
		       AND v.heading_count = (SELECT count(*) FROM document_headings WHERE repo = $1 AND path = $2)
		       AND v.blob_sha <> '' AND v.blob_sha = (
		         SELECT split_part(min(hash), '@', 1) FROM (
		           SELECT DISTINCT hash FROM chunks WHERE repo = $1 AND path = $2
		           UNION ALL
		           SELECT blob_sha FROM indexed_empty_files WHERE repo = $1 AND path = $2
		         ) versions HAVING count(*) = 1
		       )
		   )`
	}
	condition, args := s.boundCondition(args...)
	rows, err := s.pool.Query(ctx, query+condition+" ORDER BY line_start", args...)
	if err != nil {
		return nil, fmt.Errorf("list headings for file: %w", err)
	}
	defer rows.Close()

	var out []HeadingRow
	for rows.Next() {
		var h HeadingRow
		if err := rows.Scan(
			&h.Repo, &h.Path, &h.LineStart, &h.LineEnd,
			&h.Level, &h.Title, &h.HeadingPath, &h.InsertedAt,
		); err != nil {
			return nil, fmt.Errorf("scan heading row: %w", err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate heading rows: %w", err)
	}
	return out, nil
}

// ListHeadingsByPrefix returns headings whose path starts with the given prefix.
// Empty prefix means all files in the repo. maxDepth=0 means no level filter.
// Reads omit the embedding column.
func (s *PgvectorStore) ListHeadingsByPrefix(ctx context.Context, repo, prefix string, maxDepth int) ([]HeadingRow, error) {
	var rows pgx.Rows
	var err error
	if prefix == "" {
		condition, args := s.boundCondition(repo, maxDepth)
		rows, err = s.pool.Query(ctx,
			`SELECT repo, path, line_start, line_end, level, title, heading_path, inserted_at
			 FROM document_headings
			 WHERE repo = $1
			   AND ($2::int = 0 OR level <= $2)`+condition+`
			 ORDER BY path, line_start`,
			args...,
		)
	} else {
		condition, args := s.boundCondition(repo, escapeLike(prefix), maxDepth)
		rows, err = s.pool.Query(ctx,
			`SELECT repo, path, line_start, line_end, level, title, heading_path, inserted_at
			 FROM document_headings
			 WHERE repo = $1 AND path LIKE $2 || '%' ESCAPE '\'
			   AND ($3::int = 0 OR level <= $3)`+condition+`
			 ORDER BY path, line_start`,
			args...,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("list headings by prefix: %w", err)
	}
	defer rows.Close()

	var out []HeadingRow
	for rows.Next() {
		var h HeadingRow
		if err := rows.Scan(
			&h.Repo, &h.Path, &h.LineStart, &h.LineEnd,
			&h.Level, &h.Title, &h.HeadingPath, &h.InsertedAt,
		); err != nil {
			return nil, fmt.Errorf("scan heading row: %w", err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate heading rows: %w", err)
	}
	return out, nil
}

// UpdateHeadingEmbedding writes the embedding for the claimed heading row
// and clears its claim and attempt counter. The row must still carry the
// claimed heading_path and no embedding: SaveHeadings may have replaced the
// file's rows while the vector was computed, and a vector of the old heading
// text must not land on a new heading at the same line. Empty embedding is
// an error; zero rows affected (row replaced or deleted) is a silent success.
func (s *PgvectorStore) UpdateHeadingEmbedding(ctx context.Context, h PendingHeading, embedding []float32) error {
	if len(embedding) == 0 {
		return fmt.Errorf("update heading embedding: empty embedding")
	}
	return s.inSourceTx(ctx, "update heading embedding", h.Repo, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`UPDATE document_headings
			 SET embedding = $5, claimed_until = NULL, attempts = 0
			 WHERE repo = $1 AND path = $2 AND line_start = $3
			   AND heading_path = $4 AND embedding IS NULL`,
			h.Repo, h.Path, h.LineStart, h.HeadingPath, pgvector.NewVector(embedding),
		); err != nil {
			return fmt.Errorf("update heading embedding: %w", err)
		}
		return nil
	})
}

// ClaimPendingHeadings reserves up to batch pending rows (embedding IS NULL,
// claim free or expired, attempts below HeadingMaxEmbedAttempts), oldest
// first, in one UPDATE ... RETURNING: the reservation is the claimed_until
// column, not a row lock, so it outlives the statement and covers the
// embedding HTTP call. FOR UPDATE SKIP LOCKED in the subquery keeps two
// concurrent claimers from picking the same rows. With pinned sources only
// rows of the bound ones are claimed.
func (s *PgvectorStore) ClaimPendingHeadings(ctx context.Context, batch int) ([]PendingHeading, error) {
	if batch <= 0 {
		return nil, nil
	}
	// A pinned instance whose model is no longer the database's must not
	// embed rows written for the new model.
	if err := s.checkPinnedModel(ctx, s.pool); err != nil {
		return nil, err
	}
	condition, args := s.boundCondition(batch, HeadingClaimTTL.Seconds(), HeadingMaxEmbedAttempts)
	rows, err := s.pool.Query(ctx,
		`UPDATE document_headings h
		 SET claimed_until = now() + make_interval(secs => $2),
		     attempts = h.attempts + 1
		 FROM (
		     SELECT repo, path, line_start
		     FROM document_headings
		     WHERE embedding IS NULL
		       AND attempts < $3
		       AND (claimed_until IS NULL OR claimed_until < now())`+condition+`
		     ORDER BY inserted_at ASC
		     LIMIT $1
		     FOR UPDATE SKIP LOCKED
		 ) c
		 WHERE h.repo = c.repo AND h.path = c.path AND h.line_start = c.line_start
		 RETURNING h.repo, h.path, h.line_start, h.heading_path`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("claim pending headings: %w", err)
	}
	defer rows.Close()

	var pending []PendingHeading
	for rows.Next() {
		var p PendingHeading
		if err := rows.Scan(&p.Repo, &p.Path, &p.LineStart, &p.HeadingPath); err != nil {
			return nil, fmt.Errorf("scan pending heading: %w", err)
		}
		pending = append(pending, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending headings: %w", err)
	}
	return pending, nil
}

// RefundHeadingAttempts decrements attempts of the given rows (not below 0)
// and leaves claimed_until as is, so the rows stay hidden until the claim
// expires and the worker moves on to other rows meanwhile. Rows of a source
// which another instance has rebound since are skipped: the statement reads
// bindings and rows in one snapshot, so it cannot touch the new ones.
func (s *PgvectorStore) RefundHeadingAttempts(ctx context.Context, keys []HeadingKey) error {
	if len(keys) == 0 {
		return nil
	}
	repos := make([]string, len(keys))
	paths := make([]string, len(keys))
	lines := make([]int32, len(keys))
	for i, k := range keys {
		repos[i], paths[i], lines[i] = k.Repo, k.Path, int32(k.LineStart)
	}
	condition, args := s.boundCondition(repos, paths, lines)
	if _, err := s.pool.Exec(ctx,
		`UPDATE document_headings h
		 SET attempts = GREATEST(h.attempts - 1, 0)
		 FROM (
		     SELECT repo, path, line_start
		     FROM unnest($1::text[], $2::text[], $3::int4[]) AS u(repo, path, line_start)
		     WHERE true`+condition+`
		 ) k
		 WHERE h.repo = k.repo AND h.path = k.path AND h.line_start = k.line_start`,
		args...,
	); err != nil {
		return fmt.Errorf("refund heading attempts: %w", err)
	}
	return nil
}

// SaveHeadings replaces all heading rows for (repo, path) atomically.
// DELETE all existing rows then INSERT new ones via pgx.Batch in a single tx.
// Empty headings = delete-only (valid no-op-after-delete) — short-circuited
// to a single DELETE round-trip without opening a tx.
func (s *PgvectorStore) SaveHeadings(ctx context.Context, repo, path string, headings []HeadingRow) error {
	if len(headings) == 0 {
		return s.DeleteHeadingsForPath(ctx, repo, path)
	}
	return s.inSourceTx(ctx, "save headings", repo, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM document_headings WHERE repo = $1 AND path = $2", repo, path); err != nil {
			return fmt.Errorf("delete existing headings: %w", err)
		}
		return insertHeadings(ctx, tx, repo, path, headings)
	})
}

// A single-file save supplies a path. Whole-model publications use the
// path of each heading row.
func insertHeadings(ctx context.Context, tx pgx.Tx, repo, path string, headings []HeadingRow) error {
	if len(headings) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, h := range headings {
		rowPath := path
		if rowPath == "" {
			rowPath = h.Path
		}
		var embArg any
		if len(h.Embedding) > 0 {
			embArg = pgvector.NewVector(h.Embedding)
		} else {
			// NULL — pending row; backfill worker will populate it later.
			embArg = nil
		}
		batch.Queue(
			`INSERT INTO document_headings
			    (repo, path, line_start, line_end, level, title, heading_path, embedding, section_meta)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8,$9)`,
			repo, rowPath, h.LineStart, h.LineEnd, h.Level, h.Title, h.HeadingPath, embArg, h.SectionMeta,
		)
	}
	br := tx.SendBatch(ctx, batch)
	for range headings {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			return fmt.Errorf("insert heading: %w", err)
		}
	}
	if err := br.Close(); err != nil {
		return fmt.Errorf("close save headings batch: %w", err)
	}

	return nil
}

// SearchHeadings returns up to limit hits ranked via Reciprocal Rank Fusion
// (RRF) of vector and FTS candidates. queryVec may be nil — in that case the
// search degrades to FTS-only and degraded=true is returned.
func (s *PgvectorStore) SearchHeadings(ctx context.Context, query string, queryVec []float32, filter SearchFilter, limit int) ([]HeadingResult, bool, error) {
	degraded := len(queryVec) == 0

	// Both candidate legs are capped at 50 rows, below the session
	// hnsw.ef_search (poolEfSearch, set in AfterConnect), and
	// hnsw.iterative_scan keeps the HNSW scan going when the repo filter or
	// embedding IS NOT NULL discards candidates — no per-query override needed.
	var rows pgx.Rows
	var err error
	if degraded {
		// FTS-only path: no vector candidates, score is FTS rank score.
		where, verified, args := s.bound(filter).headingPredicate(query, limit)
		rows, err = s.pool.Query(ctx,
			`WITH fts_candidates AS (
			    SELECT repo, path, line_start,
			           ts_rank_cd(tsv_ru, plainto_tsquery('russian', $1)) +
			           ts_rank_cd(tsv_en, plainto_tsquery('english', $1)) AS fts_score
			    FROM document_headings
			    WHERE (tsv_ru @@ plainto_tsquery('russian', $1)
			        OR tsv_en @@ plainto_tsquery('english', $1))
			      `+where+verified+`
			    ORDER BY fts_score DESC, repo, path, line_start
			    LIMIT 50
			)
			SELECT h.repo, h.path, h.title, h.heading_path,
			       h.level, h.line_start, h.line_end, COALESCE(v.blob_sha, ''), h.section_meta, fc.fts_score
			FROM fts_candidates fc
			JOIN document_headings h
			  ON h.repo = fc.repo AND h.path = fc.path AND h.line_start = fc.line_start
			LEFT JOIN heading_file_versions v ON v.repo = h.repo AND v.path = h.path
			ORDER BY fc.fts_score DESC, h.repo, h.path, h.line_start
			LIMIT $2`,
			args...,
		)
	} else {
		// Hybrid reciprocal rank fusion. The contribution at
		// rank>50 is <0.012; widening cutoff only inflates JOIN cost. k=60 is
		// the canonical RRF constant from Cormack et al. 2009.
		where, verified, args := s.bound(filter).headingPredicate(pgvector.NewVector(queryVec), query, limit)
		nearest := filter.nearestCTEs("document_headings", "repo, path, line_start", " AND embedding IS NOT NULL"+where, verified, "50")
		rows, err = s.pool.Query(ctx,
			`WITH `+nearest+`, vec_candidates AS (
			    SELECT repo, path, line_start,
			           ROW_NUMBER() OVER (ORDER BY distance, repo, path, line_start) AS rank
			    FROM nearest
			),
			fts_candidates AS (
			    SELECT repo, path, line_start,
			           ROW_NUMBER() OVER (
			               ORDER BY ts_rank_cd(tsv_ru, plainto_tsquery('russian', $2)) +
			                        ts_rank_cd(tsv_en, plainto_tsquery('english', $2)) DESC,
			                        repo, path, line_start
			           ) AS rank
			    FROM document_headings
			    WHERE (tsv_ru @@ plainto_tsquery('russian', $2)
			        OR tsv_en @@ plainto_tsquery('english', $2))
			      `+where+verified+`
			    ORDER BY rank
			    LIMIT 50
			),
			rrf_scores AS (
			    SELECT COALESCE(v.repo, f.repo) AS repo,
			           COALESCE(v.path, f.path) AS path,
			           COALESCE(v.line_start, f.line_start) AS line_start,
			           COALESCE(1.0/(60 + v.rank), 0) + COALESCE(1.0/(60 + f.rank), 0) AS score
			    FROM vec_candidates v
			    FULL OUTER JOIN fts_candidates f
			      ON v.repo = f.repo AND v.path = f.path AND v.line_start = f.line_start
			)
			SELECT h.repo, h.path, h.title, h.heading_path,
			       h.level, h.line_start, h.line_end, COALESCE(v.blob_sha, ''), h.section_meta, rs.score
			FROM rrf_scores rs
			JOIN document_headings h
			  ON h.repo = rs.repo AND h.path = rs.path AND h.line_start = rs.line_start
			LEFT JOIN heading_file_versions v ON v.repo = h.repo AND v.path = h.path
			ORDER BY rs.score DESC, h.repo, h.path, h.line_start
			LIMIT $3`,
			args...,
		)
	}
	if err != nil {
		return nil, degraded, fmt.Errorf("search headings: %w", err)
	}
	defer rows.Close()

	var results []HeadingResult
	for rows.Next() {
		var r HeadingResult
		if err := rows.Scan(
			&r.Repo, &r.Path, &r.Title, &r.HeadingPath,
			&r.Level, &r.LineStart, &r.LineEnd, &r.Revision, &r.SectionMeta, &r.Score,
		); err != nil {
			return nil, degraded, fmt.Errorf("scan heading result: %w", err)
		}
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return nil, degraded, fmt.Errorf("iterate heading results: %w", err)
	}
	return results, degraded, nil
}

// Compile-time interface check.
var _ VectorStore = (*PgvectorStore)(nil)

// PendingSectionMetadata identifies legacy Markdown files for bounded repair
// under the existing source-poll lock. NULL is distinct from a checked {}.
func (s *PgvectorStore) PendingSectionMetadata(ctx context.Context, repo string, limit int) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT path FROM chunks WHERE repo=$1 AND section_meta IS NULL AND content_hash IS NOT NULL AND lower(right(path,3))='.md' ORDER BY path LIMIT $2`, repo, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		out[path] = true
	}
	return out, rows.Err()
}
