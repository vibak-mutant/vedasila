package store

import "context"

// FileRevision is the single-path equivalent of GetTracking. Reading one
// Git document should not aggregate every chunk in the corpus.
func (s *PgvectorStore) FileRevision(ctx context.Context, repo, path string) (string, error) {
	var hash string
	err := s.pool.QueryRow(ctx, `
		SELECT CASE WHEN count(*) = 1 THEN min(hash) ELSE '' END FROM (
			SELECT DISTINCT hash FROM chunks WHERE repo=$1 AND path=$2 AND hash <> ''
			UNION ALL
			SELECT blob_sha FROM indexed_empty_files WHERE repo=$1 AND path=$2
		) versions`, repo, path).Scan(&hash)
	return TrackingVersion(hash), err
}
