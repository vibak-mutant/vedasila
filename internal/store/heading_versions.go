package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// HeadingVersions also repairs interrupted legacy deletes, even when the
// old writer never created a marker. Only paths absent from the current
// Git tree and both tracking tables qualify. The caller holds the repo lock.
func (s *PgvectorStore) HeadingVersions(ctx context.Context, repo string, parserVersion int, treePaths []string) (map[string]string, error) {
	const orphan = ` WHERE f.repo = $1
		AND NOT (f.path = ANY($2::text[]))
		AND NOT EXISTS (SELECT FROM chunks c WHERE c.repo = f.repo AND c.path = f.path)
		AND NOT EXISTS (SELECT FROM indexed_empty_files e WHERE e.repo = f.repo AND e.path = f.path)`
	var changed bool
	if err := s.inSourceTx(ctx, "retire orphan headings", repo, func(tx pgx.Tx) error {
		headings, err := tx.Exec(ctx, "DELETE FROM document_headings f"+orphan, repo, treePaths)
		if err != nil {
			return fmt.Errorf("%w: retire orphan headings: %w", ErrHeadingPublication, err)
		}
		versions, err := tx.Exec(ctx, "DELETE FROM heading_file_versions f"+orphan, repo, treePaths)
		if err != nil {
			return fmt.Errorf("%w: retire orphan versions: %w", ErrHeadingPublication, err)
		}
		changed = headings.RowsAffected() > 0 || versions.RowsAffected() > 0
		return nil
	}); err != nil {
		return nil, markHeadingCommitError(err, changed)
	}

	// The trigger invalidates markers on structural writes even if an
	// earlier transaction commits last with the same number of headings.
	rows, err := s.pool.Query(ctx, `
		SELECT v.path, v.blob_sha
		FROM heading_file_versions v
		LEFT JOIN document_headings h USING (repo, path)
		WHERE v.repo = $1 AND v.parser_version = $2
		GROUP BY v.repo, v.path
		HAVING count(h.line_start) = v.heading_count`, repo, parserVersion)
	if err != nil {
		return nil, fmt.Errorf("query heading versions: %w", err)
	}
	defer rows.Close()
	versions := make(map[string]string)
	for rows.Next() {
		var path, blobSHA string
		if err := rows.Scan(&path, &blobSHA); err != nil {
			return nil, fmt.Errorf("scan heading version: %w", err)
		}
		versions[path] = blobSHA
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate heading versions: %w", err)
	}
	return versions, nil
}

// SyncHeadings publishes parser output and its completion marker together.
// The caller holds the Git repo lock. Check the published generation
// again in this transaction so a stale result or an interrupted generation
// swap cannot be marked current. No chunk or embedding-cache writes.
func (s *PgvectorStore) SyncHeadings(ctx context.Context, repo, path, blobSHA string, parserVersion int, headings []HeadingRow) error {
	return s.syncHeadings(ctx, repo, path, blobSHA, parserVersion, headings, false)
}

// SyncEmptyHeadings records zero headings only for a verified empty source.
func (s *PgvectorStore) SyncEmptyHeadings(ctx context.Context, repo, path, blobSHA string, parserVersion int) error {
	return s.syncHeadings(ctx, repo, path, blobSHA, parserVersion, nil, true)
}

func (s *PgvectorStore) syncHeadings(ctx context.Context, repo, path, blobSHA string, parserVersion int, headings []HeadingRow, requireEmpty bool) error {
	return s.inSourceTx(ctx, "sync headings", repo, func(tx pgx.Tx) error {
		var current bool
		if err := tx.QueryRow(ctx, `
			SELECT count(*) = 1 AND split_part(min(hash), '@', 1) = $3
			       AND (NOT $4 OR bool_and(is_empty))
			FROM (
				SELECT DISTINCT hash, false AS is_empty FROM chunks WHERE repo = $1 AND path = $2
				UNION ALL
				SELECT blob_sha, true FROM indexed_empty_files WHERE repo = $1 AND path = $2
			) versions`, repo, path, blobSHA, requireEmpty).Scan(&current); err != nil {
			return fmt.Errorf("check heading source version: %w", err)
		}
		if !current || blobSHA == "" {
			return errors.New("heading source generation no longer current")
		}

		return mergeGitHeadings(ctx, tx, repo, path, blobSHA, parserVersion, headings)
	})
}

// mergeGitHeadings runs after the calling transaction has published or
// verified the corresponding chunks or empty-file marker.
func mergeGitHeadings(ctx context.Context, tx pgx.Tx, repo, path, blobSHA string, parserVersion int, headings []HeadingRow) error {
	starts, ends, levels := make([]int, len(headings)), make([]int, len(headings)), make([]int, len(headings))
	titles, paths := make([]string, len(headings)), make([]string, len(headings))
	metadata := make([]string, len(headings))
	for i, h := range headings {
		b, err := json.Marshal(h.SectionMeta)
		if err != nil {
			return err
		}
		metadata[i] = string(b)
		starts[i], ends[i], levels[i] = h.LineStart, h.LineEnd, h.Level
		titles[i], paths[i] = h.Title, h.HeadingPath
	}
	// Keep existing rows, claims and vectors for the same key and
	// heading_path. A changed range alone needs no new embedding.
	if _, err := tx.Exec(ctx, `
		DELETE FROM document_headings
		WHERE repo = $1 AND path = $2 AND NOT (line_start = ANY($3::int[]))`,
		repo, path, starts); err != nil {
		return fmt.Errorf("delete obsolete headings: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO document_headings AS h (repo, path, line_start, line_end, level, title, heading_path,section_meta)
		SELECT $1,$2,u.start_line,u.end_line,u.level,u.title,u.path,nullif(u.meta,'null')::jsonb FROM unnest($3::int[], $4::int[], $5::int[], $6::text[], $7::text[], $8::text[]) AS u(start_line,end_line,level,title,path,meta)
		ON CONFLICT (repo, path, line_start) DO UPDATE SET
			line_end = excluded.line_end, level = excluded.level,
			title = excluded.title, heading_path = excluded.heading_path,section_meta=excluded.section_meta,
			embedding = CASE WHEN h.heading_path = excluded.heading_path THEN h.embedding END,
			claimed_until = CASE WHEN h.heading_path = excluded.heading_path THEN h.claimed_until END,
			attempts = CASE WHEN h.heading_path = excluded.heading_path THEN h.attempts ELSE 0 END,
			inserted_at = now()
		WHERE (h.line_end, h.level, h.title, h.heading_path,h.section_meta)
		   IS DISTINCT FROM (excluded.line_end, excluded.level, excluded.title, excluded.heading_path,excluded.section_meta)`,
		repo, path, starts, ends, levels, titles, paths, metadata); err != nil {
		return fmt.Errorf("merge headings: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO heading_file_versions (repo, path, blob_sha, parser_version, heading_count)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (repo, path) DO UPDATE SET
			blob_sha = excluded.blob_sha, parser_version = excluded.parser_version,
			heading_count = excluded.heading_count, checked_at = now()`,
		repo, path, blobSHA, parserVersion, len(headings)); err != nil {
		return fmt.Errorf("record heading version: %w", err)
	}
	return nil
}
