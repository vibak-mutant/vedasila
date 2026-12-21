package indexer

import (
	"context"
	"crypto/sha1" // Git object identity, not a security primitive.
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// HeadingParserVersion changes with heading paths, levels or source ranges.
// This is independent of both Git blob identity and the embedding model.
const HeadingParserVersion = 1

// IsMarkdownPath identifies files with versioned GitLab headings.
func IsMarkdownPath(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".md")
}

// GitLab's raw endpoint reads the branch, not the earlier tree snapshot.
// A newer commit or a truncated response must never certify that snapshot.
func matchesGitBlob(content []byte, id string) bool {
	return id != "" && GitBlobID(content, len(id)) == id
}

// GitBlobID computes a Git blob identity in the source repository's hash format.
func GitBlobID(content []byte, hexLength int) string {
	var digest hash.Hash
	switch hexLength {
	case sha1.Size * 2:
		digest = sha1.New()
	case sha256.Size * 2:
		digest = sha256.New()
	default:
		return ""
	}
	fmt.Fprintf(digest, "blob %d\x00", len(content))
	digest.Write(content)
	return hex.EncodeToString(digest.Sum(nil))
}

// Run inside the regular poll's per-repo lock, after processing source
// changes. Retry incomplete paths on later polls without a one-shot flag.
func (idx *Indexer) refreshHeadings(ctx context.Context, repo RepoConfig, source fileSource, entries []sourcetree.Entry, treePaths []string, tracking map[string]string) error {
	st, ok := idx.store.(store.HeadingVersionStore)
	if !ok {
		return nil
	}
	versions, err := st.HeadingVersions(ctx, repo.Name, HeadingParserVersion, treePaths)
	if err != nil {
		observeHeadingPublicationFailure(repo.Name, err)
		return fmt.Errorf("read heading versions: %s", safeFailureReason(err))
	}
	var pending []sourcetree.Entry
	for _, e := range entries {
		if IsMarkdownPath(e.Path) && e.ID != "" && e.ID == tracking[e.Path] && versions[e.Path] != e.ID {
			pending = append(pending, e)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	metrics.HeadingBackfillPendingRepos.Inc()
	defer metrics.HeadingBackfillPendingRepos.Dec()
	slog.Info("refreshing heading metadata", "repo", repo.Name, "files", len(pending), "parser_version", HeadingParserVersion)
	var failed atomic.Int64
	var group errgroup.Group
	group.SetLimit(fetchConcurrency)
	for _, e := range pending {
		if ctx.Err() != nil {
			break
		}
		group.Go(func() error {
			if err := idx.refreshHeadingFile(ctx, st, repo, source, e); err != nil {
				failed.Add(1)
				slog.Warn("heading refresh deferred", "repo", repo.Name, "path", e.Path, "reason", err)
			}
			return nil // preserve progress on independent files
		})
	}
	_ = group.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	if n := failed.Load(); n > 0 {
		return fmt.Errorf("heading refresh deferred for %d of %d files", n, len(pending))
	}
	slog.Info("heading metadata current", "repo", repo.Name, "files", len(pending), "parser_version", HeadingParserVersion)
	return nil
}

func (idx *Indexer) refreshHeadingFile(ctx context.Context, st store.HeadingVersionStore, repo RepoConfig, source fileSource, e sourcetree.Entry) error {
	content, err := source.readTreeEntry(ctx, repo, e)
	if err != nil {
		return fmt.Errorf("read blob: %s", safeFailureReason(err))
	}
	if !utf8.Valid(content) {
		// Only a matching indexed_empty_files entry proves a previous
		// indexer already treated these exact bytes as non-indexable.
		if err := st.SyncEmptyHeadings(ctx, repo.Name, e.Path, e.ID, HeadingParserVersion); err != nil {
			metrics.SourceHeadingErrors.WithLabelValues(repo.Name, "publish").Inc()
			return fmt.Errorf("confirm non-UTF-8 empty file: %s", safeFailureReason(err))
		}
		return nil
	}
	rows, err := buildHeadingRows(repo.Name, e.Path, string(content))
	if err != nil {
		return errors.New("parse headings failed")
	}
	if err := st.SyncHeadings(ctx, repo.Name, e.Path, e.ID, HeadingParserVersion, rows); err != nil {
		metrics.SourceHeadingErrors.WithLabelValues(repo.Name, "publish").Inc()
		return fmt.Errorf("publish headings: %s", safeFailureReason(err))
	}
	return nil
}
