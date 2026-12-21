// Package reranker is an HTTP client for a TEI-compatible cross-encoder
// reranking service (BAAI/bge-reranker-v2-m3 on HuggingFace Text Embeddings
// Inference). It rescores hybrid-search candidates against the query.
//
// Every error returned here is a signal for the caller to fall back to the
// unreranked candidate order — never to surface an error to the user.
package reranker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	defaultTimeout  = 5 * time.Second
	defaultMaxBatch = 64

	// maxAttempts is the initial request plus 2 retries on network errors and 5xx.
	maxAttempts = 3

	// baseBackoff is the pause before the first retry; it grows linearly with
	// the attempt number so that all attempts still fit inside Timeout.
	baseBackoff = 100 * time.Millisecond

	// maxSplitDepth bounds how many times an over-large batch may be halved.
	// Each level doubles the request count against a single GPU with no
	// standby, so the fan-out has to stay bounded even if MaxBatch is
	// misconfigured: depth 3 caps one call at 8 sub-requests.
	maxSplitDepth = 3

	// Bound memory use when decoding a successful response. A typical
	// response with 50 scores fits in a few kilobytes.
	maxResponseBytes = 8 << 20
)

// Options configures the Client.
type Options struct {
	URL        string        // RERANK_URL, e.g. http://reranker:8080
	Timeout    time.Duration // budget for a single call including its retries, default 5s
	MaxBatch   int           // how many texts to send at once, default 64
	APIKey     string        // optional Bearer token (RERANK_API_KEY), for routers that require one
	HTTPClient *http.Client  // optional, for tests
}

// Client talks to a TEI-compatible reranking service.
type Client struct {
	baseURL  string
	timeout  time.Duration
	maxBatch int
	apiKey   string
	client   *http.Client
}

// RankedIndex is one scored candidate.
type RankedIndex struct {
	Index int     // position in the texts slice passed to Rank
	Score float64 // relevance score, higher is better
}

// ErrCandidateRevoked means the caller no longer permits the candidate text
// to be sent. It says nothing about the health of either backend.
var ErrCandidateRevoked = errors.New("rerank candidate verification changed")

// TEI wire format (POST /rerank).
type rerankRequest struct {
	Query     string   `json:"query"`
	Texts     []string `json:"texts"`
	RawScores bool     `json:"raw_scores"`
}

type rerankResult struct {
	Index int     `json:"index"`
	Score float64 `json:"score"`
}

// infoResponse is the subset of GET /info we care about.
type infoResponse struct {
	ModelID string `json:"model_id"`
}

// New creates a Client. Zero-value Timeout and MaxBatch fall back to defaults.
func New(opts Options) *Client {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	maxBatch := opts.MaxBatch
	if maxBatch <= 0 {
		maxBatch = defaultMaxBatch
	}
	httpClient := http.Client{Timeout: timeout}
	if opts.HTTPClient != nil {
		httpClient = *opts.HTTPClient
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Client{
		baseURL:  strings.TrimRight(opts.URL, "/"),
		timeout:  timeout,
		maxBatch: maxBatch,
		apiKey:   opts.APIKey,
		client:   &httpClient,
	}
}

// Rank returns the indices of texts ordered by descending relevance to query.
// The result has the same length as texts and its indices always refer to the
// original slice, even when the request was split into several batches.
// An empty texts slice yields an empty result with no network traffic.
func (c *Client) Rank(ctx context.Context, query string, texts []string) ([]RankedIndex, error) {
	return c.rank(ctx, query, texts, nil)
}

func (c *Client) rank(ctx context.Context, query string, texts []string, maySend func() bool) ([]RankedIndex, error) {
	if len(texts) == 0 {
		return []RankedIndex{}, nil
	}
	if c.baseURL == "" {
		return nil, fmt.Errorf("reranker: no URL configured")
	}

	// One deadline for the whole call, not one per batch. Timeout is documented
	// as the budget for a single Rank including its retries and any splitting;
	// applying it per batch would let a 200-text call run for 4x that.
	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	merged := make([]RankedIndex, 0, len(texts))
	for offset := 0; offset < len(texts); offset += c.maxBatch {
		end := min(offset+c.maxBatch, len(texts))
		batch := texts[offset:end]

		scored, err := c.rankBatch(callCtx, query, batch, maxSplitDepth, maySend)
		if err != nil {
			// Our own budget ran out while the caller is still waiting: the
			// service is too slow, which is a health signal, unlike the
			// caller giving up.
			if !errors.Is(err, ErrCandidateRevoked) && ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
				err = errBudgetExceeded{err: err}
			}
			return nil, fmt.Errorf("reranker: batch [%d:%d) of %d: %w", offset, end, len(texts), err)
		}
		for _, s := range scored {
			merged = append(merged, RankedIndex{Index: s.Index + offset, Score: s.Score})
		}
	}

	// Batches are scored independently, so the merged list has to be reordered
	// globally. Ties break on the original index to keep the order stable.
	sort.SliceStable(merged, func(i, j int) bool {
		if merged[i].Score != merged[j].Score {
			return merged[i].Score > merged[j].Score
		}
		return merged[i].Index < merged[j].Index
	})
	return merged, nil
}

// Ready reports whether the reranking service answers on GET /info.
func (c *Client) Ready(ctx context.Context) error {
	if c.baseURL == "" {
		return fmt.Errorf("reranker: no URL configured")
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/info", nil)
	if err != nil {
		return errors.New("reranker: create info request")
	}
	c.setAuth(req)
	resp, err := c.client.Do(req)
	if err != nil {
		return errors.New("reranker: info request failed")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("reranker: info returned %d", resp.StatusCode)
	}
	var info infoResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&info); err != nil {
		return errors.New("reranker: decode info response")
	}
	if info.ModelID == "" {
		return fmt.Errorf("reranker: info response has no model_id")
	}
	return nil
}

// rankBatch scores one batch; returned indices are relative to batch.
// A payload rejected as too large (413) is split in half and retried, which
// also covers a MaxBatch set higher than the server accepts. depth bounds how
// often that may happen.
func (c *Client) rankBatch(ctx context.Context, query string, batch []string, depth int, maySend func() bool) ([]rerankResult, error) {
	scored, err := c.post(ctx, query, batch, maySend)
	if err == nil {
		return scored, nil
	}

	// Splitting is bounded: each level doubles the number of requests hitting
	// the single GPU, so a misconfigured batch size must not be able to turn
	// one call into an unbounded fan-out.
	var tooLarge errPayloadTooLarge
	if !errors.As(err, &tooLarge) || len(batch) < 2 || depth <= 0 {
		return nil, err
	}

	half := len(batch) / 2
	left, err := c.rankBatch(ctx, query, batch[:half], depth-1, maySend)
	if err != nil {
		return nil, err
	}
	right, err := c.rankBatch(ctx, query, batch[half:], depth-1, maySend)
	if err != nil {
		return nil, err
	}
	for i := range right {
		right[i].Index += half
	}
	return append(left, right...), nil
}

// post performs one POST /rerank with retries. The time budget is the deadline
// already set on ctx by Rank — post must not add one of its own, or the
// documented whole-call budget would multiply by the number of batches.
func (c *Client) post(ctx context.Context, query string, batch []string, maySend func() bool) ([]rerankResult, error) {
	body, err := json.Marshal(rerankRequest{Query: query, Texts: batch, RawScores: false})
	if err != nil {
		return nil, fmt.Errorf("marshal rerank request: %w", err)
	}

	var lastErr error
	for attempt := range maxAttempts {
		if attempt > 0 {
			if err := sleepWithContext(ctx, time.Duration(attempt)*baseBackoff); err != nil {
				return nil, fmt.Errorf("cancelled during backoff after %v: %w", lastErr, err)
			}
		}
		if err := ctx.Err(); err != nil {
			if lastErr != nil {
				return nil, fmt.Errorf("cancelled after %v: %w", lastErr, err)
			}
			return nil, fmt.Errorf("cancelled: %w", err)
		}

		scored, err := c.do(ctx, body, len(batch), maySend)
		if err == nil {
			return scored, nil
		}
		lastErr = err
		if !retryable(err) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("%d attempts failed, last error: %w", maxAttempts, lastErr)
}

// do performs one HTTP round-trip and validates the response.
func (c *Client) do(ctx context.Context, body []byte, batchLen int, maySend func() bool) ([]rerankResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/rerank", bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("create rerank request")
	}
	req.Header.Set("Content-Type", "application/json")
	c.setAuth(req)
	if maySend != nil {
		// A body replay must pass through the guarded retry loop.
		req.GetBody = nil
		if !maySend() {
			return nil, ErrCandidateRevoked
		}
	}

	resp, err := c.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("rerank request cancelled: %w", ctxErr)
		}
		return nil, errTransport{err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// Error responses can echo queries and documents into caller logs.
		switch {
		// Only 413 means "this batch is too big, try smaller". TEI answers 422
		// for any validation failure — an empty text, one over-long text, a
		// malformed body. Splitting on 422 turns one permanently invalid
		// request into ~2N requests against a single GPU with no standby,
		// which is precisely the load the best-effort design exists to avoid.
		case resp.StatusCode == http.StatusRequestEntityTooLarge:
			return nil, errPayloadTooLarge{status: resp.StatusCode}
		case resp.StatusCode >= 500:
			return nil, errServer{status: resp.StatusCode}
		default:
			return nil, fmt.Errorf("rerank returned %d", resp.StatusCode)
		}
	}

	var scored []rerankResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&scored); err != nil {
		return nil, errors.New("decode rerank response")
	}
	if len(scored) != batchLen {
		return nil, fmt.Errorf("rerank returned %d results for %d texts", len(scored), batchLen)
	}
	seen := make(map[int]struct{}, len(scored))
	for _, s := range scored {
		if s.Index < 0 || s.Index >= batchLen {
			return nil, fmt.Errorf("rerank returned index %d out of range for %d texts", s.Index, batchLen)
		}
		if _, dup := seen[s.Index]; dup {
			return nil, fmt.Errorf("rerank returned duplicate index %d", s.Index)
		}
		seen[s.Index] = struct{}{}
	}
	return scored, nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// errTransport is a network-level failure — worth retrying.
type errTransport struct{ err error }

func (e errTransport) Error() string { return "rerank request failed" }
func (e errTransport) Unwrap() error { return e.err }

// errServer is a 5xx from the service — worth retrying.
type errServer struct {
	status int
}

func (e errServer) Error() string {
	return fmt.Sprintf("rerank returned %d", e.status)
}

// errPayloadTooLarge is 413 — the batch must be split, not retried as is.
type errPayloadTooLarge struct {
	status int
}

func (e errPayloadTooLarge) Error() string {
	return fmt.Sprintf("rerank rejected batch with %d", e.status)
}

// errBudgetExceeded is Client.Timeout expiring while the caller's own context
// is still alive — the service did not answer in time.
type errBudgetExceeded struct{ err error }

func (e errBudgetExceeded) Error() string {
	return "rerank budget exceeded: " + e.err.Error()
}
func (e errBudgetExceeded) Unwrap() error { return e.err }

// IsBackendFailure reports whether err from Client.Rank says the service
// itself is unhealthy: a transport failure, a 5xx, or the client's own
// Timeout expiring while the caller's context was still alive. Cancellation
// by the caller and 4xx answers to a particular request return false — they
// must not take a working backend out of service.
func IsBackendFailure(err error) bool {
	var budget errBudgetExceeded
	return retryable(err) || errors.As(err, &budget)
}

// retryable reports whether another attempt makes sense: transport failures
// and 5xx only. Bad requests, decode failures and cancellation are terminal.
func retryable(err error) bool {
	var transport errTransport
	var server errServer
	return errors.As(err, &transport) || errors.As(err, &server)
}

// setAuth adds the Bearer token when one is configured.
func (c *Client) setAuth(req *http.Request) {
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
}
