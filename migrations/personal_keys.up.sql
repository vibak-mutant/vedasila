-- Applied only when personal access keys are switched on. It is not recorded in
-- vedasila_schema_migrations: earlier releases refuse to start with a version
-- they do not know, and this additive table must not stand in the way of a
-- rollback. Every statement can be repeated.
CREATE TABLE IF NOT EXISTS personal_access_keys (
    id           TEXT PRIMARY KEY CHECK (id ~ '^[0-9a-f]{16}$'),
    issuer       TEXT NOT NULL CHECK (issuer <> ''),
    subject      TEXT NOT NULL CHECK (subject <> ''),
    name         TEXT NOT NULL CHECK (name <> ''),
    -- SHA-256 of the whole key. The key itself is never stored.
    digest       BYTEA NOT NULL CHECK (octet_length(digest) = 32),
    scopes       TEXT[] NOT NULL CHECK (cardinality(scopes) > 0 AND scopes <@ ARRAY['search', 'read', 'edit', 'workspace_create', 'workspace_delete']),
    -- The form which asked for the key. It makes one at most.
    request_id   TEXT NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL,
    expires_at   TIMESTAMPTZ NOT NULL,
    last_used_at TIMESTAMPTZ,
    revoked_at   TIMESTAMPTZ,
    UNIQUE (issuer, subject, request_id),
    -- Hours, because the length of a day depends on the time zone.
    CONSTRAINT personal_access_keys_lifetime_check CHECK (
        expires_at = TIMESTAMPTZ '0001-01-01 00:00:00+00'
        OR (expires_at > created_at AND expires_at <= created_at + interval '8760 hours')
    )
);

-- Tables of earlier releases refuse the workspace scope. Replace their constraint
-- once: a further start finds the new one and leaves the table alone. The keys
-- in the table keep their scopes.
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT FROM pg_constraint
        WHERE conrelid = 'personal_access_keys'::regclass
          AND conname = 'personal_access_keys_scopes_check'
          AND pg_get_constraintdef(oid) LIKE '%''workspace_delete''%'
    ) THEN
        ALTER TABLE personal_access_keys
            DROP CONSTRAINT IF EXISTS personal_access_keys_scopes_check,
            ADD CONSTRAINT personal_access_keys_scopes_check
                CHECK (cardinality(scopes) > 0 AND scopes <@ ARRAY['search', 'read', 'edit', 'workspace_create', 'workspace_delete']);
    END IF;
END
$$;

-- Install the new lifetime constraint before removing the original unnamed one.
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT FROM pg_constraint
        WHERE conrelid = 'personal_access_keys'::regclass
          AND conname = 'personal_access_keys_lifetime_check'
    ) THEN
        ALTER TABLE personal_access_keys
            ADD CONSTRAINT personal_access_keys_lifetime_check CHECK (
                expires_at = TIMESTAMPTZ '0001-01-01 00:00:00+00'
                OR (expires_at > created_at AND expires_at <= created_at + interval '8760 hours')
            );
        ALTER TABLE personal_access_keys
            DROP CONSTRAINT IF EXISTS personal_access_keys_check;
    END IF;
END
$$;
