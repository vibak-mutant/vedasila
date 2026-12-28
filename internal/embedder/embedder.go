package embedder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/vibak-mutant/vedasila/internal/metrics"
)

// Backend selects the embedding API protocol.
type Backend string

const (
	BackendOllama Backend = "ollama"
	BackendTEI    Backend = "tei" // HuggingFace Text Embeddings Inference
)

const (
	// httpTimeout bounds one embed round-trip. Indexing batches on a CPU
	// Ollama pod can take tens of seconds, so it is generous.
	httpTimeout = 120 * time.Second

	// maxAttempts is the initial request plus 2 retries on transport
	// errors, 429 and 5xx.
	maxAttempts = 3

	// defaultRetryBase is the first backoff; it doubles per retry.
	defaultRetryBase = time.Second

	// maxResponseBytes caps a successful response body. A batch of 64 texts
	// at 4096 dims is ~5 MB of JSON; the ceiling leaves an order of
	// magnitude of headroom while still stopping a runaway body.
	maxResponseBytes = 64 << 20

	// Container ports of pods behind a headless service, per backend.
	defaultOllamaPort = "11434"
	defaultTEIPort    = "11436"
)

// endpoint tracks a backend URL and its in-flight request count.
type endpoint struct {
	url      string
	inflight atomic.Int64
}

// Embedder is an HTTP client for an embedding API (Ollama or TEI).
// Supports least-connections balancing across multiple pod IPs via headless service DNS.
type Embedder struct {
	startupFallback atomic.Pointer[Embedder] // temporary alternate for a dedicated search pool

	backend     Backend
	baseURL     string // fallback URL (ClusterIP service)
	headlessSvc string // headless service hostname (Ollama only)
	scheme      string // scheme for pod URLs, taken from BaseURL
	port        string // pod container port, fixed per backend
	model       string
	maxDim      int    // max embedding dimensions (0 = no truncation; TEI ignores this)
	poolLabel   string // Prometheus metric label (index, search, ...)
	apiKey      string // optional Bearer token (Ollama gateway / TEI auth)
	queryPrefix string // prepended to query text before embedding (e5 needs "query: ")
	docPrefix   string // prepended to document text before embedding (e5 needs "passage: ")
	client      *http.Client
	retryBase   time.Duration
	endpoints   atomic.Pointer[[]*endpoint]
	fallbackEP  *endpoint
}

// Ollama wire format.
type ollamaEmbedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type ollamaEmbedResponse struct {
	Embeddings [][]float32 `json:"embeddings"`
}

// TEI wire format (POST /embed).
type teiEmbedRequest struct {
	Inputs    []string `json:"inputs"`
	Normalize bool     `json:"normalize"`
	Truncate  bool     `json:"truncate"`
}

// Options configures the Embedder. Zero-value Backend defaults to Ollama.
type Options struct {
	Backend     Backend
	BaseURL     string
	Model       string
	HeadlessSvc string
	MaxDim      int
	PoolLabel   string
	APIKey      string
	QueryPrefix string
	DocPrefix   string
}

// New creates an Embedder. Ollama is the default backend if Options.Backend is empty.
func New(opts Options) *Embedder {
	backend := opts.Backend
	if backend == "" {
		backend = BackendOllama
	}
	scheme, port := podSchemePort(opts.BaseURL, backend)
	pool := opts.PoolLabel
	if pool == "" {
		pool = "default"
	}
	return &Embedder{
		backend:     backend,
		baseURL:     opts.BaseURL,
		headlessSvc: opts.HeadlessSvc,
		scheme:      scheme,
		port:        port,
		model:       opts.Model,
		maxDim:      opts.MaxDim,
		poolLabel:   pool,
		apiKey:      opts.APIKey,
		queryPrefix: opts.QueryPrefix,
		docPrefix:   opts.DocPrefix,
		client: &http.Client{Timeout: httpTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		retryBase:  defaultRetryBase,
		fallbackEP: &endpoint{url: opts.BaseURL},
	}
}

// podSchemePort derives how pods behind the headless service are addressed.
// The scheme follows BaseURL (http when it names none). The port is the
// backend's container port (Ollama 11434, TEI 11436), never BaseURL's: that
// one belongs to the Service, whose targetPort may differ.
func podSchemePort(baseURL string, backend Backend) (scheme, port string) {
	scheme, port = "http", defaultOllamaPort
	if backend == BackendTEI {
		port = defaultTEIPort
	}
	if u, err := url.Parse(baseURL); err == nil && u.Scheme != "" {
		scheme = u.Scheme
	}
	return scheme, port
}

// Dim returns the configured max embedding dimension (0 = use model's native dim).
func (e *Embedder) Dim() int {
	return e.maxDim
}

// resolveEndpoints refreshes the list of pod IPs from headless service DNS.
func (e *Embedder) resolveEndpoints(ctx context.Context) {
	if e.headlessSvc == "" {
		return
	}
	ips, err := net.DefaultResolver.LookupHost(ctx, e.headlessSvc)
	if err != nil || len(ips) == 0 {
		slog.Warn("failed to resolve headless service, using fallback", "svc", e.headlessSvc, "error", err)
		return
	}
	// Reuse existing endpoint structs to preserve in-flight counters.
	oldMap := make(map[string]*endpoint)
	if old := e.endpoints.Load(); old != nil {
		for _, ep := range *old {
			oldMap[ep.url] = ep
		}
	}
	eps := make([]*endpoint, len(ips))
	for i, ip := range ips {
		// JoinHostPort brackets IPv6 pod addresses (dual-stack cluster).
		epURL := e.scheme + "://" + net.JoinHostPort(ip, e.port)
		if existing, ok := oldMap[epURL]; ok {
			eps[i] = existing
		} else {
			eps[i] = &endpoint{url: epURL}
		}
	}
	e.endpoints.Store(&eps)
	metrics.EmbedEndpoints.WithLabelValues(e.poolLabel).Set(float64(len(eps)))
	slog.Info("resolved ollama endpoints", "pool", e.poolLabel, "count", len(eps), "ips", ips)
}

// pickEndpoint returns the endpoint with the fewest in-flight requests (least-connections).
// excludeURL is the URL of the last failed endpoint; it will be skipped if other endpoints are available.
// Caller must call ep.inflight.Add(-1) when the request completes.
func (e *Embedder) pickEndpoint(excludeURL string) *endpoint {
	eps := e.endpoints.Load()
	if eps == nil || len(*eps) == 0 {
		e.fallbackEP.inflight.Add(1)
		return e.fallbackEP
	}
	var best *endpoint
	var bestVal int64
	for _, ep := range *eps {
		if excludeURL != "" && ep.url == excludeURL && len(*eps) > 1 {
			continue
		}
		v := ep.inflight.Load()
		if best == nil || v < bestVal {
			best = ep
			bestVal = v
		}
	}
	if best == nil {
		// All endpoints excluded (shouldn't happen), fall back to first.
		best = (*eps)[0]
	}
	best.inflight.Add(1)
	return best
}

// Embed returns embedding vectors for the given texts (no prefix applied — caller decides).
// Use EmbedDocs / EmbedQuery to get automatic prefix handling.
func (e *Embedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return e.embed(ctx, texts, retryable)
}

func (e *Embedder) embed(ctx context.Context, texts []string, shouldRetry func(error) bool) ([][]float32, error) {
	var body []byte
	var err error
	if e.backend == BackendTEI {
		body, err = json.Marshal(teiEmbedRequest{Inputs: texts, Normalize: true, Truncate: true})
	} else {
		body, err = json.Marshal(ollamaEmbedRequest{Model: e.model, Input: texts})
	}
	if err != nil {
		return nil, fmt.Errorf("marshal embed request: %w", err)
	}

	target := e
	if backup := e.startupFallback.Load(); backup != nil {
		target = backup
	}
	vecs, err := target.doWithRetry(ctx, body, shouldRetry)
	if err != nil {
		return nil, err
	}

	if len(vecs) != len(texts) {
		return nil, fmt.Errorf("expected %d embeddings, got %d", len(texts), len(vecs))
	}

	// Truncate vectors if maxDim is configured (Matryoshka representation).
	if e.maxDim > 0 {
		for i, vec := range vecs {
			if len(vec) > e.maxDim {
				vecs[i] = vec[:e.maxDim]
			}
		}
	}

	return vecs, nil
}

// EmbedDocs embeds passages with the configured doc prefix (e5 expects "passage: ").
func (e *Embedder) EmbedDocs(ctx context.Context, texts []string) ([][]float32, error) {
	if e.docPrefix == "" {
		return e.Embed(ctx, texts)
	}
	prefixed := make([]string, len(texts))
	for i, t := range texts {
		prefixed[i] = e.docPrefix + t
	}
	return e.Embed(ctx, prefixed)
}

// EmbedQuery embeds a single query with the configured query prefix (e5 expects "query: ").
func (e *Embedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	return e.EmbedSingle(ctx, e.queryPrefix+text)
}

// EmbedSingle embeds an unprefixed search term, as used by heading search.
func (e *Embedder) EmbedSingle(ctx context.Context, text string) ([]float32, error) {
	// Search has a lexical alternative. Retrying a throttled query adds load
	// to the same quota and delays that alternative.
	vecs, err := e.embed(ctx, []string{text}, func(err error) bool {
		return !IsRateLimited(err) && retryable(err)
	})
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

// WaitReady blocks until the backend responds to a health check or the timeout is reached.
// Also resolves headless service endpoints (Ollama only).
func (e *Embedder) WaitReady(ctx context.Context, timeout time.Duration) error {
	healthPath := "/"
	if e.backend == BackendTEI {
		healthPath = "/health"
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("cancelled while waiting for embedder: %w", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.baseURL+healthPath, nil)
		if err != nil {
			return errors.New("invalid embedder health endpoint")
		}
		if e.apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+e.apiKey)
		}
		resp, err := e.client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				if e.backend == BackendOllama {
					e.resolveEndpoints(ctx)
					if e.headlessSvc != "" {
						if eps := e.endpoints.Load(); eps == nil || len(*eps) == 0 {
							slog.Error("headless service configured but resolved zero endpoints — check OLLAMA_HEADLESS_SVC", "svc", e.headlessSvc)
						}
					}
				}
				return nil
			}
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return fmt.Errorf("cancelled while waiting for embedder: %w", ctx.Err())
		}
	}
	return fmt.Errorf("%s embedder not ready after %v", e.backend, timeout)
}

// UseStartupFallback keeps an existing index searchable if only the indexing
// pool is healthy at startup. Both pools must use the same backend and model.
// If both are offline, callers use lexical search until the preferred pool
// returns. If only the preferred pool is offline, route inference to the
// alternate until a background health check confirms recovery.
func (e *Embedder) UseStartupFallback(ctx context.Context, alternate *Embedder) {
	reachable := func(pool *Embedder) bool {
		const budget = time.Second
		probe, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		return pool.WaitReady(probe, budget) == nil
	}
	if reachable(e) || !reachable(alternate) {
		return
	}
	e.startupFallback.Store(alternate)
	slog.Warn("dedicated search embedder unavailable at startup, using indexing embedder")
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if reachable(e) {
					e.startupFallback.Store(nil)
					slog.Info("dedicated search embedder recovered")
					return
				}
			}
		}
	}()
}

// RefreshEndpoints re-resolves headless service DNS. Call periodically to pick up new pods.
func (e *Embedder) RefreshEndpoints(ctx context.Context) {
	e.resolveEndpoints(ctx)
}

func (e *Embedder) doWithRetry(ctx context.Context, body []byte, shouldRetry func(error) bool) (vecs [][]float32, finalErr error) {
	start := time.Now()
	metrics.EmbedInflight.WithLabelValues(e.poolLabel).Inc()
	defer func() {
		metrics.EmbedInflight.WithLabelValues(e.poolLabel).Dec()
		status := "ok"
		switch {
		case errors.Is(finalErr, context.Canceled):
			// The caller left: not a failure of the backend.
			status = "cancelled"
		case finalErr != nil:
			status = "error"
		}
		metrics.EmbedRequestDuration.WithLabelValues(e.poolLabel, status).Observe(time.Since(start).Seconds())
	}()

	path := "/api/embed"
	if e.backend == BackendTEI {
		path = "/embed"
	}

	var lastFailedURL string
	var lastErr error
	for attempt := range maxAttempts {
		if attempt > 0 {
			if err := e.backoff(ctx, attempt-1); err != nil {
				return nil, fmt.Errorf("embed request cancelled during backoff after %v: %w", lastErr, err)
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("embed request cancelled: %w", err)
		}

		ep := e.pickEndpoint(lastFailedURL)
		vecs, err := e.doOnce(ctx, ep, path, body)
		if err == nil {
			return vecs, nil
		}
		lastErr = err
		lastFailedURL = ep.url
		if !shouldRetry(err) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("%d attempts failed, last error: %w", maxAttempts, lastErr)
}

// doOnce performs a single embed round-trip against ep. The in-flight counter
// covers the whole exchange including reading the body, so least-connections
// sees a pod as busy until it has actually delivered the vectors.
func (e *Embedder) doOnce(ctx context.Context, ep *endpoint, path string, body []byte) ([][]float32, error) {
	defer ep.inflight.Add(-1)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.url+path, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid embedding endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	if e.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.apiKey)
	}

	resp, err := e.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("%s embed request cancelled: %w", e.backend, ctxErr)
		}
		return nil, errTransport{backend: e.backend, err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, errStatus{backend: e.backend, status: resp.StatusCode}
	}

	// Decode based on backend wire format. A body cut off by the limit fails
	// to decode instead of yielding a silently short result.
	dec := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes))
	if e.backend == BackendTEI {
		var arr [][]float32
		if err := dec.Decode(&arr); err != nil {
			return nil, e.badResponse(ctx, "TEI")
		}
		return arr, nil
	}
	var out ollamaEmbedResponse
	if err := dec.Decode(&out); err != nil {
		return nil, e.badResponse(ctx, "ollama")
	}
	return out.Embeddings, nil
}

// badResponse says why a response body could not be read. An ended request cuts
// the body off, which says nothing about the backend.
func (e *Embedder) badResponse(ctx context.Context, format string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s embed request cancelled: %w", e.backend, err)
	}
	return fmt.Errorf("invalid %s embedding response", format)
}

// backoff waits retryBase * 2^attempt (1s, 2s with the default base).
func (e *Embedder) backoff(ctx context.Context, attempt int) error {
	timer := time.NewTimer(e.retryBase << attempt)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// errTransport is a network-level failure — worth retrying, possibly on
// another pod.
type errTransport struct {
	backend Backend
	err     error
}

func (e errTransport) Error() string {
	return fmt.Sprintf("%s embed request failed", e.backend)
}
func (e errTransport) Unwrap() error { return e.err }

// errStatus is a non-200 answer from the embedding service.
type errStatus struct {
	backend Backend
	status  int
}

func (e errStatus) Error() string {
	return fmt.Sprintf("%s embed returned %d", e.backend, e.status)
}

// StatusCode exposes a safe diagnostic without the upstream response body.
func (e errStatus) StatusCode() int { return e.status }

// IsRateLimited reports an HTTP 429 from the embedding service.
func IsRateLimited(err error) bool {
	var status errStatus
	return errors.As(err, &status) && status.status == http.StatusTooManyRequests
}

// IsBackendFailure reports whether err from EmbedDocs/EmbedQuery means the
// embedding backend failed rather than rejected the input: transport errors,
// blocked redirects, 429, 5xx (also after the retries are exhausted), and an expired or
// cancelled context (timeout, shutdown). false for any other 4xx — the
// backend rejected this request's content and will reject it again.
func IsBackendFailure(err error) bool {
	// A redirect is an endpoint problem. Neither retry nor split the batch.
	var status errStatus
	if errors.As(err, &status) && status.status >= 300 && status.status < 400 {
		return true
	}
	return retryable(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// retryable reports whether another attempt makes sense: transport failures,
// 429 and 5xx. Any other 4xx means the service rejected this request's
// content (too long a batch, unknown model) and will reject it again.
func retryable(err error) bool {
	var transport errTransport
	if errors.As(err, &transport) {
		return true
	}
	var status errStatus
	if errors.As(err, &status) {
		return status.status == http.StatusTooManyRequests || status.status >= 500
	}
	return false
}
