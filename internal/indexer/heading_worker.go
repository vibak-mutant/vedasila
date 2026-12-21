package indexer

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// Heading worker tuning constants.
//
// The worker is a single goroutine that periodically claims a small batch of
// pending heading rows (embedding IS NULL), embeds them, and writes back the
// vectors. Concurrency inside one batch matches the existing per-repo
// embedConcurrency=3 used by the main indexer to keep Ollama load uniform.
const (
	headingWorkerInitialInterval  = 5 * time.Second
	headingWorkerMaxInterval      = 60 * time.Second
	headingWorkerBatchSize        = 32
	headingWorkerEmbedConcurrency = 3

	// headingTextLimit caps the heading_path string before embedding. Heading
	// paths concatenate ancestor titles ("# Foo / ## Bar / ### Baz") and stay
	// well under this limit in practice — the cap is a safety net against
	// pathological inputs.
	headingTextLimit = 4096

	// headingWorkerCacheRepoLabel is a synthetic repo label used when the
	// worker reuses the chunk_embeddings cache via embedWithCache. Cache
	// rows are keyed by content hash, not by repo, so the label only affects
	// per-repo Prometheus counters (mcp_kb_embedding_cache_hits_total et al.)
	// which we deliberately separate from regular indexing traffic.
	headingWorkerCacheRepoLabel = "_heading_worker"
)

// HeadingWorker fills pending heading_embeddings asynchronously.
//
// It runs as a single goroutine started by main(). Each tick it claims a
// small batch via ClaimPendingHeadings, embeds the heading embed text
// (document title + heading_path when enrichment is on) through the
// indexer's embedder and the chunk_embeddings cache, and persists the vectors
// via UpdateHeadingEmbedding. A claim reserves the rows for
// store.HeadingClaimTTL (claimed_until column), so two pods never embed the
// same row; a row gets store.HeadingMaxEmbedAttempts claims, after which it
// is reported by mcp_kb_heading_embed_exhausted instead of being retried.
//
// On consecutive batch failures the interval grows exponentially
// (5s → 10s → 30s → 60s) and resets to 5s on the next success.
type HeadingWorker struct {
	store store.VectorStore
	idx   *Indexer
}

// NewHeadingWorker wires the worker to its dependencies. Embedding goes
// through idx (its embedder and embedding cache).
func NewHeadingWorker(st store.VectorStore, idx *Indexer) *HeadingWorker {
	return &HeadingWorker{store: st, idx: idx}
}

// Start runs the worker loop until ctx is cancelled. It blocks the caller
// goroutine — typical usage is `go worker.Start(ctx)`.
func (w *HeadingWorker) Start(ctx context.Context) {
	interval := headingWorkerInitialInterval
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			slog.Info("heading worker shutting down")
			return
		case <-timer.C:
			n, err := w.processBatch(ctx)
			if err != nil {
				// Don't spam logs on graceful cancellation.
				if ctx.Err() != nil {
					slog.Info("heading worker shutting down")
					return
				}
				interval = nextBackoff(interval)
				slog.Warn("heading worker batch failed",
					"error", safeFailureReason(err),
					"next_interval", interval,
				)
			} else {
				if interval != headingWorkerInitialInterval {
					slog.Info("heading worker recovered, resetting interval",
						"written", n,
					)
				}
				interval = headingWorkerInitialInterval
			}
			timer.Reset(interval)
		}
	}
}

// nextBackoff steps the polling interval up the failure ladder
// 5s → 10s → 30s → 60s. The cap is headingWorkerMaxInterval; once reached
// we keep retrying at that rate until the next success resets us back to 5s.
func nextBackoff(current time.Duration) time.Duration {
	switch {
	case current < 10*time.Second:
		return 10 * time.Second
	case current < 30*time.Second:
		return 30 * time.Second
	default:
		return headingWorkerMaxInterval
	}
}

// embed runs embedWithCache and checks that one vector came back per input.
func (w *HeadingWorker) embed(ctx context.Context, chunks []chunk) ([][]float32, error) {
	vectors, err := w.idx.embedWithCache(ctx, headingWorkerCacheRepoLabel, chunks)
	if err != nil {
		return nil, err
	}
	if len(vectors) != len(chunks) {
		return nil, fmt.Errorf("embedder returned %d vectors for %d rows", len(vectors), len(chunks))
	}
	return vectors, nil
}

// embedRowByRow embeds each row on its own after the embedder rejected the
// whole batch. Rejected rows get a nil vector (attempt stays consumed). If
// the backend itself fails midway, the attempts of that row and of every row
// not tried yet are refunded and an error is returned together with the
// vectors obtained so far (nil for the rest).
func (w *HeadingWorker) embedRowByRow(ctx context.Context, rows []store.PendingHeading, chunks []chunk) ([][]float32, error) {
	vectors := make([][]float32, len(rows))
	for i := range rows {
		v, err := w.embed(ctx, chunks[i:i+1])
		if err == nil {
			vectors[i] = v[0]
			continue
		}
		if embedder.IsBackendFailure(err) {
			w.refundAttempts(rows[i:])
			return vectors, fmt.Errorf("embed heading row: %w", err)
		}
		// vectors[i] stays nil: the write loop counts the failure.
		slog.Warn("heading rejected by embedder",
			"repo", rows[i].Repo,
			"path", rows[i].Path,
			"line", rows[i].LineStart,
			"error", safeFailureReason(err),
		)
	}
	return vectors, nil
}

// refundAttempts returns the attempts consumed by claiming rows. Background
// context: it must run even when the batch failed because ctx was cancelled.
func (w *HeadingWorker) refundAttempts(rows []store.PendingHeading) {
	keys := make([]store.HeadingKey, len(rows))
	for i, r := range rows {
		keys[i] = r.HeadingKey
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := w.store.RefundHeadingAttempts(ctx, keys); err != nil {
		slog.Warn("refund heading attempts failed", "rows", len(keys), "error", safeFailureReason(err))
	}
}

// truncateAtRuneBoundary returns text capped at limit bytes, walking back to
// the last valid UTF-8 rune start so multibyte chars (Cyrillic, emoji) aren't
// split mid-byte. Returns text unchanged when len(text) <= limit.
func truncateAtRuneBoundary(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

// processBatch claims up to headingWorkerBatchSize pending heading rows,
// embeds them via the indexer's embedWithCache (which reuses the chunk
// embedding cache so duplicate heading_paths hit the cache), and writes
// vectors back via UpdateHeadingEmbedding.
//
// Embedding failures are split by cause (embedder.IsBackendFailure):
//   - backend failure (transport, 429, 5xx, timeout): nothing is wrong with
//     the rows, so their claim attempts are refunded and an error is
//     returned (the worker backs off);
//   - anything else (a 4xx rejecting the content, malformed response): the
//     batch is re-embedded row by row so one rejected heading does not fail
//     its neighbours; rejected rows keep their consumed attempt and are
//     retried after the claim expires until HeadingMaxEmbedAttempts.
//
// Returns the number of rows whose UPDATE succeeded plus an error if the
// batch as a whole failed (claim or backend). Per-row failures are not
// returned — they are logged and counted via HeadingEmbedFailures, which
// counts every row that did not get an embedding this tick (including rows
// whose vectors were in the cache when the backend failed).
func (w *HeadingWorker) processBatch(ctx context.Context) (int, error) {
	start := time.Now()
	defer func() {
		metrics.HeadingWorkerBatchDuration.Observe(time.Since(start).Seconds())
	}()

	rows, err := w.store.ClaimPendingHeadings(ctx, headingWorkerBatchSize)
	if err != nil {
		return 0, fmt.Errorf("claim pending headings: %w", err)
	}
	if len(rows) == 0 {
		return 0, nil
	}

	// Build a chunk slice so we can reuse embedWithCache and benefit from
	// the chunk_embeddings cache on duplicate heading_path values (very
	// common: "# Overview", "## Configuration", "## Troubleshooting", etc.).
	enrich := w.idx != nil && w.idx.ContextualEnrichment
	chunks := make([]chunk, len(rows))
	for i, r := range rows {
		text := r.HeadingPath
		if enrich {
			text = EnrichHeading(r.Path, r.HeadingPath)
		}
		text = truncateAtRuneBoundary(text, headingTextLimit)
		chunks[i] = chunk{
			text:        r.HeadingPath,
			embedText:   text,
			path:        r.Path,
			contentHash: sha256.Sum256([]byte(text)),
		}
		if enrich && text != r.HeadingPath {
			metrics.ChunksEnriched.WithLabelValues(r.Repo, "heading").Inc()
		}
	}

	vectors, err := w.embed(ctx, chunks)
	if err != nil {
		if embedder.IsBackendFailure(err) {
			for _, r := range rows {
				metrics.HeadingEmbedFailures.WithLabelValues(r.Repo).Inc()
			}
			// The rows are not at fault: give the attempts back so an outage
			// cannot exhaust the budget. The claim stays until it expires, so
			// the next ticks move on to other rows meanwhile.
			w.refundAttempts(rows)
			return 0, fmt.Errorf("embed heading batch: %w", err)
		}
		slog.Warn("heading batch rejected by embedder, retrying row by row", "rows", len(rows), "error", safeFailureReason(err))
	}
	var splitErr error
	if err != nil {
		// Vectors obtained before a backend failure in the split pass are
		// still written below; splitErr is returned after that.
		vectors, splitErr = w.embedRowByRow(ctx, rows, chunks)
	}

	// errgroup is used purely for its SetLimit() concurrency cap; we never
	// return errors from g.Go because per-row UPDATE failures are benign
	// races (handled by HeadingEmbedFailures + slog.Warn). gctx is identical
	// to ctx in practice but we use it for the inner UPDATE so a future
	// change that returns errors gets correct cancellation semantics.
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(headingWorkerEmbedConcurrency)
	var written atomic.Int64
	for i := range rows {
		g.Go(func() error {
			if vectors[i] == nil {
				// No vector for this row (rejected by the embedder in the
				// row-by-row pass). Leave the row pending, count the failure.
				metrics.HeadingEmbedFailures.WithLabelValues(rows[i].Repo).Inc()
				return nil
			}
			if err := w.store.UpdateHeadingEmbedding(gctx, rows[i], vectors[i]); err != nil {
				// The PG store swallows the SaveHeadings race (returns nil for
				// 0 rows affected), so any error reaching here is a real
				// driver/connection/SQL fault that ops needs to see.
				slog.Warn("heading embedding update failed",
					"repo", rows[i].Repo,
					"path", rows[i].Path,
					"line", rows[i].LineStart,
					"error", safeFailureReason(err),
				)
				metrics.HeadingEmbedFailures.WithLabelValues(rows[i].Repo).Inc()
				return nil
			}
			written.Add(1)
			return nil
		})
	}
	// errgroup.Wait will only ever return nil here — none of the per-row
	// goroutines propagate errors (failures are logged and counted instead).
	// We still check err to keep static analyzers happy.
	if err := g.Wait(); err != nil {
		return int(written.Load()), err
	}
	return int(written.Load()), splitErr
}
