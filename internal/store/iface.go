package store

import (
	"context"
	"errors"
	"github.com/vibak-mutant/vedasila/internal/sectionmeta"
	"strings"
	"time"
)

// GenerationSeparator splits a chunk hash into "<version>@<generation>".
// version is what change detection compares (Git blob SHA, Atlas model
// ContentHash); generation is unique per indexing run, so a re-index of an
// unchanged version never collides with the rows it is about to replace
// (idx_chunks_unique would otherwise swallow the new rows via ON CONFLICT
// DO NOTHING, and a rollback by hash would delete the old ones). Neither hex
// SHAs nor Atlas content hashes contain '@'.
const GenerationSeparator = "@"

// GenerationHash builds the chunks.hash value for one indexing run.
func GenerationHash(version, generation string) string {
	return version + GenerationSeparator + generation
}

func validateAtlasGeneration(docs []Document) error {
	if len(docs) == 0 || docs[0].Hash == "" {
		return errors.New("empty Atlas generation")
	}
	for _, doc := range docs {
		if doc.Hash != docs[0].Hash {
			return errors.New("mixed Atlas generations")
		}
	}
	return nil
}

// TrackingVersion returns the version part of a chunks.hash value. Legacy
// rows written before generations existed carry a bare version and are
// returned unchanged.
func TrackingVersion(hash string) string {
	if i := strings.Index(hash, GenerationSeparator); i >= 0 {
		return hash[:i]
	}
	return hash
}

// Heading embedding claim tuning.
const (
	// HeadingMaxEmbedAttempts is how many claims a pending heading row gets
	// before ClaimPendingHeadings stops handing it out. Exhausted rows are
	// reported via HeadingIndexStats.Exhausted (metric
	// mcp_kb_heading_embed_exhausted) and get a fresh budget only when
	// SaveHeadings rewrites their file.
	HeadingMaxEmbedAttempts = 5
	// HeadingClaimTTL is how long a claimed row is hidden from other
	// claimers. A worker that dies mid-batch loses its rows for this long.
	HeadingClaimTTL = 5 * time.Minute
)

// ErrEmbeddingModelChanged is returned by RepoLocker.TryLockRepo when the
// embedding model recorded in the database differs from the one this process
// pinned at startup: another instance switched models and wiped the index,
// so this instance must not write vectors of the old model.
var ErrEmbeddingModelChanged = errors.New("embedding model in database differs from this instance")

// RepoLocker is implemented by stores that can serialise indexing of a repo
// across processes (two pods overlap during a RollingUpdate). TryLockRepo
// returns acquired=false without error when another process holds the lock.
// release must be called exactly once when acquired is true.
type RepoLocker interface {
	TryLockRepo(ctx context.Context, repo string) (release func(), acquired bool, err error)
}

// HeadingVersionStore is the persistent heading index of Git files. Calls are
// serialized by the same repo lock as chunk generation changes. MemoryStore
// has no heading index and must not refetch unchanged source files.
type HeadingVersionStore interface {
	HeadingVersions(ctx context.Context, repo string, parserVersion int, treePaths []string) (map[string]string, error)
	SyncHeadings(ctx context.Context, repo, path, blobSHA string, parserVersion int, headings []HeadingRow) error
	SyncEmptyHeadings(ctx context.Context, repo, path, blobSHA string, parserVersion int) error
}

// CurrentHeadingReader returns only rows verified against the requested
// parser and the published source generation in one database snapshot.
type CurrentHeadingReader interface {
	ListCurrentHeadingsForFile(ctx context.Context, repo, path string, maxDepth, parserVersion int) ([]HeadingRow, error)
}

// ContentHash is sha256 of the text that was embedded, used as the cache key.
type ContentHash [32]byte

// Document represents a single indexed chunk with its embedding vector.
type Document struct {
	SectionMeta *sectionmeta.Meta
	Vector      []float32
	Text        string // original chunk, returned to API/MCP callers
	EmbedText   string // text that was embedded and FTS-indexed; empty means Text
	Filename    string
	Path        string
	Repo        string
	Hash        string      // "<version>@<generation>" (see GenerationHash); version is the blob SHA / Atlas ContentHash used for change detection
	ContentHash ContentHash // sha256(EmbedText or Text) — cache key for embedding dedup
}

// SearchResult is a document with its similarity score.
type SearchResult struct {
	Document
	Score float32
}

// CachedEmbedding is a row in the chunk_embeddings cache table.
type CachedEmbedding struct {
	ContentHash ContentHash
	Vector      []float32
}

// HeadingRow is a row in document_headings.
// Embedding is nil/empty when the row hasn't been embedded yet, or when
// returned by a read API that does not project the embedding column.
type HeadingRow struct {
	SectionMeta *sectionmeta.Meta
	Repo        string
	Path        string
	LineStart   int
	LineEnd     int
	Level       int
	Title       string
	HeadingPath string
	Embedding   []float32
	InsertedAt  time.Time
}

// HeadingResult is a single hit from SearchHeadings (no embedding bytes).
type HeadingResult struct {
	SectionMeta *sectionmeta.Meta
	Revision    string
	Repo        string
	Path        string
	Title       string
	HeadingPath string
	Level       int
	LineStart   int
	LineEnd     int
	Score       float64
}

// HeadingKey identifies a heading row by PK (repo, path, line_start).
type HeadingKey struct {
	Repo      string
	Path      string
	LineStart int
}

// PendingHeading is a row claimed by the async embedding worker.
type PendingHeading struct {
	HeadingKey
	HeadingPath string
}

// HeadingIndexStats is a single-query snapshot for heading-index metrics.
// Repo == "" returns aggregate stats across all repos.
type HeadingIndexStats struct {
	TotalRows     int
	DistinctFiles int
	Pending       int
	// Exhausted counts pending rows that used up HeadingMaxEmbedAttempts
	// and are no longer claimed by the embedding worker.
	Exhausted        int
	OldestPendingAge time.Duration
}

// VectorStore is the interface for vector storage backends.
type VectorStore interface {
	// Insert writes immediately visible rows. Never use it to build Git files.
	Insert(ctx context.Context, repo string, docs []Document) error
	// StageGitBatch saves one bounded batch without publishing or taking cache references.
	StageGitBatch(ctx context.Context, repo string, docs []Document) error
	// PublishGitFile atomically replaces one complete file, including empty files.
	PublishGitFile(ctx context.Context, repo string, file GitGeneration) error
	// DiscardGitStage removes unpublished batches under the repo lock. An
	// empty run discards all orphaned attempts before a new poll starts.
	DiscardGitStage(ctx context.Context, repo, run string) error
	// ReplaceAtlas atomically publishes one full Atlas generation including
	// its heading index. A failed publication leaves the old snapshot visible.
	ReplaceAtlas(ctx context.Context, repo string, docs []Document, headings []HeadingRow) error
	// Delete atomically removes the path's chunks, empty-file marker,
	// headings and heading version.
	Delete(ctx context.Context, repo string, path string) error
	// DeleteGeneration removes every chunk of a repo carrying hash.
	DeleteGeneration(ctx context.Context, repo string, hash string) error
	// DeleteExceptHash removes all chunks for a repo whose hash differs from keepHash.
	DeleteExceptHash(ctx context.Context, repo string, keepHash string) error
	// DeleteRepo removes chunks, headings and tracking markers for a repo.
	DeleteRepo(ctx context.Context, repo string) error
	// Search returns the top-k most similar documents within filter.
	// queryText is the raw search query used for full-text search (FTS) hybrid scoring.
	Search(ctx context.Context, vec []float32, k int, filter SearchFilter, queryText string) ([]SearchResult, error)
	// SearchFullText returns the best lexical passage per document without a vector.
	SearchFullText(ctx context.Context, query string, k int, filter SearchFilter) ([]SearchResult, error)
	// SearchFullTextSections keeps competing section scopes of the same file.
	SearchFullTextSections(ctx context.Context, query string, k int, filter SearchFilter) ([]SearchResult, error)
	RegexScan(ctx context.Context, pattern string, filter SearchFilter, limit int) ([]SearchResult, error)

	// Clear removes all chunks, heading rows and empty-file markers and
	// releases every embedding-cache reference (refcount 0), atomically.
	Clear(ctx context.Context) error
	ClearMarker
	// Len returns the total number of chunks.
	Len(ctx context.Context) (int, error)
	// HasSearchableRows reports whether searches can return any chunk. Rows
	// hidden from them by SourceBinder.PinSources do not count.
	HasSearchableRows(ctx context.Context) (bool, error)
	// GetTracking returns map[path]version for a repo, derived from the
	// stored chunks (TrackingVersion of chunks.hash) plus empty-file markers.
	// A path whose chunks carry more than one generation (an unfinished swap)
	// maps to "" so the indexer treats it as changed.
	GetTracking(ctx context.Context, repo string) (map[string]string, error)
	// ListPaths returns all distinct file paths for a repo.
	// Empty repo means no filter (paths across all repos).
	ListPaths(ctx context.Context, repo string) ([]string, error)

	// --- Embedding cache ---

	// GetCachedEmbeddings returns cached vectors for the requested hashes.
	// Missing keys are simply absent from the result map.
	GetCachedEmbeddings(ctx context.Context, hashes []ContentHash) (map[ContentHash][]float32, error)
	// PutCachedEmbeddings inserts fresh cache entries. Existing hashes are
	// left untouched (their last_used_at timestamp is refreshed).
	PutCachedEmbeddings(ctx context.Context, entries []CachedEmbedding) error
	// GCCacheExpired deletes cache rows whose refcount dropped to zero and
	// have not been referenced for `idleFor`. Returns the number of deleted rows.
	GCCacheExpired(ctx context.Context, idleFor time.Duration) (int, error)
	// CacheStats returns (rows, approx_bytes) for observability.
	CacheStats(ctx context.Context) (rows int, bytes int64, err error)

	// --- Heading index ---

	// SaveHeadings replaces all heading rows for (repo, path) atomically.
	// Empty headings = delete-only (valid no-op).
	SaveHeadings(ctx context.Context, repo, path string, headings []HeadingRow) error
	// DeleteHeadingsForPath removes all heading rows for (repo, path).
	DeleteHeadingsForPath(ctx context.Context, repo, path string) error
	// DeleteHeadingsForRepo removes all heading rows for a repo.
	DeleteHeadingsForRepo(ctx context.Context, repo string) error
	// DeleteHeadingsExceptPaths removes heading rows of repo whose path is
	// not in keepPaths. An empty keepPaths removes every row of the repo.
	DeleteHeadingsExceptPaths(ctx context.Context, repo string, keepPaths []string) error
	// TruncateHeadings removes all heading rows.
	TruncateHeadings(ctx context.Context) error
	// SearchHeadings returns up to limit hits ranked via RRF (vec + FTS).
	// queryVec may be nil — in that case the search degrades to FTS-only and
	// degraded=true is returned.
	SearchHeadings(ctx context.Context, query string, queryVec []float32, filter SearchFilter, limit int) (results []HeadingResult, degraded bool, err error)
	// ListHeadingsForFile returns headings for a single file ordered by line_start.
	// maxDepth=0 means no level filter.
	ListHeadingsForFile(ctx context.Context, repo, exactPath string, maxDepth int) ([]HeadingRow, error)
	// ListHeadingsByPrefix returns headings whose path starts with the given prefix.
	// Empty prefix means all files in the repo. maxDepth=0 means no level filter.
	ListHeadingsByPrefix(ctx context.Context, repo, prefix string, maxDepth int) ([]HeadingRow, error)
	// GetHeadingByPath returns a single heading by exact heading_path within (repo, path).
	// Returns (nil, nil) when not found.
	GetHeadingByPath(ctx context.Context, repo, path, headingPath string) (*HeadingRow, error)
	// ClaimPendingHeadings reserves up to batch heading rows whose embedding
	// is NULL, oldest first: each returned row is hidden from other claimers
	// for HeadingClaimTTL and its attempt counter is incremented. Rows with
	// HeadingMaxEmbedAttempts or more attempts are never returned. A store
	// pinned to an embedding model the database no longer has returns
	// ErrEmbeddingModelChanged.
	ClaimPendingHeadings(ctx context.Context, batch int) ([]PendingHeading, error)
	// RefundHeadingAttempts gives back the attempt consumed by a claim
	// without releasing the claim. Used when the whole batch failed for a
	// reason unrelated to the rows themselves (embedder outage), so an outage
	// does not exhaust the attempt budget.
	RefundHeadingAttempts(ctx context.Context, keys []HeadingKey) error
	// UpdateHeadingEmbedding writes the embedding for a claimed heading row
	// and clears its claim and attempt counter. Only a row that still has the
	// claimed heading_path and no embedding is updated, so a vector computed
	// for a heading that SaveHeadings has since replaced is dropped.
	// Empty embedding is an error. Zero rows affected = silent success.
	UpdateHeadingEmbedding(ctx context.Context, h PendingHeading, embedding []float32) error
	// CountHeadings returns total heading rows and pending (embedding IS NULL) count.
	// Empty repo = aggregate across all repos.
	CountHeadings(ctx context.Context, repo string) (total, pending int, err error)
	// HeadingIndexStats returns a single-query snapshot for metrics.
	// Empty repo = aggregate across all repos.
	HeadingIndexStats(ctx context.Context, repo string) (HeadingIndexStats, error)
}
