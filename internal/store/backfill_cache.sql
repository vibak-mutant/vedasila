-- One-shot backfill for the chunk embedding cache.
--
-- After the chunk_embeddings table is introduced (see migrate.go), existing
-- chunks sit with content_hash = NULL. This script:
--
--   1. Fills chunks.content_hash with sha256(text) in small batches.
--      All batches share a transaction. Pause writers for this backfill.
--      (Historical: hashes original `text`. The current indexer
--      keys the cache on sha256(embed_text). Do not re-run this script on a
--      corpus that already has embed_text populated.)
--   2. Populates chunk_embeddings by grouping existing chunks on content_hash,
--      reusing the vectors already stored in chunks.embedding (no Ollama call).
--   3. Records the current embedding model/dim so subsequent starts don't
--      trigger the model-change TRUNCATE path.
--
-- The embedding model name and dimension are passed as psql variables, e.g.:
--
--   psql -U postgres -d vedasila \
--       -v model="'qwen3-embedding:0.6b'" \
--       -v dim=1024 \
--       -f internal/store/backfill_cache.sql
--
-- A repeat run updates cache timestamps even when the counts stay the same.

\timing on
\set ON_ERROR_STOP on

BEGIN;

-- Step 1: fill content_hash for rows missing it. PostgreSQL 17 provides
-- sha256() without pgcrypto. Row locks are held until the final commit.
DO $$
DECLARE
    batch_size CONSTANT int := 5000;
    updated int;
BEGIN
    LOOP
        UPDATE chunks
        SET content_hash = sha256(convert_to(text, 'UTF8'))
        WHERE ctid IN (
            SELECT ctid FROM chunks WHERE content_hash IS NULL LIMIT batch_size
        );
        GET DIAGNOSTICS updated = ROW_COUNT;
        EXIT WHEN updated = 0;
        RAISE NOTICE 'backfill chunks.content_hash: +% rows', updated;
        PERFORM pg_sleep(0.05);
    END LOOP;
END $$;

-- Step 2: populate chunk_embeddings from existing data. Identical chunk texts
-- share one cache row; refcount tracks how many chunks reference it.
-- ON CONFLICT merges re-runs cleanly: refcount gets recomputed from scratch.
INSERT INTO chunk_embeddings (content_hash, embedding, model, dim, refcount, created_at, last_used_at)
SELECT
    content_hash,
    (array_agg(embedding ORDER BY id))[1] AS embedding,
    :model,
    :dim,
    COUNT(*)::int AS refcount,
    now(),
    now()
FROM chunks
WHERE content_hash IS NOT NULL
GROUP BY content_hash
ON CONFLICT (content_hash) DO UPDATE
    SET refcount = EXCLUDED.refcount,
        last_used_at = now();

-- Step 3: record the embedding parameters so the next startup does not
-- TRUNCATE the freshly populated cache.
INSERT INTO embedding_cache_meta (key, value)
VALUES ('model', :model), ('dim', :dim::text)
ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value;

-- Verification prints totals and aborts the transaction on a mismatch.
DO $$
DECLARE
    chunks_total bigint;
    chunks_with_hash bigint;
    cache_rows bigint;
    cache_sum_refcount bigint;
BEGIN
    SELECT COUNT(*) INTO chunks_total FROM chunks;
    SELECT COUNT(*) INTO chunks_with_hash FROM chunks WHERE content_hash IS NOT NULL;
    SELECT COUNT(*), COALESCE(SUM(refcount), 0) INTO cache_rows, cache_sum_refcount FROM chunk_embeddings;
    RAISE NOTICE 'verify: chunks_total=%, chunks_with_hash=%, cache_rows=%, sum(refcount)=%',
        chunks_total, chunks_with_hash, cache_rows, cache_sum_refcount;
    IF chunks_total <> chunks_with_hash THEN
        RAISE EXCEPTION 'backfill incomplete: % chunks still have NULL content_hash',
            chunks_total - chunks_with_hash;
    END IF;
    IF chunks_total <> cache_sum_refcount THEN
        RAISE EXCEPTION 'refcount mismatch: sum(refcount)=% but chunks_total=%',
            cache_sum_refcount, chunks_total;
    END IF;
END $$;

COMMIT;
