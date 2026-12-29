package indexer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/sync/errgroup"

	"github.com/vibak-mutant/vedasila/internal/atlas"
	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/markdown"
	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/sectionmeta"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
)

const (
	chunkSize        = 2000 // ~512 tokens in runes
	chunkOverlap     = 400  // ~100 tokens overlap
	batchSize        = 16   // smaller batches for large embedding models (qwen3-8b)
	embedConcurrency = 3    // parallel chunk embedding workers per repository
	fetchConcurrency = 5    // parallel file reads per repo

	// chunkQueueSize bounds the chunks parsed but not yet batched for
	// embedding. Together with fetchConcurrency it caps how much of a repo
	// is held in memory at once: at most fetchConcurrency raw files plus
	// this many chunks, instead of the whole repo.
	chunkQueueSize = batchSize * embedConcurrency * 2
)

// peerLockRetryInterval is how often RequestReindex re-tries the
// cross-process repo lock while another instance is indexing the repo.
// A variable so tests can shorten it.
var peerLockRetryInterval = 2 * time.Second

// docEmbedder is the embedding API surface the indexer uses (*embedder.Embedder).
type docEmbedder interface {
	EmbedDocs(ctx context.Context, texts []string) ([][]float32, error)
}

// RepoConfig defines a repository to index.
type RepoConfig struct {
	CorpusRoots *store.CorpusRoots `json:"corpus_roots,omitempty"`
	Name        string             `json:"name"`
	Branch      string             `json:"branch"`
	Path        string             `json:"path"`
	Extensions  []string           `json:"extensions"`
	Exclude     []string           `json:"exclude"`
	Interval    string             `json:"interval"`
	// URL is the remote for the Git source.
	URL string `json:"url,omitempty"`
	// SourceType selects git (default) or atlas_api.
	SourceType string `json:"source_type,omitempty"`
	// APIURL is the base URL for HTTP API sources (e.g. "https://catalog.example.org").
	APIURL string `json:"api_url,omitempty"`
	// APIKeyEnv is the env var name holding the API key (e.g. "ATLAS_API_KEY").
	APIKeyEnv string `json:"api_key_env,omitempty"`
	// RemoteID names the Git repository independently of its address, so that
	// two addresses of one repository are recognized and a moved one is kept.
	RemoteID string `json:"remote_id,omitempty"`
	// ClientRoot is the directory of the client in the repository. Nothing
	// outside it is read or written. Empty is the whole repository.
	ClientRoot string `json:"client_root,omitempty"`
	// The Workspace of the source, set from WORKSPACES_CONFIG. An empty ID is
	// an installation without Workspaces. Orders start at zero, and the first
	// source of a Workspace is its main one.
	WorkspaceID    string `json:"-"`
	WorkspaceName  string `json:"-"`
	WorkspaceOrder int    `json:"-"`
	SourceOrder    int    `json:"-"`
	// WorkspaceUnnamed marks the built-in workspace which nobody has named: the
	// web interface shows it in the language of the reader.
	WorkspaceUnnamed bool `json:"-"`
	// SharedIndex keeps the rules of the index which an installation without
	// configured workspaces had: rows of the source are not bound to its
	// workspace, so that an upgrade hides and removes nothing.
	SharedIndex bool `json:"-"`
}

// Isolated reports whether the index of the source is bound to its workspace.
func (r RepoConfig) Isolated() bool { return r.WorkspaceID != "" && !r.SharedIndex }

// IsAtlas returns true if this source is an Atlas API source.
func (r RepoConfig) IsAtlas() bool {
	return r.SourceType == "atlas_api"
}

// ParseInterval returns the polling interval as a time.Duration.
func (r RepoConfig) ParseInterval() time.Duration {
	d, err := time.ParseDuration(r.Interval)
	if err != nil || d < 10*time.Second {
		return 60 * time.Second
	}
	return d
}

// Result holds indexing outcome.
type Result struct {
	Message        string   `json:"message"`
	Repo           string   `json:"repo,omitempty"`
	ProcessedFiles int      `json:"processed_files"`
	TotalChunks    int      `json:"total_chunks"`
	Files          []string `json:"files,omitempty"`
	// Locked is true when the run did not happen because another indexing
	// run for the same repo was in progress — in this process, or (with a
	// store.RepoLocker store) in another instance. RequestReindex also sets
	// it, with Message "queued", when it handed the request to the running
	// holder. Callers may use this as a typed sentinel instead of
	// string-matching Message.
	Locked bool `json:"locked,omitempty"`
	// Err is the cause when the run failed as a whole (file listing,
	// tracking read, Atlas fetch, repo lock, embedding/insert failures).
	// nil for successful, up-to-date and locked results; Message carries the
	// same information as text.
	Err error `json:"-"`
	// source is the confirmed input snapshot, independent of how many files
	// were reindexed and which chunk generation was installed.
	source sourceSnapshot
	// Exact path/version pairs in the successfully enumerated source.
	publicFiles map[string]string
}

type chunk struct {
	sectionMeta *sectionmeta.Meta
	text        string // original chunk, stored and returned to callers
	embedText   string // text sent to the embedder and FTS; equals text when enrichment is off
	filename    string
	path        string
	hash        string            // generation hash: store.GenerationHash(blob SHA or Atlas ContentHash, run id)
	contentHash store.ContentHash // sha256(embedText) — cache key for embedding dedup
}

func (c chunk) forEmbed() string {
	if c.embedText != "" {
		return c.embedText
	}
	return c.text
}

// newGeneration returns a run-unique generation id for chunk hashes.
func newGeneration() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on supported platforms; fall back to
		// the clock, which is unique enough for one process.
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// embedWithCache runs the embedder for a batch of chunks with cache lookup.
// It returns the vectors aligned with the input order. On any lookup or put
// failure it logs and falls back to calling the embedder for the full batch —
// cache is best-effort and must never block indexing.
func (idx *Indexer) embedWithCache(ctx context.Context, repoName string, chunks []chunk) ([][]float32, error) {
	if len(chunks) == 0 {
		return nil, nil
	}

	hashes := make([]store.ContentHash, len(chunks))
	for i, c := range chunks {
		hashes[i] = c.contentHash
	}

	cached, err := idx.store.GetCachedEmbeddings(ctx, hashes)
	if err != nil {
		slog.Warn("cache lookup failed, falling back to full embed", "repo", repoName, "error", safeFailureReason(err))
		cached = map[store.ContentHash][]float32{}
	}

	out := make([][]float32, len(chunks))
	var missIdx []int
	var missTexts []string
	missHashes := make(map[store.ContentHash]struct{})
	for i, c := range chunks {
		if v, ok := cached[c.contentHash]; ok {
			out[i] = v
			metrics.EmbeddingCacheHits.WithLabelValues(repoName).Inc()
			continue
		}
		// Dedup misses inside the same batch so two identical chunks in the
		// same file go to Ollama only once. Nil slots are patched up after
		// the Embed call returns (see vectorByHash below).
		if _, seen := missHashes[c.contentHash]; seen {
			metrics.EmbeddingCacheMisses.WithLabelValues(repoName).Inc()
			continue
		}
		missHashes[c.contentHash] = struct{}{}
		missIdx = append(missIdx, i)
		missTexts = append(missTexts, c.forEmbed())
		metrics.EmbeddingCacheMisses.WithLabelValues(repoName).Inc()
	}

	if len(missTexts) == 0 {
		return out, nil
	}

	vectors, err := idx.embedder.EmbedDocs(ctx, missTexts)
	if err != nil {
		return nil, fmt.Errorf("embed %d texts: %w", len(missTexts), err)
	}
	if len(vectors) != len(missTexts) {
		return nil, fmt.Errorf("embedder returned %d vectors for %d inputs", len(vectors), len(missTexts))
	}

	// Stash fresh results in the cache before writing chunks. Best-effort:
	// if PutCachedEmbeddings fails we still return the vectors to the caller,
	// the next cycle will fill the cache.
	entries := make([]store.CachedEmbedding, 0, len(missTexts))
	seenInBatch := make(map[store.ContentHash]struct{}, len(missTexts))
	for i, idxInOut := range missIdx {
		ch := chunks[idxInOut].contentHash
		out[idxInOut] = vectors[i]
		if _, ok := seenInBatch[ch]; ok {
			continue
		}
		seenInBatch[ch] = struct{}{}
		entries = append(entries, store.CachedEmbedding{
			ContentHash: ch,
			Vector:      vectors[i],
		})
	}
	if err := idx.store.PutCachedEmbeddings(ctx, entries); err != nil {
		slog.Warn("cache put failed, continuing", "repo", repoName, "error", safeFailureReason(err))
	}

	// Fill any remaining nils (duplicate hashes that got skipped in the miss
	// loop above) from the newly returned vectors.
	vectorByHash := make(map[store.ContentHash][]float32, len(entries))
	for _, e := range entries {
		vectorByHash[e.ContentHash] = e.Vector
	}
	for i, c := range chunks {
		if out[i] == nil {
			out[i] = vectorByHash[c.contentHash]
		}
	}

	return out, nil
}

// extractHeadings parses markdown headings with panic recovery.
// A parser failure must not be mistaken for a file with zero headings.
func extractHeadings(content string) (headings []markdown.Heading, err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("ParseHeadings panic", "stack", string(debug.Stack()))
			err = errors.New("ParseHeadings panic")
			headings = nil
		}
	}()
	return markdown.ParseHeadings(content), nil
}

// buildHeadingRows parses headings of a markdown file into store rows
// (embeddings nil — the async worker fills them). A parser panic is
// returned as an error and counted in HeadingExtractionErrors.
func buildHeadingRows(repo, path, content string) ([]store.HeadingRow, error) {
	headings, err := extractHeadings(content)
	if err != nil {
		slog.Error("ParseHeadings panic", "repo", repo, "path", path, "error", err)
		metrics.HeadingExtractionErrors.WithLabelValues(repo).Inc()
		metrics.SourceHeadingErrors.WithLabelValues(repo, "parse").Inc()
		return nil, err
	}
	spans := metadataSpans(path, content, headings)
	rows := make([]store.HeadingRow, len(headings))
	for i, h := range headings {
		rows[i] = store.HeadingRow{
			SectionMeta: &spans[i+1].meta,
			Repo:        repo,
			Path:        path,
			LineStart:   h.LineStart,
			LineEnd:     h.LineEnd,
			Level:       h.Level,
			Title:       h.Title,
			HeadingPath: h.Path,
		}
	}
	return rows, nil
}

// persistHeadings writes the heading rows of one file. After a parser
// failure (parseErr != nil) the stored rows for the path are deleted so the
// index does not retain stale data.
//
// A background context is used because the
// parent ctx may already be cancelled during shutdown.
func (idx *Indexer) persistHeadings(repo, path string, rows []store.HeadingRow, parseErr error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if parseErr != nil {
		if err := idx.store.DeleteHeadingsForPath(ctx, repo, path); err != nil {
			metrics.SourceHeadingErrors.WithLabelValues(repo, "publish").Inc()
			slog.Error("failed to delete headings after panic", "repo", repo, "path", path, "error", err)
			return err
		}
		return parseErr
	}
	if err := idx.store.SaveHeadings(ctx, repo, path, rows); err != nil {
		metrics.SourceHeadingErrors.WithLabelValues(repo, "publish").Inc()
		slog.Error("SaveHeadings failed", "repo", repo, "path", path, "rows", len(rows), "error", err)
		return err
	}
	return nil
}

// saveHeadingsForFile parses headings from content and persists them.
func (idx *Indexer) saveHeadingsForFile(repo, path, content string) {
	rows, err := buildHeadingRows(repo, path, content)
	idx.persistHeadings(repo, path, rows, err)
}

// atlasDocCache holds the rendered Atlas document set of one repo.
type atlasDocCache struct {
	contentHash string
	docs        map[string]string // path -> rendered markdown
	fetchedAt   time.Time
}

// Indexer handles repository indexing from Git and the Atlas API.
type Indexer struct {
	embedder docEmbedder
	store    store.VectorStore
	sources  map[string]sourceDefinition
	// snapshot holds the sources. See catalog.go.
	snapshot  atomic.Pointer[[]RepoConfig]
	catalogMu sync.Mutex // serialises AddSources and the start and stop of polling
	polls     *polling
	// PollObserver learns how each completed pass of a source went: the code of
	// its failure, or nothing. Set it before polling starts.
	PollObserver func(ctx context.Context, repo RepoConfig, code string)
	// ConfirmCatalog records the rebuild after the given clear while the list of
	// sources cannot change, and only if read names every source of it. Without it
	// the sources of the indexer are all there are. Set it before polling starts.
	ConfirmCatalog func(ctx context.Context, read []string, cleared int64, index store.ClearMarker) error
	// RefreshSources looks for sources which this process does not know yet.
	// Callers use it before they refuse an unknown name. It may be nil.
	RefreshSources func(context.Context)
	mu             sync.Mutex               // guards indexing and dirty
	indexing       map[string]bool          // repo -> a run holds the in-process lock
	dirty          map[string]bool          // repo -> RequestReindex arrived while a run held the lock
	atlasClients   map[string]*atlas.Client // cached Atlas API clients by repo name
	// Protected by mu. Published maps are immutable and process-local.
	publicFiles map[string]publicConfirmation

	claimed sync.Map // repo -> this process has bound the source to its Workspace
	reading sync.Map // repo -> a pass of this process may be reading its files
	passed  sync.Map // repo -> a first pass has ended, here or earlier

	// For readiness where an empty index is allowed, see UpdateReadiness.
	emptyIsReady bool
	readinessMu  sync.Mutex    // orders UpdateReadiness with ClearIndex
	succeeded    sync.Map      // repo -> last clear before its last pass, if successful
	emptyCheck   time.Duration // see confirmEmptyIndex, zero is the default

	atlasMu    sync.Mutex
	atlasCache map[string]atlasDocCache // repo name -> last rendered document set

	// ContextualEnrichment prepends a deterministic document/section prefix
	// to each chunk and heading before embedding and FTS. Default off (New
	// sets false); main sets it from CONTEXTUAL_ENRICHMENT.
	ContextualEnrichment bool

	// CommitAuthor signs the commits of Git writes.
	CommitAuthor Signature
}

// New creates a new Indexer.
func New(emb *embedder.Embedder, st store.VectorStore, repos []RepoConfig) *Indexer {
	// Pre-create Atlas clients for atlas_api sources.
	ac := make(map[string]*atlas.Client)
	for _, r := range repos {
		if r.IsAtlas() {
			apiKey := ""
			if r.APIKeyEnv != "" {
				apiKey = os.Getenv(r.APIKeyEnv)
			}
			ac[r.Name] = atlas.New(r.APIURL, apiKey)
		}
	}

	idx := &Indexer{
		store:        st,
		sources:      sourceRegistry(),
		indexing:     make(map[string]bool),
		dirty:        make(map[string]bool),
		atlasClients: ac,
		atlasCache:   make(map[string]atlasDocCache),
	}
	// Keep the interface field nil (not typed-nil) when no embedder is given.
	if emb != nil {
		idx.embedder = emb
	}
	idx.publish(slices.Clone(repos))
	idx.pin(idx.list())
	return idx
}

// Repos returns a copy of the sources.
func (idx *Indexer) Repos() []RepoConfig {
	return append([]RepoConfig(nil), idx.list()...)
}

// FindRepo returns a repo config by name.
func (idx *Indexer) FindRepo(name string) (RepoConfig, bool) {
	for _, r := range idx.list() {
		if r.Name == name {
			return r, true
		}
	}
	return RepoConfig{}, false
}

// atlasDocuments returns a complete render. The cache holds only published
// snapshots. After the TTL, check storage for updates published by a peer.
func (idx *Indexer) atlasDocuments(ctx context.Context, repo RepoConfig, revision string) (atlasDocCache, error) {
	idx.atlasMu.Lock()
	c, ok := idx.atlasCache[repo.Name]
	idx.atlasMu.Unlock()
	// A peer can publish a newer search result during our local TTL.
	if ok && (revision == "" || revision == c.contentHash) && time.Since(c.fetchedAt) < repo.ParseInterval() {
		return c, nil
	}
	return idx.loadAtlasDocuments(ctx, repo, c)
}

func (idx *Indexer) loadAtlasDocuments(ctx context.Context, repo RepoConfig, cached atlasDocCache) (atlasDocCache, error) {
	client, ok := idx.atlasClients[repo.Name]
	if !ok {
		return atlasDocCache{}, fmt.Errorf("no atlas client configured for repo %q", repo.Name)
	}
	readPublished := func() (atlasDocCache, error) {
		if st, ok := idx.store.(store.AtlasDocumentStore); ok {
			hash, docs, err := st.LoadAtlasDocuments(ctx, repo.Name, client.SnapshotSource())
			if err != nil {
				return atlasDocCache{}, atlasFailure(repo.Name, "read published documents", err).Err
			}
			if docs != nil {
				idx.atlasMu.Lock()
				defer idx.atlasMu.Unlock()
				latest := idx.atlasCache[repo.Name]
				if latest.fetchedAt.After(cached.fetchedAt) {
					return latest, nil
				}
				published := atlasDocCache{contentHash: hash, docs: docs, fetchedAt: time.Now()}
				idx.atlasCache[repo.Name] = published
				return published, nil
			}
		}
		return atlasDocCache{}, nil
	}
	if published, err := readPublished(); err != nil || published.docs != nil {
		return published, err
	}
	// Legacy indexes may not have stored full documents yet.
	if cached.docs != nil {
		tracking, err := idx.store.GetTracking(ctx, repo.Name)
		if err != nil {
			return atlasDocCache{}, atlasFailure(repo.Name, "tracking", err).Err
		}
		if atlasUpToDate(tracking, cached.contentHash) && len(tracking) == len(cached.docs) {
			return cached, nil
		}
	}
	model, err := atlas.FetchModel(ctx, client)
	if err != nil {
		if published, readErr := readPublished(); readErr != nil || published.docs != nil {
			return published, readErr
		}
		return atlasDocCache{}, fmt.Errorf("fetch atlas model: %w", err)
	}
	rendered := renderAtlasDocuments(model.ContentHash, atlas.ConvertToDocuments(model))
	tracking, err := idx.store.GetTracking(ctx, repo.Name)
	if err != nil {
		return atlasDocCache{}, atlasFailure(repo.Name, "tracking", err).Err
	}
	// A cold read may overlap a successful publication by this process or a peer.
	idx.atlasMu.Lock()
	latest, exists := idx.atlasCache[repo.Name]
	idx.atlasMu.Unlock()
	if exists && latest.contentHash != cached.contentHash && atlasUpToDate(tracking, latest.contentHash) {
		return latest, nil
	}
	if len(tracking) > 0 && (!atlasUpToDate(tracking, model.ContentHash) || len(tracking) != len(rendered.docs)) {
		if published, readErr := readPublished(); readErr != nil || published.docs != nil {
			return published, readErr
		}
		return atlasDocCache{}, errors.New("fetched Atlas model differs from the published index")
	}
	// With no index yet, allow the initial read without publishing anything.
	return rendered, nil
}

func renderAtlasDocuments(contentHash string, docs []atlas.Document) atlasDocCache {
	m := make(map[string]string, len(docs))
	for _, d := range docs {
		m[d.Path] = d.Text
	}
	return atlasDocCache{contentHash: contentHash, docs: m, fetchedAt: time.Now()}
}

// acquire takes the in-process lock of repo. When it is held and queue is
// true, the repo is marked dirty instead, atomically with the check, so the
// holder cannot release without seeing the mark.
func (idx *Indexer) acquire(repo string, queue bool) bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.indexing[repo] {
		if queue {
			idx.dirty[repo] = true
		}
		return false
	}
	idx.indexing[repo] = true
	return true
}

// clearDirty drops the pending-request mark: called at the start of every
// run, whose fresh source snapshot covers every request made before it.
func (idx *Indexer) clearDirty(repo string) {
	idx.mu.Lock()
	delete(idx.dirty, repo)
	idx.mu.Unlock()
}

// releaseOrContinue is called by the lock holder after a run. If a request
// arrived during the run (dirty) and ctx is still alive, the lock is kept and
// true is returned so the holder runs again; otherwise the lock is released.
func (idx *Indexer) releaseOrContinue(ctx context.Context, repo string) bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.dirty[repo] && ctx.Err() == nil {
		return true
	}
	delete(idx.indexing, repo)
	return false
}

// IndexRepo indexes a single repository. Returns immediately with
// Result.Locked when a run for this repo is already in progress in this
// process or, with a store.RepoLocker store, in another instance.
func (idx *Indexer) IndexRepo(ctx context.Context, repo RepoConfig, force bool) Result {
	if !idx.acquire(repo.Name, false) {
		return Result{Message: "Indexing already in progress", Repo: repo.Name, Locked: true}
	}
	return idx.runHoldingLock(ctx, repo, force, false)
}

// RequestReindex asks for an incremental run of repo after a change was
// written to its source (e.g. a commit made by an MCP tool), so the
// change is indexed soon even when a run is already going on:
//   - repo idle in this process: runs like IndexRepo(ctx, repo, false) and
//     returns its result. If another instance holds the cross-process lock,
//     it waits for it (re-trying every peerLockRetryInterval until ctx ends)
//     instead of returning Locked, because that instance may have read the
//     source before the change.
//   - a run is in progress in this process: marks the repo dirty and returns
//     Result{Locked: true, Message: "queued"} at once. The holder, after its
//     run, sees the mark and runs incrementally again (repeatedly, while new
//     marks keep arriving); the mark is cleared at the start of each run.
//
// Not a hard guarantee: if the holder's ctx has ended when its run finishes,
// it releases the lock without the extra run, and the change is picked up by
// the next regular poll (RepoConfig.Interval); a wait for another instance's
// lock that outlives ctx is given up the same way.
func (idx *Indexer) RequestReindex(ctx context.Context, repo RepoConfig) Result {
	if !idx.acquire(repo.Name, true) {
		return Result{Message: "queued", Repo: repo.Name, Locked: true}
	}
	return idx.runHoldingLock(ctx, repo, false, true)
}

// runHoldingLock runs one indexing pass and then the re-runs requested
// while it was going on, and finally releases the in-process lock. It
// returns the result of the first pass.
func (idx *Indexer) runHoldingLock(ctx context.Context, repo RepoConfig, force, waitForPeer bool) Result {
	first := idx.runOnce(ctx, repo, force, waitForPeer)
	for idx.releaseOrContinue(ctx, repo.Name) {
		slog.Info("reindex requested during run, running again", "repo", repo.Name)
		r := idx.runOnce(ctx, repo, false, true)
		slog.Info("requested reindex done", "repo", repo.Name, "message", r.Message,
			"files", r.ProcessedFiles, "chunks", r.TotalChunks)
	}
	return first
}

// runOnce performs one pass while the in-process lock is held.
func (idx *Indexer) runOnce(ctx context.Context, repo RepoConfig, force, waitForPeer bool) Result {
	start := time.Now()
	since := idx.lastClear(ctx)
	idx.clearDirty(repo.Name)
	lock, res, ok := idx.lockPeer(ctx, repo.Name, waitForPeer)
	if !ok {
		idx.observeSourcePoll(ctx, repo.Name, start, &res, nil)
		if res.Err != nil {
			idx.succeeded.Delete(repo.Name)
			idx.mu.Lock()
			if last, public := idx.publicFiles[repo.Name]; public {
				last.available = false
				idx.publicFiles[repo.Name] = last
			}
			idx.mu.Unlock()
		}
		return res
	}
	defer lock.release()
	// From here the pass reads files of the tip it lists.
	idx.reading.Store(repo.Name, true)
	defer idx.reading.Delete(repo.Name)
	idx.mu.Lock()
	last, public := idx.publicFiles[repo.Name]
	idx.mu.Unlock()
	// The first successful pass under this configuration must build and
	// verify all public rows. Later polls keep serving the verified versions
	// until the replacement is ready; partial failures revoke availability
	// for anonymous search, but not readiness.
	force = force || public && last.files == nil

	source, sourceErr := idx.sourceFor(repo)
	if sourceErr == nil {
		sourceErr = idx.bindSource(ctx, repo)
	}
	if sourceErr != nil {
		res = Result{Repo: repo.Name, Message: sourceErr.Error(), Err: sourceErr}
	} else {
		res = source.sync(ctx, idx, repo, force)
		if res.Err == nil && ctx.Err() == nil {
			idx.confirmSource(ctx, repo)
		}
	}
	idx.observeSourcePoll(ctx, repo.Name, start, &res, lock.record)
	if res.Err == nil && ctx.Err() == nil {
		idx.succeeded.Store(repo.Name, since)
		idx.confirmRebuilt(ctx, since)
	} else {
		idx.succeeded.Delete(repo.Name)
	}
	if ctx.Err() == nil {
		idx.passed.Store(repo.Name, true)
		if idx.PollObserver != nil {
			idx.PollObserver(ctx, repo, FailureCode(res.Err))
		}
	}
	if public {
		last.available = ctx.Err() == nil && res.Err == nil && res.publicFiles != nil
		if last.available {
			last.files = res.publicFiles
		}
		idx.mu.Lock()
		idx.publicFiles[repo.Name] = last
		idx.mu.Unlock()
	}
	return res
}

type peerRepoLock struct {
	release func()
	record  store.SourcePollRecorder
}

func (idx *Indexer) tryLockPeer(ctx context.Context, repo string) (peerRepoLock, bool, error) {
	if locker, ok := idx.store.(store.SourcePollLocker); ok {
		release, record, acquired, err := locker.TryLockSourcePoll(ctx, repo)
		return peerRepoLock{release: release, record: record}, acquired, err
	}
	if locker, ok := idx.store.(store.RepoLocker); ok {
		release, acquired, err := locker.TryLockRepo(ctx, repo)
		return peerRepoLock{release: release}, acquired, err
	}
	lock := peerRepoLock{release: func() {}}
	if local, ok := idx.store.(interface {
		RecordSourcePoll(context.Context, string, string, int) (store.SourcePollState, error)
	}); ok {
		lock.record = func(ctx context.Context, fingerprint string, documents int) (store.SourcePollState, error) {
			return local.RecordSourcePoll(ctx, repo, fingerprint, documents)
		}
	}
	return lock, true, nil
}

// lockPeer takes the cross-process repo lock when the store supports it
// (two pods overlap during a RollingUpdate and must not index one repo from
// different snapshots). With wait=false a busy lock yields a Locked result.
func (idx *Indexer) lockPeer(ctx context.Context, repo string, wait bool) (peerRepoLock, Result, bool) {
	for {
		lock, acquired, err := idx.tryLockPeer(ctx, repo)
		if err != nil {
			if errors.Is(err, store.ErrEmbeddingModelChanged) {
				slog.Error("embedding model changed by another instance, not indexing", "repo", repo, "error", err)
				return peerRepoLock{}, Result{Message: "embedding model changed by another instance, not indexing", Repo: repo, Err: err}, false
			}
			slog.Error("repo lock failed", "repo", repo, "error", err)
			return peerRepoLock{}, Result{Message: fmt.Sprintf("failed to take repo lock: %v", err), Repo: repo, Err: err}, false
		}
		if acquired {
			return lock, Result{}, true
		}
		if !wait {
			return peerRepoLock{}, Result{Message: "Indexing already in progress in another instance", Repo: repo, Locked: true}, false
		}
		t := time.NewTimer(peerLockRetryInterval)
		select {
		case <-ctx.Done():
			t.Stop()
			return peerRepoLock{}, Result{Message: fmt.Sprintf("gave up waiting for repo lock: %v", ctx.Err()), Repo: repo, Err: ctx.Err()}, false
		case <-t.C:
		}
	}
}

func (idx *Indexer) pendingSectionMetadata(ctx context.Context, repo string) (map[string]bool, error) {
	if st, ok := idx.store.(interface {
		PendingSectionMetadata(context.Context, string, int) (map[string]bool, error)
	}); ok {
		return st.PendingSectionMetadata(ctx, repo, 16)
	}
	return nil, nil
}

// syncFiles publishes complete file generations independently. Only successful,
// unambiguous listings can authorize deletions.
func (idx *Indexer) syncFiles(ctx context.Context, repo RepoConfig, source fileSource, force bool) Result {
	if force {
		slog.Info("starting full reindex", "repo", repo.Name)
	}
	entries, err := source.list(ctx, repo)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return Result{Message: fmt.Sprintf("failed to list tree: %v", err), Repo: repo.Name, Err: fmt.Errorf("%w: %w", errListTree, err)}
	}

	// Without tracking every file would look new: a full pass through the
	// embedder, and no way to tell a re-index from a first index. Skip the
	// cycle instead; the next poll retries.
	tracking, err := idx.store.GetTracking(ctx, repo.Name)
	if err != nil {
		slog.Error("failed to get tracking", "repo", repo.Name, "error", err)
		return Result{Message: fmt.Sprintf("failed to get tracking: %v", err), Repo: repo.Name, Err: fmt.Errorf("get tracking: %w", err)}
	}

	currentFiles := make(map[string]string, len(entries)) // path -> blob SHA
	treePaths := make([]string, 0, len(entries))
	for _, e := range entries {
		full, pathErr := repo.ResolvePath(e.Path, true)
		if pathErr != nil || full != e.Path || e.ID == "" || strings.Contains(e.ID, store.GenerationSeparator) || currentFiles[e.Path] != "" {
			return Result{Repo: repo.Name, Message: "invalid file listing", Err: errors.New("ambiguous or excluded source entry")}
		}
		currentFiles[e.Path] = e.ID
		treePaths = append(treePaths, e.Path)
	}

	// The repo lock excludes another writer. Reclaim interrupted attempts
	// even if the tree is unchanged after a failed forced reindex.
	if err := idx.store.DiscardGitStage(ctx, repo.Name, ""); err != nil {
		return Result{Repo: repo.Name, Message: "failed to clear abandoned Git batches", Err: fmt.Errorf("clear Git staging: %s", safeFailureReason(err))}
	}
	pending, err := idx.pendingSectionMetadata(ctx, repo.Name)
	if err != nil {
		return Result{Message: "failed to check section metadata", Repo: repo.Name, Err: err}
	}

	// Detect deleted files.
	var deleted []string
	for path := range tracking {
		if _, exists := currentFiles[path]; !exists {
			deleted = append(deleted, path)
		}
	}
	var removed, removeFailures int
	for _, path := range deleted {
		// Background context: parent ctx may already be cancelled during shutdown.
		delCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := idx.store.Delete(delCtx, repo.Name, path)
		cancel()
		if err != nil {
			observeHeadingPublicationFailure(repo.Name, err)
			removeFailures++
			slog.Error("failed to delete", "repo", repo.Name, "path", path, "error", safeFailureReason(err))
			continue
		}
		removed++
		slog.Info("removed deleted file", "repo", repo.Name, "path", path)
	}

	message := "Incremental update"
	var changed []sourcetree.Entry
	if force {
		message = "Full reindex"
		changed = entries
		// A full reindex also drops heading rows of paths that no longer
		// exist and never had chunks (left behind by older versions).
		// Do not split a publication whose atomic deletion just failed.
		if removeFailures == 0 {
			hdCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			if err := idx.store.DeleteHeadingsExceptPaths(hdCtx, repo.Name, treePaths); err != nil {
				metrics.SourceHeadingErrors.WithLabelValues(repo.Name, "publish").Inc()
				slog.Error("failed to delete orphan headings", "repo", repo.Name, "error", safeFailureReason(err))
				removeFailures++
			}
			cancel()
		}
	} else {
		for _, e := range entries {
			if storedSHA, exists := tracking[e.Path]; !exists || storedSHA != e.ID || pending[e.Path] {
				changed = append(changed, e)
			}
		}
	}

	res := Result{Repo: repo.Name}
	if len(changed) > 0 {
		res = idx.indexEntries(ctx, repo, source, changed, message)
	}
	var messages []string
	if res.Message != "" {
		messages = append(messages, res.Message)
	}
	if removed > 0 {
		messages = append(messages, fmt.Sprintf("Removed %d deleted file(s)", removed))
	}
	if removeFailures > 0 {
		err := fmt.Errorf("%d deletion(s) failed", removeFailures)
		res.Err = errors.Join(res.Err, err)
		messages = append(messages, err.Error())
	}
	if !force {
		if err := idx.refreshHeadings(ctx, repo, source, entries, treePaths, tracking); err != nil {
			slog.Warn("heading refresh incomplete", "repo", repo.Name, "error", err)
			res.Err = errors.Join(res.Err, err)
			messages = append(messages, err.Error())
		}
	}
	if len(messages) == 0 {
		messages = append(messages, "Already up to date")
	}
	res.Message = strings.Join(messages, ". ")
	if res.Err == nil {
		res.source = gitSourceSnapshot(currentFiles)
		res.publicFiles = currentFiles
	}
	return res
}

// indexEntries stages bounded batches, then publishes complete files individually.
//
// Pipeline with bounded memory: up to fetchConcurrency files are fetched and
// parsed at once; their chunks flow through a bounded queue into cross-file
// batches of batchSize, embedded and staged by embedConcurrency workers.
// Raw content is dropped right after parsing.
func (idx *Indexer) indexEntries(ctx context.Context, repo RepoConfig, source fileSource, entries []sourcetree.Entry, message string) Result {
	gen := newGeneration()
	states := make([]*store.GitGeneration, len(entries))
	errs := make([]error, len(entries))
	failedPaths := &sync.Map{}
	var batchNum atomic.Int64

	chunkCh := make(chan chunk, chunkQueueSize)
	jobs := make(chan []chunk, embedConcurrency)

	var workers sync.WaitGroup
	for range embedConcurrency {
		workers.Go(func() {
			for job := range jobs {
				idx.embedAndStage(ctx, repo.Name, job, int(batchNum.Add(1)), failedPaths)
			}
		})
	}

	batcherDone := make(chan struct{})
	go func() {
		defer close(batcherDone)
		defer close(jobs)
		buf := make([]chunk, 0, batchSize)
		for c := range chunkCh {
			buf = append(buf, c)
			if len(buf) == batchSize {
				jobs <- buf
				buf = make([]chunk, 0, batchSize)
			}
		}
		if len(buf) > 0 {
			jobs <- buf
		}
	}()

	// g.Go blocks once fetchConcurrency goroutines are running, so at most
	// that many exist at a time regardless of the number of files.
	var g errgroup.Group
	g.SetLimit(fetchConcurrency)
	for i, e := range entries {
		g.Go(func() error {
			states[i], errs[i] = idx.fetchAndParse(ctx, repo, source, e, gen, chunkCh, failedPaths)
			return nil
		})
	}
	_ = g.Wait() // goroutines never return errors; outcomes are in states and errs
	close(chunkCh)
	<-batcherDone
	workers.Wait()

	var processed, emptyFiles, oversized, failedCount, totalPublished int
	var fileNames []string
	for i, st := range states {
		if errors.Is(errs[i], sourcetree.ErrFileTooLarge) && ctx.Err() == nil && idx.dropOversized(ctx, repo.Name, entries[i].Path) {
			oversized++
			continue
		}
		if errs[i] != nil {
			failedCount++
			continue
		}
		if _, failed := failedPaths.Load(st.Path); failed || ctx.Err() != nil {
			failedCount++
			continue
		}
		if err := idx.store.PublishGitFile(ctx, repo.Name, *st); err != nil {
			observeHeadingPublicationFailure(repo.Name, err)
			slog.Error("failed to publish Git file", "repo", repo.Name, "path", st.Path, "error", safeFailureReason(err))
			failedCount++
			continue
		}
		processed++
		totalPublished += st.Chunks
		if st.Chunks == 0 {
			emptyFiles++
		} else {
			fileNames = append(fileNames, st.Path)
		}
	}

	if failedCount > 0 {
		// Failed publications roll back their staging deletes. If cleanup
		// itself fails, the next run will reclaim these invisible batches.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := idx.store.DiscardGitStage(cleanupCtx, repo.Name, gen); err != nil {
			slog.Warn("Git batch cleanup deferred", "repo", repo.Name, "error", safeFailureReason(err))
		}
		slog.Warn("some files failed", "repo", repo.Name, "failed", failedCount)
	}
	res := Result{
		Message:        message,
		Repo:           repo.Name,
		ProcessedFiles: processed,
		TotalChunks:    totalPublished,
		Files:          fileNames,
	}
	if emptyFiles > 0 && len(fileNames) == 0 && failedCount == 0 {
		res.Message = message + ": no chunks produced"
	}
	if oversized > 0 {
		res.Message += fmt.Sprintf(". Skipped %d file(s) over the size limit", oversized)
	}
	if failedCount > 0 {
		res.Err = fmt.Errorf("%d file(s) failed to index", failedCount)
		res.Message = res.Err.Error()
	}
	return res
}

// dropOversized removes what an earlier, smaller version of the file left in
// the index. The path stays untracked, so every poll checks its size again.
func (idx *Indexer) dropOversized(ctx context.Context, repo, path string) bool {
	if err := idx.store.Delete(ctx, repo, path); err != nil {
		observeHeadingPublicationFailure(repo, err)
		slog.Error("failed to remove oversized file from the index", "repo", repo, "path", path, "error", safeFailureReason(err))
		return false
	}
	metrics.SourceOversizedFiles.WithLabelValues(repo).Inc()
	slog.Warn("file over the size limit not indexed", "repo", repo, "path", path, "limit_bytes", sourcetree.MaxFileSize)
	return true
}

// fetchAndParse downloads one file, parses it into chunks and sends them to
// out. After an error the published file stays as it is, unless the error is
// ErrFileTooLarge: indexEntries then removes it.
func (idx *Indexer) fetchAndParse(ctx context.Context, repo RepoConfig, source fileSource, e sourcetree.Entry, gen string, out chan<- chunk, failedPaths *sync.Map) (*store.GitGeneration, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	content, err := source.readTreeEntry(ctx, repo, e)
	if err != nil {
		if !errors.Is(err, sourcetree.ErrFileTooLarge) {
			slog.Warn("failed to fetch file", "repo", repo.Name, "path", e.Path, "error", safeFailureReason(err))
		}
		return nil, err
	}

	st := &store.GitGeneration{Path: e.Path, Hash: store.GenerationHash(e.ID, gen)}
	if IsMarkdownPath(e.Path) {
		st.ParserVersion = HeadingParserVersion
	}
	if !utf8.Valid(content) {
		slog.Debug("non-UTF8 file, indexing as empty", "repo", repo.Name, "path", e.Path)
		return st, nil
	}
	text := string(content)
	if st.ParserVersion > 0 {
		st.Headings, err = buildHeadingRows(repo.Name, e.Path, text)
		if err != nil {
			return nil, err
		}
	}
	chunks := parseFile(e.Path, text, idx.ContextualEnrichment)
	// The staging key matches the published unique index. Count expected
	// inputs from the parser independently of successful batch writes.
	seen := make(map[store.ContentHash]struct{}, len(chunks))
	for _, c := range chunks {
		if _, dup := seen[c.contentHash]; dup {
			continue
		}
		seen[c.contentHash] = struct{}{}
		st.Chunks++
		c.hash = st.Hash
		select {
		case out <- c:
		case <-ctx.Done():
			// Part of the file never reaches the embedder: do not swap it in.
			failedPaths.Store(e.Path, struct{}{})
			return st, nil
		}
	}
	return st, nil
}

// embedAndStage embeds one batch and stages it. Any failure marks every
// path in the batch as failed.
func (idx *Indexer) embedAndStage(ctx context.Context, repoName string, job []chunk, num int, failedPaths *sync.Map) {
	markFailed := func() {
		for _, c := range job {
			failedPaths.Store(c.path, struct{}{})
		}
	}
	if ctx.Err() != nil {
		markFailed()
		return
	}

	vectors, err := idx.embedWithCache(ctx, repoName, job)
	if err != nil {
		paths := make([]string, 0, len(job))
		totalLen := 0
		for _, c := range job {
			paths = append(paths, c.path)
			totalLen += len(c.text)
		}
		markFailed()
		metrics.IndexBatchesTotal.WithLabelValues(repoName, "error").Inc()
		slog.Error("embedding failed", "repo", repoName, "error", safeFailureReason(err), "batch", num, "paths", paths, "total_text_len", totalLen)
		return
	}

	docs := make([]store.Document, len(job))
	for j, c := range job {
		if c.forEmbed() != c.text {
			metrics.ChunksEnriched.WithLabelValues(repoName, "chunk").Inc()
		}
		docs[j] = store.Document{
			Vector:      vectors[j],
			Text:        c.text,
			SectionMeta: c.sectionMeta,
			EmbedText:   c.forEmbed(),
			Filename:    c.filename,
			Path:        c.path,
			Repo:        repoName,
			Hash:        c.hash,
			ContentHash: c.contentHash,
		}
	}
	if err := idx.store.StageGitBatch(ctx, repoName, docs); err != nil {
		markFailed()
		metrics.IndexBatchesTotal.WithLabelValues(repoName, "error").Inc()
		slog.Error("Git batch staging failed", "repo", repoName, "error", safeFailureReason(err), "batch", num)
		return
	}
	metrics.IndexBatchesTotal.WithLabelValues(repoName, "success").Inc()
	metrics.IndexChunksTotal.WithLabelValues(repoName).Add(float64(len(docs)))
	slog.Info("staged Git batch", "repo", repoName, "batch", num, "chunks", len(docs))
}

// parseFile parses a file into chunks based on its extension.
// When enrich is true, each chunk's embedText is the original plus a
// deterministic document/section prefix; text stays the original.
func parseFile(path, content string, enrich bool) []chunk {
	filename := filepath.Base(path)
	ext := strings.ToLower(filepath.Ext(path))
	fileCtx := extractFileContext(path, content)

	var sections []contentSection
	switch ext {
	case ".md":
		sections = splitMarkdownSections(content)
	case ".go":
		sections = asSections(splitGoBlocks(content))
	case ".cs":
		sections = asSections(splitCSharpBlocks(content))
	case ".py":
		sections = asSections(splitPythonBlocks(content))
	case ".yml", ".yaml":
		if isAnsibleTasks(content) {
			sections = asSections(splitAnsibleTasks(content, path))
		} else {
			content = preprocessYAML(path, content)
			sections = asSections(defaultCodeSections(content, path))
		}
	default:
		sections = asSections(defaultCodeSections(content, path))
	}

	// Add file path header to first section (language splitters don't add it themselves).
	if ext != ".yml" && ext != ".yaml" && ext != ".md" {
		if len(sections) > 0 {
			switch ext {
			case ".go", ".cs", ".py":
				sections[0].text = fmt.Sprintf("# File: %s\n\n", path) + sections[0].text
			}
		}
	}

	return chunksForSections(path, filename, content, "", fileCtx, sections, enrich)
}

func chunksForSections(path, filename, content, hash string, fileCtx DocContext, sections []contentSection, enrich bool) []chunk {
	var spans []metadataSpan
	if IsMarkdownPath(path) {
		hs, err := extractHeadings(content)
		if err == nil {
			spans = metadataSpans(path, content, hs)
		}
	}
	cursor := 0
	var chunks []chunk
	for _, section := range sections {
		sectionText := strings.TrimSpace(section.text)
		if sectionText == "" {
			continue
		}
		offset := -1
		if len(spans) > 0 {
			if n := strings.Index(content[cursor:], sectionText); n >= 0 {
				offset = cursor + n
				cursor = offset + len(sectionText)
			}
		}
		ctx := fileCtx
		ctx.HeadingPath = section.headingPath
		walkChunks(sectionText, func(text string, start int) {
			c := makeChunk(text, filename, path, hash, ctx, enrich)
			if offset >= 0 {
				c.sectionMeta = passageMeta(spans, offset+start, offset+start+len(text))
			}
			chunks = append(chunks, c)
		})
	}
	// Equal embedding inputs share a stored row. Suppress metadata when
	// identical passages occur in sections with conflicting scopes.
	if IsMarkdownPath(path) {
		first := make(map[store.ContentHash]*sectionmeta.Meta, len(chunks))
		for i := range chunks {
			c := &chunks[i]
			if c.sectionMeta == nil {
				c.sectionMeta = &sectionmeta.Meta{}
			}
			prior, found := first[c.contentHash]
			if !found {
				first[c.contentHash] = c.sectionMeta
			} else if prior != nil && *prior != *c.sectionMeta {
				first[c.contentHash] = nil
			}
		}
		for i := range chunks {
			if first[chunks[i].contentHash] == nil {
				chunks[i].sectionMeta = &sectionmeta.Meta{}
			}
		}
	}

	return chunks
}

// SourcePassages returns the passages which indexing cuts from a file, with
// the same formatting and boundaries.
func SourcePassages(path, content string) []string {
	chunks := parseFile(path, content, false)
	passages := make([]string, len(chunks))
	for i, c := range chunks {
		passages[i] = c.text
	}
	return passages
}

// HasSourceChunk verifies an indexed code/configuration passage against the
// source bytes.
func HasSourceChunk(path, content, passage string) bool {
	return slices.Contains(SourcePassages(path, content), passage)
}

// splitByHeadings splits markdown text on ## and ### headings.
func splitByHeadings(text string) []string {
	secs := splitMarkdownSections(text)
	out := make([]string, len(secs))
	for i, s := range secs {
		out[i] = s.text
	}
	return out
}

// chunkText splits text into chunks of at most chunkSize runes, consecutive
// chunks overlapping by up to chunkOverlap runes. A chunk ends after the last
// newline in the second half of its window when there is one. All positions
// are in runes, and start strictly advances on every iteration whatever the
// constants are.
func chunkText(text string) []string {
	var chunks []string
	walkChunks(text, func(piece string, _ int) { chunks = append(chunks, piece) })
	return chunks
}
func walkChunks(text string, visit func(string, int)) {
	runes := []rune(text)
	if len(runes) <= chunkSize {
		visit(text, 0)
		return
	}

	offset := 0
	start := 0
	for start < len(runes) {
		end := start + chunkSize
		if end >= len(runes) {
			visit(string(runes[start:]), offset)
			break
		}
		for i := end - 1; i > start+chunkSize/2; i-- {
			if runes[i] == '\n' {
				end = i + 1
				break
			}
		}
		piece := string(runes[start:end])
		visit(piece, offset)
		next := end - chunkOverlap
		if next <= start {
			next = end
		}
		offset += len(piece) - len(string(runes[next:end]))
		start = next
	}
}

// splitByParagraphs splits text on double newlines (paragraph boundaries).
// Blocks smaller than minSize are merged with the next block.
// Blocks larger than maxSize are further split by chunkText.
func splitByParagraphs(text string, minSize, maxSize int) []string {
	rawBlocks := strings.Split(text, "\n\n")

	// Merge small blocks (< minSize) with next.
	var merged []string
	var current strings.Builder
	for _, block := range rawBlocks {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		if current.Len() > 0 {
			current.WriteString("\n\n")
		}
		current.WriteString(block)
		if current.Len() >= minSize {
			merged = append(merged, current.String())
			current.Reset()
		}
	}
	if current.Len() > 0 {
		merged = append(merged, current.String())
	}

	// Split oversized blocks further via chunkText.
	var result []string
	for _, block := range merged {
		if len([]rune(block)) > maxSize {
			result = append(result, chunkText(block)...)
		} else {
			result = append(result, block)
		}
	}
	return result
}

// defaultCodeSections splits code/config files by paragraphs with a file path header.
func defaultCodeSections(content, path string) []string {
	blocks := splitByParagraphs(content, 200, chunkSize)
	var sections []string
	for i, block := range blocks {
		header := ""
		if i == 0 {
			header = fmt.Sprintf("# File: %s\n\n", path)
		}
		sections = append(sections, header+block)
	}
	return sections
}

// splitGoBlocks splits Go source by func and type declarations at line start.
func splitGoBlocks(content string) []string {
	lines := strings.Split(content, "\n")
	var blocks []string
	var current strings.Builder

	for _, line := range lines {
		if (strings.HasPrefix(line, "func ") || strings.HasPrefix(line, "type ")) && current.Len() > 0 {
			blocks = append(blocks, current.String())
			current.Reset()
		}
		current.WriteString(line)
		current.WriteString("\n")
	}
	if current.Len() > 0 {
		blocks = append(blocks, current.String())
	}
	return blocks
}

// splitCSharpBlocks splits C# source by namespace, class, interface, and method boundaries.
func splitCSharpBlocks(content string) []string {
	lines := strings.Split(content, "\n")
	var blocks []string
	var current strings.Builder

	isBlockStart := func(line string) bool {
		trimmed := strings.TrimSpace(line)
		for _, kw := range []string{
			"namespace ", "public class ", "internal class ", "private class ",
			"public static class ", "public abstract class ", "public sealed class ",
			"public interface ", "internal interface ", "public enum ", "public struct ",
			"public record ",
		} {
			if strings.HasPrefix(trimmed, kw) {
				return true
			}
		}
		// Methods: access modifier + contains "(" but not class/interface declarations
		for _, access := range []string{"public ", "private ", "protected ", "internal "} {
			if strings.HasPrefix(trimmed, access) && strings.Contains(trimmed, "(") &&
				!strings.HasPrefix(trimmed, "public class") &&
				!strings.HasPrefix(trimmed, "public interface") &&
				!strings.HasPrefix(trimmed, "internal class") &&
				!strings.HasPrefix(trimmed, "internal interface") {
				return true
			}
		}
		// Attributes before methods
		if strings.HasPrefix(trimmed, "[Http") || strings.HasPrefix(trimmed, "[Route") || strings.HasPrefix(trimmed, "[Api") {
			return true
		}
		return false
	}

	for _, line := range lines {
		if isBlockStart(line) && current.Len() > 200 {
			blocks = append(blocks, current.String())
			current.Reset()
		}
		current.WriteString(line)
		current.WriteString("\n")
	}
	if current.Len() > 0 {
		blocks = append(blocks, current.String())
	}
	return blocks
}

// splitPythonBlocks splits Python source by def and class at zero indentation.
func splitPythonBlocks(content string) []string {
	lines := strings.Split(content, "\n")
	var blocks []string
	var current strings.Builder

	for _, line := range lines {
		if (strings.HasPrefix(line, "def ") || strings.HasPrefix(line, "class ") || strings.HasPrefix(line, "async def ")) && current.Len() > 0 {
			blocks = append(blocks, current.String())
			current.Reset()
		}
		current.WriteString(line)
		current.WriteString("\n")
	}
	if current.Len() > 0 {
		blocks = append(blocks, current.String())
	}
	return blocks
}

// isAnsibleTasks detects whether YAML content looks like Ansible tasks/playbook.
func isAnsibleTasks(content string) bool {
	return strings.Contains(content, "- name:") &&
		(strings.Contains(content, "ansible.builtin") ||
			strings.Contains(content, "hosts:") ||
			strings.Contains(content, "tasks:"))
}

// splitAnsibleTasks splits Ansible YAML by "- name:" task boundaries.
func splitAnsibleTasks(content string, path string) []string {
	lines := strings.Split(content, "\n")
	var blocks []string
	var current strings.Builder
	first := true

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "- name:") && current.Len() > 0 {
			blocks = append(blocks, current.String())
			current.Reset()
		}
		if first {
			current.WriteString(fmt.Sprintf("# File: %s\n\n", path))
			first = false
		}
		current.WriteString(line)
		current.WriteString("\n")
	}
	if current.Len() > 0 {
		blocks = append(blocks, current.String())
	}
	return blocks
}

// preprocessYAML generates a human-readable text description for K8s manifests
// and prepends it to the original YAML content. Handles multi-document YAML.
// Non-K8s YAML (no apiVersion+kind) is returned unchanged.
//
// The raw YAML is indexed verbatim after the description: whatever a
// repository contains — including secret values in Secret manifests or env
// entries — ends up in the index and in search results. Redaction (see
// flattenMap) applies only to the generated description, so the description
// does not add copies of such values; it does not protect the raw text.
func preprocessYAML(path string, content string) string {
	// Split multi-document YAML by "---" separator.
	rawDocs := strings.Split(content, "\n---")
	if len(rawDocs) == 1 {
		// Try without leading newline for documents starting with "---".
		if strings.HasPrefix(content, "---") {
			body := strings.TrimPrefix(content, "---")
			desc := describeK8sDoc(body)
			if desc == "" {
				return content
			}
			return desc + "\n---\n" + content
		}
		desc := describeK8sDoc(content)
		if desc == "" {
			return content
		}
		return desc + "\n---\n" + content
	}

	// Multi-document: collect descriptions for all K8s docs.
	var descriptions []string
	for i, raw := range rawDocs {
		doc := raw
		if i > 0 {
			// Re-add the "---" that was split away for correct parsing context,
			// but we only need the content for parsing.
			doc = strings.TrimPrefix(raw, "\n")
		}
		desc := describeK8sDoc(doc)
		if desc != "" {
			descriptions = append(descriptions, desc)
		}
	}

	if len(descriptions) == 0 {
		return content
	}
	return strings.Join(descriptions, "\n") + "\n---\n" + content
}

// describeK8sDoc generates a text description for a single K8s YAML document.
// Returns empty string if the document is not a K8s manifest.
func describeK8sDoc(doc string) string {
	m, err := unmarshalYAMLStringy([]byte(doc))
	if err != nil {
		return ""
	}

	apiVersion := strVal(m, "apiVersion")
	kind := strVal(m, "kind")
	if apiVersion == "" || kind == "" {
		return ""
	}

	meta, _ := m["metadata"].(map[string]interface{})
	name := strVal(meta, "name")
	namespace := strVal(meta, "namespace")

	switch kind {
	case "Deployment", "StatefulSet", "DaemonSet":
		return describeWorkload(kind, name, namespace, m)
	case "Service":
		return describeService(name, namespace, m)
	case "HelmRelease":
		return describeHelmRelease(name, namespace, m)
	case "Kustomization":
		// Flux Kustomization (not kustomize.config.k8s.io)
		if strings.Contains(apiVersion, "kustomize.toolkit.fluxcd.io") {
			return describeFluxKustomization(name, namespace, m)
		}
		return fmt.Sprintf("%s %q in namespace %q.", kind, name, namespace)
	case "ConfigMap":
		return describeConfigMap(name, namespace, m)
	case "Secret":
		return describeSecret(name, namespace, m)
	case "Ingress":
		return describeIngress(name, namespace, m)
	case "HTTPRoute":
		return fmt.Sprintf("HTTPRoute %q in namespace %q.", name, namespace)
	case "CronJob":
		return describeCronJob(name, namespace, m)
	case "Job":
		return fmt.Sprintf("Job %q in namespace %q.", name, namespace)
	default:
		return fmt.Sprintf("%s %q in namespace %q.", kind, name, namespace)
	}
}

// describeWorkload describes Deployment, StatefulSet, or DaemonSet.
func describeWorkload(kind, name, namespace string, m map[string]interface{}) string {
	var b strings.Builder

	spec, _ := m["spec"].(map[string]interface{})
	// Kubernetes runs one replica when the field is absent or null.
	replicas := 1
	if r, ok := spec["replicas"]; ok {
		switch r {
		case nil, "", "~", "null", "Null", "NULL":
		default:
			replicas = intVal(r)
		}
	}

	if kind == "DaemonSet" {
		fmt.Fprintf(&b, "%s %q in namespace %q.", kind, name, namespace)
	} else {
		suffix := "s"
		if replicas == 1 {
			suffix = ""
		}
		fmt.Fprintf(&b, "%s %q in namespace %q, %d replica%s.", kind, name, namespace, replicas, suffix)
	}

	// Get pod template spec.
	tmpl, _ := spec["template"].(map[string]interface{})
	tmplSpec, _ := tmpl["spec"].(map[string]interface{})
	containers, _ := tmplSpec["containers"].([]interface{})

	for _, c := range containers {
		cm, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		cName := strVal(cm, "name")
		image := strVal(cm, "image")
		fmt.Fprintf(&b, "\nContainer %q: image %s", cName, image)

		// Ports.
		if ports, ok := cm["ports"].([]interface{}); ok && len(ports) > 0 {
			var portStrs []string
			for _, p := range ports {
				pm, _ := p.(map[string]interface{})
				portStrs = append(portStrs, fmt.Sprintf("%d", intVal(pm["containerPort"])))
			}
			fmt.Fprintf(&b, ", ports: %s", strings.Join(portStrs, ", "))
		}
		b.WriteString(".")

		// Resources.
		if res, ok := cm["resources"].(map[string]interface{}); ok {
			resStr := describeResources(res)
			if resStr != "" {
				fmt.Fprintf(&b, "\n%s", resStr)
			}
		}
	}

	// Volumes.
	if volumes, ok := tmplSpec["volumes"].([]interface{}); ok && len(volumes) > 0 {
		var volDescs []string
		for _, v := range volumes {
			vm, _ := v.(map[string]interface{})
			vName := strVal(vm, "name")
			volDescs = append(volDescs, describeVolume(vName, vm))
		}
		fmt.Fprintf(&b, "\nVolumes: %s.", strings.Join(volDescs, ", "))
	}

	return b.String()
}

// describeResources formats resource requests/limits.
func describeResources(res map[string]interface{}) string {
	var parts []string
	if req, ok := res["requests"].(map[string]interface{}); ok {
		cpu := strVal(req, "cpu")
		mem := strVal(req, "memory")
		if cpu != "" || mem != "" {
			parts = append(parts, fmt.Sprintf("requests cpu=%s memory=%s", cpu, mem))
		}
	}
	if lim, ok := res["limits"].(map[string]interface{}); ok {
		cpu := strVal(lim, "cpu")
		mem := strVal(lim, "memory")
		if cpu != "" || mem != "" {
			parts = append(parts, fmt.Sprintf("limits cpu=%s memory=%s", cpu, mem))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "Resources: " + strings.Join(parts, ", ") + "."
}

// describeVolume formats a volume description.
func describeVolume(name string, vm map[string]interface{}) string {
	if cm, ok := vm["configMap"].(map[string]interface{}); ok {
		return fmt.Sprintf("%s (ConfigMap: %s)", name, strVal(cm, "name"))
	}
	if pvc, ok := vm["persistentVolumeClaim"].(map[string]interface{}); ok {
		return fmt.Sprintf("%s (PVC: %s)", name, strVal(pvc, "claimName"))
	}
	if sec, ok := vm["secret"].(map[string]interface{}); ok {
		return fmt.Sprintf("%s (Secret: %s)", name, strVal(sec, "secretName"))
	}
	return name
}

// describeService describes a K8s Service.
func describeService(name, namespace string, m map[string]interface{}) string {
	var b strings.Builder
	spec, _ := m["spec"].(map[string]interface{})
	svcType := strVal(spec, "type")
	if svcType == "" {
		svcType = "ClusterIP"
	}
	fmt.Fprintf(&b, "Service %q (%s) in namespace %q.", name, svcType, namespace)

	// Ports.
	if ports, ok := spec["ports"].([]interface{}); ok && len(ports) > 0 {
		var portStrs []string
		for _, p := range ports {
			pm, _ := p.(map[string]interface{})
			port := intVal(pm["port"])
			target := intVal(pm["targetPort"])
			proto := strVal(pm, "protocol")
			if proto == "" {
				proto = "TCP"
			}
			if target > 0 {
				portStrs = append(portStrs, fmt.Sprintf("%d/%s -> %d", port, proto, target))
			} else {
				portStrs = append(portStrs, fmt.Sprintf("%d/%s", port, proto))
			}
		}
		fmt.Fprintf(&b, "\nPorts: %s.", strings.Join(portStrs, ", "))
	}

	// Selector.
	if sel, ok := spec["selector"].(map[string]interface{}); ok && len(sel) > 0 {
		var selParts []string
		for k, v := range sel {
			selParts = append(selParts, fmt.Sprintf("%s=%v", k, v))
		}
		sort.Strings(selParts)
		fmt.Fprintf(&b, "\nSelector: %s.", strings.Join(selParts, ", "))
	}

	return b.String()
}

// describeHelmRelease describes a Flux HelmRelease.
func describeHelmRelease(name, namespace string, m map[string]interface{}) string {
	var b strings.Builder
	fmt.Fprintf(&b, "HelmRelease %q in namespace %q.", name, namespace)

	spec, _ := m["spec"].(map[string]interface{})
	if chart, ok := spec["chart"].(map[string]interface{}); ok {
		chartSpec, _ := chart["spec"].(map[string]interface{})
		chartName := strVal(chartSpec, "chart")
		version := strVal(chartSpec, "version")
		sourceRef, _ := chartSpec["sourceRef"].(map[string]interface{})
		sourceName := strVal(sourceRef, "name")
		fmt.Fprintf(&b, "\nChart: %s version %s from source %s.", chartName, version, sourceName)
	}

	// Flatten values to dot notation.
	if values, ok := spec["values"].(map[string]interface{}); ok && len(values) > 0 {
		var flat []string
		flattenMap("", values, &flat)
		if len(flat) > maxFlatValues {
			flat = flat[:maxFlatValues]
			flat = append(flat, "...")
		}
		fmt.Fprintf(&b, "\nValues: %s.", strings.Join(flat, ", "))
	}

	return b.String()
}

// describeFluxKustomization describes a Flux Kustomization.
func describeFluxKustomization(name, namespace string, m map[string]interface{}) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Kustomization %q in namespace %q.", name, namespace)

	spec, _ := m["spec"].(map[string]interface{})
	if srcRef, ok := spec["sourceRef"].(map[string]interface{}); ok {
		fmt.Fprintf(&b, "\nSource: %s", strVal(srcRef, "name"))
	}
	if path := strVal(spec, "path"); path != "" {
		fmt.Fprintf(&b, ", path: %s.", path)
	} else {
		b.WriteString(".")
	}

	if deps, ok := spec["dependsOn"].([]interface{}); ok && len(deps) > 0 {
		var depNames []string
		for _, d := range deps {
			dm, _ := d.(map[string]interface{})
			depNames = append(depNames, strVal(dm, "name"))
		}
		fmt.Fprintf(&b, "\nDependsOn: %s.", strings.Join(depNames, ", "))
	}

	return b.String()
}

// describeConfigMap describes a ConfigMap.
func describeConfigMap(name, namespace string, m map[string]interface{}) string {
	var b strings.Builder
	fmt.Fprintf(&b, "ConfigMap %q in namespace %q.", name, namespace)

	var keys []string
	if data, ok := m["data"].(map[string]interface{}); ok {
		for k := range data {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) > 0 {
		fmt.Fprintf(&b, "\nKeys: %s.", strings.Join(keys, ", "))
	}
	return b.String()
}

// describeSecret describes a Secret.
func describeSecret(name, namespace string, m map[string]interface{}) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Secret %q in namespace %q.", name, namespace)

	var keys []string
	if data, ok := m["data"].(map[string]interface{}); ok {
		for k := range data {
			keys = append(keys, k)
		}
	}
	if data, ok := m["stringData"].(map[string]interface{}); ok {
		for k := range data {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) > 0 {
		fmt.Fprintf(&b, "\nKeys: %s.", strings.Join(keys, ", "))
	}
	return b.String()
}

// describeIngress describes an Ingress resource.
func describeIngress(name, namespace string, m map[string]interface{}) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Ingress %q in namespace %q.", name, namespace)

	spec, _ := m["spec"].(map[string]interface{})

	// TLS.
	if tls, ok := spec["tls"].([]interface{}); ok && len(tls) > 0 {
		b.WriteString("\nTLS: enabled.")
	}

	// Rules -> hosts and paths.
	if rules, ok := spec["rules"].([]interface{}); ok {
		for _, r := range rules {
			rm, _ := r.(map[string]interface{})
			host := strVal(rm, "host")
			http, _ := rm["http"].(map[string]interface{})
			paths, _ := http["paths"].([]interface{})
			var pathDescs []string
			for _, p := range paths {
				pm, _ := p.(map[string]interface{})
				pathStr := strVal(pm, "path")
				backend, _ := pm["backend"].(map[string]interface{})
				svc, _ := backend["service"].(map[string]interface{})
				svcName := strVal(svc, "name")
				port, _ := svc["port"].(map[string]interface{})
				svcPort := intVal(port["number"])
				if svcPort > 0 {
					pathDescs = append(pathDescs, fmt.Sprintf("%s -> %s:%d", pathStr, svcName, svcPort))
				} else {
					pathDescs = append(pathDescs, fmt.Sprintf("%s -> %s", pathStr, svcName))
				}
			}
			fmt.Fprintf(&b, "\nHost: %s, paths: %s.", host, strings.Join(pathDescs, ", "))
		}
	}

	return b.String()
}

// describeCronJob describes a CronJob.
func describeCronJob(name, namespace string, m map[string]interface{}) string {
	var b strings.Builder
	spec, _ := m["spec"].(map[string]interface{})
	schedule := strVal(spec, "schedule")
	fmt.Fprintf(&b, "CronJob %q in namespace %q, schedule %q.", name, namespace, schedule)

	// Containers from job template.
	jobTmpl, _ := spec["jobTemplate"].(map[string]interface{})
	jobSpec, _ := jobTmpl["spec"].(map[string]interface{})
	tmpl, _ := jobSpec["template"].(map[string]interface{})
	tmplSpec, _ := tmpl["spec"].(map[string]interface{})
	containers, _ := tmplSpec["containers"].([]interface{})
	for _, c := range containers {
		cm, _ := c.(map[string]interface{})
		fmt.Fprintf(&b, "\nContainer %q: image %s.", strVal(cm, "name"), strVal(cm, "image"))
	}

	return b.String()
}

// sensitivePatterns lists substrings that indicate a key holds a secret value.
var sensitivePatterns = []string{"password", "token", "secret", "key", "credential", "apikey", "api_key"}

// containsSensitive returns true if key contains any sensitive pattern (case-insensitive).
func containsSensitive(key string) bool {
	lower := strings.ToLower(key)
	for _, p := range sensitivePatterns {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

const (
	// maxFlatValues is how many values of flattenMap a description shows.
	maxFlatValues = 20
	// maxFlatKey bounds the path of one value in bytes: it repeats the keys of
	// all maps above it.
	maxFlatKey = 512
)

// cutKey bounds the path of a value.
func cutKey(key string) string {
	if len(key) <= maxFlatKey {
		return key
	}
	end := maxFlatKey
	for end > 0 && !utf8.RuneStart(key[end]) {
		end--
	}
	return key[:end] + "…"
}

// flattenMap flattens a nested map into dot-notation key=value pairs for the
// generated YAML description; list items become key[i]. Keys are sorted for
// deterministic output. Redacted with "***": values whose key matches a
// sensitive pattern, and the "value" of a {name: ..., value: ...} item whose
// name matches one (the env: [{name: DB_PASSWORD, value: ...}] shape). This
// only keeps secrets out of the description — the raw YAML is indexed as is
// (see preprocessYAML). It stops after one value more than a description shows.
func flattenMap(prefix string, m map[string]interface{}, out *[]string) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// A name which is no text is not formatted to be searched, which would
	// repeat all below it at every level: its "value" is redacted.
	value, named := m["name"]
	name, isText := value.(string)
	sensitiveName := named && (!isText || containsSensitive(name))
	for _, k := range keys {
		if len(*out) > maxFlatValues {
			return
		}
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}
		key = cutKey(key)
		if containsSensitive(k) || (k == "value" && sensitiveName) {
			*out = append(*out, key+"=***")
			continue
		}
		flattenValue(key, m[k], out)
	}
}

// flattenValue appends one value of flattenMap, descending into maps and lists.
func flattenValue(key string, v interface{}, out *[]string) {
	switch val := v.(type) {
	case map[string]interface{}:
		flattenMap(key, val, out)
	case []interface{}:
		for i, item := range val {
			if len(*out) > maxFlatValues {
				return
			}
			flattenValue(cutKey(fmt.Sprintf("%s[%d]", key, i)), item, out)
		}
	default:
		*out = append(*out, fmt.Sprintf("%s=%v", key, val))
	}
}

func strVal(m map[string]interface{}, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok {
		return ""
	}
	s, ok := v.(string)
	if ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

// intVal converts an interface{} to int. Since unmarshalYAMLStringy keeps all
// scalars as strings, this primarily parses string values like "8000" or "1".
func intVal(v interface{}) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case string:
		var i int
		if _, err := fmt.Sscanf(n, "%d", &i); err == nil {
			return i
		}
		return 0
	default:
		return 0
	}
}

// AllowEmptyIndex lets an installation without a configured source be ready
// with nothing to search, once every source was read. Call it before polling.
func (idx *Indexer) AllowEmptyIndex() { idx.emptyIsReady = true }

// ClearIndex empties the index with clear and then lets reset withdraw
// readiness. UpdateReadiness waits meanwhile, so that nothing it saw before can
// count afterwards.
func (idx *Indexer) ClearIndex(ctx context.Context, clear func() error, reset func()) error {
	idx.readinessMu.Lock()
	defer idx.readinessMu.Unlock()
	if err := clear(); err != nil {
		return err
	}
	reset()
	// Without a source there is nothing to read again.
	if len(idx.list()) == 0 {
		idx.confirmRebuilt(ctx, idx.lastClear(ctx))
	}
	return nil
}

// lastClear is the number a pass which starts now can confirm, or -1.
func (idx *Indexer) lastClear(ctx context.Context) int64 {
	if !idx.emptyIsReady {
		return -1
	}
	cleared, _, err := idx.store.ClearState(ctx)
	if err != nil {
		slog.Warn("index clear state unavailable", "error", err)
		return -1
	}
	return cleared
}

// confirmRebuilt tells all instances that every source has been read after the
// given clear, if the last pass of each in this process did so. The sources of
// this process may lag behind, so ConfirmCatalog decides what every source is.
func (idx *Indexer) confirmRebuilt(ctx context.Context, cleared int64) {
	if cleared <= 0 {
		return
	}
	if _, rebuilt, err := idx.store.ClearState(ctx); err == nil && rebuilt >= cleared {
		return
	}
	var read []string
	for _, repo := range idx.list() {
		if since, ok := idx.succeeded.Load(repo.Name); !ok || since != cleared {
			return
		}
		read = append(read, repo.Name)
	}
	var err error
	if idx.ConfirmCatalog != nil {
		err = idx.ConfirmCatalog(ctx, read, cleared, idx.store)
	} else {
		err = idx.store.MarkRebuilt(ctx, cleared)
	}
	if err != nil {
		slog.Warn("index clear state not recorded", "error", err)
	}
}

// UpdateReadiness restores readiness after a poll or maintenance pass leaves
// usable chunks. Query the store because a concurrent clear can retire the
// chunks reported by the pass, and a peer may also have populated the index.
// Where an empty index is allowed, having read every source is enough.
func (idx *Indexer) UpdateReadiness(ctx context.Context, ready *atomic.Bool, result Result) {
	if ready.Load() || result.Locked || (result.Err != nil && result.TotalChunks == 0) {
		return
	}
	idx.readinessMu.Lock()
	defer idx.readinessMu.Unlock()
	usable, err := store.Usable(ctx, idx.store, idx.emptyIsReady)
	if err == nil && usable && ready.CompareAndSwap(false, true) {
		slog.Info("search index available", "repo", result.Repo)
	}
}

// During a rollout the outgoing pod may hold the repo lock. Retry promptly
// during a cold start or while a source still needs verification.
func (idx *Indexer) pollRepo(ctx context.Context, repo RepoConfig, ready *atomic.Bool) Result {
	for {
		result := idx.IndexRepo(ctx, repo, false)
		if !result.Locked || ready.Load() && !repo.UsesSnapshot() && !idx.publicVerificationPending(repo) && !idx.claimPending(repo) {
			return result
		}
		timer := time.NewTimer(peerLockRetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return result
		case <-timer.C:
		}
	}
}

// BackfillHeadings is the startup repair for legacy Atlas deployments.
// Git files are repaired by the regular, version-aware polling path.
func (idx *Indexer) BackfillHeadings(ctx context.Context, repo RepoConfig) error {
	if !repo.IsAtlas() {
		return errors.New("Git heading refresh runs during polling")
	}
	// The PostgreSQL repo lock also serializes this migration with a
	// concurrent poll in the same process. MemoryStore has no headings.
	lock, result, acquired := idx.lockPeer(ctx, repo.Name, true)
	if !acquired {
		return result.Err
	}
	defer lock.release()
	if err := idx.bindSource(ctx, repo); err != nil {
		return err
	}
	n, _, err := idx.store.CountHeadings(ctx, repo.Name)
	if err != nil {
		return atlasFailure(repo.Name, "count headings", err).Err
	}
	if n > 0 {
		return nil // a successful poll already populated the index
	}
	paths, err := idx.store.ListPaths(ctx, repo.Name)
	if err != nil {
		return fmt.Errorf("list paths: %w", err)
	}
	idx.atlasMu.Lock()
	cached := idx.atlasCache[repo.Name]
	idx.atlasMu.Unlock()
	atlasDocs, err := idx.loadAtlasDocuments(ctx, repo, cached)
	if err != nil {
		return err
	}
	for _, path := range paths {
		if !IsMarkdownPath(path) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		content, ok := atlasDocs.docs[path]
		if !ok {
			slog.Warn("backfill: atlas doc missing", "repo", repo.Name, "path", path)
			continue
		}
		idx.saveHeadingsForFile(repo.Name, path, content)
	}
	return nil
}

// indexAtlas fetches data from Atlas API, converts to Markdown documents, and indexes them.
func (idx *Indexer) indexAtlas(ctx context.Context, repo RepoConfig, force bool) Result {
	client, ok := idx.atlasClients[repo.Name]
	if !ok {
		slog.Error("atlas client missing", "repo", repo.Name)
		return Result{Message: "no Atlas client configured", Repo: repo.Name, Err: errors.New("no atlas client configured")}
	}

	model, err := atlas.FetchModel(ctx, client)
	if err != nil {
		return Result{Message: fmt.Sprintf("failed to fetch Atlas model: %v", err), Repo: repo.Name, Err: fmt.Errorf("fetch atlas model: %w", err)}
	}
	docs := atlas.ConvertToDocuments(model)
	result := idx.indexAtlasDocuments(ctx, repo, model.ContentHash, docs, force)
	// A failed publication must not replace the last good read cache.
	// An unchanged hash is also a successful refresh of its TTL.
	if result.Err == nil {
		result.source = sourceSnapshot{fingerprint: "atlas:" + model.ContentHash, documents: len(docs)}
		if idx.isPublicSource(repo.Name) {
			result.publicFiles = make(map[string]string, len(docs))
			for _, doc := range docs {
				result.publicFiles[doc.Path] = model.ContentHash
			}
		}
		snapshot := renderAtlasDocuments(model.ContentHash, docs)
		idx.atlasMu.Lock()
		idx.atlasCache[repo.Name] = snapshot
		idx.atlasMu.Unlock()
	}
	return result
}

// atlasUpToDate reports whether every stored path of the repo carries the
// given model version. Any path with "" (unfinished swap) or another version
// means the stored index does not match the model.
func atlasUpToDate(tracking map[string]string, contentHash string) bool {
	if len(tracking) == 0 {
		return false
	}
	for _, v := range tracking {
		if v != contentHash {
			return false
		}
	}
	return true
}

// indexAtlasDocuments stages the complete rendered generation, then publishes
// it atomically, even on a forced refresh with the same ContentHash.
func (idx *Indexer) indexAtlasDocuments(ctx context.Context, repo RepoConfig, contentHash string, atlasDocs []atlas.Document, force bool) Result {
	var source string
	var rendered map[string]string
	persisted, retainDocuments := idx.store.(store.AtlasDocumentStore)
	if client, ok := idx.atlasClients[repo.Name]; retainDocuments && ok {
		source = client.SnapshotSource()
		rendered = renderAtlasDocuments(contentHash, atlasDocs).docs
	}
	if !force {
		tracking, err := idx.store.GetTracking(ctx, repo.Name)
		if err != nil {
			return atlasFailure(repo.Name, "tracking", err)
		}
		pending, err := idx.pendingSectionMetadata(ctx, repo.Name)
		if err != nil {
			return atlasFailure(repo.Name, "section metadata", err)
		}
		if atlasUpToDate(tracking, contentHash) && len(tracking) == len(atlasDocs) && len(pending) == 0 {
			if rendered != nil {
				if err := persisted.EnsureAtlasDocuments(ctx, repo.Name, source, contentHash, rendered); err != nil {
					return atlasFailure(repo.Name, "backfill published documents", err)
				}
			}
			slog.Info("atlas index unchanged", "repo", repo.Name, "content_hash", contentHash, "documents", len(atlasDocs))
			return Result{Message: "Already up to date", Repo: repo.Name}
		}
	}

	if len(atlasDocs) == 0 {
		return atlasFailure(repo.Name, "empty model", errors.New("empty model"))
	}

	gen := store.GenerationHash(contentHash, newGeneration())

	var allChunks []chunk
	var headings []store.HeadingRow
	for _, doc := range atlasDocs {
		rows, err := buildHeadingRows(repo.Name, doc.Path, doc.Text)
		if err != nil {
			return atlasFailure(repo.Name, "build headings", err)
		}
		headings = append(headings, rows...)
		fileCtx := extractFileContext(doc.Path, doc.Text)
		sections := splitMarkdownSections(doc.Text)
		allChunks = append(allChunks, chunksForSections(doc.Path, doc.Filename, doc.Text, gen, fileCtx, sections, idx.ContextualEnrichment)...)
	}

	if len(allChunks) == 0 {
		return atlasFailure(repo.Name, "no chunks", errors.New("no chunks"))
	}

	// Embed all chunks BEFORE touching stored data — if Ollama is down, old index survives.
	embedded := make([]store.Document, len(allChunks))
	var failed atomic.Bool
	totalBatches := (len(allChunks) + batchSize - 1) / batchSize

	type batchJob struct {
		chunks []chunk
		num    int
	}
	jobs := make(chan batchJob, totalBatches)
	for i := 0; i < len(allChunks); i += batchSize {
		end := min(i+batchSize, len(allChunks))
		jobs <- batchJob{chunks: allChunks[i:end], num: i/batchSize + 1}
	}
	close(jobs)

	var wg sync.WaitGroup
	for range embedConcurrency {
		wg.Go(func() {
			for job := range jobs {
				if ctx.Err() != nil {
					failed.Store(true)
					continue
				}

				vectors, err := idx.embedWithCache(ctx, repo.Name, job.chunks)
				if err != nil {
					// Embedder errors can include the upstream response body.
					slog.Error("atlas embedding failed", "repo", repo.Name, "error", safeFailureReason(err), "batch", job.num)
					failed.Store(true)
					continue
				}

				docs := embedded[(job.num-1)*batchSize:]
				for j, c := range job.chunks {
					if c.forEmbed() != c.text {
						metrics.ChunksEnriched.WithLabelValues(repo.Name, "chunk").Inc()
					}
					docs[j] = store.Document{
						Vector:      vectors[j],
						Text:        c.text,
						SectionMeta: c.sectionMeta,
						EmbedText:   c.forEmbed(),
						Filename:    c.filename,
						Path:        c.path,
						Repo:        repo.Name,
						Hash:        c.hash,
						ContentHash: c.contentHash,
					}
				}

				slog.Info("embedded batch", "repo", repo.Name, "batch", job.num, "total_batches", totalBatches)
			}
		})
	}
	wg.Wait()

	// Check for embedding failures before writing anything.
	if err := ctx.Err(); err != nil {
		return atlasFailure(repo.Name, "embedding", err)
	}
	if failed.Load() {
		slog.Warn("atlas embedding had failures, aborting index", "repo", repo.Name)
		return Result{Message: "Atlas: embedding failed, keeping old data", Repo: repo.Name, Err: errors.New("atlas embedding failed")}
	}

	// Chunks, cache reference counts and all headings change together. A
	// failure at any stage rolls the entire generation back in the store.
	var publishErr error
	if rendered != nil {
		publishErr = persisted.ReplaceAtlasDocuments(ctx, repo.Name, embedded, headings, source, rendered)
	} else {
		publishErr = idx.store.ReplaceAtlas(ctx, repo.Name, embedded, headings)
	}
	if publishErr != nil {
		observeHeadingPublicationFailure(repo.Name, publishErr)
		return atlasFailure(repo.Name, "publication", publishErr)
	}

	slog.Info("atlas index done", "repo", repo.Name, "documents", len(atlasDocs), "chunks", len(embedded))
	return Result{
		Message:        "Atlas model indexed",
		Repo:           repo.Name,
		ProcessedFiles: len(atlasDocs),
		TotalChunks:    len(embedded),
	}
}

var errListTree = errors.New("list tree")

// The codes which FailureCode gives.
const (
	FailureFolder = "folder_missing"
	FailureGit    = "unreachable"
	FailureIndex  = "index_failed"
)

// FailureCode names the failure of a pass without any of its text, which can
// hold addresses and credentials. It is empty for a successful pass.
func FailureCode(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errGitPathAbsent):
		return FailureFolder
	case errors.Is(err, errListTree):
		return FailureGit
	default:
		return FailureIndex
	}
}

// Only expose controlled diagnostic categories. Upstream and database errors
// can contain response bodies, SQL parameters and connection strings.
func safeFailureReason(err error) string {
	var httpStatus interface{ StatusCode() int }
	var pgErr *pgconn.PgError
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.As(err, &httpStatus):
		return fmt.Sprintf("HTTP %d", httpStatus.StatusCode())
	case errors.As(err, &pgErr):
		if len(pgErr.Code) != 5 || strings.IndexFunc(pgErr.Code, func(r rune) bool {
			return !(r >= '0' && r <= '9' || r >= 'A' && r <= 'Z')
		}) != -1 {
			return "database error"
		}
		return "SQLSTATE " + pgErr.Code
	case errors.Is(err, store.ErrEmbeddingModelChanged):
		return "embedding model changed"
	case errors.Is(err, errGitPathAbsent):
		return "configured path not in the branch"
	case errors.As(err, &netErr):
		return "network error"
	default:
		return "operation failed"
	}
}

func atlasFailure(repo, stage string, err error) Result {
	reason := safeFailureReason(err)
	slog.Error("atlas indexing failed", "repo", repo, "stage", stage, "error", reason)
	msg := fmt.Sprintf("Atlas %s: %s", stage, reason)
	return Result{Repo: repo, Message: msg, Err: errors.New(msg)}
}
