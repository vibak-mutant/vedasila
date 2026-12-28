-- Whose data the index of a source holds. The table has no schema version, so
-- that earlier releases still start. They ignore it.
CREATE TABLE source_bindings (
    repo        TEXT PRIMARY KEY,
    workspace   TEXT NOT NULL, -- empty: indexed without Workspaces
    kind        TEXT NOT NULL,
    branch      TEXT NOT NULL,
    client_root TEXT NOT NULL,
    remote_id   TEXT NOT NULL, -- of an API source: digest of its address and credential
    remote_url  TEXT NOT NULL, -- normalized Git address without a user
    selection   TEXT NOT NULL, -- fingerprint of path, extensions and exclusions
    lease_until TIMESTAMPTZ NOT NULL
);
