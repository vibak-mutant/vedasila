package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// GitGeneration describes a whole file, independently of which batches
// succeeded. Chunks is the number of distinct embedding inputs. Zero is
// an explicit empty-file publication. ParserVersion is zero for non-Markdown.
type GitGeneration struct {
	Path          string
	Hash          string
	Chunks        int
	ParserVersion int
	Headings      []HeadingRow
}

func (f GitGeneration) validate() error {
	blob, run, ok := strings.Cut(f.Hash, GenerationSeparator)
	if f.Path == "" || !ok || blob == "" || run == "" || f.Chunks < 0 {
		return errors.New("invalid Git file generation")
	}
	return nil
}

// StageGitBatch is intentionally separate from Insert. Older readers and
// maintenance queries see only committed files, even after a process crash.
func (s *PgvectorStore) StageGitBatch(ctx context.Context, repo string, docs []Document) error {
	return s.inModelTx(ctx, "stage Git batch", func(tx pgx.Tx) error {
		if err := s.checkBinding(ctx, tx, repo); err != nil {
			return err
		}
		return tx.SendBatch(ctx, chunkBatch("git_chunk_stage", repo, docs)).Close()
	})
}

// DiscardGitStage never touches published chunks or their cache references.
func (s *PgvectorStore) DiscardGitStage(ctx context.Context, repo, run string) error {
	return s.inSourceTx(ctx, "discard Git stage", repo, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM git_chunk_stage
			WHERE repo=$1 AND ($2='' OR split_part(hash,'@',2)=$2)`, repo, run)
		return err
	})
}

// PublishGitFile consumes the staged generation in a single transaction.
// The indexer holds the repo lock. Model reset takes the exclusive counterpart
// of the shared migration lock, so the model cannot change after validation.
func (s *PgvectorStore) PublishGitFile(ctx context.Context, repo string, file GitGeneration) error {
	if err := file.validate(); err != nil {
		return err
	}
	blob := TrackingVersion(file.Hash)
	err := s.inModelTx(ctx, "publish Git file", func(tx pgx.Tx) error {
		if err := s.checkBinding(ctx, tx, repo); err != nil {
			return err
		}
		if err := swapGitChunks(ctx, tx, repo, file); err != nil {
			return err
		}
		if file.Chunks == 0 {
			if _, err := tx.Exec(ctx, `INSERT INTO indexed_empty_files (repo,path,blob_sha) VALUES ($1,$2,$3)
				ON CONFLICT (repo,path) DO UPDATE SET blob_sha=excluded.blob_sha,indexed_at=now()`, repo, file.Path, blob); err != nil {
				return fmt.Errorf("record empty file: %w", err)
			}
		} else if _, err := tx.Exec(ctx, `DELETE FROM indexed_empty_files WHERE repo=$1 AND path=$2`, repo, file.Path); err != nil {
			return fmt.Errorf("delete empty file marker: %w", err)
		}
		if file.ParserVersion > 0 {
			if err := mergeGitHeadings(ctx, tx, repo, file.Path, blob, file.ParserVersion, file.Headings); err != nil {
				return fmt.Errorf("%w: %w", ErrHeadingPublication, err)
			}
		}
		return nil
	})
	return markHeadingCommitError(err, file.ParserVersion > 0)
}

// Move the vectors entirely inside PostgreSQL. Aggregate both sides before
// locking cache rows in global hash order. A shared passage has net delta zero.
func swapGitChunks(ctx context.Context, tx pgx.Tx, repo string, file GitGeneration) error {
	var published int
	err := tx.QueryRow(ctx, `
		WITH staged AS (
			DELETE FROM git_chunk_stage WHERE repo=$1 AND path=$2 AND hash=$3
			RETURNING repo,path,filename,hash,text,embed_text,embedding,content_hash,section_meta
		), inserted AS (
			INSERT INTO chunks (repo,path,filename,hash,text,embed_text,embedding,content_hash,section_meta)
			SELECT * FROM staged RETURNING content_hash
		), removed AS (
			DELETE FROM chunks WHERE repo=$1 AND path=$2 RETURNING content_hash
		), deltas AS (
			SELECT content_hash, sum(delta)::int AS delta FROM (
				SELECT content_hash,1 AS delta FROM inserted
				UNION ALL
				SELECT content_hash,-1 FROM removed
			) changes GROUP BY content_hash HAVING sum(delta)<>0
		), locked AS (
			SELECT e.content_hash,d.delta FROM chunk_embeddings e JOIN deltas d USING (content_hash)
			ORDER BY e.content_hash FOR UPDATE OF e
		), adjusted AS (
			UPDATE chunk_embeddings e SET refcount=e.refcount+l.delta,last_used_at=now()
			FROM locked l WHERE e.content_hash=l.content_hash
		)
		SELECT count(*) FROM inserted`, repo, file.Path, file.Hash).Scan(&published)
	if err != nil {
		return fmt.Errorf("swap Git chunks: %w", err)
	}
	if published != file.Chunks {
		return fmt.Errorf("incomplete Git generation: got %d chunks, expected %d", published, file.Chunks)
	}
	return nil
}

type gitFileKey struct{ path, hash string }

// StageGitBatch mirrors the staging table's unique key.
func (s *MemoryStore) StageGitBatch(ctx context.Context, repo string, docs []Document) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.gitStage[repo] == nil {
		s.gitStage[repo] = make(map[gitFileKey]map[ContentHash]Document)
	}
	for _, d := range docs {
		key := gitFileKey{d.Path, d.Hash}
		if s.gitStage[repo][key] == nil {
			s.gitStage[repo][key] = make(map[ContentHash]Document)
		}
		s.gitStage[repo][key][d.ContentHash] = d
	}
	return nil
}

// DiscardGitStage removes failed or abandoned batches.
func (s *MemoryStore) DiscardGitStage(ctx context.Context, repo, run string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	for key := range s.gitStage[repo] {
		if run == "" || strings.HasSuffix(key.hash, GenerationSeparator+run) {
			delete(s.gitStage[repo], key)
		}
	}
	if len(s.gitStage[repo]) == 0 {
		delete(s.gitStage, repo)
	}
	return nil
}

// PublishGitFile changes all reader-visible state under one lock. The memory
// backend has no separate heading index.
func (s *MemoryStore) PublishGitFile(ctx context.Context, repo string, file GitGeneration) error {
	if err := file.validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	key := gitFileKey{file.Path, file.Hash}
	docs := s.gitStage[repo][key]
	if len(docs) != file.Chunks {
		return fmt.Errorf("incomplete Git generation: got %d chunks, expected %d", len(docs), file.Chunks)
	}
	s.deleteWhere(func(d Document) bool { return d.Repo == repo && d.Path == file.Path })
	s.deleteEmptyMarker(repo, file.Path)
	if file.Chunks == 0 {
		if s.emptyFiles[repo] == nil {
			s.emptyFiles[repo] = make(map[string]string)
		}
		s.emptyFiles[repo][file.Path] = TrackingVersion(file.Hash)
	}
	for _, d := range docs {
		s.insertLocked(repo, []Document{d})
	}
	delete(s.gitStage[repo], key)
	return nil
}
