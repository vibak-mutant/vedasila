-- The catalog of workspaces and their sources. It is kept outside the schema
-- version, so that earlier releases still start and leave it untouched.
CREATE TABLE IF NOT EXISTS catalog_workspaces (
    id             TEXT PRIMARY KEY,
    name           TEXT NOT NULL,
    unnamed        BOOLEAN NOT NULL,
    origin         TEXT NOT NULL CHECK (origin IN ('config', 'ui')),
    position       INTEGER NOT NULL,
    seq            BIGINT GENERATED ALWAYS AS IDENTITY,
    retired        BOOLEAN NOT NULL DEFAULT false,
    author_issuer  TEXT NOT NULL,
    author_subject TEXT NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE IF NOT EXISTS catalog_sources (
    name           TEXT PRIMARY KEY,
    workspace_id   TEXT NOT NULL REFERENCES catalog_workspaces (id),
    origin         TEXT NOT NULL CHECK (origin IN ('config', 'ui')),
    position       INTEGER NOT NULL,
    seq            BIGINT GENERATED ALWAYS AS IDENTITY,
    definition     JSONB NOT NULL,
    retired        BOOLEAN NOT NULL DEFAULT false,
    request_id     TEXT UNIQUE,
    author_issuer  TEXT NOT NULL,
    author_subject TEXT NOT NULL,
    poll_code      TEXT NOT NULL DEFAULT '',
    polled_at      TIMESTAMPTZ,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
