package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
)

// AtlasDocumentStore retains the exact rendered Markdown of the published
// Atlas generation. Chunks may overlap or omit text and cannot reconstruct it.
type AtlasDocumentStore interface {
	ReplaceAtlasDocuments(context.Context, string, []Document, []HeadingRow, string, map[string]string) error
	EnsureAtlasDocuments(context.Context, string, string, string, map[string]string) error
	LoadAtlasDocuments(context.Context, string, string) (string, map[string]string, error)
}

type atlasDocuments struct {
	source, generation string
	documents          map[string]string
}

func validateAtlasDocuments(docs []Document, source string, rendered map[string]string) error {
	if source == "" || len(rendered) == 0 {
		return errors.New("empty Atlas document snapshot")
	}
	paths := make(map[string]struct{}, len(rendered))
	for _, doc := range docs {
		if _, ok := rendered[doc.Path]; !ok {
			return errors.New("Atlas render differs from the indexed paths")
		}
		paths[doc.Path] = struct{}{}
	}
	if len(paths) != len(rendered) {
		return errors.New("Atlas render differs from the indexed paths")
	}
	return nil
}

func (s *PgvectorStore) ReplaceAtlasDocuments(ctx context.Context, repo string, docs []Document, headings []HeadingRow, source string, rendered map[string]string) error {
	if err := validateAtlasDocuments(docs, source, rendered); err != nil {
		return err
	}
	return s.replaceAtlas(ctx, repo, docs, headings, source, rendered)
}

// EnsureAtlasDocuments backfills a matching generation indexed before the
// complete renders were stored. The caller holds the repository poll lock.
func (s *PgvectorStore) EnsureAtlasDocuments(ctx context.Context, repo, source, revision string, rendered map[string]string) error {
	if source == "" || revision == "" || len(rendered) == 0 {
		return errors.New("empty Atlas document snapshot")
	}
	return s.inSourceTx(ctx, "backfill Atlas documents", repo, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `WITH indexed AS (
		SELECT min(hash) AS generation FROM chunks WHERE repo=$1
		HAVING min(hash)=max(hash) AND split_part(min(hash), '@', 1)=$3
		AND count(DISTINCT path)=$4 AND bool_and(path=ANY($5::text[]))
		AND NOT EXISTS (SELECT 1 FROM indexed_empty_files WHERE repo=$1)
	)
	INSERT INTO atlas_documents (repo, source, generation, document_count, documents)
	SELECT $1, $2, generation, $4, $6 FROM indexed
	ON CONFLICT (repo) DO UPDATE SET source=EXCLUDED.source, generation=EXCLUDED.generation,
		document_count=EXCLUDED.document_count, documents=EXCLUDED.documents
	WHERE (atlas_documents.source, atlas_documents.generation) IS DISTINCT FROM (EXCLUDED.source, EXCLUDED.generation)`,
			repo, source, revision, len(rendered), slices.Collect(maps.Keys(rendered)), rendered); err != nil {
			return fmt.Errorf("backfill Atlas documents: %w", err)
		}
		return nil
	})
}

// LoadAtlasDocuments validates the generation in one MVCC snapshot. An old
// replica can still publish chunks without updating the rendered documents.
func (s *PgvectorStore) LoadAtlasDocuments(ctx context.Context, repo, source string) (string, map[string]string, error) {
	var generation string
	var rendered map[string]string
	err := s.pool.QueryRow(ctx, `SELECT a.generation, a.documents FROM atlas_documents a
		WHERE a.repo=$1 AND a.source=$2
		AND (SELECT count(DISTINCT c.path) FROM chunks c WHERE c.repo=$1 AND c.hash=a.generation)=a.document_count
		AND NOT EXISTS (SELECT 1 FROM chunks c WHERE c.repo=$1 AND c.hash<>a.generation)
		AND NOT EXISTS (SELECT 1 FROM indexed_empty_files WHERE repo=$1)`, repo, source).Scan(&generation, &rendered)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("read Atlas documents: %w", err)
	}
	return TrackingVersion(generation), rendered, nil
}

func (s *MemoryStore) ReplaceAtlasDocuments(ctx context.Context, repo string, docs []Document, headings []HeadingRow, source string, rendered map[string]string) error {
	if err := validateAtlasDocuments(docs, source, rendered); err != nil {
		return err
	}
	return s.replaceAtlas(ctx, repo, docs, source, rendered)
}

func (s *MemoryStore) EnsureAtlasDocuments(ctx context.Context, repo, source, revision string, rendered map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if generation := s.atlasGeneration(repo, rendered); generation != "" && TrackingVersion(generation) == revision {
		s.atlasDocuments[repo] = atlasDocuments{source, generation, maps.Clone(rendered)}
	}
	return nil
}

func (s *MemoryStore) LoadAtlasDocuments(ctx context.Context, repo, source string) (string, map[string]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	snapshot, ok := s.atlasDocuments[repo]
	if !ok || snapshot.source != source || s.atlasGeneration(repo, snapshot.documents) != snapshot.generation {
		return "", nil, nil
	}
	return TrackingVersion(snapshot.generation), maps.Clone(snapshot.documents), nil
}

// atlasGeneration is called while holding s.mu.
func (s *MemoryStore) atlasGeneration(repo string, rendered map[string]string) string {
	if len(s.emptyFiles[repo]) > 0 {
		return ""
	}
	var generation string
	paths := make(map[string]struct{}, len(rendered))
	for _, doc := range s.docs {
		if doc.Repo != repo {
			continue
		}
		if generation == "" {
			generation = doc.Hash
		}
		if _, ok := rendered[doc.Path]; !ok || doc.Hash == "" || doc.Hash != generation {
			return ""
		}
		paths[doc.Path] = struct{}{}
	}
	if len(paths) != len(rendered) {
		return ""
	}
	return generation
}
