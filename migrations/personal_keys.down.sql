-- Not needed to roll back the application: earlier releases ignore the table and
-- refuse the keys. Run it by hand to give up personal access keys for good.
DO $$
BEGIN
    PERFORM pg_advisory_xact_lock(7170914, hashtext('migrations'));
    SET LOCAL lock_timeout = '30s';
    LOCK TABLE personal_access_keys IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT FROM personal_access_keys WHERE revoked_at IS NULL AND (expires_at = TIMESTAMPTZ '0001-01-01 00:00:00+00' OR expires_at > now())) THEN
        RAISE EXCEPTION 'refusing to remove active personal access keys';
    END IF;
    DROP TABLE personal_access_keys;
END $$;
