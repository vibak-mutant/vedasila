-- The engine renders {{dimension}} from EMBEDDING_DIM and runs this file in one transaction.
CREATE TABLE IF NOT EXISTS vedasila_schema_migrations (
    version integer PRIMARY KEY CHECK (version > 0),
    applied_at timestamptz NOT NULL DEFAULT now()
);

CREATE EXTENSION IF NOT EXISTS vector;

-- If embedding dimension changed, recreate chunks (and wipe the cache).
-- Read the declared dimension from pg_catalog (atttypmod) instead of probing
-- a row — pgvector encodes the dimension directly in atttypmod, so the check
-- works correctly even when the table is empty.
DO $$
DECLARE
    typmod int;
BEGIN
    SELECT atttypmod INTO typmod
    FROM pg_attribute
    WHERE attrelid = 'chunks'::regclass
      AND attname  = 'embedding';
    IF typmod IS NOT NULL AND typmod > 0 AND typmod != {{dimension}} THEN
        DROP TABLE chunks;
    END IF;
EXCEPTION WHEN undefined_table THEN NULL;
END $$;

DO $$
DECLARE
    typmod int;
BEGIN
    SELECT atttypmod INTO typmod
    FROM pg_attribute
    WHERE attrelid = 'chunk_embeddings'::regclass
      AND attname  = 'embedding';
    IF typmod IS NOT NULL AND typmod > 0 AND typmod != {{dimension}} THEN
        DROP TABLE chunk_embeddings;
    END IF;
EXCEPTION WHEN undefined_table THEN NULL;
END $$;

-- If embedding dimension changed, recreate document_headings (mirrors chunks pattern).
DO $$
DECLARE
    typmod int;
BEGIN
    SELECT atttypmod INTO typmod
    FROM pg_attribute
    WHERE attrelid = 'document_headings'::regclass
      AND attname  = 'embedding';
    IF typmod IS NOT NULL AND typmod > 0 AND typmod != {{dimension}} THEN
        DROP TABLE document_headings;
    END IF;
EXCEPTION WHEN undefined_table THEN NULL;
END $$;

CREATE TABLE IF NOT EXISTS chunks (
    id           BIGSERIAL PRIMARY KEY,
    repo         TEXT NOT NULL DEFAULT '',
    path         TEXT NOT NULL,
    filename     TEXT NOT NULL,
    hash         TEXT NOT NULL DEFAULT '',
    text         TEXT NOT NULL,
    embed_text   TEXT,
    embedding    vector({{dimension}}) NOT NULL,
    content_hash BYTEA
);

ALTER TABLE chunks ADD COLUMN IF NOT EXISTS content_hash BYTEA;
ALTER TABLE chunks ADD COLUMN IF NOT EXISTS embed_text TEXT;
ALTER TABLE chunks ADD COLUMN IF NOT EXISTS section_meta JSONB;
CREATE INDEX IF NOT EXISTS idx_chunks_missing_section_meta ON chunks(repo,path)
  WHERE section_meta IS NULL AND content_hash IS NOT NULL AND lower(right(path,3))='.md';

CREATE INDEX IF NOT EXISTS idx_chunks_embedding
    ON chunks USING hnsw (embedding vector_cosine_ops)
    WITH (m = 32, ef_construction = 200);

CREATE INDEX IF NOT EXISTS idx_chunks_path
    ON chunks (path);

CREATE INDEX IF NOT EXISTS idx_chunks_repo
    ON chunks (repo);

CREATE INDEX IF NOT EXISTS idx_chunks_content_hash
    ON chunks (content_hash);

-- Idempotency for chunk inserts. Without it, every reindex of an
-- unchanged document (notably Atlas — its hash flips on real model
-- changes, but each generation of N chunks gets re-inserted alongside
-- the previous one until DeleteExceptHash catches up) duplicates rows.
-- The unique key matches what Insert collides on: same repo, same file,
-- same generation hash, same chunk text. New generations (different
-- hash) coexist as before; DeleteExceptHash still cleans them up.
-- Created with IF NOT EXISTS so re-running migrations is a no-op.
-- Before upgrading a legacy index, check for duplicate non-null keys
-- (repo, path, hash, content_hash). Duplicates prevent index creation.
CREATE UNIQUE INDEX IF NOT EXISTS idx_chunks_unique
    ON chunks (repo, path, hash, content_hash);

-- Multi-language full-text search. Combines english and russian
-- stemmers so the same query matches documents in either language, over
-- coalesce(embed_text, text): the enriched embedding text, or the original
-- text for rows written before embed_text existed. Stored as a generated
-- column so ranking (ts_rank_cd) reads it instead of recomputing the
-- tsvector for every match. Adding the column rewrites chunks once.
ALTER TABLE chunks ADD COLUMN IF NOT EXISTS fts tsvector GENERATED ALWAYS AS (
    to_tsvector('english', coalesce(embed_text, text)) || to_tsvector('russian', coalesce(embed_text, text))
) STORED;

CREATE INDEX IF NOT EXISTS idx_chunks_fts ON chunks USING gin (fts);

-- Superseded expression indexes.
DROP INDEX IF EXISTS idx_chunks_fts_embed;
DROP INDEX IF EXISTS idx_chunks_fts_multi;

-- Drop the legacy 'simple' FTS column and index if present.
DO $$ BEGIN
    ALTER TABLE chunks DROP COLUMN tsv CASCADE;
EXCEPTION WHEN undefined_column THEN NULL;
END $$;

-- Chunk-level embedding cache. Deduplicates embedding calls across
-- identical chunks (both inside one file after small edits and across
-- files with copy-pasted boilerplate). Keyed by sha256(chunk text) plus
-- model+dim so a model change auto-invalidates the cache.
CREATE TABLE IF NOT EXISTS chunk_embeddings (
    content_hash BYTEA PRIMARY KEY,
    embedding    vector({{dimension}}) NOT NULL,
    model        TEXT NOT NULL,
    dim          INT NOT NULL,
    refcount     INT NOT NULL DEFAULT 0,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- GC lookup: find orphans (refcount<=0) that have been idle long enough.
CREATE INDEX IF NOT EXISTS idx_chunk_embeddings_gc
    ON chunk_embeddings (last_used_at)
    WHERE refcount <= 0;

-- Single-row metadata table for cache invalidation on model/dim change.
CREATE TABLE IF NOT EXISTS embedding_cache_meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

-- ----- document_headings (heading-level index) -----
-- Heading-level index for fast section search/browse/TOC. Populated by the
-- indexer at parse time; embeddings are filled asynchronously by a backfill
-- worker (column is nullable). The heading index uses a smaller HNSW
-- connectivity parameter than the chunk index.
CREATE TABLE IF NOT EXISTS document_headings (
    repo         TEXT NOT NULL,
    path         TEXT NOT NULL,
    line_start   INT NOT NULL,
    line_end     INT NOT NULL,
    level        INT NOT NULL,
    title        TEXT NOT NULL,
    heading_path TEXT NOT NULL,
    embedding    vector({{dimension}}),
    inserted_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    tsv_ru       tsvector GENERATED ALWAYS AS (
        setweight(to_tsvector('russian', coalesce(title, '')), 'A') ||
        setweight(to_tsvector('russian', coalesce(heading_path, '')), 'B')
    ) STORED,
    tsv_en       tsvector GENERATED ALWAYS AS (
        setweight(to_tsvector('english', coalesce(title, '')), 'A') ||
        setweight(to_tsvector('english', coalesce(heading_path, '')), 'B')
    ) STORED,
    PRIMARY KEY (repo, path, line_start),
    CHECK (line_end > line_start),
    CHECK (level BETWEEN 1 AND 6)
);

CREATE INDEX IF NOT EXISTS idx_document_headings_repo_path
    ON document_headings (repo, path);

CREATE INDEX IF NOT EXISTS idx_document_headings_tsv_ru
    ON document_headings USING gin (tsv_ru);

CREATE INDEX IF NOT EXISTS idx_document_headings_tsv_en
    ON document_headings USING gin (tsv_en);

CREATE INDEX IF NOT EXISTS idx_document_headings_embedding
    ON document_headings USING hnsw (embedding vector_cosine_ops)
    WITH (m = 16, ef_construction = 128);

-- Partial index for the async backfill worker (SELECT ... FOR UPDATE SKIP LOCKED
-- WHERE embedding IS NULL). Empty in steady state.
CREATE INDEX IF NOT EXISTS idx_document_headings_pending
    ON document_headings (repo, path, line_start)
    WHERE embedding IS NULL;

-- Explicit claim for the async embedding worker: ClaimPendingHeadings sets
-- claimed_until = now() + TTL and increments attempts in one UPDATE, so two
-- workers never embed the same row and a row that keeps failing stops being
-- handed out after HeadingMaxEmbedAttempts.
ALTER TABLE document_headings ADD COLUMN IF NOT EXISTS section_meta JSONB;
ALTER TABLE document_headings ADD COLUMN IF NOT EXISTS claimed_until TIMESTAMPTZ;
ALTER TABLE document_headings ADD COLUMN IF NOT EXISTS attempts INT NOT NULL DEFAULT 0;

-- Independent from chunk tracking. Also marks documents with zero headings.
CREATE TABLE IF NOT EXISTS heading_file_versions (
    repo           TEXT NOT NULL,
    path           TEXT NOT NULL,
    blob_sha       TEXT NOT NULL,
    parser_version INT NOT NULL,
    heading_count  INT NOT NULL CHECK (heading_count >= 0),
    checked_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (repo, path)
);

-- Pre-versioning pods still use DELETE + INSERT without the repo lock.
-- Invalidate on structural writes, independent of transaction start time.
-- Embedding/claim updates do not fire this trigger. SyncHeadings writes
-- its new marker after all structural changes in the same transaction.
CREATE OR REPLACE FUNCTION invalidate_heading_version() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        DELETE FROM heading_file_versions WHERE repo = OLD.repo AND path = OLD.path;
    END IF;
    IF TG_OP = 'INSERT' OR (TG_OP = 'UPDATE' AND (NEW.repo, NEW.path) IS DISTINCT FROM (OLD.repo, OLD.path)) THEN
        DELETE FROM heading_file_versions WHERE repo = NEW.repo AND path = NEW.path;
    END IF;
    RETURN NULL;
END $$;

CREATE OR REPLACE TRIGGER invalidate_heading_version
    AFTER INSERT OR DELETE OR UPDATE OF repo, path, line_start, line_end, level, title, heading_path
    ON document_headings FOR EACH ROW EXECUTE FUNCTION invalidate_heading_version();

-- Tracking for files that produced no chunks (empty, whitespace-only or not
-- UTF-8). GetTracking unions it with chunks.hash so such a file is not
-- refetched from GitLab on every poll and its stale chunks are removed.
CREATE TABLE IF NOT EXISTS indexed_empty_files (
    repo       TEXT NOT NULL,
    path       TEXT NOT NULL,
    blob_sha   TEXT NOT NULL,
    indexed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (repo, path)
);

-- Unpublished Git batches are disposable and never queried by readers.
-- A model switch need not alter this table's dimension. Publication casts
-- to chunks.embedding after checking the pinned model and row count.
CREATE UNLOGGED TABLE IF NOT EXISTS git_chunk_stage (
    repo         TEXT NOT NULL,
    path         TEXT NOT NULL,
    filename     TEXT NOT NULL,
    hash         TEXT NOT NULL,
    text         TEXT NOT NULL,
    embed_text   TEXT NOT NULL,
    embedding    vector NOT NULL,
    content_hash BYTEA NOT NULL,
    section_meta JSONB,
    PRIMARY KEY (repo, path, hash, content_hash)
);

-- Successful source polls are tracked independently of index generations.
CREATE TABLE IF NOT EXISTS source_poll_state (
    repo         TEXT PRIMARY KEY,
    fingerprint  TEXT NOT NULL,
    last_success TIMESTAMPTZ NOT NULL,
    last_change  TIMESTAMPTZ,
    documents    INT NOT NULL CHECK (documents >= 0)
);

-- Commit receipts disambiguate a poll if its connection loses the reply.
CREATE TABLE IF NOT EXISTS source_poll_receipts (
    attempt_id   TEXT PRIMARY KEY,
    confirmed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);

CREATE INDEX IF NOT EXISTS idx_source_poll_receipts_confirmed_at
    ON source_poll_receipts (confirmed_at);

-- Exact Atlas reads use the complete render of the published generation.
CREATE TABLE IF NOT EXISTS atlas_documents (
    repo           TEXT PRIMARY KEY,
    source         TEXT NOT NULL,
    generation     TEXT NOT NULL,
    document_count INTEGER NOT NULL CHECK (document_count > 0),
    documents      JSONB NOT NULL
);

INSERT INTO vedasila_schema_migrations (version) VALUES (1) ON CONFLICT DO NOTHING;
