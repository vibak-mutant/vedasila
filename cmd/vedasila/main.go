package main

import (
	"context"

	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/vibak-mutant/vedasila/internal/auth"
	"github.com/vibak-mutant/vedasila/internal/catalog"
	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/logging"
	"github.com/vibak-mutant/vedasila/internal/markdown"
	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/reranker"
	"github.com/vibak-mutant/vedasila/internal/sectionmeta"
	"github.com/vibak-mutant/vedasila/internal/store"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "smoke" {
		os.Exit(runSmokeCommand(os.Args[2:]))
	}
	slog.SetDefault(slog.New(logging.NewDualHandler(os.Stdout, slog.LevelInfo)).With("service", "vedasila"))

	if err := sectionmeta.Configure(os.Getenv("VEDASILA_LANGUAGES"), os.Getenv("VEDASILA_DICTIONARY_DIR")); err != nil {
		slog.Error("invalid search dictionaries", "error", err)
		os.Exit(1)
	}
	cfg, err := config.Load()
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	smokeName := os.Getenv("MCP_SMOKE_PROFILE")
	var scheduledProfile smokeProfile
	if smokeName != "" {
		scheduledProfile, err = loadSmokeProfile(os.Getenv("MCP_SMOKE_PROFILES_FILE"), smokeName)
		if err != nil || scheduledProfile.ScheduleOffset == nil || strings.TrimSpace(cfg.APIKey) == "" {
			if err == nil {
				err = errors.New("scheduled smoke requires schedule_offset_minutes and MCP_API_KEY")
			}
			slog.Error("invalid scheduled smoke configuration", "error", err)
			os.Exit(1)
		}
	}

	slog.Info("starting vedasila",
		"backend", cfg.EmbedderBackend,
		"separate_search", cfg.OllamaSearchURL != "",
		"model", cfg.OllamaModel,
		"port", cfg.Port,
		"database", cfg.DatabaseURL != "",
		"repos", len(cfg.Repos),
		"contextual_enrichment", cfg.ContextualEnrichment,
	)

	// sigCtx ends on SIGTERM/SIGINT and aborts startup waits. bgCtx drives
	// background work; it is cancelled only after in-flight HTTP requests
	// (including commits) have drained, so a write is not cut mid-way.
	sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()
	bgCtx, cancelBg := context.WithCancel(context.Background())
	defer cancelBg()
	// streamsCtx ends long-lived MCP GET streams when shutdown starts; they
	// never go idle on their own and would hold Shutdown until its deadline.
	streamsCtx, endStreams := context.WithCancel(context.Background())
	defer endStreams()

	// The public listener starts first: liveness must not depend on the
	// embedder or PostgreSQL. Readiness stays 503 until the index is usable;
	// the remaining routes are registered on the same mux once wired.
	var ready atomic.Bool
	var readyStore atomic.Pointer[store.PgvectorStore]
	var readyIndex atomic.Pointer[indexer.Indexer]
	publicReady := func() bool {
		idx := readyIndex.Load()
		return idx != nil && idx.PublicSearchReady()
	}
	mux := http.NewServeMux()
	mux.Handle("GET /healthz", http.TimeoutHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}), probeTimeout, "timeout"))
	var started atomic.Bool // of an installation without a configured source
	var emptyStarted []*atomic.Bool
	if len(cfg.Repos) == 0 {
		emptyStarted = append(emptyStarted, &started)
	}
	readiness := http.TimeoutHandler(readinessHandler(&ready, &readyStore, publicReady, emptyStarted...), probeTimeout, "timeout")
	mux.Handle("GET /ready", readiness)
	mux.Handle("GET /readyz", readiness) // probe path used by the manifests
	mux.Handle("GET /metrics", promhttp.Handler())

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	// WriteTimeout intentionally omitted: Streamable HTTP GET long-poll needs
	// long-lived connections for server-initiated messages. ReadHeaderTimeout
	// bounds header parsing; ReadTimeout is generous enough for multi-megabyte
	// tool-call payloads (e.g. update_document with large files) uploaded over
	// slow links — the previous 15s cap caused silent request aborts.
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       5 * time.Minute,
		IdleTimeout:       300 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	serverErr := make(chan error, 2)
	go func() {
		slog.Info("public listener started", "addr", addr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- fmt.Errorf("public listener: %w", err)
		}
	}()

	backend := embedder.Backend(cfg.EmbedderBackend)

	emb := embedder.New(embedder.Options{
		Backend:     backend,
		BaseURL:     cfg.OllamaURL,
		Model:       cfg.OllamaModel,
		HeadlessSvc: cfg.OllamaHeadless,
		MaxDim:      cfg.EmbeddingDim,
		PoolLabel:   "index",
		APIKey:      cfg.OllamaAPIKey,
		QueryPrefix: cfg.EmbedQueryPrefix,
		DocPrefix:   cfg.EmbedDocPrefix,
	})
	// A populated, compatible PostgreSQL index can serve lexical queries
	// immediately, including when this process starts during a TEI outage.
	// For a new index or changed model retain the initial readiness gate.
	var pgPool *pgxpool.Pool
	var canServeFTS bool
	if cfg.DatabaseURL != "" {
		pool, err := store.NewPgvectorPool(sigCtx, cfg.DatabaseURL)
		if err != nil {
			slog.Error("failed to create pgvector pool", "reason", lookupFailure(err))
			os.Exit(1)
		}
		pgPool = pool
		canServeFTS, err = store.HasSearchableIndex(sigCtx, pool, cfg.OllamaModel, cfg.EmbeddingDim)
		if err != nil {
			slog.Warn("could not confirm existing index, waiting for embedder", "reason", lookupFailure(err))
		}
	}
	if !canServeFTS {
		if err := waitForEmbedder(sigCtx, emb, "index"); err != nil {
			shutdownHTTP(shutdownTimeout, httpServer)
			return
		}
	} else {
		emb.RefreshEndpoints(sigCtx)
	}

	// Search embedder: dedicated pool (no headless round-robin needed).
	// Falls back to the indexing embedder if OLLAMA_SEARCH_URL is not set.
	searchEmb := emb
	if cfg.OllamaSearchURL != "" {
		searchEmb = embedder.New(embedder.Options{
			Backend:     backend,
			BaseURL:     cfg.OllamaSearchURL,
			Model:       cfg.OllamaModel,
			MaxDim:      cfg.EmbeddingDim,
			PoolLabel:   "search",
			APIKey:      cfg.OllamaAPIKey,
			QueryPrefix: cfg.EmbedQueryPrefix,
			DocPrefix:   cfg.EmbedDocPrefix,
		})
		if canServeFTS {
			searchEmb.UseStartupFallback(sigCtx, emb)
		} else {
			slog.Info("waiting for search embedder...")
			if err := searchEmb.WaitReady(sigCtx, searchEmbedderWait); err != nil {
				slog.Error("search embedder not available, falling back to indexing embedder", "reason", lookupFailure(err))
				searchEmb = emb
			} else {
				slog.Info("search embedder ready")
			}
		}
	}

	// Periodically refresh Ollama endpoints (pick up new/removed pods).
	go func() {
		ticker := time.NewTicker(endpointRefreshEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				emb.RefreshEndpoints(bgCtx)
			case <-bgCtx.Done():
				return
			}
		}
	}()

	// Initialize store.
	var st store.VectorStore
	var aliased *store.Aliased    // nil without PostgreSQL
	var keys *personalkey.Service // nil unless switched on, which requires PostgreSQL
	if pgPool != nil {
		pool := pgPool
		if err := store.RunMigrations(sigCtx, pool, cfg.EmbeddingDim); err != nil {
			slog.Error("failed to run migrations", "reason", lookupFailure(err))
			os.Exit(1)
		}
		if cfg.PersonalKeys {
			if err := store.MigratePersonalKeys(sigCtx, pool); err != nil {
				slog.Error("failed to migrate personal keys", "reason", lookupFailure(err))
				os.Exit(1)
			}
			var err error
			keys, err = newPersonalKeyService(cfg, store.NewPersonalKeys(pool))
			if err != nil {
				slog.Error("failed to init personal keys", "error", err)
				os.Exit(1)
			}
		}
		// A changed embedding model or dimension invalidates every stored
		// vector: the store wipes chunks, headings and the embedding cache, and
		// the startup index below rebuilds everything from scratch.
		reset, err := store.CheckAndResetCacheOnModelChange(sigCtx, pool, cfg.OllamaModel, cfg.EmbeddingDim)
		if err != nil {
			slog.Error("failed to check embedding cache meta", "reason", lookupFailure(err))
			os.Exit(1)
		}
		if reset {
			slog.Warn("embedding model or dimension changed: index wiped, full reindex on startup",
				"model", cfg.OllamaModel, "dim", cfg.EmbeddingDim)
		}
		pgStore := store.NewPgvectorStore(pool)
		// During a rolling update the old pod must not refill the wiped index
		// with vectors of the previous model; pinning makes it refuse to.
		pgStore.PinEmbeddingModel(cfg.OllamaModel, cfg.EmbeddingDim)
		aliased = store.NewAliased(pgStore)
		st = aliased
		readyStore.Store(pgStore)
		slog.Info("using pgvector store")
	} else {
		st = store.NewMemoryStore()
		slog.Info("using in-memory store")
	}

	// Fusion search: cross-encoder reranking on top of the hybrid chunk search,
	// merged with the heading index via RRF. GPU is preferred; a CPU standby
	// (RERANK_FALLBACK_URL) keeps the rerank leg alive when the GPU box blinks.
	// Only when both backends fail does the search lose that signal — it still
	// does not fail the request. Startup probes once for the log, not as a gate.
	var rr *reranker.Failover
	if cfg.RerankEnabled && (cfg.RerankURL != "" || cfg.RerankFallbackURL != "") {
		var gpu, cpu *reranker.Client
		if cfg.RerankURL != "" {
			gpu = reranker.New(reranker.Options{URL: cfg.RerankURL, Timeout: cfg.RerankTimeout, APIKey: cfg.RerankAPIKey})
		}
		if cfg.RerankFallbackURL != "" {
			cpu = reranker.New(reranker.Options{URL: cfg.RerankFallbackURL, Timeout: cfg.RerankTimeout})
		}
		rr = reranker.NewFailover(reranker.FailoverOptions{
			GPU:    gpu,
			CPU:    cpu,
			CPUMax: cfg.RerankFallbackPool,
		})
		probeCtx, probeCancel := context.WithTimeout(sigCtx, 10*time.Second)
		if err := rr.Ready(probeCtx); err != nil {
			slog.Warn("reranker not reachable at startup, search will degrade until it recovers",
				"primary", gpu != nil, "fallback", cpu != nil, "reason", lookupFailure(err))
		} else {
			slog.Info("reranker ready",
				"primary", gpu != nil, "fallback", cpu != nil, "pool", cfg.RerankPool)
		}
		probeCancel()
		go rr.ProbeLoop(bgCtx)
	} else {
		slog.Info("reranking disabled",
			"url_set", cfg.RerankURL != "", "fallback_set", cfg.RerankFallbackURL != "",
			"enabled", cfg.RerankEnabled)
	}

	searcher := &fusionSearcher{
		emb:         searchEmb,
		st:          st,
		rr:          rr,
		pool:        cfg.RerankPool,
		headingPool: cfg.RerankHeadingPool,
	}

	// Background GC for the embedding cache: drop orphaned rows (refcount<=0)
	// that have been idle for longer than the retention window. Runs hourly.
	// The 7-day window protects against reverts/short outages — a chunk that
	// briefly disappeared and comes back still hits the cache.
	if pgPool != nil {
		go runEmbeddingCacheGC(bgCtx, st)
	}

	// Check if default repo exists in config.
	hasDefaultRepo := false
	for _, r := range cfg.Repos {
		if r.Name == "knowledge-base" {
			hasDefaultRepo = true
			break
		}
	}
	if !hasDefaultRepo && len(cfg.Repos) > 1 && !namesWorkspaces(cfg.Repos) {
		slog.Warn("default repo 'knowledge-base' not found in REPOS_CONFIG — get_document tool requires explicit repo parameter")
	}

	// The catalog holds the configured workspaces and those of the web
	// interface. Its sources are those of the indexer.
	var catalogStore store.CatalogStore = store.NewMemoryCatalog()
	if pgPool != nil {
		if err := store.MigrateCatalog(sigCtx, pgPool); err != nil {
			slog.Error("failed to migrate the workspace catalog", "reason", lookupFailure(err))
			os.Exit(1)
		}
		catalogStore = store.NewPgCatalog(pgPool)
	}
	// Before any use of a repository which the web interface added.
	if err := indexer.LimitCredentials(cfg.Repos); err != nil {
		slog.Error("failed to init Git", "error", err)
		os.Exit(1)
	}
	workspaceCatalog := newCatalog(cfg, catalogStore, keys)
	sources, err := workspaceCatalog.Start(sigCtx)
	if err != nil {
		slog.Error("failed to read the workspace catalog", "reason", lookupFailure(err))
		os.Exit(1)
	}
	if aliased != nil {
		// Before the first use of a source by name.
		aliased.SetAliases(workspaceCatalog.TakenNames())
	}
	indexer.RemoveAbandonedProbes()

	// Initialize indexer.
	idx := indexer.New(emb, st, sources)
	idx.ConfigurePublicSearch(cfg.PublicSearchRepos)
	connectCatalog(workspaceCatalog, idx)
	logWorkspaces(cfg, idx)
	idx.ContextualEnrichment = cfg.ContextualEnrichment
	idx.CommitAuthor = indexer.Signature{Name: cfg.CommitAuthorName, Email: cfg.CommitAuthorEmail}
	readyIndex.Store(idx)

	// Reindexes triggered by writes, webhooks, index_documents and clear_index
	// run on bgCtx and are joined on shutdown.
	rx := &reindexer{ctx: bgCtx, idx: idx, ready: &ready, emptyIsReady: len(cfg.Repos) == 0}

	authenticator, err := mountMCP(sigCtx, streamsCtx, mux, cfg, keys, searcher, idx, rx, workspaceCatalog)
	if err != nil {
		slog.Error("failed to init auth", "reason", lookupFailure(err))
		os.Exit(1)
	}
	if cfg.Web {
		if err := registerWeb(mux, cfg, authenticator, idx, webSearch{searcher: searcher, idx: idx}, keys, workspaceCatalog); err != nil {
			slog.Error("failed to init web interface", "error", err)
			os.Exit(1)
		}
	}

	registerPublicSearch(mux, cfg, searcher, idx.PublicSearchVersions)

	// Internal HTTP listener for webhooks.
	var webhookWg sync.WaitGroup
	reindexSem := make(chan struct{}, 1) // allow only 1 concurrent reindex
	internalMux := http.NewServeMux()
	if cfg.EnableMaintenance {
		internalMux.HandleFunc("POST /reindex", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Repo string `json:"repo"`
			}
			if r.ContentLength != 0 {
				r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // 1MB limit
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid JSON body"})
					return
				}
			}

			slog.Info("reindex webhook triggered", "repo", body.Repo)

			// Validate repo name if provided.
			if body.Repo != "" {
				if _, ok := idx.FindRepo(body.Repo); !ok {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": "unknown repo: " + body.Repo})
					return
				}
			}

			// Run indexing asynchronously to avoid blocking the webhook caller.
			// Only 1 reindex can run at a time; reject concurrent requests.
			select {
			case reindexSem <- struct{}{}:
			default:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "reindex already in progress"})
				return
			}

			webhookWg.Add(1)
			go func() {
				defer func() { <-reindexSem }()
				defer webhookWg.Done()
				reindexCtx, reindexCancel := context.WithTimeout(bgCtx, webhookReindexTimeout)
				defer reindexCancel()

				var repos []indexer.RepoConfig
				if body.Repo != "" {
					repo, _ := idx.FindRepo(body.Repo)
					repos = []indexer.RepoConfig{repo}
				} else {
					repos = idx.Repos()
				}

				for _, repo := range repos {
					rx.run(reindexCtx, repo, "webhook")
				}
			}()

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "accepted"})
		})
	}
	internalAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.InternalPort))
	internalServer := &http.Server{
		Addr:         internalAddr,
		Handler:      internalMux,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 16 * time.Minute,
	}

	// Async heading-embedding worker (single goroutine, ticker 5s + backoff).
	// Runs only when the pgvector backend is in use — the in-memory store has
	// no document_headings table to claim from. Tracked via headingWorkerWg
	// so shutdown joins the in-flight processBatch before pgPool.Close()
	// closes the connection pool out from under it.
	var headingWorkerWg sync.WaitGroup
	if pgPool != nil {
		headingWorker := indexer.NewHeadingWorker(st, idx)
		headingWorkerWg.Go(func() {
			headingWorker.Start(bgCtx)
		})
		slog.Info("heading embedding worker started")

		// One-shot backfill for v2.8 → v2.9 migration. Runs alongside
		// the worker — as we insert heading rows with embedding=NULL the worker
		// claims and embeds them.
		headingWorkerWg.Go(func() { backfillIfNeeded(bgCtx, idx, st) })

		// Periodic gauge updater for heading-index observability.
		// Not in headingWorkerWg — read-only Stats query, safe to abandon on shutdown.
		go indexer.RunHeadingMetricsUpdater(bgCtx, st, idx.Repos)
	}

	// Background polling for all repos.
	if len(cfg.Repos) == 0 {
		idx.AllowEmptyIndex()
	}
	waitPolling := idx.StartPolling(bgCtx, &ready)
	// Nothing has to be indexed before an installation without a configured
	// source can serve: its first one is added in the web interface.
	if len(cfg.Repos) == 0 {
		ready.Store(true)
		started.Store(true)
	}
	// Workspaces which other replicas add appear here.
	headingWorkerWg.Go(func() { workspaceCatalog.Run(bgCtx) })
	// Reuse this process's authenticated loopback connection. No other Pod
	// needs access to a key which also permits writes.
	if smokeName != "" {
		headingWorkerWg.Go(func() {
			// Follows readiness: the checks go on while a later failed poll
			// withdraws a public source, and report what they see of it.
			scheduleSmoke(bgCtx, smokeName, cfg.APIKey, scheduledProfile, cfg.Port, func() bool {
				return ready.Load() && publicReady()
			})
		})
	}
	go func() {
		slog.Info("internal listener started", "addr", internalAddr)
		if err := internalServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- fmt.Errorf("internal listener: %w", err)
		}
	}()

	slog.Info("VedaSila ready to serve", "addr", addr, "transport", "StreamableHTTP(/mcp)", "oauth", cfg.OAuthEnabled)

	exitCode := 0
	select {
	case <-sigCtx.Done():
		slog.Info("shutting down...")
	case err := <-serverErr:
		slog.Error("listener failed, shutting down", "error", err)
		exitCode = 1
	}

	// Order matters: stop accepting and drain in-flight requests first (a
	// patch_section between read and commit must finish), then stop
	// background work, then close the pool it uses.
	endStreams()
	shutdownHTTP(drainTimeout(cfg), httpServer, internalServer)
	rx.close()
	cancelBg()
	waitPolling()
	headingWorkerWg.Wait()
	webhookWg.Wait()
	if pgPool != nil {
		pgPool.Close()
	}
	slog.Info("server stopped")
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

// drainTimeout is how long a stop waits for requests in flight. It is longer
// when anybody may write: through MCP_ENABLE_WRITES or with a personal key.
func drainTimeout(cfg config.Config) time.Duration {
	if cfg.EnableWrites || len(cfg.PersonalKeyEditors) > 0 {
		return writeShutdownTimeout
	}
	return shutdownTimeout
}

func newMCPServer(cfg config.Config, searcher *fusionSearcher, idx *indexer.Indexer, rx *reindexer) *server.MCPServer {
	instructions := readInstructions
	if cfg.EnableWrites {
		instructions += writeInstructions
	}
	return newMCPServerWithInstructions(cfg, instructions, searcher, idx, rx)
}

func newMCPServerWithInstructions(cfg config.Config, instructions string, searcher *fusionSearcher, idx *indexer.Indexer, rx *reindexer) *server.MCPServer {
	st := searcher.st
	// Sources can be added while the server runs: each new session gets the
	// instructions of that moment.
	hooks := &server.Hooks{}
	initial := instructions
	if idx != nil {
		initial = instructionsFor(instructions, orderedRepos(idx))
		hooks.AddAfterInitialize(func(_ context.Context, _ any, _ *mcp.InitializeRequest, result *mcp.InitializeResult) {
			result.Instructions = instructionsFor(instructions, orderedRepos(idx))
		})
	}
	mcpServer := server.NewMCPServer(
		"vedasila",
		"1.0.0",
		server.WithToolCapabilities(false),
		server.WithInstructions(initial),
		server.WithHooks(hooks),
		server.WithToolFilter(personalKeyTools),
		server.WithToolHandlerMiddleware(personalKeyGuard),
		server.WithToolHandlerMiddleware(refreshUnknown(idx)),
	)
	workspaces := idx != nil && offersWorkspaces(idx.Repos())
	addTool := func(tool mcp.Tool, handler server.ToolHandlerFunc) {
		if workspaces {
			tool = workspaceTool(tool)
		}
		mcpServer.AddTool(tool, handler)
	}
	if workspaces {
		addTool(
			mcp.NewTool(listWorkspacesTool,
				mcp.WithDescription("List the workspaces, one for each client, with their sources. Use a workspace ID or a repo from it to choose the context of other tools."),
			),
			listWorkspacesHandler(idx),
		)
	}

	for _, tool := range []struct {
		name, description string
		scope             store.SearchScope
	}{
		{"search_documents", "Default search for operational guidance, runbooks, configuration and service documentation. Excludes configured research and archive corpora.", store.ScopeOperational},
		{"search_research", "Search configured research corpus for investigations, experiments and technical evaluations. Verify applicability before using a result operationally.", store.ScopeResearch},
		{"search_archive", "Search configured archive for historical documentation, retired services and superseded procedures. Verify current guidance before acting.", store.ScopeArchive},
		{"search_all", "Search all accessible categories together when explicitly looking across operations, research and history.", store.ScopeAll},
	} {
		addTool(
			mcp.NewTool(tool.name,
				mcp.WithDescription(tool.description+" Use repo and filename (File in text) for document reads. Structured results include category and revision-pinned read_section arguments when available. Read heading-only matches before citing them."),
				mcp.WithString("query", mcp.Required(), mcp.Description("Natural language search query")),
				mcp.WithNumber("k", mcp.Description("Number of results to return"), mcp.DefaultNumber(5)),
				mcp.WithString("repo", mcp.Description("Filter by configured repository name")),
				mcp.WithString("mode", mcp.Description("'accurate' (default) merges hybrid search, cross-encoder reranking and the heading index. 'fast' runs hybrid search only.")),
			),
			searchHandler(searcher, idx, tool.scope),
		)
	}

	if cfg.EnableMaintenance {
		addTool(
			mcp.NewTool("index_documents",
				mcp.WithDescription("Trigger indexing for a repository. Runs in the background and returns immediately; a full reindex keeps serving the old data until the new one is in place."),
				mcp.WithString("repo", mcp.Description("Repository name to index. If empty, indexes all repositories.")),
				mcp.WithBoolean("force_reindex", mcp.Description("Reprocess every file in the selected repositories"), mcp.DefaultBool(false)),
			),
			indexHandler(idx, rx),
		)

		addTool(
			mcp.NewTool("clear_index",
				mcp.WithDescription("Clear the whole search index (all repositories) and rebuild it from scratch in the background. Search returns nothing until the rebuild finishes. Not needed for normal operation — writes reindex automatically."),
			),
			clearHandler(st, rx),
		)
	}

	addTool(
		mcp.NewTool("get_document",
			mcp.WithDescription("Get full content of a document by filename. Reads from the configured source."),
			mcp.WithString("filename", mcp.Required(), mcp.Description("Relative path to the document, e.g. 'services/catalog.md'")),
			mcp.WithString("repo", mcp.Description("Repository name (default: 'knowledge-base')")),
			mcp.WithBoolean("root", mcp.Description("If true, path is relative to repo root (skip repo.path prefix). Use for files like mkdocs.yml"), mcp.DefaultBool(false)),
		),
		getDocumentHandler(idx),
	)

	addTool(
		mcp.NewTool("list_documents",
			mcp.WithDescription("List all indexed documents."),
			mcp.WithString("repo", mcp.Description("Filter by repository name")),
			mcp.WithString("prefix", mcp.Description("Filter by path prefix, e.g. 'infrastructure/' or 'roles/'")),
		),
		listDocumentsHandler(st, idx),
	)

	addTool(
		mcp.NewTool("regex_scan",
			mcp.WithDescription("Scan indexed content for a text pattern. Searches operational material by default. Use scope for research, archive, or a deliberate cross-category search. Pass repo and filename (File in text) to get_document or get_toc."),
			mcp.WithString("pattern", mcp.Required(), mcp.Description("PostgreSQL regular expression, for example 'release-[0-9]+' or '192\\.0\\.2\\.\\d+'")),
			mcp.WithString("repo", mcp.Description("Filter by repository name (optional)")),
			scopeArgument(),
			mcp.WithNumber("limit", mcp.Description("Maximum results to return"), mcp.DefaultNumber(50)),
		),
		regexScanHandler(st, idx),
	)

	if cfg.EnableWrites {
		addTool(
			mcp.NewTool("create_document",
				mcp.WithDescription("Create a new file in a Git repository and commit to the configured branch. Refused if the path already exists."),
				mcp.WithString("path", mcp.Required(), mcp.Description("Relative file path, e.g. 'docs/services/my-svc.md'")),
				mcp.WithString("content", mcp.Required(), mcp.Description("Full file content")),
				mcp.WithString("commit_message", mcp.Required(), mcp.Description("Git commit message")),
				mcp.WithString("repo", mcp.Description("Repository name (default: 'knowledge-base')")),
				mcp.WithBoolean("root", mcp.Description("If true, path is relative to repo root (skip repo.path prefix). Use for files outside indexed directory, e.g. mkdocs.yml"), mcp.DefaultBool(false)),
			),
			createDocumentHandler(idx, rx),
		)

		addTool(
			mcp.NewTool("update_document",
				mcp.WithDescription("Replace an existing file in a Git repository and commit to the configured branch. Refused, with the current revision, if the file changed since the revision you pass."),
				mcp.WithString("path", mcp.Required(), mcp.Description("Relative file path, e.g. 'docs/services/my-svc.md'")),
				mcp.WithString("content", mcp.Required(), mcp.Description("Full new file content (replaces entire file)")),
				mcp.WithString("commit_message", mcp.Required(), mcp.Description("Git commit message")),
				mcp.WithString("repo", mcp.Description("Repository name (default: 'knowledge-base')")),
				mcp.WithBoolean("root", mcp.Description("If true, path is relative to repo root (skip repo.path prefix). Use for files outside indexed directory, e.g. mkdocs.yml"), mcp.DefaultBool(false)),
				mcp.WithString("expected_revision", mcp.Required(), mcp.Description(revisionArgument)),
			),
			updateDocumentHandler(idx, rx),
		)

		addTool(
			mcp.NewTool("delete_document",
				mcp.WithDescription("Delete a file from a Git repository and commit to the configured branch. Refused, with the current revision, if the file changed since the revision you pass."),
				mcp.WithString("path", mcp.Required(), mcp.Description("Relative file path to delete")),
				mcp.WithString("commit_message", mcp.Required(), mcp.Description("Git commit message")),
				mcp.WithString("repo", mcp.Description("Repository name (default: 'knowledge-base')")),
				mcp.WithBoolean("root", mcp.Description("If true, path is relative to repo root (skip repo.path prefix)"), mcp.DefaultBool(false)),
				mcp.WithString("expected_revision", mcp.Required(), mcp.Description(revisionArgument)),
			),
			deleteDocumentHandler(idx, rx),
		)
	}

	// --- Section-level tools ---

	addTool(
		mcp.NewTool("get_toc",
			mcp.WithDescription("Get document structure as a table of contents (heading tree). Returns heading paths that can be used with read_section, patch_section, and insert_section."),
			mcp.WithString("filename", mcp.Required(), mcp.Description("Relative path to the document")),
			mcp.WithString("repo", mcp.Description("Repository name (default: 'knowledge-base')")),
			mcp.WithNumber("max_depth", mcp.Description("Maximum heading depth to include (1-6, default: 6 = all levels)"), mcp.DefaultNumber(6)),
			mcp.WithBoolean("root", mcp.Description("If true, path is relative to repo root"), mcp.DefaultBool(false)),
		),
		getTOCHandler(st, idx),
	)

	addTool(
		mcp.NewTool("read_section",
			mcp.WithDescription("Read content of a single section by heading path (from get_toc). Avoids loading the entire document."),
			mcp.WithString("filename", mcp.Required(), mcp.Description("Relative path to the document")),
			mcp.WithString("heading_path", mcp.Description("Heading path from get_toc or a search result")),
			mcp.WithString("excerpt", mcp.Description("Exact excerpt supplied by a search result as an alternative to heading_path")),
			mcp.WithString("expected_revision", mcp.Description("Git blob SHA or Atlas model hash returned by search")),
			mcp.WithString("repo", mcp.Description("Repository name (default: 'knowledge-base')")),
			mcp.WithBoolean("include_children", mcp.Description("Include nested subsections (default: true)"), mcp.DefaultBool(true)),
			mcp.WithBoolean("root", mcp.Description("If true, path is relative to repo root"), mcp.DefaultBool(false)),
		),
		readSectionHandler(st, idx),
	)

	if cfg.EnableWrites {
		addTool(patchSectionTool, patchSectionHandler(idx, rx))

		addTool(
			mcp.NewTool("insert_section",
				mcp.WithDescription("Insert a new section before or after an existing section of a Git document and commit to the configured branch. Content must start with a heading (e.g. '## New Section'). "+sectionEditNote),
				mcp.WithString("filename", mcp.Required(), mcp.Description("Relative path to the document")),
				mcp.WithString("heading_path", mcp.Required(), mcp.Description("Heading path of the reference section")),
				mcp.WithString("position", mcp.Required(), mcp.Description("Where to insert: 'before' or 'after'")),
				mcp.WithString("content", mcp.Required(), mcp.Description("Content of the new section (must start with a heading line)")),
				mcp.WithString("commit_message", mcp.Required(), mcp.Description("Git commit message")),
				mcp.WithString("repo", mcp.Description("Repository name (default: 'knowledge-base')")),
				mcp.WithBoolean("root", mcp.Description("If true, path is relative to repo root"), mcp.DefaultBool(false)),
			),
			insertSectionHandler(idx, rx),
		)
	}

	addTool(
		mcp.NewTool("browse_documents",
			mcp.WithDescription("Browse the knowledge base structure: file tree with optional heading extraction. Use heading_depth=0 for file list only, heading_depth=2 to see h1+h2 inside each file."),
			mcp.WithString("repo", mcp.Description("Repository name (optional, default: all repos)")),
			mcp.WithString("prefix", mcp.Description("Filter by path prefix, e.g. 'services/' or 'infrastructure/'")),
			mcp.WithNumber("heading_depth", mcp.Description("0 = files only, 1-6 = include headings up to this level (default: 0)"), mcp.DefaultNumber(0)),
		),
		browseDocumentsHandler(st, idx),
	)

	addTool(
		mcp.NewTool("search_headings",
			mcp.WithDescription("Search indexed headings for operational material by default. Set scope to search research, archive, or all categories. Use repo, filename (also returned as file) and heading_path to read a section."),
			mcp.WithString("query", mcp.Required(), mcp.Description("Heading search query")),
			mcp.WithString("repo", mcp.Description("Filter by repository name")),
			scopeArgument(),
			mcp.WithNumber("max_results", mcp.Description("Maximum results to return (default: 20)"), mcp.DefaultNumber(20)),
		),
		searchHeadingsHandler(searcher.emb, st, idx),
	)

	return mcpServer
}

// mountMCP builds the MCP servers and the authentication which cfg describes and
// registers their routes. A nil keys leaves personal keys off. ctx bounds the
// setup of the authentication; the end of streams closes open GET streams.
func mountMCP(ctx, streams context.Context, mux *http.ServeMux, cfg config.Config, keys *personalkey.Service, searcher *fusionSearcher, idx *indexer.Indexer, rx *reindexer, workspaceCatalog *catalog.Service) (*auth.Authenticator, error) {
	mcpServer := newMCPServer(cfg, searcher, idx, rx)

	// Streamable HTTP transport (MCP spec 2025-03-26+). SSE is dropped as of
	// OAuth migration: SSE is deprecated in Claude Code and OAuth token refresh
	// does not work reliably over long-lived SSE streams.
	//
	// WithHeartbeatInterval keeps the parallel GET long-poll alive: Claude Code
	// SDK opens a persistent GET /mcp channel for server-initiated messages,
	// and without periodic keepalives the connection can stall inside proxies
	// (nginx proxy_read_timeout, HTTP/2 idle) — the client then appears to
	// "hang" on tool-call responses even though the POST handler returned.
	streamableServer := server.NewStreamableHTTPServer(mcpServer,
		server.WithHeartbeatInterval(10*time.Second),
	)

	// Build OAuth authenticator. When OAUTH_ENABLED=false, falls back to
	// legacy x-api-key middleware. config.Load refuses to start with neither
	// unless MCP_AUTH_DISABLED=true was set explicitly.
	authConfig := auth.Config{
		Enabled:           cfg.OAuthEnabled,
		Issuer:            cfg.OAuthIssuer,
		JWKSURL:           cfg.OAuthJWKSURL,
		Audience:          cfg.OAuthAudience,
		RequiredScopes:    cfg.OAuthRequiredScopes,
		LegacyAPIKey:      cfg.APIKey,
		ResourceURL:       cfg.OAuthResourceURL,
		AuthorizationSrvs: cfg.OAuthAuthServerURLs,
	}
	stream := endStreamsOnShutdown(streams, streamableServer)
	if keys != nil {
		authConfig.PersonalKeys = keys
		personalServer := personalKeyMCPServer(cfg, searcher, idx, rx)
		if workspaceCatalog != nil {
			addWorkspaceTools(personalServer, workspaceCatalog, keys, idx)
		}
		stream = personalKeyRequests(personalServer, stream)
	}
	authenticator, err := auth.New(ctx, authConfig)
	if err != nil {
		return nil, err
	}

	registerMCPRoutes(mux, authenticator, stream)
	return authenticator, nil
}

func registerMCPRoutes(mux *http.ServeMux, authenticator *auth.Authenticator, stream http.Handler) {
	const mcpPath = "/mcp"
	// RFC 9728 metadata is public. Clients can discover the resource using
	// either the root or the path-specific well-known URL.
	metadata := authenticator.ProtectedResourceMetadata()
	mux.Handle("GET "+auth.ProtectedResourceMetadataPath, metadata)
	mux.Handle("GET "+auth.ProtectedResourceMetadataPath+mcpPath, metadata)

	// Preserve the Keycloak discovery aliases used directly by MCP clients.
	mux.Handle("GET /.well-known/oauth-authorization-server", authenticator.AuthorizationServerMetadata())
	mux.Handle("GET /.well-known/oauth-authorization-server/mcp", authenticator.AuthorizationServerMetadata())
	mux.Handle("GET /.well-known/openid-configuration", authenticator.AuthorizationServerMetadata())
	mux.Handle("GET /.well-known/openid-configuration/mcp", authenticator.AuthorizationServerMetadata())

	// mcp-go reads the request body with io.ReadAll. Limit it before auth.
	mux.Handle(mcpPath, http.MaxBytesHandler(authenticator.Middleware(stream), maxMCPBodyBytes))
}

const (
	probeTimeout          = 5 * time.Second
	searchEmbedderWait    = 5 * time.Minute
	endpointRefreshEvery  = 30 * time.Second
	writeReindexTimeout   = 10 * time.Minute
	webhookReindexTimeout = 15 * time.Minute
	manualReindexTimeout  = 30 * time.Minute
	lockRetryEvery        = 2 * time.Second
	// Requests in flight get this long when the server stops. With editing
	// enabled, be it for personal keys only, it must outlast a started Git
	// write, which ends within a minute.
	// Whatever stops the process has to wait longer than that.
	shutdownTimeout      = 20 * time.Second
	writeShutdownTimeout = 75 * time.Second
	// maxMCPBodyBytes caps one MCP request; files are read up to 2 MiB, so a
	// full update_document with JSON escaping fits comfortably.
	maxMCPBodyBytes = 8 << 20
	// Public /api/search budget for the MkDocs frontend, shared by all clients.
	searchRateBurst  = 10
	searchRatePerSec = 5
)

// waitForEmbedder blocks until the embedder answers its health endpoint,
// retrying until ctx ends.
func waitForEmbedder(ctx context.Context, emb *embedder.Embedder, label string) error {
	for {
		slog.Info("waiting for embedder...", "pool", label)
		err := emb.WaitReady(ctx, time.Minute)
		if err == nil {
			slog.Info("embedder ready", "pool", label)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.Warn("embedder not available yet, retrying", "pool", label, "reason", lookupFailure(err))
	}
}

// endStreamsOnShutdown cancels GET (server-to-client stream) requests when
// streams ends. POST requests — tool calls, including commits — are left to
// finish within the shutdown grace period.
func endStreamsOnShutdown(streams context.Context, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			next.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(streams, cancel)
		defer stop()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// shutdownHTTP drains the servers within timeout and closes whatever is still
// open at the deadline.
func shutdownHTTP(timeout time.Duration, servers ...*http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, srv := range servers {
		wg.Go(func() {
			if err := srv.Shutdown(ctx); err != nil {
				slog.Warn("graceful shutdown incomplete, closing connections", "addr", srv.Addr, "error", err)
				_ = srv.Close()
			}
		})
	}
	wg.Wait()
}

// readinessIndex is what the probe asks the shared index.
type readinessIndex interface {
	store.ClearMarker
	HasSearchableRows(ctx context.Context) (bool, error)
}

// readinessHandler checks the usable index, the first confirmation of the public
// sources and the database on every probe.
//
// emptyStarted is given by an installation which may serve an empty index, and
// becomes true when its startup is over. From then on the shared index decides,
// so that the passes of another replica end what a clear_index here began.
func readinessHandler[T any, P interface {
	*T
	readinessIndex
}](ready *atomic.Bool, index *atomic.Pointer[T], publicReady func() bool, emptyStarted ...*atomic.Bool) http.Handler {
	emptyAllowed := len(emptyStarted) > 0
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !ready.Load() && !(emptyAllowed && emptyStarted[0].Load() && index.Load() != nil) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"indexing"}`))
			return
		}
		if !publicReady() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"not ready","error":"public sources pending verification"}`))
			return
		}
		if st := index.Load(); st != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			// The shared markers show a clear which another replica ran.
			usable, err := store.Usable(ctx, P(st), emptyAllowed)
			if err != nil {
				slog.Warn("readiness: database unavailable", "reason", lookupFailure(err))
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"status":"not ready","error":"database unavailable"}`))
				return
			}
			if !usable {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"status":"indexing"}`))
				return
			}
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
}

// reindexer runs reindexes requested by writes and admin tools on the
// service context and lets shutdown wait for them. A request that finds the
// repo busy is queued in the indexer and re-run after the current pass, so a
// write is never left out of the index until the next poll.
type reindexer struct {
	ctx   context.Context
	idx   *indexer.Indexer
	ready *atomic.Bool
	// emptyIsReady stays ready without any source, for an installation whose
	// first one is added in the web interface.
	emptyIsReady bool

	mu      sync.Mutex // orders spawn against close: no wg.Add after Wait began
	closing bool
	wg      sync.WaitGroup
}

// spawn runs fn in a tracked goroutine unless shutdown has begun. Work
// dropped during shutdown is picked up by the next start's poll.
func (rx *reindexer) spawn(fn func()) {
	rx.mu.Lock()
	defer rx.mu.Unlock()
	if rx.closing {
		return
	}
	rx.wg.Go(fn)
}

// close stops accepting work and waits for what is running.
func (rx *reindexer) close() {
	rx.mu.Lock()
	rx.closing = true
	rx.mu.Unlock()
	rx.wg.Wait()
}

// after schedules an incremental reindex of repo following a write.
func (rx *reindexer) after(repo indexer.RepoConfig, reason string) {
	rx.spawn(func() {
		ctx, cancel := context.WithTimeout(rx.ctx, writeReindexTimeout)
		defer cancel()
		rx.run(ctx, repo, reason)
	})
}

// manual runs an index_documents / clear_index pass of repo. Unlike after it
// waits for a busy repo instead of queueing: a forced rebuild must not be
// folded into an incremental pass, and clear_index needs the result to
// restore readiness. The indexer keeps old data until the new set is in.
func (rx *reindexer) manual(repo indexer.RepoConfig, force bool) {
	rx.spawn(func() {
		ctx, cancel := context.WithTimeout(rx.ctx, manualReindexTimeout)
		defer cancel()
		for {
			res := rx.idx.IndexRepo(ctx, repo, force)
			if !res.Locked {
				slog.Info("manual reindex finished", "repo", repo.Name, "force", force, "failed", res.Err != nil,
					"files", res.ProcessedFiles, "chunks", res.TotalChunks)
				rx.idx.UpdateReadiness(ctx, rx.ready, res)
				return
			}
			select {
			case <-ctx.Done():
				slog.Warn("manual reindex gave up waiting for a busy repo", "repo", repo.Name, "force", force, "error", ctx.Err())
				return
			case <-time.After(lockRetryEvery):
			}
		}
	})
}

// run reindexes repo now (or queues it behind a running pass) and logs which
// of the two happened.
func (rx *reindexer) run(ctx context.Context, repo indexer.RepoConfig, reason string) indexer.Result {
	res := rx.idx.RequestReindex(ctx, repo)
	if res.Locked {
		slog.Info("reindex queued behind running pass", "repo", repo.Name, "reason", reason)
		return res
	}
	slog.Info("reindex done", "repo", repo.Name, "reason", reason, "failed", res.Err != nil,
		"files", res.ProcessedFiles, "chunks", res.TotalChunks)
	rx.idx.UpdateReadiness(ctx, rx.ready, res)
	return res
}

func searchHandler(searcher *fusionSearcher, idx *indexer.Indexer, scope store.SearchScope) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		query, err := req.RequireString("query")
		if err != nil {
			return mcp.NewToolResultError("query parameter is required"), nil
		}

		k := 5
		if kVal, err := req.RequireFloat("k"); err == nil {
			if !math.IsNaN(kVal) && !math.IsInf(kVal, 0) {
				k = int(math.Round(kVal))
			}
		}
		if k < 1 {
			k = 1
		}
		if k > 20 {
			k = 20
		}

		selection, err := requestSources(idx, req)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		filter := selection.filter(scope)

		mode := modeAccurate
		if m, err := req.RequireString("mode"); err == nil && m != "" {
			switch strings.ToLower(m) {
			case modeFast:
				mode = modeFast
			case modeAccurate:
				mode = modeAccurate
			default:
				return mcp.NewToolResultError(fmt.Sprintf("unknown mode %q — use %q or %q", m, modeAccurate, modeFast)), nil
			}
		}

		// The MCP transport imposes no deadline of its own, so a wedged index
		// query would hold the connection until the client gives up.
		ctx, cancel := context.WithTimeout(ctx, searchDeadline)
		defer cancel()

		started := time.Now()
		results, stats, err := searcher.searchDocuments(ctx, query, k, filter, mode)
		path := "hybrid"
		if stats.FTSReason != "" {
			path = stats.FTSReason
		}
		outcome := "ok"
		if err != nil {
			outcome = "error"
		}
		defer func() {
			metrics.MCPSearchDuration.WithLabelValues(mode, path, outcome).Observe(time.Since(started).Seconds())
		}()
		// Only successful searches carry a meaningful duration; a failure that
		// returned in microseconds would otherwise skew the latency histogram
		// towards zero and mask a real slowdown.
		if err == nil {
			defer func() {
				metrics.FusionSearchDuration.WithLabelValues(stats.Mode).Observe(time.Since(started).Seconds())
			}()
		}
		if err != nil {
			metrics.FusionSearchFailures.WithLabelValues(stats.Mode).Inc()
			slog.Error("search failed", "reason", lookupFailure(err), "mode", stats.Mode)
			return mcp.NewToolResultError("search failed"), nil
		}
		slog.Debug("search served",
			"mode", stats.Mode, "chunks", stats.Chunks, "headings", stats.Headings,
			"rerank_ok", stats.RerankOK, "rerank_backend", stats.RerankBackend,
			"elapsed_ms", stats.Elapsed.Milliseconds())

		res := formatSearchResults(ctx, idx, filter, results, len(results) > 0 && mode == modeAccurate && !stats.RerankOK && stats.FTSReason == "")
		selection.describe(res.StructuredContent.(map[string]any))
		if stats.FTSReason != "" {
			note := "Embedding unavailable. Showing full-text-only results."
			res.Content[0] = mcp.NewTextContent(note + "\n\n" + res.Content[0].(mcp.TextContent).Text)
			meta := res.StructuredContent.(map[string]any)
			meta["degraded"] = true
			meta["retrieval_mode"] = "fts_only"
			meta["reason"] = stats.FTSReason
		}
		addSourceStatus(ctx, res, searcher.st, idx, filter, selection.repo, results)
		return res, nil
	}
}

type sectionReference struct {
	Repo     string `json:"repo"`
	Filename string `json:"filename"`
	Root     bool   `json:"root"`
	Revision string `json:"expected_revision"`
	Heading  string `json:"heading_path,omitempty"`
	Excerpt  string `json:"excerpt,omitempty"`
}
type searchCitation struct {
	searchEntry
	Section  *sectionmeta.Meta `json:"section,omitempty"`
	Source   string            `json:"source"`
	Revision string            `json:"revision,omitempty"`
	Read     *sectionReference `json:"read_section,omitempty"`
}

func formatSearchResults(ctx context.Context, idx *indexer.Indexer, filter store.SearchFilter, results []fusionResult, degraded bool) *mcp.CallToolResult {
	var b, records strings.Builder
	if degraded {
		b.WriteString(searchRerankUnavailable + "\n\n")
	}
	cited := citeResults(ctx, idx, filter, results, true)
	citations := make([]searchCitation, 0, len(cited))
	for _, c := range cited {
		r, entry, ref := c.result, c.entry, c.ref
		if r.Source == "heading" {
			fmt.Fprintf(&b, "Result %d is a heading-only match; read the section before citing it.\n", len(citations)+1)
		}
		cite := searchCitation{searchEntry: entry, Source: r.Source, Revision: ref.Revision}
		facts := r.SectionMeta
		if facts == nil {
			m := sectionmeta.Describe(r.Path, "")
			facts = &m
		}
		if *facts != (sectionmeta.Meta{}) {
			cite.Section = facts
		}

		if ref.Revision != "" {
			cite.Read = &ref
		}
		citations = append(citations, cite)
		entry.writeLabel(&records)
		fmt.Fprintf(&records, "---\nText: %s\n---\n\n", r.Text)
	}
	if len(citations) == 0 {
		fmt.Fprintf(&b, "No documents found in scope %s.", filter.Scope)
	}
	result := mcp.NewToolResultText(b.String() + records.String())
	result.StructuredContent = map[string]any{"results": citations, "scope": filter.Scope}
	return result
}

// citedResult is a search result with what it takes to read it again.
type citedResult struct {
	result fusionResult
	entry  searchEntry
	ref    sectionReference
}

// citeResults keeps the results which the filter admits and pins each to the
// revision of the text it came from, where that can be told. A heading without a
// stored revision is pinned to the current file. With resolve this is done only
// if the file holds the heading, which parses it without any bounds; a caller
// without resolve has to check the heading itself.
func citeResults(ctx context.Context, idx *indexer.Indexer, filter store.SearchFilter, results []fusionResult, resolve bool) []citedResult {
	cited := make([]citedResult, 0, len(results))
	for _, r := range results {
		entry, ok := describeSearchEntry(idx, filter, r.Repo, r.Path)
		if !ok {
			continue
		}
		ref := sectionReference{Repo: r.Repo, Filename: r.Path, Root: true, Revision: r.Revision}
		if r.Source == "heading" {
			ref.Heading = r.Text
			// Older heading rows and Atlas can lack a per-file heading version.
			if ref.Revision == "" {
				doc, err := idx.ReadDocument(ctx, r.Repo, r.Path, "")
				if err == nil && !doc.Truncated && resolve {
					_, err = markdown.FindSection(string(doc.Content), r.Text, true)
				}
				if err == nil && !doc.Truncated {
					ref.Revision = doc.Revision
				}
			}
		} else {
			ref.Excerpt = r.Text
		}
		cited = append(cited, citedResult{result: r, entry: entry, ref: ref})
	}
	return cited
}

func indexHandler(idx *indexer.Indexer, rx *reindexer) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		actor := auth.ActorFromContext(ctx)
		// An argument of another type is refused before anything is indexed.
		repoName, err := searchRepoArgument(req)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		force, err := boolArgument(req, "force_reindex")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		slog.Info("index_documents invoked", "actor", actor, "repo", repoName, "force_reindex", force)

		repos := idx.Repos()
		_, named := req.GetArguments()["workspace"]
		// While there is one workspace a call without these arguments is answered
		// as before, and a given one is checked as with several.
		_, all := req.GetArguments()["all_workspaces"]
		if named || namesWorkspaces(repos) || all && offersWorkspaces(repos) {
			selection, err := requestSources(idx, req)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if repoName != "" && len(selection.sources) == 0 {
				return mcp.NewToolResultError(fmt.Sprintf("unknown repo: %s", repoName)), nil
			}
			repos = selection.sources
		} else if repoName != "" {
			repo, ok := idx.FindRepo(repoName)
			if !ok {
				return mcp.NewToolResultError(fmt.Sprintf("unknown repo: %s", repoName)), nil
			}
			repos = []indexer.RepoConfig{repo}
		}
		// Indexing takes minutes; tying it to the MCP request would let a
		// client timeout cancel a full reindex halfway.
		names := make([]string, 0, len(repos))
		for _, repo := range repos {
			rx.manual(repo, force)
			names = append(names, repo.Name)
		}

		data, err := json.Marshal(map[string]any{"status": "accepted", "repos": names, "force_reindex": force})
		if err != nil {
			return mcp.NewToolResultError("failed to marshal result"), nil
		}
		return mcp.NewToolResultText(string(data)), nil
	}
}

func clearHandler(st store.VectorStore, rx *reindexer) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		actor := auth.ActorFromContext(ctx)
		slog.Warn("clear_index invoked — destructive operation", "actor", actor)
		var repos []indexer.RepoConfig
		err := rx.idx.ClearIndex(ctx, func() error { return st.Clear(ctx) }, func() {
			// The pod has nothing to serve until the rebuild writes chunks again.
			repos = rx.idx.Repos()
			if len(repos) > 0 || !rx.emptyIsReady {
				rx.ready.Store(false)
			}
		})
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("failed to clear: %v", err)), nil
		}
		for _, repo := range repos {
			rx.manual(repo, false)
		}
		slog.Warn("clear_index completed, rebuild started", "actor", actor)
		return mcp.NewToolResultText(`{"message":"index cleared, rebuild started"}`), nil
	}
}

func getDocumentHandler(idx *indexer.Indexer) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		filename, err := req.RequireString("filename")
		if err != nil {
			return mcp.NewToolResultError("filename parameter is required"), nil
		}
		name, err := documentRepo(idx, req, false)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		root, _ := req.RequireBool("root")
		repo, full, _, err := resolveDocPath(idx, name, filename, root)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		doc, err := idx.ReadDocument(ctx, repo, full, "")
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("failed to get document: %v", err)), nil
		}
		header := fmt.Sprintf("File: **%s**", filename)
		switch {
		case doc.Truncated:
			header += fmt.Sprintf(" | TRUNCATED to the first %d bytes — the file is larger; do not write this copy back", len(doc.Content))
		case doc.Pinned:
			header += fmt.Sprintf(" | revision: `%s`", doc.Revision)
		}
		return withSource(idx, repo, full, mcp.NewToolResultText(header+"\n---\n"+string(doc.Content))), nil
	}
}

func listDocumentsHandler(st store.VectorStore, idx *indexer.Indexer) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		selection, err := requestSources(idx, req)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		prefix, _ := req.RequireString("prefix")

		// An empty store filter also includes repositories retired from the configuration.
		var paths []string
		var grouped strings.Builder
		filter := selection.filter(store.ScopeAll)
		for _, source := range selection.sources {
			files, err := st.ListPaths(ctx, source.Name)
			if err != nil {
				return mcp.NewToolResultError("failed to list documents"), nil
			}
			first := len(paths)
			for _, file := range files {
				if filter.Matches(source.Name, file) && strings.HasPrefix(file, prefix) {
					paths = append(paths, file)
				}
			}
			if own := paths[first:]; len(own) > 0 {
				slices.Sort(own)
				fmt.Fprintf(&grouped, "**%s**\n- %s\n", sourceHeading(source, selection.explicit), strings.Join(own, "\n- "))
			}
		}
		// Clients can have documents of the same name: keep them apart.
		if selection.explicit && len(paths) > 0 {
			return mcp.NewToolResultText(grouped.String()), nil
		}
		slices.Sort(paths)
		paths = slices.Compact(paths)

		var b strings.Builder
		for _, p := range paths {
			fmt.Fprintf(&b, "- %s\n", p)
		}

		if len(paths) == 0 {
			return mcp.NewToolResultText("No documents found."), nil
		}
		return mcp.NewToolResultText(b.String()), nil
	}
}

func regexScanHandler(st store.VectorStore, idx *indexer.Indexer) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		pattern, err := req.RequireString("pattern")
		if err != nil {
			return mcp.NewToolResultError("pattern parameter is required"), nil
		}

		scope, err := requestScope(req)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		selection, err := requestSources(idx, req)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		filter := selection.filter(scope)

		limit := 50
		if v, err := req.RequireFloat("limit"); err == nil {
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				limit = int(math.Round(v))
			}
		}
		if limit < 1 {
			limit = 1
		}
		if limit > 200 {
			limit = 200
		}

		results, err := st.RegexScan(ctx, pattern, filter, limit)
		if err != nil {
			slog.Error("regex scan failed", "reason", lookupFailure(err))
			if isQueryTimeout(err) {
				return mcp.NewToolResultError("regex scan timed out: pattern may be too complex"), nil
			}
			return mcp.NewToolResultError("regex scan failed: check pattern syntax"), nil
		}

		type regexMatch struct {
			searchEntry
			Match string `json:"match"`
		}
		matches := make([]regexMatch, 0, len(results))
		var b strings.Builder
		for _, r := range results {
			entry, ok := describeSearchEntry(idx, filter, r.Repo, r.Path)
			if !ok {
				continue
			}
			entry.writeLabel(&b)
			fmt.Fprintf(&b, "Match: `%s`\n\n", r.Text)
			matches = append(matches, regexMatch{entry, r.Text})
		}
		res := mcp.NewToolResultText(fmt.Sprintf("Found %d matches in scope %s.\n\n", len(matches), scope) + b.String())
		meta := map[string]any{"scope": scope, "results": matches}
		selection.describe(meta)
		res.StructuredContent = meta
		return res, nil
	}
}

// resolveRepo returns repo config and validated full path for document operations.
// When root is true, path is relative to repo root (repo.Path prefix is not added).
func resolveRepo(idx *indexer.Indexer, repoName, relPath string, root bool) (indexer.RepoConfig, string, error) {
	if repoName == "" {
		repoName = "knowledge-base"
	}
	repo, ok := idx.FindRepo(repoName)
	if !ok {
		return indexer.RepoConfig{}, "", fmt.Errorf("unknown repo: %s", repoName)
	}
	if !repo.IsGit() {
		return indexer.RepoConfig{}, "", fmt.Errorf("repo %s is read-only", repoName)
	}

	full, err := repo.ResolvePath(relPath, root)
	return repo, full, err
}

// gitTools names the tool behind each write to a Git source and the status it
// reports.
var gitTools = map[string]struct{ tool, status string }{
	indexer.GitCreate: {"create_document", "created"},
	indexer.GitUpdate: {"update_document", "updated"},
	indexer.GitDelete: {"delete_document", "deleted"},
	indexer.GitPatch:  {"patch_section", "patched"},
	indexer.GitInsert: {"insert_section", "inserted"},
}

// writeGit runs one write to a Git source and reports it. The extra
// fields are added to a successful answer.
func writeGit(ctx context.Context, idx *indexer.Indexer, rx *reindexer, repo indexer.RepoConfig, displayPath string, change indexer.GitChange, extra ...string) *mcp.CallToolResult {
	// Without a subject the actor trailer would become the subject.
	if strings.TrimSpace(change.Message) == "" {
		return mcp.NewToolResultError("commit_message must not be empty")
	}
	actor, tool := auth.ActorFromContext(ctx), gitTools[change.Op].tool
	change.Message = annotateCommit(change.Message, actor)
	written, err := idx.WriteGit(ctx, repo, change)
	attrs := []any{"actor", actor, "repo", repo.Name, "path", change.Path, "op", change.Op, "outcome", indexer.WriteOutcome(err)}
	if err != nil {
		// The reason is written by the server and holds no remote diagnostics.
		// A refused section edit quotes headings, which stay out of the log.
		reason, answer := err.Error(), err.Error()
		var lost *subsectionsLostError
		switch {
		case errors.As(err, &lost):
			reason = fmt.Sprintf("replace would drop %d subsections", len(lost.missing))
		case errors.Is(err, indexer.ErrEditRefused):
			reason = "the edit does not apply to the document"
		}
		slog.Warn("Git write failed", append(attrs, "reason", reason)...)
		if errors.Is(err, indexer.ErrWriteUnknown) {
			rx.after(repo, tool)
			if change.Edit != nil {
				answer += ". Repeating an insert or append that did land adds the text twice"
			}
		}
		return mcp.NewToolResultError(answer)
	}
	slog.Info("Git write committed", append(attrs, "commit", written.Commit)...)
	rx.after(repo, tool)
	fields := map[string]string{"status": gitTools[change.Op].status, "path": displayPath, "repo": repo.Name}
	if labelled(idx) {
		// The path is the one of the request. The file cannot be mistaken for
		// that of another client in the same repository.
		fields["workspace"], fields["workspace_name"], fields["file"] = repo.WorkspaceID, repo.WorkspaceName, change.Path
	}
	for i := 0; i+1 < len(extra); i += 2 {
		fields[extra[i]] = extra[i+1]
	}
	if written.Commit != "" {
		fields["commit"] = written.Commit
	}
	if written.Revision != "" {
		fields["revision"] = written.Revision
	}
	return writeResult(fields)
}

// sqlstateQueryCanceled is PostgreSQL's query_canceled (statement_timeout).
const sqlstateQueryCanceled = "57014"

// isQueryTimeout reports whether a store error is PostgreSQL cancelling the
// statement (statement_timeout, SQLSTATE 57014) or our own deadline.
func isQueryTimeout(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == sqlstateQueryCanceled {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// writeResult renders a write tool's JSON answer.
func writeResult(fields map[string]string) *mcp.CallToolResult {
	data, _ := json.Marshal(fields)
	return mcp.NewToolResultText(string(data))
}

// annotateCommit appends a trailer identifying the MCP actor that triggered
// the write. Needed because all commits go under the vedasila deploy token,
// so git history alone can't tell "who changed this" — the trailer and the
// matching slog line together form the audit trail.
func annotateCommit(msg, actor string) string {
	// A name from a token must not start a trailer of its own.
	actor = strings.Join(strings.FieldsFunc(actor, func(r rune) bool { return r == '\r' || r == '\n' }), " ")
	return fmt.Sprintf("%s\n\nmcp-actor: %s", strings.TrimRight(msg, "\n"), actor)
}

func createDocumentHandler(idx *indexer.Indexer, rx *reindexer) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path, err := req.RequireString("path")
		if err != nil {
			return mcp.NewToolResultError("path parameter is required"), nil
		}
		content, err := req.RequireString("content")
		if err != nil {
			return mcp.NewToolResultError("content parameter is required"), nil
		}
		commitMsg, err := req.RequireString("commit_message")
		if err != nil {
			return mcp.NewToolResultError("commit_message parameter is required"), nil
		}

		repoName, err := documentRepo(idx, req, true)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		root, _ := req.RequireBool("root")
		repo, fullPath, err := resolveRepo(idx, repoName, path, root)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return writeGit(ctx, idx, rx, repo, path, indexer.GitChange{Op: indexer.GitCreate, Path: fullPath, Content: content, Message: commitMsg}), nil
	}
}

func updateDocumentHandler(idx *indexer.Indexer, rx *reindexer) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path, err := req.RequireString("path")
		if err != nil {
			return mcp.NewToolResultError("path parameter is required"), nil
		}
		content, err := req.RequireString("content")
		if err != nil {
			return mcp.NewToolResultError("content parameter is required"), nil
		}
		commitMsg, err := req.RequireString("commit_message")
		if err != nil {
			return mcp.NewToolResultError("commit_message parameter is required"), nil
		}
		expected, _ := req.RequireString("expected_revision")
		if expected == "" {
			return mcp.NewToolResultError(revisionRequired), nil
		}

		repoName, err := documentRepo(idx, req, true)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		root, _ := req.RequireBool("root")
		repo, fullPath, err := resolveRepo(idx, repoName, path, root)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return writeGit(ctx, idx, rx, repo, path, indexer.GitChange{Op: indexer.GitUpdate, Path: fullPath, Content: content, Revision: expected, Message: commitMsg}), nil
	}
}

func deleteDocumentHandler(idx *indexer.Indexer, rx *reindexer) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		path, err := req.RequireString("path")
		if err != nil {
			return mcp.NewToolResultError("path parameter is required"), nil
		}
		commitMsg, err := req.RequireString("commit_message")
		if err != nil {
			return mcp.NewToolResultError("commit_message parameter is required"), nil
		}
		expected, _ := req.RequireString("expected_revision")
		if expected == "" {
			return mcp.NewToolResultError(revisionRequired), nil
		}

		repoName, err := documentRepo(idx, req, true)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		root, _ := req.RequireBool("root")
		repo, fullPath, err := resolveRepo(idx, repoName, path, root)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return writeGit(ctx, idx, rx, repo, path, indexer.GitChange{Op: indexer.GitDelete, Path: fullPath, Revision: expected, Message: commitMsg}), nil
	}
}

// --- Section-level tool handlers ---

// Raw PostgreSQL and dial errors can contain data or connection details.
func lookupFailure(err error) string {
	var upstream interface{ StatusCode() int }
	var pgErr *pgconn.PgError
	var connectErr *pgconn.ConnectError
	var netErr net.Error
	switch {
	case err == nil:
		return "none"
	case errors.As(err, &upstream):
		return fmt.Sprintf("HTTP %d", upstream.StatusCode())
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case isQueryTimeout(err), errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.As(err, &pgErr):
		if pgErr.Code == "42P01" {
			return "missing_table"
		}
		if strings.HasPrefix(pgErr.Code, "08") {
			return "connection"
		}
		return "database"
	case errors.As(err, &connectErr), errors.As(err, &netErr):
		return "connection"
	default:
		return "unknown"
	}
}

func getTOCHandler(st store.VectorStore, idx *indexer.Indexer) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		filename, err := req.RequireString("filename")
		if err != nil {
			return mcp.NewToolResultError("filename parameter is required"), nil
		}

		repoName, err := documentRepo(idx, req, false)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		maxDepth := 6
		if v, err := req.RequireFloat("max_depth"); err == nil && !math.IsNaN(v) {
			maxDepth = int(math.Round(v))
		}
		if maxDepth < 1 {
			maxDepth = 1
		}
		if maxDepth > 6 {
			maxDepth = 6
		}

		root, _ := req.RequireBool("root")
		resolvedRepo, fullPath, snapshot, err := resolveDocPath(idx, repoName, filename, root)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		// An old duplicate suffix can identify a different section after
		// a parser upgrade. Never expose unverified Git Markdown paths,
		// even briefly while a previous replica is still writing.
		versioned := !snapshot && indexer.IsMarkdownPath(fullPath)
		// Rows can outlive a change of the configured path or extensions. The
		// live read below decides about a path which is no longer selected.
		source, ok := idx.FindRepo(resolvedRepo)
		indexed := ok && source.Indexes(fullPath)
		var rows []store.HeadingRow
		if !indexed {
			slog.Debug("get_toc: path not selected for the index", "repo", resolvedRepo, "path", fullPath)
		} else if versioned {
			if reader, ok := st.(store.CurrentHeadingReader); ok {
				rows, err = reader.ListCurrentHeadingsForFile(ctx, resolvedRepo, fullPath, maxDepth, indexer.HeadingParserVersion)
			}
		} else {
			rows, err = st.ListHeadingsForFile(ctx, resolvedRepo, fullPath, maxDepth)
		}
		if err != nil {
			slog.Warn("get_toc: heading lookup failed", "repo", resolvedRepo, "path", fullPath, "reason", lookupFailure(err))
		}

		if err == nil && len(rows) > 0 {
			var b strings.Builder
			for _, h := range rows {
				indent := strings.Repeat("  ", h.Level-1)
				fmt.Fprintf(&b, "%s- %s (lines %d–%d)\n", indent, h.HeadingPath, h.LineStart+1, h.LineEnd)
			}
			return withSource(idx, resolvedRepo, fullPath, mcp.NewToolResultText(b.String())), nil
		}

		// Stale or missing index — fall back to live fetch + parse and bump
		// the stale counter. Happens for files that haven't been indexed yet
		// or whose heading rows are still pending the worker.
		if indexed {
			metrics.HeadingIndexStale.WithLabelValues(resolvedRepo).Inc()
			slog.Warn("get_toc: PG index missing or stale, falling back to live parse",
				"repo", resolvedRepo, "path", fullPath)
		}

		doc, err := idx.ReadDocument(ctx, resolvedRepo, fullPath, "")
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("failed to get document: %v", err)), nil
		}
		if doc.Truncated {
			return mcp.NewToolResultError("cannot build a complete TOC: document exceeds the size limit"), nil
		}
		headings := markdown.BuildTOC(string(doc.Content), maxDepth)
		if len(headings) == 0 {
			return mcp.NewToolResultText("No headings found in this document."), nil
		}

		var b strings.Builder
		for _, h := range headings {
			indent := strings.Repeat("  ", h.Level-1)
			fmt.Fprintf(&b, "%s- %s (lines %d–%d)\n", indent, h.Path, h.LineStart+1, h.LineEnd)
		}
		return withSource(idx, resolvedRepo, fullPath, mcp.NewToolResultText(b.String())), nil
	}
}

func readSectionHandler(st store.VectorStore, idx *indexer.Indexer) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		filename, err := req.RequireString("filename")
		if err != nil {
			return mcp.NewToolResultError("filename parameter is required"), nil
		}
		headingPath, _ := req.RequireString("heading_path")
		excerpt, _ := req.RequireString("excerpt")
		revision, _ := req.RequireString("expected_revision")
		if (headingPath == "") == (excerpt == "") {
			return mcp.NewToolResultError("provide exactly one of heading_path or excerpt"), nil
		}

		repoName, err := documentRepo(idx, req, false)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		includeChildren := true
		if v, err := req.RequireBool("include_children"); err == nil {
			includeChildren = v
		}

		root, _ := req.RequireBool("root")

		resolvedRepo, fullPath, _, err := resolveDocPath(idx, repoName, filename, root)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		// The same heading can survive a parser upgrade or a document edit
		// while its indexed end still spans a neighbour. Only the live parse
		// can verify both boundaries and identify the first real child.
		doc, err := idx.ReadDocument(ctx, resolvedRepo, fullPath, revision)
		if err != nil {
			message := err.Error()
			if revision != "" {
				message += "; repeat the original search with the same tool and scope"
			}
			return mcp.NewToolResultError(message), nil
		}
		if doc.Truncated {
			return mcp.NewToolResultError("cannot verify section: source exceeds the size limit"), nil
		}
		content := doc.Content
		if excerpt != "" {
			if !indexer.IsMarkdownPath(fullPath) {
				// Code and configuration passages can include generated file headers
				// and manifest descriptions. Reproduce the indexed representation.
				if !indexer.HasSourceChunk(fullPath, string(content), excerpt) {
					return mcp.NewToolResultError("passage is absent from this revision"), nil
				}
				return labelReadSection(idx, resolvedRepo, fullPath, excerpt), nil
			}
			headingPath, err = markdown.ExcerptHeading(string(content), excerpt)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if headingPath == "" {
				return labelReadSection(idx, resolvedRepo, fullPath, excerpt), nil
			}
		}
		sec, err := markdown.FindSection(string(content), headingPath, includeChildren)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		// PG stores the full range only. Keep reporting stale entries while
		// the index catches up, but never slice live content by unverified rows.
		if includeChildren {
			row, lookupErr := st.GetHeadingByPath(ctx, resolvedRepo, fullPath, headingPath)
			if lookupErr != nil || row == nil || row.HeadingPath != sec.Path ||
				row.LineStart != sec.LineStart || row.LineEnd != sec.LineEnd {
				metrics.HeadingIndexStale.WithLabelValues(resolvedRepo).Inc()
				slog.Warn("read_section: missing or stale PG range, using live parse",
					"repo", resolvedRepo, "path", fullPath, "reason", lookupFailure(lookupErr))
			}
		}
		return labelReadSection(idx, resolvedRepo, fullPath, fmt.Sprintf("File: **%s** | Section: **%s**\n---\n%s", filename, sec.Path, sec.Content)), nil
	}
}

// sectionEditNote tells agents how section edits treat concurrent changes.
const sectionEditNote = "The edit is applied to the current file of the branch, so no revision is needed; of two edits of one section the later one wins."

const (
	patchReplaceBody = "replace_body"
	patchReplace     = "replace"
	patchAppend      = "append"
	patchPrepend     = "prepend"
	patchDelete      = "delete"
)

var (
	patchSectionOperations               = []string{patchReplaceBody, patchReplace, patchAppend, patchPrepend, patchDelete}
	patchSectionTool, patchSectionSchema = newPatchSectionTool()
)

func newPatchSectionTool() (mcp.Tool, *jsonschema.Resolved) {
	tool := mcp.NewTool("patch_section",
		mcp.WithDescription("Modify a section in a Git document and commit to the configured branch. "+sectionEditNote+"\n\n"+
			"Ops:\n"+
			"- replace_body: replace only the section's own text (heading line to its first nested subheading). Heading and subsections stay untouched. Use this to fix a paragraph or table of a section. content = body text without headings.\n"+
			"- replace: replace the WHOLE section, heading line AND all nested subsections, with content. content must start with the heading and must contain every subsection to keep. If a current subsection is missing from content, the call is refused and nothing is committed; pass drop_children=true to delete them on purpose.\n"+
			"- append / prepend: add content at the end of the section's own text (before the first subsection) / right after the heading.\n"+
			"- delete: remove the section with its subsections."),
		mcp.WithString("filename", mcp.Required(), mcp.Description("Relative path to the document")),
		mcp.WithString("heading_path", mcp.Required(), mcp.Description("Heading path from get_toc")),
		mcp.WithString("op", mcp.Required(), mcp.Enum(patchSectionOperations...),
			mcp.Description("Required operation. One of: "+strings.Join(patchSectionOperations, ", ")+". Prefer 'replace_body' to edit the text of a section. 'replace' replaces the section together with its subsections.")),
		mcp.WithString("content", mcp.Description("New content (required for replace_body/replace/append/prepend, ignored for delete)")),
		mcp.WithBoolean("drop_children", mcp.Description("Only for op=replace: allow deleting nested subsections that are absent from content (default: false — the call is refused instead)"), mcp.DefaultBool(false)),
		mcp.WithString("commit_message", mcp.Required(), mcp.Description("Git commit message")),
		mcp.WithString("repo", mcp.Description("Repository name (default: 'knowledge-base')")),
		mcp.WithBoolean("root", mcp.Description("If true, path is relative to repo root"), mcp.DefaultBool(false)),
	)
	// Compile the same input schema that the MCP server publishes in tools/list.
	wire, err := json.Marshal(tool.InputSchema)
	if err != nil {
		panic(fmt.Errorf("marshal patch_section input schema: %w", err))
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(wire, &schema); err != nil {
		panic(fmt.Errorf("decode patch_section input schema: %w", err))
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		panic(fmt.Errorf("resolve patch_section input schema: %w", err))
	}
	return tool, resolved
}

func patchSectionInputError(args map[string]any) *mcp.CallToolResult {
	if args == nil {
		return mcp.NewToolResultError("patch_section: arguments must be an object")
	}
	schema := patchSectionSchema.Schema()
	for _, field := range schema.Required {
		if _, ok := args[field]; !ok {
			return mcp.NewToolResultErrorf("patch_section: %s is required", field)
		}
	}
	// The schema decides validity. Use its field names and types to explain a
	// rejection without exposing the submitted values in validation errors.
	for _, field := range slices.Sorted(maps.Keys(schema.Properties)) {
		value, present := args[field]
		if !present {
			continue
		}
		var matches bool
		expected := schema.Properties[field].Type
		switch expected {
		case "string":
			_, matches = value.(string)
		case "boolean":
			_, matches = value.(bool)
		default:
			continue
		}
		if !matches {
			return mcp.NewToolResultErrorf("patch_section: %s must be of type %s", field, expected)
		}
	}
	if op, ok := args["op"].(string); ok && !slices.Contains(patchSectionOperations, op) {
		return mcp.NewToolResultErrorf("patch_section: op must be one of %s", strings.Join(patchSectionOperations, ", "))
	}
	return mcp.NewToolResultError("patch_section: invalid arguments")
}

// patchSectionHandler intentionally does NOT consult document_headings for
// line ranges. Write paths must re-parse freshly fetched content because the
// PG heading index can lag commits by up to a few seconds (worker tick).
func patchSectionHandler(idx *indexer.Indexer, rx *reindexer) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if err := patchSectionSchema.Validate(req.GetRawArguments()); err != nil {
			return patchSectionInputError(req.GetArguments()), nil
		}

		op := req.GetString("op", "")
		content := req.GetString("content", "")
		if op != patchDelete && content == "" {
			return mcp.NewToolResultErrorf("patch_section: content is required for %s", op), nil
		}

		filename := req.GetString("filename", "")
		headingPath := req.GetString("heading_path", "")
		commitMsg := req.GetString("commit_message", "")
		dropChildren := req.GetBool("drop_children", false)
		repoName, err := documentRepo(idx, req, true)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		root := req.GetBool("root", false)
		repo, fullPath, err := resolveRepo(idx, repoName, filename, root)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		edit := func(original string) (string, error) {
			return applySectionPatch(original, op, headingPath, content, dropChildren)
		}
		return writeGit(ctx, idx, rx, repo, filename, indexer.GitChange{Op: indexer.GitPatch, Path: fullPath, Edit: edit, Message: commitMsg}, "op", op), nil
	}
}

// applySectionPatch applies one patch_section op to the document text and
// returns the new text. op=replace refuses with *subsectionsLostError when
// content would silently drop nested subsections, unless dropChildren is set.
func applySectionPatch(original, op, headingPath, content string, dropChildren bool) (string, error) {
	switch op {
	case patchReplaceBody:
		return markdown.ReplaceSectionBody(original, headingPath, content)
	case patchReplace:
		if !dropChildren {
			missing, err := markdown.MissingSubsections(original, headingPath, content)
			if err != nil {
				return "", err
			}
			if len(missing) > 0 {
				return "", &subsectionsLostError{headingPath: headingPath, missing: missing}
			}
		}
		return markdown.ReplaceSection(original, headingPath, content)
	case patchAppend:
		return markdown.AppendToSection(original, headingPath, content)
	case patchPrepend:
		return markdown.PrependToSection(original, headingPath, content)
	case patchDelete:
		return markdown.DeleteSection(original, headingPath)
	}
	return "", errors.New("patch_section: unsupported op")
}

// subsectionsLostError is a refused op=replace. Its text is addressed to the
// calling agent: which subsections would vanish and the three ways forward.
type subsectionsLostError struct {
	headingPath string
	missing     []string
}

func (e *subsectionsLostError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "refused: op=replace replaces the section %q together with all its nested subsections, and %d of them are missing from content, so they would be deleted:\n", e.headingPath, len(e.missing))
	for _, m := range e.missing {
		b.WriteString("  - " + m + "\n")
	}
	b.WriteString("Nothing was committed. Choose one:\n")
	b.WriteString("  1. op=replace_body — replace only the section's own text up to its first subsection; subsections stay as they are (usual choice for fixing a paragraph or table);\n")
	b.WriteString("  2. op=replace with content that includes these subsections (read the full section with read_section first);\n")
	b.WriteString("  3. op=replace with drop_children=true — delete these subsections on purpose.")
	return b.String()
}

// insertSectionHandler intentionally does NOT consult document_headings for
// line ranges. Write paths must re-parse freshly fetched content because the
// PG heading index can lag commits by up to a few seconds (worker tick).
func insertSectionHandler(idx *indexer.Indexer, rx *reindexer) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		filename, err := req.RequireString("filename")
		if err != nil {
			return mcp.NewToolResultError("filename parameter is required"), nil
		}
		headingPath, err := req.RequireString("heading_path")
		if err != nil {
			return mcp.NewToolResultError("heading_path parameter is required"), nil
		}
		position, err := req.RequireString("position")
		if err != nil {
			return mcp.NewToolResultError("position parameter is required"), nil
		}
		content, err := req.RequireString("content")
		if err != nil {
			return mcp.NewToolResultError("content parameter is required"), nil
		}
		commitMsg, err := req.RequireString("commit_message")
		if err != nil {
			return mcp.NewToolResultError("commit_message parameter is required"), nil
		}

		// Preserve leading indentation: an indented code example is not
		// a heading, even if its trimmed text starts with '#'.
		var firstLine string
		for line := range strings.SplitSeq(content, "\n") {
			if strings.TrimSpace(line) != "" {
				firstLine = line
				break
			}
		}
		headings := markdown.ParseHeadings(firstLine)
		if len(headings) == 0 {
			return mcp.NewToolResultError("content must start with a valid heading line (e.g. '## New Section')"), nil
		}

		repoName, err := documentRepo(idx, req, true)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		root, _ := req.RequireBool("root")
		repo, fullPath, err := resolveRepo(idx, repoName, filename, root)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		edit := func(original string) (string, error) {
			return markdown.InsertAtSection(original, headingPath, position, content)
		}
		return writeGit(ctx, idx, rx, repo, filename, indexer.GitChange{Op: indexer.GitInsert, Path: fullPath, Edit: edit, Message: commitMsg}, "position", position), nil
	}
}

func browseDocumentsHandler(st store.VectorStore, idx *indexer.Indexer) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		selection, err := requestSources(idx, req)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		prefix, _ := req.RequireString("prefix")

		headingDepth := 0
		if v, err := req.RequireFloat("heading_depth"); err == nil && !math.IsNaN(v) {
			headingDepth = int(math.Round(v))
		}
		if headingDepth < 0 {
			headingDepth = 0
		}
		if headingDepth > 6 {
			headingDepth = 6
		}

		type repoEntry struct {
			name, label string
			paths       []string
		}
		var repos []repoEntry
		filter := selection.filter(store.ScopeAll)
		for _, source := range selection.sources {
			repo := source.Name
			paths, err := st.ListPaths(ctx, repo)
			if err != nil {
				if selection.repo != "" {
					return mcp.NewToolResultError("failed to list documents"), nil
				}
				slog.Warn("browse_documents: ListPaths failed", "repo", repo, "reason", lookupFailure(err))
				continue
			}
			if len(paths) > 0 {
				repos = append(repos, repoEntry{name: repo, label: sourceHeading(source, selection.explicit), paths: paths})
			}
		}

		var b strings.Builder

		for _, re := range repos {
			// Filter by prefix.
			var filtered []string
			for _, p := range re.paths {
				if filter.Matches(re.name, p) && (prefix == "" || strings.HasPrefix(p, prefix)) {
					filtered = append(filtered, p)
				}
			}
			if len(filtered) == 0 {
				continue
			}

			if selection.explicit || len(repos) > 1 {
				fmt.Fprintf(&b, "**%s**\n", re.label)
			}

			if headingDepth == 0 {
				// Files only.
				for _, p := range filtered {
					fmt.Fprintf(&b, "- %s\n", p)
				}
			} else {
				// Files + headings, served from PG document_headings index.
				// One SQL call per repo replaces the previous 200-file cap and
				// parallel file reads.
				hdgs, err := st.ListHeadingsByPrefix(ctx, re.name, prefix, headingDepth)
				if err != nil {
					slog.Warn("browse_documents: ListHeadingsByPrefix failed",
						"repo", re.name, "reason", lookupFailure(err))
					// Fallback to file list only on error.
					for _, p := range filtered {
						fmt.Fprintf(&b, "- %s\n", p)
					}
					continue
				}

				// Group headings by file path. ListHeadingsByPrefix orders by
				// (path, line_start), so per-file slices are already sorted.
				byPath := make(map[string][]store.HeadingRow, len(filtered))
				for _, h := range hdgs {
					byPath[h.Path] = append(byPath[h.Path], h)
				}

				for _, p := range filtered {
					fmt.Fprintf(&b, "- %s\n", p)
					for _, h := range byPath[p] {
						indent := strings.Repeat("  ", h.Level)
						fmt.Fprintf(&b, "%s- %s\n", indent, h.Title)
					}
				}
			}
		}

		if b.Len() == 0 {
			return mcp.NewToolResultText("No documents found."), nil
		}
		return mcp.NewToolResultText(b.String()), nil
	}
}

// searchHeadingsResult is a single hit returned by search_headings.
type searchHeadingsResult struct {
	searchEntry
	File        string            `json:"file"`
	HeadingPath string            `json:"heading_path"`
	Level       int               `json:"level"`
	Score       float64           `json:"score"`
	Read        *sectionReference `json:"read_section,omitempty"`
}

// searchHeadingsResponse is the JSON envelope for search_headings.
type searchHeadingsResponse struct {
	Scope              store.SearchScope      `json:"scope"`
	Workspaces         []workspaceRef         `json:"workspaces,omitempty"`
	Results            []searchHeadingsResult `json:"results"`
	Degraded           bool                   `json:"degraded"`
	BackfillInProgress bool                   `json:"backfill_in_progress"`
}

func searchHeadingsHandler(emb *embedder.Embedder, st store.VectorStore, idx *indexer.Indexer) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		query, err := req.RequireString("query")
		if err != nil {
			return mcp.NewToolResultError("query parameter is required"), nil
		}

		scope, err := requestScope(req)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		selection, err := requestSources(idx, req)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		repoName, filter := selection.repo, selection.filter(scope)
		eligible := filter.SearchRepos()
		hasSources := len(eligible) > 0

		maxResults := 20
		if v, err := req.RequireFloat("max_results"); err == nil && !math.IsNaN(v) {
			maxResults = int(math.Round(v))
		}
		if maxResults < 1 {
			maxResults = 1
		}
		if maxResults > 100 {
			maxResults = 100
		}

		// Use "all" as the metric label for a search without a repository.
		repoLabel := repoName
		if repoLabel == "" {
			repoLabel = "all"
		} else if len(filter.Repos) == 0 {
			repoLabel = "unknown"
		}
		timer := prometheus.NewTimer(metrics.SearchHeadingsDuration.WithLabelValues(repoLabel))
		defer timer.ObserveDuration()

		// Try to embed the query. On failure or timeout, fall back to FTS-only
		// (queryVec=nil) so search still works while Ollama is busy/down.
		embedCtx, embedCancel := context.WithTimeout(ctx, 3*time.Second)
		defer embedCancel()
		var queryVec []float32
		if hasSources {
			if vec, err := emb.EmbedSingle(embedCtx, query); err == nil && validQueryVector(emb, vec) {
				queryVec = vec
			} else {
				slog.Debug("search_headings: embed failed, falling back to FTS-only", "reason", lookupFailure(err))
			}
		}

		// Compute degraded label from queryVec — survives both success and
		// error paths so dashboards correctly count FTS-only failures.
		degradedLabel := "false"
		if len(queryVec) == 0 && hasSources {
			degradedLabel = "true"
		}

		var hits []store.HeadingResult
		var degraded bool
		if hasSources {
			hits, degraded, err = st.SearchHeadings(ctx, query, queryVec, filter, maxResults)
			if err != nil {
				slog.Error("search_headings: SearchHeadings failed", "reason", lookupFailure(err))
				metrics.SearchHeadingsTotal.WithLabelValues(repoLabel, degradedLabel).Inc()
				return mcp.NewToolResultError("search failed"), nil
			}
		}
		metrics.SearchHeadingsTotal.WithLabelValues(repoLabel, degradedLabel).Inc()

		results := make([]searchHeadingsResult, 0, len(hits))
		for _, h := range hits {
			entry, ok := describeSearchEntry(idx, filter, h.Repo, h.Path)
			if !ok {
				continue
			}
			result := searchHeadingsResult{
				searchEntry: entry,
				File:        entry.Filename,
				HeadingPath: h.HeadingPath,
				Level:       h.Level,
				Score:       h.Score,
			}
			if h.Revision != "" {
				result.Read = &sectionReference{
					Repo: h.Repo, Filename: h.Path, Root: true, Heading: h.HeadingPath, Revision: h.Revision,
				}
			}
			results = append(results, result)
		}

		resp := searchHeadingsResponse{
			Scope:              scope,
			Workspaces:         workspacesOf(selection.sources),
			Results:            results,
			Degraded:           degraded,
			BackfillInProgress: backfillInProgress(selection, eligible),
		}
		body, err := json.Marshal(resp)
		if err != nil {
			return mcp.NewToolResultError("failed to encode response"), nil
		}
		result := mcp.NewToolResultText(string(body))
		result.StructuredContent = resp
		return result, nil
	}
}

// Resolve the index key before any lookup, including cached headings.
func resolveDocPath(idx *indexer.Indexer, repoName, filename string, root bool) (string, string, bool, error) {
	if repoName == "" {
		repoName = "knowledge-base"
	}
	repo, ok := idx.FindRepo(repoName)
	if !ok {
		return "", "", false, fmt.Errorf("unknown repo: %s", repoName)
	}
	full, err := repo.ResolvePath(filename, root)
	return repoName, full, repo.UsesSnapshot(), err
}

// runEmbeddingCacheGC periodically drops orphaned rows from chunk_embeddings
// and refreshes Prometheus gauges for cache size. The GC retention window is
// deliberately generous (7 days) — cache entries that briefly lose all refs
// during an incremental swap should still hit on the next cycle.
func runEmbeddingCacheGC(ctx context.Context, st store.VectorStore) {
	const (
		interval  = 1 * time.Hour
		retention = 7 * 24 * time.Hour
	)
	updateStats := func() {
		statCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		rows, bytes, err := st.CacheStats(statCtx)
		if err != nil {
			slog.Warn("cache stats query failed", "reason", lookupFailure(err))
			return
		}
		metrics.EmbeddingCacheEntries.Set(float64(rows))
		metrics.EmbeddingCacheBytes.Set(float64(bytes))
	}
	updateStats()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			gcCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			n, err := st.GCCacheExpired(gcCtx, retention)
			cancel()
			if err != nil {
				slog.Warn("embedding cache GC failed", "reason", lookupFailure(err))
				continue
			}
			if n > 0 {
				metrics.EmbeddingCacheGCDeleted.Add(float64(n))
				slog.Info("embedding cache GC", "deleted", n)
			}
			updateStats()
		}
	}
}

// backfillIfNeeded scans Atlas repos for the v2.8 → v2.9 migration shape:
// chunks indexed (ListPaths returns rows) but no heading rows
// (CountHeadings.total == 0). For each such repo it calls
// idx.BackfillHeadings, which parses already-indexed Markdown files and
// inserts heading rows with embedding=NULL. The async heading worker
// (started concurrently) drains the pending queue afterwards.
//
// The heading worker WaitGroup joins this one-shot repair on shutdown.
func backfillIfNeeded(ctx context.Context, idx *indexer.Indexer, st store.VectorStore) {
	repos := idx.Repos()
	if len(repos) == 0 {
		return
	}

	var pending []indexer.RepoConfig
	for _, repo := range repos {
		// Git polls refresh missing and outdated files under their
		// repo lock. A concurrent unversioned backfill could undo them.
		if !repo.IsAtlas() {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		paths, err := st.ListPaths(ctx, repo.Name)
		if err != nil {
			slog.Warn("backfill: ListPaths failed", "repo", repo.Name, "reason", lookupFailure(err))
			continue
		}
		if len(paths) == 0 {
			continue // no chunks yet — initial index will populate headings inline
		}
		total, _, err := st.CountHeadings(ctx, repo.Name)
		if err != nil {
			slog.Warn("backfill: CountHeadings failed", "repo", repo.Name, "reason", lookupFailure(err))
			continue
		}
		if total > 0 {
			continue // already migrated
		}
		pending = append(pending, repo)
	}

	for _, repo := range pending {
		headingBackfills.add(repo.Name)
		defer headingBackfills.done(repo.Name) // also when the context ends early
	}
	metrics.HeadingBackfillPendingRepos.Add(float64(len(pending)))
	if len(pending) == 0 {
		slog.Info("heading backfill: nothing to do")
		return
	}
	slog.Info("heading backfill needed", "repos", len(pending))

	for done, repo := range pending {
		if ctx.Err() != nil {
			slog.Info("heading backfill: context canceled, stopping", "remaining", len(pending)-done)
			metrics.HeadingBackfillPendingRepos.Sub(float64(len(pending) - done))
			return
		}
		slog.Info("heading backfill: starting", "repo", repo.Name)
		if err := idx.BackfillHeadings(ctx, repo); err != nil {
			slog.Warn("heading backfill: failed", "repo", repo.Name, "reason", lookupFailure(err))
		} else {
			slog.Info("heading backfill: done", "repo", repo.Name)
		}
		headingBackfills.done(repo.Name)
		metrics.HeadingBackfillPendingRepos.Dec()
	}
	slog.Info("heading backfill: complete")
}

// --- REST API: public search endpoint ---

// restSearchResult is the JSON response item for /api/search.
type restSearchResult struct {
	Source  string `json:"source"`
	Title   string `json:"title"`
	Path    string `json:"path"`
	Snippet string `json:"snippet"`
	// Score is the ranking value for the selected search mode.
	// Fast includes a full-text match bonus and can exceed 1.
	Score float64 `json:"score"`
}

type publicSearchView func([]string) store.SearchVersions

func registerPublicSearch(mux *http.ServeMux, cfg config.Config, searcher *fusionSearcher, view publicSearchView) {
	if len(cfg.PublicSearchRepos) == 0 {
		return
	}
	// REST API: public search endpoint for MkDocs frontend.
	mux.Handle("GET /api/search", corsMiddleware(cfg.WebSearchOrigin, rateLimitMiddleware(searchRateBurst, searchRatePerSec, restSearchHandler(searcher, cfg.PublicSearchRepos, view))))
	mux.Handle("OPTIONS /api/search", corsMiddleware(cfg.WebSearchOrigin, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})))
}

func restSearchHandler(searcher *fusionSearcher, allowed []string, view publicSearchView) http.Handler {
	if len(allowed) == 0 {
		return http.NotFoundHandler()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		q := r.URL.Query().Get("q")
		if q == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"q parameter is required"}`))
			return
		}

		k := 7
		if kStr := r.URL.Query().Get("k"); kStr != "" {
			if v, err := strconv.Atoi(kStr); err == nil {
				k = v
			}
		}
		if k < 1 {
			k = 1
		}
		if k > 10 {
			k = 10
		}

		// Public searches share the reranker with MCP clients. Run the
		// lower-cost hybrid search unless the caller requests accurate mode.
		mode := modeFast
		if m := strings.ToLower(r.URL.Query().Get("mode")); m == modeAccurate {
			mode = modeAccurate
		}

		// Timeout covers embedding + both index queries + reranking.
		ctx, cancel := context.WithTimeout(r.Context(), searchDeadline)
		defer cancel()

		repos := allowed
		if requested, present := r.URL.Query()["repo"]; present {
			if len(requested) != 1 || !slices.Contains(allowed, requested[0]) {
				http.NotFound(w, r)
				return
			}
			repos = requested
		}
		versions := view(repos)
		if versions == nil {
			http.Error(w, "public sources pending verification", http.StatusServiceUnavailable)
			return
		}
		scoped := *searcher
		scoped.refreshPublicVersions = func() store.SearchVersions { return view(repos) }
		results, stats, err := scoped.Search(ctx, q, k, store.SearchFilter{Repos: repos, Versions: versions}, mode)
		if err == nil {
			metrics.FusionSearchDuration.WithLabelValues(stats.Mode).Observe(stats.Elapsed.Seconds())
		}
		if err != nil {
			metrics.FusionSearchFailures.WithLabelValues(stats.Mode).Inc()
			slog.Error("rest search failed", "reason", lookupFailure(err), "mode", stats.Mode)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"search unavailable"}`))
			return
		}

		items := make([]restSearchResult, 0, len(results))
		// Recheck after the database call. Another process may update rows,
		// or a concurrent local poll may revoke the source during a search.
		versions = view(repos)
		if versions == nil {
			http.Error(w, "public sources pending verification", http.StatusServiceUnavailable)
			return
		}
		for _, r := range results {
			if !versions.Allows(r.Repo, r.Path, r.Revision) {
				continue
			}
			p := transformPath(r.Path)
			items = append(items, restSearchResult{
				Source: r.Source, Title: pathToTitle(p),
				Path:    p,
				Snippet: truncate(r.Text, 300),
				Score:   r.Score,
			})
		}

		w.Header().Set("Content-Type", "application/json")
		response := map[string]any{"results": items}
		if stats.FTSReason != "" {
			slog.Warn("rest search used full-text fallback", "reason", stats.FTSReason, "mode", stats.Mode)
			response["degraded"] = true
			response["retrieval_mode"] = "fts_only"
			response["reason"] = stats.FTSReason
		}
		_ = json.NewEncoder(w).Encode(response)
	})
}

// transformPath converts indexed path to MkDocs URL path.
// "docs/index.md" → "."
// "docs/services/example/index.md" → "services/example"
// "docs/infrastructure/dns.md" → "infrastructure/dns"
func transformPath(p string) string {
	p = strings.TrimPrefix(p, "docs/")
	p = strings.TrimSuffix(p, ".md")
	if p == "index" {
		return "."
	}
	return strings.TrimSuffix(p, "/index")
}

// pathToTitle converts "infrastructure/proxmox" to "Infrastructure / Proxmox".
func pathToTitle(p string) string {
	if p == "." {
		return "Index"
	}
	parts := strings.Split(p, "/")
	for i, part := range parts {
		part = strings.ReplaceAll(part, "-", " ")
		part = strings.ReplaceAll(part, "_", " ")
		if len(part) > 0 {
			words := strings.Fields(part)
			for j, w := range words {
				if len(w) > 0 {
					r, size := utf8.DecodeRuneInString(w)
					words[j] = string(unicode.ToUpper(r)) + w[size:]
				}
			}
			parts[i] = strings.Join(words, " ")
		}
	}
	return strings.Join(parts, " / ")
}

// truncate returns the first n runes of s, appending "..." if truncated.
func truncate(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "..."
}

// corsMiddleware adds CORS headers for the MkDocs frontend.
func corsMiddleware(origin string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin != "" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		}
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// rateLimitMiddleware implements a simple token bucket rate limiter.
// burst is the maximum tokens (instantaneous capacity), rate is tokens per second (sustained).
func rateLimitMiddleware(burst int, ratePerSec int, next http.Handler) http.Handler {
	var (
		mu       sync.Mutex
		tokens   = float64(burst)
		lastTime = time.Now()
	)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		now := time.Now()
		elapsed := now.Sub(lastTime).Seconds()
		lastTime = now
		tokens += elapsed * float64(ratePerSec)
		if tokens > float64(burst) {
			tokens = float64(burst)
		}
		if tokens < 1 {
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate limit exceeded"}`))
			return
		}
		tokens--
		mu.Unlock()
		next.ServeHTTP(w, r)
	})
}

const readInstructions = `Use search_documents for operational questions such as current runbooks, service configuration and incident procedures. Use search_research for investigations, experiments and evaluations. Use search_archive for historical records and retired procedures. Use search_all when the question explicitly spans categories. Search categories never expand access to repositories.

search_headings and regex_scan use operational scope by default. Set scope to research, archive, or all deliberately. browse_documents and list_documents navigate the full accessible catalog. Use get_document or read_section to read a result. If the revision has changed, repeat the original search in the same scope.

Pass heading_path from get_toc verbatim, for example "# Title / ## Section / ### Subsection".
Paths are relative to the configured source prefix unless root=true. Use root=true for top-level files such as README.md.
Copy repo and filename (File in text or file in search_headings) from a search result into get_document, get_toc or read_section without root=true. The path field is relative to the repository root. When a result includes read_section arguments, pass that entire object unchanged to verify the revision.
` + sharedRepoDefaults + ` Search supports Russian and English stemming.

search_headings returns results, degraded and backfill_in_progress. When degraded is true the server used full-text search only. Results can be partial while backfill_in_progress is true.`

const (
	revisionArgument = "Blob ID of the file as you read it: revision shown by get_document, or expected_revision of a search result"
	revisionRequired = "expected_revision parameter is required: pass the revision shown by get_document or a search result"
)

const writeInstructions = `

Writes commit to the configured branch and trigger incremental reindexing. The write tools work on Git sources. Use get_toc before patch_section or insert_section. For edits to section text, replace_body preserves subsections. A full section replacement that drops subsections requires drop_children=true. Use get_document to obtain the revision before updating or deleting a file; section edits need none.`
