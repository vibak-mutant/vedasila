package atlas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	// httpTimeout bounds one GET including reading the body.
	httpTimeout = 30 * time.Second

	// maxAttempts is the initial GET plus 2 retries on transport errors,
	// 429 and 5xx.
	maxAttempts = 3

	// defaultRetryBase is the first backoff; it doubles per retry.
	defaultRetryBase = 500 * time.Millisecond

	// Limit response size to bound memory usage when reading the model.
	maxResponseBytes = 32 << 20
)

// Client talks to the Atlas REST API.
type Client struct {
	baseURL   string
	apiKey    string
	client    *http.Client
	retryBase time.Duration
}

// New creates an Atlas API client. A trailing slash on baseURL is ignored.
func New(baseURL, apiKey string) *Client {
	return NewWithTransport(baseURL, apiKey, nil)
}

// NewWithTransport uses the supplied transport, or the HTTP default if nil.
func NewWithTransport(baseURL, apiKey string, transport http.RoundTripper) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		client: &http.Client{
			Timeout: httpTimeout, Transport: transport,
			// net/http forwards X-Api-Key even across origins by default.
			// Atlas endpoints do not require redirects.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		retryBase: defaultRetryBase,
	}
}

// SnapshotSource identifies the endpoint and credentials that produced a
// persisted render without storing the URL or credential in the index.
func (c *Client) SnapshotSource() string {
	h := sha256.New()
	fmt.Fprintf(h, "%d:%s%d:%s", len(c.baseURL), c.baseURL, len(c.apiKey), c.apiKey)
	return hex.EncodeToString(h.Sum(nil))
}

// Overview is the top-level model summary.
type Overview struct {
	ProjectID          string              `json:"projectId"`
	ProjectTitle       string              `json:"projectTitle"`
	TotalElements      int                 `json:"totalElements"`
	TotalRelationships int                 `json:"totalRelationships"`
	ElementsByKind     []KindCount         `json:"elementsByKind"`
	Products           []Product           `json:"products"`
	DeploymentClusters []DeploymentCluster `json:"deploymentClusters"`
}

type KindCount struct {
	Kind  string `json:"kind"`
	Count int    `json:"count"`
}

type Product struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Visibility   string   `json:"visibility"`
	ServiceCount int      `json:"serviceCount"`
	Description  string   `json:"description"`
	Tags         []string `json:"tags"`
}

type DeploymentCluster struct {
	ID         string             `json:"id"`
	Title      string             `json:"title"`
	Kind       string             `json:"kind"`
	K8sContext *string            `json:"k8sContext"`
	Namespaces []NamespaceSummary `json:"namespaces"`
}

type NamespaceSummary struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	InstanceCount int    `json:"instanceCount"`
}

// Element is a logical architecture element.
type Element struct {
	ID          string                   `json:"id"`
	Kind        string                   `json:"kind"`
	Title       string                   `json:"title"`
	Notation    string                   `json:"notation"`
	Description string                   `json:"description"`
	Technology  string                   `json:"technology"`
	Tags        []string                 `json:"tags"`
	Links       []Link                   `json:"links"`
	Metadata    map[string]MetadataValue `json:"metadata"`
	ParentID    string                   `json:"parentId"`
	ParentTitle string                   `json:"parentTitle"`
}

type Link struct {
	URL   string `json:"url"`
	Label string `json:"label"`
}

// ElementDetail is a resolved element with children, relationships and deployments.
type ElementDetail struct {
	Element               Element        `json:"element"`
	Children              []Element      `json:"children"`
	NestedComponents      []Element      `json:"-"` // deeper descendants from the flat listing
	OutgoingRelationships []Relationship `json:"outgoingRelationships"`
	IncomingRelationships []Relationship `json:"incomingRelationships"`
	Deployments           []Deployment   `json:"deployments"`
}

type Relationship struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Technology  string `json:"technology"`
	SourceID    string `json:"sourceId"`
	SourceTitle string `json:"sourceTitle"`
	TargetID    string `json:"targetId"`
	TargetTitle string `json:"targetTitle"`
}

type Deployment struct {
	ID                  string                   `json:"id"`
	Title               string                   `json:"title"`
	Kind                string                   `json:"kind"`
	LogicalElementID    string                   `json:"logicalElementId"`
	LogicalElementTitle string                   `json:"logicalElementTitle"`
	IsInstance          bool                     `json:"isInstance"`
	ParentID            string                   `json:"parentId"`
	Metadata            map[string]MetadataValue `json:"metadata"`
}

// MetadataValue is a string or an ordered string list. A non-nil List,
// including an empty one, is distinct from a scalar.
type MetadataValue struct {
	Text string
	List []string
}

var errMetadata = errors.New("invalid metadata: expected a string or a list of strings")

// UnmarshalJSON rejects mixed lists, including nulls (which encoding/json
// would silently turn into empty strings when decoding into []string).
func (v *MetadataValue) UnmarshalJSON(data []byte) error {
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return errMetadata
	}
	switch value := raw.(type) {
	case string:
		*v = MetadataValue{Text: value}
	case []any:
		items := make([]string, len(value))
		for i, item := range value {
			s, ok := item.(string)
			if !ok {
				return fmt.Errorf("%w, list item %d is %s", errMetadata, i, metadataType(item))
			}
			items[i] = s
		}
		*v = MetadataValue{List: items}
	default:
		return fmt.Errorf("%w, got %s", errMetadata, metadataType(value))
	}
	return nil
}

func metadataType(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case float64:
		return "number"
	case bool:
		return "boolean"
	case []any:
		return "array"
	default:
		return "object"
	}
}

// MarshalJSON preserves the wire type even for empty values.
func (v MetadataValue) MarshalJSON() ([]byte, error) {
	if v.List != nil {
		return json.Marshal(v.List)
	}
	return json.Marshal(v.Text)
}

// GetOverview fetches the model overview.
func (c *Client) GetOverview(ctx context.Context) (*Overview, error) {
	var out Overview
	if err := c.doJSON(ctx, "/api/v1/overview", &out); err != nil {
		return nil, fmt.Errorf("GET /api/v1/overview: %w", err)
	}
	return &out, nil
}

// ListElements fetches all elements, optionally filtered by kind.
func (c *Client) ListElements(ctx context.Context, kind string) ([]Element, error) {
	endpoint := "/api/v1/elements"
	if kind != "" {
		endpoint += "?" + url.Values{"kind": {kind}}.Encode()
	}
	var list []json.RawMessage
	if err := c.doJSON(ctx, endpoint, &list); err != nil {
		slog.Error("atlas fetch failed", "stage", "elements", "error", err)
		return nil, fmt.Errorf("GET /api/v1/elements: %w", err)
	}
	// Decode independently so one invalid value doesn't hide later failures,
	// including when metadata precedes the ID in the response.
	out := make([]Element, len(list))
	var failures []error
	for i, raw := range list {
		if err := json.Unmarshal(raw, &out[i]); err != nil {
			var identity struct {
				ID string `json:"id"`
			}
			if idErr := json.Unmarshal(raw, &identity); idErr != nil {
				identity.ID = ""
			}
			id, reason := diagnosticID(identity.ID), safeDecodeError(err)
			slog.Error("atlas fetch failed", "stage", "list_item", "element_id", id, "index", i, "error", reason)
			failures = append(failures, fmt.Errorf("element %d (%s): %w", i, id, reason))
		}
	}
	if len(failures) > 0 {
		return nil, fmt.Errorf("GET /api/v1/elements: %w", errors.Join(failures...))
	}
	return out, nil
}

var plainElementID = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func diagnosticID(id string) string {
	if !plainElementID.MatchString(id) {
		return "[invalid ID]"
	}
	return id
}

// GetElementDetail fetches full element detail with children, relationships and deployments.
func (c *Client) GetElementDetail(ctx context.Context, id string) (*ElementDetail, error) {
	var out ElementDetail
	if err := c.doJSON(ctx, "/api/v1/elements/"+url.PathEscape(id), &out); err != nil {
		return nil, fmt.Errorf("GET /api/v1/elements/%s: %w", diagnosticID(id), err)
	}
	if out.Element.ID != id {
		return nil, fmt.Errorf("element %s: missing or mismatched detail ID", diagnosticID(id))
	}
	return &out, nil
}

// doJSON GETs endpoint and decodes the JSON body into out, retrying
// transport errors, 429 and 5xx with exponential backoff. GET is idempotent,
// so a retry can never duplicate an effect.
func (c *Client) doJSON(ctx context.Context, endpoint string, out any) error {
	var lastErr error
	for attempt := range maxAttempts {
		if attempt > 0 {
			if err := sleepWithContext(ctx, c.retryBase<<(attempt-1)); err != nil {
				return fmt.Errorf("cancelled during backoff after %v: %w", lastErr, err)
			}
		}
		err := c.getOnce(ctx, endpoint, out)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retryable(err) {
			return err
		}
	}
	return fmt.Errorf("%d attempts failed, last error: %w", maxAttempts, lastErr)
}

func (c *Client) getOnce(ctx context.Context, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+endpoint, nil)
	if err != nil {
		return errors.New("invalid Atlas request URL")
	}
	if c.apiKey != "" {
		req.Header.Set("X-Api-Key", c.apiKey)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("request cancelled: %w", ctxErr)
		}
		return errTransport{err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return errStatus{status: resp.StatusCode}
	}

	// Reject trailing garbage and truncated responses. Never propagate raw
	// decoder errors: they can contain field names or bytes from the payload.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return errors.New("failed to read Atlas response")
	}
	if len(body) > maxResponseBytes {
		return errors.New("Atlas response too large")
	}
	if bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
		return errors.New("unexpected null Atlas response")
	}
	if err := json.Unmarshal(body, out); err != nil {
		return safeDecodeError(err)
	}
	return nil
}

func safeDecodeError(err error) error {
	if errors.Is(err, errMetadata) {
		return err // controlled type and offset only
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		switch typeErr.Value {
		case "number", "bool", "array", "object", "string", "null":
			return fmt.Errorf("unexpected JSON field type: %s", typeErr.Value)
		}
		return errors.New("unexpected JSON field type")
	}
	return errors.New("invalid JSON response")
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

func (e errTransport) Error() string {
	if errors.Is(e.err, context.DeadlineExceeded) {
		return "HTTP request timed out"
	}
	return "HTTP transport failure"
}
func (e errTransport) Unwrap() error { return e.err }

// errStatus is a non-200 answer from Atlas.
type errStatus struct {
	status int
}

func (e errStatus) Error() string { return fmt.Sprintf("HTTP %d", e.status) }

// retryable reports whether another attempt makes sense: transport errors,
// 429 and 5xx. Other 4xx (bad key, unknown id) will not change on retry.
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
