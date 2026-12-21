-- Only for empty installations. To roll back the application, use the
-- previous binary and leave the schema and all indexed data in place.
DO $$
BEGIN
    PERFORM pg_advisory_xact_lock(7170914, hashtext('migrations'));
    SET LOCAL lock_timeout = '30s';
    LOCK TABLE vedasila_schema_migrations IN ACCESS EXCLUSIVE MODE;
    IF (SELECT max(version) FROM vedasila_schema_migrations) IS DISTINCT FROM 1 THEN
        RAISE EXCEPTION 'expected initial schema';
    END IF;

    LOCK TABLE atlas_documents, source_poll_receipts, source_poll_state,
        git_chunk_stage, indexed_empty_files, heading_file_versions,
        document_headings, embedding_cache_meta, chunk_embeddings, chunks
        IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT FROM atlas_documents) OR EXISTS (SELECT FROM source_poll_receipts)
        OR EXISTS (SELECT FROM source_poll_state) OR EXISTS (SELECT FROM git_chunk_stage)
        OR EXISTS (SELECT FROM indexed_empty_files) OR EXISTS (SELECT FROM heading_file_versions)
        OR EXISTS (SELECT FROM document_headings) OR EXISTS (SELECT FROM embedding_cache_meta)
        OR EXISTS (SELECT FROM chunk_embeddings) OR EXISTS (SELECT FROM chunks) THEN
        RAISE EXCEPTION 'refusing to remove a populated installation';
    END IF;

    DROP TABLE atlas_documents, source_poll_receipts, source_poll_state,
        git_chunk_stage, indexed_empty_files, heading_file_versions,
        document_headings, embedding_cache_meta, chunk_embeddings, chunks,
        vedasila_schema_migrations;
    DROP FUNCTION invalidate_heading_version();
    -- The vector extension may also serve unrelated schemas.
END $$;
