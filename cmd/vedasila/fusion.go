package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/fusion"
	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/reranker"
	"github.com/vibak-mutant/vedasila/internal/sectionmeta"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// Search modes exposed to the caller.
const (
	modeFast                = "fast"     // hybrid chunk search only — what the server did before fusion
	modeAccurate            = "accurate" // chunk search + rerank + heading index, merged with RRF
	searchRerankUnavailable = "_Note: reranking was unavailable, results are ranked by the base hybrid search._"

	// minLegCut keeps the merge meaningful when a caller asks for very few
	// results: fusing top-1 lists would just be a three-way vote on one item.
	minLegCut = 5

	// rerankTextLimit caps how much of a chunk is sent to the cross-encoder.
	rerankTextLimit = 1500

	// fastOverfetch multiplies the requested result count in fast mode so that
	// collapsing fragments to documents still yields k of them.
	fastOverfetch = 4

	// searchDeadline bounds a whole search request end to end, on both the MCP
	// and the REST entry point. Neither transport imposes one of its own.
	searchDeadline = 30 * time.Second
)

// fusionSearcher merges three independent rankings of the same corpus:
//
//  1. hybrid chunk search  (pgvector HNSW + FTS)
//  2. the same candidates re-ordered by a cross-encoder
//  3. the section-heading index (its own hybrid vector+FTS ranking)
//
// An unavailable reranker or heading index leaves the remaining rankings usable.
type fusionSearcher struct {
	emb         *embedder.Embedder
	st          store.VectorStore
	rr          *reranker.Failover // nil when reranking is disabled or unconfigured
	pool        int                // chunk candidates pulled before fusion
	headingPool int                // heading candidates pulled before fusion
	legCut      int                // candidates per leg entering the merge; 0 = use k (see perLegCut)
	// Only set on the request-local copy used by anonymous search.
	refreshPublicVersions func() store.SearchVersions
}

// docKey identifies a document across repositories: a search without a repo
// filter spans several repos, and README.md in two of them are two documents.
func docKey(repo, path string) string { return repo + "\x00" + path }

// ErrChunkSearch means the primary index query failed, including a failed
// full-text lookup when no query vector was available.
var ErrChunkSearch = errors.New("chunk search failed")

// fusionResult is one document in the merged ranking.
type fusionResult struct {
	SectionMeta *sectionmeta.Meta
	Revision    string
	Repo        string
	Path        string
	Text        string
	Score       float64
	Source      string // "chunk", "heading" — where the text came from
}

// searchStats records what actually happened, for logging and metrics.
type searchStats struct {
	FTSReason     string // Nonempty when the search used only the full-text index.
	Mode          string
	Chunks        int
	Headings      int
	RerankOK      bool
	RerankSkipped string // reason when reranking did not run
	RerankBackend string // gpu, cpu, or none — empty when the leg did not run
	HeadingsOK    bool
	// HeadingsDegraded means the heading leg ran without its vector half.
	HeadingsDegraded bool
	Elapsed          time.Duration
}

// rerankEnabled reports whether the reranking leg is available at all.
func (f *fusionSearcher) rerankEnabled() bool {
	return f != nil && f.rr != nil && f.rr.Configured()
}

// Search runs the requested mode and returns at most k documents.
//
// Every leg except the primary chunk search is best-effort: if the heading
// index or the reranker fails, the corresponding list is simply absent from
// the fusion. The caller never sees an error for those. GPU rerank has a CPU
// standby: a GPU blink fails over silently and is not treated as a dropped
// leg. Only when both backends fail does the search lose the rerank signal.
func (f *fusionSearcher) Search(ctx context.Context, query string, k int, filter store.SearchFilter, mode string) ([]fusionResult, searchStats, error) {
	return f.searchWithFallback(ctx, query, k, filter, mode, sectionmeta.Intent{})
}

// Only MCP document searches apply section intent to the ranking.
func (f *fusionSearcher) searchDocuments(ctx context.Context, query string, k int, filter store.SearchFilter, mode string) ([]fusionResult, searchStats, error) {
	return f.searchWithFallback(ctx, query, k, filter, mode, sectionmeta.Question(query))
}

func (f *fusionSearcher) searchWithFallback(ctx context.Context, query string, k int, filter store.SearchFilter, mode string, intent sectionmeta.Intent) ([]fusionResult, searchStats, error) {
	if repos := filter.SearchRepos(); repos != nil && len(repos) == 0 {
		return nil, searchStats{Mode: mode}, nil
	}
	started := time.Now()
	// Reserve time for PostgreSQL even when transient errors trigger backoff.
	budget := 4 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)*3/4)
	}
	embedCtx, cancel := context.WithTimeout(ctx, budget)
	vec, err := f.emb.EmbedQuery(embedCtx, query)
	timedOut := errors.Is(embedCtx.Err(), context.DeadlineExceeded)
	cancel()
	if ctx.Err() != nil {
		return nil, searchStats{Mode: mode}, ctx.Err()
	}
	if !timedOut && err == nil && validQueryVector(f.emb, vec) {
		out, stats, err := f.searchWithIntent(ctx, query, vec, k, filter, mode, intent)
		stats.Elapsed = time.Since(started)
		return out, stats, err
	}
	stats := searchStats{Mode: mode, FTSReason: "embedding_error"}
	if embedder.IsRateLimited(err) {
		stats.FTSReason = "embedding_rate_limited"
	} else if timedOut {
		stats.FTSReason = "embedding_timeout"
	}
	lexical := f.st.SearchFullText
	limit := k
	if intent.Active() {
		lexical = f.st.SearchFullTextSections
		limit = k * fastOverfetch
	}
	rows, err := lexical(ctx, query, limit, filter)
	stats.Elapsed = time.Since(started)
	stats.Chunks = len(rows)
	if err != nil {
		return nil, stats, fmt.Errorf("%w: full-text search: %w", ErrChunkSearch, err)
	}
	return chunksToResults(preferSections(rows, intent, chunkMetadata), k), stats, nil
}

func validQueryVector(emb *embedder.Embedder, vec []float32) bool {
	return len(vec) > 0 && (emb.Dim() == 0 || len(vec) == emb.Dim())
}

// searchWithVector is Search minus the embedding step, split out so the
// merging logic can be tested without a live embedding service.
func (f *fusionSearcher) searchWithVector(ctx context.Context, query string, vec []float32, k int, repos []string, mode string) ([]fusionResult, searchStats, error) {
	return f.searchWithIntent(ctx, query, vec, k, store.SearchFilter{Repos: repos}, mode, sectionmeta.Intent{})
}
func (f *fusionSearcher) searchWithIntent(ctx context.Context, query string, vec []float32, k int, filter store.SearchFilter, mode string, intent sectionmeta.Intent) ([]fusionResult, searchStats, error) {
	started := time.Now()
	stats := searchStats{Mode: mode}

	// Fast mode returns the hybrid ranking directly.
	if mode == modeFast || !f.rerankEnabled() {
		if mode != modeFast {
			stats.Mode = modeFast
			stats.RerankSkipped = "reranker disabled"
		}
		// Ask for more fragments than requested documents: several fragments
		// of the same file routinely occupy the top of the ranking, and a
		// caller asking for k results wants k distinct documents, not k
		// excerpts from two of them.
		chunks, err := f.st.Search(ctx, vec, k*fastOverfetch, filter, query)
		if err != nil {
			return nil, stats, fmt.Errorf("%w: %w", ErrChunkSearch, err)
		}
		stats.Chunks = len(chunks)
		stats.Elapsed = time.Since(started)
		return chunksToResults(preferSections(chunks, intent, chunkMetadata), k), stats, nil
	}

	// Accurate mode. Chunk search and heading search hit different indexes and
	// are independent, so they run concurrently.
	var (
		wg           sync.WaitGroup
		chunks       []store.SearchResult
		chunkErr     error
		headings     []store.HeadingResult
		headDegraded bool
		headErr      error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		chunks, chunkErr = f.st.Search(ctx, vec, f.pool, filter, query)
	}()
	go func() {
		defer wg.Done()
		headings, headDegraded, headErr = f.st.SearchHeadings(ctx, query, vec, filter, f.headingPool)
	}()
	wg.Wait()
	// The sources can change during retrieval. Check the latest snapshot
	// before sending any excerpts to the cross-encoder.
	if f.refreshPublicVersions != nil {
		current := f.refreshPublicVersions()
		chunks = slices.DeleteFunc(chunks, func(row store.SearchResult) bool {
			return !current.Allows(row.Repo, row.Path, store.TrackingVersion(row.Hash))
		})
		headings = slices.DeleteFunc(headings, func(row store.HeadingResult) bool {
			return !current.Allows(row.Repo, row.Path, row.Revision)
		})
	}

	// The chunk leg is the only mandatory one.
	if chunkErr != nil {
		return nil, stats, fmt.Errorf("%w: %w", ErrChunkSearch, chunkErr)
	}
	stats.Chunks = len(chunks)

	// A caller who dropped the search, such as a reader who types on, says
	// nothing about the health of a ranking leg.
	dropped := errors.Is(ctx.Err(), context.Canceled)
	if headErr != nil {
		if !dropped {
			slog.Warn("fusion: heading search failed, continuing without it", "reason", lookupFailure(headErr))
			metrics.FusionLegFailures.WithLabelValues("headings").Inc()
		}
		headings = nil
	}
	stats.HeadingsOK = headErr == nil
	stats.Headings = len(headings)
	// degraded means the heading index answered from full-text only because its
	// vector side was unavailable. The search still returns results, so without
	// this counter monitoring would show all-green while a third of the signal
	// quietly lost half its recall.
	//
	// Today this cannot fire: the store reports degraded only for an empty
	// query vector, and we always have one by this point. It is wired up
	// because the flag is part of the store contract — if that contract ever
	// starts using it, the loss must not be invisible.
	stats.HeadingsDegraded = headDegraded
	if headDegraded {
		slog.Warn("fusion: heading index answered in degraded mode (full-text only)")
		metrics.FusionLegFailures.WithLabelValues("headings_degraded").Inc()
	}

	// An empty chunk result does not mean an empty answer: the heading index is
	// an independent signal and may well have found the document.
	headings = preferSections(headings, intent, headingMetadata)
	if len(chunks) == 0 {
		out := make([]fusionResult, 0, k)
		seen := make(map[string]bool, k)
		for _, h := range headings {
			if len(out) >= k {
				break
			}
			key := docKey(h.Repo, h.Path)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, fusionResult{
				Repo: h.Repo, Path: h.Path, Text: h.HeadingPath, SectionMeta: headingFacts(h),
				Score: h.Score, Source: "heading", Revision: h.Revision,
			})
		}
		stats.Elapsed = time.Since(started)
		return out, stats, nil
	}

	// Leg 1: chunk order as returned by the hybrid search.
	byKey := make(map[string]store.SearchResult, len(chunks))
	chunkOrder := make([]string, 0, len(chunks))
	for _, c := range preferSections(chunks, intent, chunkMetadata) {
		key := docKey(c.Repo, c.Path)
		if _, seen := byKey[key]; !seen {
			byKey[key] = c
			chunkOrder = append(chunkOrder, key)
		}
	}

	// Prefix chunks with their document paths to give the cross-encoder context.
	// Limit the text sent to the model to keep request sizes predictable.
	var rerankOrder []string
	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.Path + "\n" + truncateRunes(c.Text, rerankTextLimit)
	}
	var maySend func() bool
	if f.refreshPublicVersions != nil {
		maySend = func() bool {
			current := f.refreshPublicVersions()
			return !slices.ContainsFunc(chunks, func(row store.SearchResult) bool {
				return !current.Allows(row.Repo, row.Path, store.TrackingVersion(row.Hash))
			})
		}
	}
	// Each backend applies its own timeout. Wrapping both in one deadline
	// would let a GPU timeout leave the CPU call with nothing left on the clock.
	rankStarted := time.Now()
	ranked, backend, rankErr := f.rr.RankWithGuard(ctx, query, texts, maySend)
	revoked := errors.Is(rankErr, reranker.ErrCandidateRevoked)
	dropped = errors.Is(ctx.Err(), context.Canceled)
	if !revoked && !dropped {
		stats.RerankBackend = backend
		metrics.FusionRerankBackend.WithLabelValues(backend).Inc()
	}
	switch {
	case revoked:
		stats.RerankSkipped = "candidate verification changed"
	case dropped && rankErr != nil:
		stats.RerankSkipped = "search dropped"
	case rankErr != nil || backend == reranker.BackendNone:
		slog.Warn("fusion: rerank failed, continuing without it", "reason", lookupFailure(rankErr), "backend", backend)
		metrics.FusionLegFailures.WithLabelValues("rerank").Inc()
		stats.RerankSkipped = "rerank error"
	default:
		metrics.FusionRerankDuration.WithLabelValues(backend).Observe(time.Since(rankStarted).Seconds())
		stats.RerankOK = true
		if backend == reranker.BackendCPU {
			slog.Info("fusion: rerank served by CPU fallback", "elapsed", time.Since(rankStarted))
		}
		ranked = preferSections(ranked, intent, func(r reranker.RankedIndex) sectionmeta.Meta {
			if r.Index < 0 || r.Index >= len(chunks) {
				return sectionmeta.Meta{}
			}
			return chunkMetadata(chunks[r.Index])
		})
		seen := make(map[string]struct{}, len(ranked))
		for _, r := range ranked {
			if r.Index < 0 || r.Index >= len(chunks) {
				continue
			}
			p := docKey(chunks[r.Index].Repo, chunks[r.Index].Path)
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			// The first ranked passage for this file supplies its evidence.
			byKey[p] = chunks[r.Index]
			rerankOrder = append(rerankOrder, p)
		}
	}

	// Leg 3: heading index. Its rows carry no chunk text, so a document that
	// only this leg found is surfaced with its heading path as the snippet.
	// Chunk and heading rows use the same repository-relative path.
	headingOrder := make([]string, 0, len(headings))
	headingByKey := make(map[string]store.HeadingResult, len(headings))
	for _, h := range headings {
		key := docKey(h.Repo, h.Path)
		if _, ok := headingByKey[key]; ok {
			continue
		}
		headingOrder = append(headingOrder, key)
		headingByKey[key] = h
	}

	// Truncate each list before merging so its long tail cannot outweigh
	// documents ranked highly by several signals.
	cut := f.perLegCut(k)
	lists := [][]string{truncateList(chunkOrder, cut)}
	if len(rerankOrder) > 0 {
		lists = append(lists, truncateList(rerankOrder, cut))
	}
	if len(headingOrder) > 0 {
		lists = append(lists, truncateList(headingOrder, cut))
	}
	merged := fusion.RRF(lists, fusion.DefaultK, nil)

	out := make([]fusionResult, 0, k)
	for _, m := range merged {
		if len(out) >= k {
			break
		}
		if c, ok := byKey[m.Key]; ok {
			out = append(out, fusionResult{
				Repo: c.Repo, Path: c.Path, Text: c.Text, SectionMeta: c.SectionMeta,
				Score: m.Score, Source: "chunk", Revision: store.TrackingVersion(c.Hash),
			})
			continue
		}
		if h, ok := headingByKey[m.Key]; ok {
			out = append(out, fusionResult{
				Repo: h.Repo, Path: h.Path, Text: h.HeadingPath, SectionMeta: headingFacts(h),
				Score: m.Score, Source: "heading", Revision: h.Revision,
			})
		}
	}

	stats.Elapsed = time.Since(started)
	return out, stats, nil
}

// perLegCut is how many candidates of each leg take part in the merge.
// The default is the requested result count, subject to a minimum.
func (f *fusionSearcher) perLegCut(k int) int {
	cut := k
	if f.legCut > 0 {
		cut = f.legCut
	}
	if cut < minLegCut {
		cut = minLegCut
	}
	return cut
}

// truncateRunes limits the length without splitting a UTF-8 character.
func truncateRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func truncateList(list []string, n int) []string {
	if len(list) <= n {
		return list
	}
	return list[:n]
}

func chunksToResults(chunks []store.SearchResult, k int) []fusionResult {
	out := make([]fusionResult, 0, k)
	seen := make(map[string]struct{}, k)
	for _, c := range chunks {
		key := docKey(c.Repo, c.Path)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, fusionResult{
			Repo: c.Repo, Path: c.Path, Text: c.Text, SectionMeta: c.SectionMeta,
			Score: float64(c.Score), Source: "chunk", Revision: store.TrackingVersion(c.Hash),
		})
		if len(out) >= k {
			break
		}
	}
	return out
}
