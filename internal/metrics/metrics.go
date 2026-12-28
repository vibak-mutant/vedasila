package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	dto "github.com/prometheus/client_model/go"
)

var (
	// @metric description Duration in seconds of an embedding call including retries.
	// @metric calculation Observe elapsed time from entry to return of the embedder retry loop.
	// @label pool Configured embedder pool, typically index, search or default.
	// @label status Final embedding outcome after retries: ok, error or cancelled by the caller.
	EmbedRequestDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "mcp_kb_embed_request_duration_seconds",
			Help:    "Duration of embed requests sent to Ollama.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 20, 30, 60, 120},
		},
		[]string{"pool", "status"},
	)

	// @metric description Concurrent embedding calls currently executing.
	// @metric calculation Increment on entry to the embedder retry loop and decrement when it returns.
	// @label pool Configured embedder pool, typically index, search or default.
	EmbedInflight = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "mcp_kb_embed_inflight",
			Help: "Current number of in-flight embed requests per pool.",
		},
		[]string{"pool"},
	)

	// @metric description Resolved backends of the headless embedding service.
	// @metric calculation Set to the number of endpoints installed after a DNS lookup.
	// @label pool Configured embedder pool, typically index, search or default.
	EmbedEndpoints = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "mcp_kb_embed_endpoints",
			Help: "Number of resolved Ollama endpoints per pool.",
		},
		[]string{"pool"},
	)

	// @metric description Completed Git chunk indexing batches by outcome.
	// @metric calculation Increment once after inserting a batch, or once on embedding or insertion failure.
	// @label repo Source name from the configured REPOS_CONFIG list.
	// @label status Result of the indexing batch: success or error.
	IndexBatchesTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mcp_kb_index_batches_total",
			Help: "Total embed batches processed during indexing.",
		},
		[]string{"repo", "status"},
	)

	// @metric description Git chunks processed by successful batch insert operations.
	// @metric calculation Add the size of each successful batch after insertion, before file generation promotion.
	// @label repo Source name from the configured REPOS_CONFIG list.
	IndexChunksTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mcp_kb_index_chunks_total",
			Help: "Total chunks successfully indexed.",
		},
		[]string{"repo"},
	)

	// ChunksEnriched counts texts that were embedded with a contextual
	// prefix (CONTEXTUAL_ENRICHMENT=true): the embed text differs from the
	// original text.
	//   - Unit: texts (count), per embedded text, not per batch.
	//   - kind="chunk": incremented in internal/indexer when a chunk batch
	//     is embedded (Git indexEntries embed workers, indexAtlas), once
	//     per chunk whose embed text differs from its text. A batch that is
	//     retried in a later cycle is counted again.
	//   - kind="heading": incremented in HeadingWorker.processBatch once per
	//     claimed heading row whose enriched text differs from heading_path,
	//     before the embed call — rows whose embedding then fails are counted
	//     too, and counted again when re-claimed.
	//   - repo: configured repo name (REPOS_CONFIG name).
	// @metric description Chunk and heading texts with contextual enrichment during embedding work.
	// @metric calculation Add one per text whose embedding input differs from the original due to a contextual prefix; reattempts can count again.
	// @label repo Source name from the configured REPOS_CONFIG list.
	// @label kind Type of enriched text: chunk or heading.
	ChunksEnriched = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mcp_kb_chunks_enriched_total",
			Help: "Texts embedded with a contextual prefix (embed text differs from the original). kind=\"chunk\"|\"heading\"; repo = configured repo name.",
		},
		[]string{"repo", "kind"},
	)

	// @metric description Chunk and heading vectors found in the embedding cache during indexing.
	// @metric calculation Add one per input whose embedding is returned by a persistent cache lookup.
	// @label repo Configured source name for chunks, or _heading_worker for heading vectors.
	EmbeddingCacheHits = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mcp_kb_embedding_cache_hits_total",
			Help: "Chunk-level embedding cache hits (no Ollama call needed).",
		},
		[]string{"repo"},
	)

	// @metric description Chunk and heading inputs that lack cached embedding vectors during indexing.
	// @metric calculation Add one per input missing from the cache, including duplicate hashes coalesced before embedding.
	// @label repo Configured source name for chunks, or _heading_worker for heading vectors.
	EmbeddingCacheMisses = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mcp_kb_embedding_cache_misses_total",
			Help: "Chunk-level embedding cache misses (forwarded to Ollama).",
		},
		[]string{"repo"},
	)

	// @metric description Number of persisted chunk embedding cache rows.
	// @metric calculation Set from the chunk_embeddings row count during a successful cache stats refresh.
	EmbeddingCacheEntries = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "mcp_kb_embedding_cache_entries",
			Help: "Number of rows in chunk_embeddings.",
		},
	)

	// @metric description Storage in bytes used by the chunk embedding cache table including indexes.
	// @metric calculation Set to PostgreSQL pg_total_relation_size for chunk_embeddings during cache stats refresh.
	EmbeddingCacheBytes = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "mcp_kb_embedding_cache_bytes",
			Help: "pg_total_relation_size('chunk_embeddings') in bytes.",
		},
	)

	// @metric description Cache rows deleted by expiration of unreferenced chunk embeddings.
	// @metric calculation Add the rows deleted by each successful cache garbage collection pass.
	EmbeddingCacheGCDeleted = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "mcp_kb_embedding_cache_gc_deleted_total",
			Help: "Total rows deleted from chunk_embeddings by the idle-orphan GC.",
		},
	)

	// @metric description Repositories undergoing heading-only refresh on this process.
	// @metric calculation Increase at the start of heading backfill or refresh, then decrease as work completes or stops.
	HeadingBackfillPendingRepos = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "mcp_kb_heading_backfill_pending_repos",
			Help: "Repositories undergoing a heading-only refresh on this instance.",
		},
	)

	// @metric description Recovered panics during extraction of Markdown headings.
	// @metric calculation Increment when a file heading extraction reports a recovered parser panic.
	// @label repo Source name from the configured REPOS_CONFIG list.
	HeadingExtractionErrors = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mcp_kb_heading_extraction_errors_total",
			Help: "ParseHeadings panics caught by the indexer's defer recover().",
		},
		[]string{"repo"},
	)

	// @metric description End-to-end duration in seconds of a heading worker batch.
	// @metric calculation Observe elapsed time for claim, embedding and row updates in one worker iteration.
	HeadingWorkerBatchDuration = promauto.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "mcp_kb_heading_worker_batch_duration_seconds",
			Help:    "Duration of one HeadingWorker.processBatch (claim + embed + update).",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60},
		},
	)

	// @metric description Heading rows that failed embedding or embedding persistence.
	// @metric calculation Increment for each affected row after the worker detects a failed embedding or update.
	// @label repo Source name from the configured REPOS_CONFIG list.
	HeadingEmbedFailures = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mcp_kb_heading_embed_failures_total",
			Help: "Heading rows that failed to receive an embedding (per-row).",
		},
		[]string{"repo"},
	)

	// @metric description Writes to Git sources through the MCP tools create_document, update_document, delete_document, patch_section and insert_section on this process.
	// @metric calculation Incremented once per write that starts, after its outcome is determined. A file extension the source does not serve or a path outside the source path counts as refused. Calls stopped before the write starts are not counted: a missing argument, an empty commit message, input that fails the tool's own check, an unknown or read-only source, an excluded directory and path traversal. A push reported as rejected whose commit is in the branch counts as ok; a create, update or delete whose push is rejected while the branch cannot be read counts as error.
	// @label repo Source name from the configured REPOS_CONFIG list.
	// @label op Write operation: create, update, delete, patch or insert.
	// @label outcome ok, refused, conflict, rejected (not accepted by the Git server), unknown (the branch cannot tell whether the write was applied) or error.
	GitWrites = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mcp_kb_git_writes_total",
			Help: "Writes to Git sources by operation and outcome.",
		},
		[]string{"repo", "op", "outcome"},
	)

	// --- Heading-index observability ---

	// @metric description Current heading index rows in PostgreSQL for one source.
	// @metric calculation Set to the row count returned by the periodic heading statistics query.
	// @label repo Source name from the configured REPOS_CONFIG list.
	HeadingIndexRows = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "mcp_kb_heading_index_rows_total",
			Help: "Total heading rows in document_headings per repo.",
		},
		[]string{"repo"},
	)

	// @metric description Documents represented in the PostgreSQL heading index.
	// @metric calculation Set to the distinct file path count returned by the periodic heading statistics query.
	// @label repo Source name from the configured REPOS_CONFIG list.
	HeadingIndexFiles = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "mcp_kb_heading_index_files_total",
			Help: "Distinct paths represented in document_headings per repo.",
		},
		[]string{"repo"},
	)

	// @metric description Heading index rows awaiting embedding with attempts remaining.
	// @metric calculation Set to the count of heading rows with a null embedding and fewer than five attempts during statistics refresh.
	// @label repo Source name from the configured REPOS_CONFIG list.
	HeadingIndexPending = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "mcp_kb_heading_index_pending_total",
			Help: "Heading rows awaiting embedding per repo: embedding IS NULL and fewer than 5 claim attempts (exhausted rows are in mcp_kb_heading_embed_exhausted). Set every minute by RunHeadingMetricsUpdater.",
		},
		[]string{"repo"},
	)

	// HeadingEmbedExhausted is the number of heading rows still without an
	// embedding that used up store.HeadingMaxEmbedAttempts claims; the
	// embedding worker no longer picks them up, so they stay invisible to the
	// vector leg of search_headings until their file is re-indexed (which
	// rewrites the rows with a fresh attempt budget).
	//   - Unit: rows (count), gauge.
	//   - Set by indexer.RunHeadingMetricsUpdater every minute from
	//     HeadingIndexStats (COUNT of document_headings rows with
	//     embedding IS NULL AND attempts >= 5).
	//   - repo: configured repo name (REPOS_CONFIG name).
	// Non-zero means some heading text is consistently rejected by the
	// embedder or the row update keeps failing — look for
	// "heading embedding update failed" in the logs.
	// @metric description Heading rows still missing embeddings after exhausting retry attempts.
	// @metric calculation Set during statistics refresh to the count of rows with a null embedding and at least five attempts.
	// @label repo Source name from the configured REPOS_CONFIG list.
	HeadingEmbedExhausted = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "mcp_kb_heading_embed_exhausted",
			Help: "Heading rows without embedding that exhausted their claim attempts and are no longer retried, per repo.",
		},
		[]string{"repo"},
	)

	// @metric description Age in seconds of the oldest pending heading that can still be retried.
	// @metric calculation Set during statistics refresh to the age of the oldest pending row, or zero if there are none.
	// @label repo Source name from the configured REPOS_CONFIG list.
	HeadingIndexLagSeconds = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "mcp_kb_heading_index_lag_seconds",
			Help: "Age in seconds of the oldest pending heading row per repo (exhausted rows excluded). 0 when no pending rows. Set every minute by RunHeadingMetricsUpdater.",
		},
		[]string{"repo"},
	)

	// FusionLegFailures counts best-effort legs of the fusion search that
	// failed and were dropped from the merge. leg="rerank" is complete loss of
	// the rerank signal (GPU and CPU both failed, or no backend configured);
	// CPU failover is NOT this counter — see FusionRerankBackend. leg="headings"
	// means the heading index query failed. Neither fails the search — results
	// degrade to the remaining legs, so a rising rate here is silent precision loss.
	// @metric description Degraded ranking legs during best-effort fusion search.
	// @metric calculation Increment when a leg fails or when the headings leg falls back to its lexical-only path.
	// @label leg Affected signal: rerank, headings or headings_degraded.
	FusionLegFailures = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mcp_kb_fusion_leg_failures_total",
			Help: "Fusion-search legs dropped due to failure. leg=\"rerank\" is complete rerank loss (not CPU failover). leg=\"headings\"|\"headings_degraded\". Search still succeeds with reduced precision.",
		},
		[]string{"leg"},
	)

	// @metric description End-to-end duration in seconds of successful fusion searches.
	// @metric calculation Observe the elapsed time reported by a completed REST or MCP search with no error.
	// @label mode Search mode selected by the handler: fast or accurate.
	FusionSearchDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "mcp_kb_fusion_search_duration_seconds",
			Help:    "End-to-end search duration by mode. mode=\"fast\" is chunk-only, mode=\"accurate\" is the three-signal fusion.",
			Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10},
		},
		[]string{"mode"},
	)

	// MCPSearchDuration includes embedding retries, SQL, ranking, reference
	// construction and failed searches. Client-side timing also includes transport.
	MCPSearchDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mcp_kb_mcp_search_duration_seconds",
		Help:    "MCP search_documents handler duration including embedding, fallback and failures.",
		Buckets: []float64{0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 3, 4, 5, 10, 20, 30},
	}, []string{"mode", "path", "outcome"})

	// FusionSearchFailures counts searches that returned an error to the
	// caller. Failures are deliberately kept out of the latency histogram —
	// a search that failed in microseconds would drag the observed latency
	// down — so without this counter they would leave no trace at all.
	// @metric description Fusion searches that returned an error to the caller.
	// @metric calculation Increment on a failed REST or MCP search operation.
	// @label mode Search mode selected by the handler: fast or accurate.
	FusionSearchFailures = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mcp_kb_fusion_search_failures_total",
			Help: "Searches that failed outright, by mode. Distinct from fusion_leg_failures, which counts degraded but successful searches.",
		},
		[]string{"mode"},
	)

	// @metric description Cross-encoder reranking duration in seconds on successful ranking.
	// @metric calculation Observe elapsed time of the reranking leg when it produced a ranking.
	// @label backend Backend that supplied the result: gpu or cpu.
	FusionRerankDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "mcp_kb_fusion_rerank_duration_seconds",
			Help:    "Duration of the cross-encoder rerank leg that produced a ranking. backend=\"gpu\"|\"cpu\". Failures are not observed here.",
			Buckets: []float64{0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 5},
		},
		[]string{"backend"},
	)

	// FusionRerankBackend counts which rerank backend served the accurate
	// search, including complete loss. backend="gpu" primary, "cpu" failover,
	// "none" both failed — the last is also counted on FusionLegFailures{leg=rerank}.
	// @metric description Outcome of cross-encoder reranking by selected backend.
	// @metric calculation Increment once on completion of the reranking leg for the backend that supplied the result or none on failure.
	// @label backend Selected outcome: gpu, cpu or none.
	FusionRerankBackend = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mcp_kb_fusion_rerank_backend_total",
			Help: "Rerank-leg outcomes by backend. backend=\"gpu\"|\"cpu\"|\"none\". none is complete signal loss; cpu is the quality floor, not an outage.",
		},
		[]string{"backend"},
	)

	// @metric description Completed heading search attempts by repository and degradation state.
	// @metric calculation Increment after the heading search call returns, including an error returned by the index query.
	// @label repo Source filter supplied by the MCP caller, or all when omitted.
	// @label degraded Whether heading search ran in degraded mode: true or false.
	SearchHeadingsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mcp_kb_search_headings_total",
			Help: "Heading searches after argument validation, including index errors. repo=\"all\" without a repository filter or \"unknown\" for an unconfigured repository. degraded=\"true\" for full-text-only attempts.",
		},
		[]string{"repo", "degraded"},
	)

	// @metric description End-to-end duration in seconds of heading search requests.
	// @metric calculation Observe latency after the search interface returns, including embedding, query and response encoding.
	// @label repo Source filter supplied by the MCP caller, or all when omitted.
	SearchHeadingsDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "mcp_kb_search_headings_duration_seconds",
			Help:    "End-to-end duration of search_headings handler (embed + RRF query + JSON encode).",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 5},
		},
		[]string{"repo"},
	)

	// @metric description Heading lookups that fell back to parsing the live file.
	// @metric calculation Increment when get_toc or read_section detects missing or stale heading index rows and falls back.
	// @label repo Source name from the configured REPOS_CONFIG list.
	HeadingIndexStale = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mcp_kb_heading_index_stale_total",
			Help: "Times read_section/get_toc detected stale or missing PG line ranges and re-parsed live content.",
		},
		[]string{"repo"},
	)
)

// GetBackfillPendingRepos returns the current value of the
// HeadingBackfillPendingRepos gauge. Used by search_headings handler
// to surface backfill_in_progress in its response.
func GetBackfillPendingRepos() float64 {
	var m dto.Metric
	if err := HeadingBackfillPendingRepos.Write(&m); err != nil {
		return 0
	}
	if m.Gauge == nil {
		return 0
	}
	return m.Gauge.GetValue()
}
