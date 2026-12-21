package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vibak-mutant/vedasila/internal/sourcetree"
)

// MaxFileSize limits document previews. Indexing and edits require complete files.
const MaxFileSize = sourcetree.MaxFileSize

// ErrFileTooLarge is returned by GetFileForEdit for files over MaxFileSize.
var ErrFileTooLarge = sourcetree.ErrFileTooLarge

// getRetries is how many times an idempotent request is attempted on a
// transport error, 429 or 5xx. Commits are never retried here: a POST whose
// outcome is unknown must be resolved by the caller via last_commit_id.
const getRetries = 3

// File is a file read for a read-modify-write edit.
type File struct {
	Content []byte
	// LastCommitID is the last commit that touched the file. Passing it back
	// in CommitAction makes GitLab refuse the commit if the file changed
	// in between, instead of silently overwriting someone else's edit.
	LastCommitID string
}

// CommitError reports an unexpected status without exposing upstream content.
type CommitError struct {
	Status int
}

func (e *CommitError) Error() string {
	return fmt.Sprintf("commit files: HTTP %d", e.Status)
}

// Client is an HTTP client for the GitLab REST API.
type Client struct {
	baseURL string
	token   string
	client  *http.Client
}

// TreeEntry represents a file or directory in a GitLab repository tree.
type TreeEntry = sourcetree.Entry

// DiffEntry represents a single file change between two commits.
type DiffEntry struct {
	OldPath     string `json:"old_path"`
	NewPath     string `json:"new_path"`
	NewFile     bool   `json:"new_file"`
	DeletedFile bool   `json:"deleted_file"`
	RenamedFile bool   `json:"renamed_file"`
}

// CompareResult is the response from the repository compare API.
type CompareResult struct {
	Diffs []DiffEntry `json:"diffs"`
}

// Commit represents a GitLab commit.
type Commit struct {
	ID        string `json:"id"`
	ShortID   string `json:"short_id"`
	Title     string `json:"title"`
	CreatedAt string `json:"created_at"`
}

// New creates a new GitLab API client.
func New(baseURL, token string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		client: &http.Client{
			Timeout: 30 * time.Second,
			// Keep PRIVATE-TOKEN on the configured origin and never replay writes.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				first := via[0]
				if len(via) >= 10 || first.Method == http.MethodPost || req.URL.User != nil ||
					req.URL.Scheme != first.URL.Scheme || !strings.EqualFold(req.URL.Host, first.URL.Host) {
					return http.ErrUseLastResponse
				}
				return nil
			},
		},
	}
}

// ListTree returns all blob entries in a repository, filtered by extensions.
// Uses keyset pagination to handle large repositories.
func (c *Client) ListTree(ctx context.Context, project, ref, basePath string, extensions []string, excludeDirs []string) ([]TreeEntry, error) {
	excludeDirs, err := sourcetree.NormalizeExclusions(excludeDirs)
	if err != nil {
		return nil, err
	}
	var all []TreeEntry
	pageToken := ""
	seen := make(map[string]bool)

	extSet := make(map[string]struct{}, len(extensions))
	for _, ext := range extensions {
		extSet[ext] = struct{}{}
	}

	for {
		params := url.Values{
			"ref":        {ref},
			"recursive":  {"true"},
			"per_page":   {"100"},
			"pagination": {"keyset"},
		}
		if basePath != "" {
			params.Set("path", basePath)
		}
		if pageToken != "" {
			params.Set("page_token", pageToken)
		}

		endpoint := fmt.Sprintf("/api/v4/projects/%s/repository/tree?%s",
			url.PathEscape(project), params.Encode())

		var entries []TreeEntry
		nextToken, err := c.doJSON(ctx, endpoint, &entries)
		if err != nil {
			return nil, fmt.Errorf("list tree: %w", err)
		}

		if entries == nil || (nextToken != "" && (len(entries) == 0 || seen[nextToken])) {
			return nil, errors.New("incomplete GitLab tree pagination")
		}
		for _, e := range entries {
			if e.Path == "" || e.Type == "" {
				return nil, errors.New("invalid GitLab tree entry")
			}
			if e.Type != "blob" {
				continue
			}
			// Filter by extension.
			if len(extSet) > 0 {
				ext := strings.ToLower(filepath.Ext(e.Path))
				if _, ok := extSet[ext]; !ok {
					continue
				}
			}
			// Filter excluded directories.
			if sourcetree.IsExcluded(e.Path, excludeDirs) {
				continue
			}
			all = append(all, e)
		}

		if nextToken == "" {
			break
		}
		seen[nextToken] = true
		pageToken = nextToken
	}
	return all, nil
}

// GetFileRaw returns the raw content of a file, truncated to MaxFileSize.
// Use it only for previews. Call GetFileRawWithCommit to detect truncation
// when indexing, and GetFileForEdit before writing.
func (c *Client) GetFileRaw(ctx context.Context, project, filePath, ref string) ([]byte, error) {
	data, _, err := c.getRaw(ctx, project, filePath, ref)
	if errors.Is(err, ErrFileTooLarge) {
		slog.Warn("file truncated at size limit", "path", filePath, "limit", MaxFileSize)
		return data, nil
	}
	return data, err
}

// GetFileForEdit returns the full content of a file together with the last
// commit that touched it. Files over MaxFileSize yield ErrFileTooLarge.
func (c *Client) GetFileForEdit(ctx context.Context, project, filePath, ref string) (*File, error) {
	data, header, err := c.getRaw(ctx, project, filePath, ref)
	if err != nil {
		return nil, err
	}
	lastCommit := header.Get("X-Gitlab-Last-Commit-Id")
	if lastCommit == "" {
		return nil, fmt.Errorf("get file %s: response has no X-Gitlab-Last-Commit-Id", filePath)
	}
	return &File{Content: data, LastCommitID: lastCommit}, nil
}

// GetFileRawWithCommit is GetFileRaw that also returns the last commit that
// touched the file, so a reader can later pass it as expected_last_commit_id.
// truncated reports that only the first MaxFileSize bytes were returned.
func (c *Client) GetFileRawWithCommit(ctx context.Context, project, filePath, ref string) (data []byte, lastCommitID string, truncated bool, err error) {
	data, header, err := c.getRaw(ctx, project, filePath, ref)
	if errors.Is(err, ErrFileTooLarge) {
		slog.Warn("file truncated at size limit", "path", filePath, "limit", MaxFileSize)
		return data, "", true, nil
	}
	if err != nil {
		return nil, "", false, err
	}
	return data, header.Get("X-Gitlab-Last-Commit-Id"), false, nil
}

// FileLastCommit returns the last commit that touched a file, or exists=false
// when the file is absent. It does not download the content.
func (c *Client) FileLastCommit(ctx context.Context, project, filePath, ref string) (lastCommitID string, exists bool, err error) {
	endpoint := fmt.Sprintf("/api/v4/projects/%s/repository/files/%s?ref=%s",
		url.PathEscape(project),
		url.PathEscape(filePath),
		url.QueryEscape(ref))

	resp, err := c.doGet(ctx, http.MethodHead, endpoint)
	if err != nil {
		return "", false, fmt.Errorf("check file %s: %w", filePath, err)
	}
	resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		id := resp.Header.Get("X-Gitlab-Last-Commit-Id")
		if id == "" {
			return "", true, fmt.Errorf("check file %s: response has no X-Gitlab-Last-Commit-Id", filePath)
		}
		return id, true, nil
	case http.StatusNotFound:
		return "", false, nil
	default:
		return "", false, fmt.Errorf("check file %s: HTTP %d", filePath, resp.StatusCode)
	}
}

// getRaw reads a file via the raw endpoint. On ErrFileTooLarge the returned
// data holds the first MaxFileSize bytes.
func (c *Client) getRaw(ctx context.Context, project, filePath, ref string) ([]byte, http.Header, error) {
	endpoint := fmt.Sprintf("/api/v4/projects/%s/repository/files/%s/raw?ref=%s",
		url.PathEscape(project),
		url.PathEscape(filePath),
		url.QueryEscape(ref))

	resp, err := c.doGet(ctx, http.MethodGet, endpoint)
	if err != nil {
		return nil, nil, fmt.Errorf("get file %s: %w", filePath, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("get file %s: HTTP %d", filePath, resp.StatusCode)
	}

	// One byte past the limit tells "exactly MaxFileSize" from "larger".
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxFileSize+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read file %s: %w", filePath, err)
	}
	if len(data) > MaxFileSize {
		return data[:MaxFileSize], resp.Header, fmt.Errorf("get file %s: %w (%d bytes)", filePath, ErrFileTooLarge, MaxFileSize)
	}
	return data, resp.Header, nil
}

// doGet sends an idempotent request, retrying transport errors, 429 and 5xx
// with backoff (honouring Retry-After). The caller closes the body.
func (c *Client) doGet(ctx context.Context, method, endpoint string) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt < getRetries; attempt++ {
		if attempt > 0 {
			wait := time.Duration(1<<(attempt-1)) * 500 * time.Millisecond
			var ra retryAfterError
			if errors.As(lastErr, &ra) && ra.after > 0 {
				wait = ra.after
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+endpoint, nil)
		if err != nil {
			return nil, errors.New("invalid GitLab endpoint")
		}
		req.Header.Set("PRIVATE-TOKEN", c.token)

		resp, err := c.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = errors.New("GitLab request failed")
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			resp.Body.Close()
			lastErr = retryAfterError{
				err:   fmt.Errorf("HTTP %d", resp.StatusCode),
				after: parseRetryAfter(resp.Header.Get("Retry-After")),
			}
			continue
		}
		return resp, nil
	}
	return nil, lastErr
}

type retryAfterError struct {
	err   error
	after time.Duration
}

func (e retryAfterError) Error() string { return e.err.Error() }
func (e retryAfterError) Unwrap() error { return e.err }

// parseRetryAfter reads the delay-seconds form of Retry-After, capped so a
// misbehaving server cannot stall indexing.
func parseRetryAfter(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		return 0
	}
	return min(time.Duration(n)*time.Second, 30*time.Second)
}

// GetLatestCommitSHA returns the HEAD commit SHA for a branch.
func (c *Client) GetLatestCommitSHA(ctx context.Context, project, ref string) (string, error) {
	endpoint := fmt.Sprintf("/api/v4/projects/%s/repository/commits?ref_name=%s&per_page=1",
		url.PathEscape(project), url.QueryEscape(ref))

	var commits []Commit
	if _, err := c.doJSON(ctx, endpoint, &commits); err != nil {
		return "", fmt.Errorf("get latest commit: %w", err)
	}
	if len(commits) == 0 {
		return "", fmt.Errorf("no commits found for ref %s", ref)
	}
	return commits[0].ID, nil
}

// Compare returns the diff between two commits.
func (c *Client) Compare(ctx context.Context, project, from, to string) (*CompareResult, error) {
	endpoint := fmt.Sprintf("/api/v4/projects/%s/repository/compare?from=%s&to=%s",
		url.PathEscape(project),
		url.QueryEscape(from),
		url.QueryEscape(to))

	var result CompareResult
	if _, err := c.doJSON(ctx, endpoint, &result); err != nil {
		return nil, fmt.Errorf("compare: %w", err)
	}
	return &result, nil
}

// doJSON executes a GET request and decodes the JSON response.
// Returns the next page token for keyset pagination (empty if no more pages).
func (c *Client) doJSON(ctx context.Context, endpoint string, out any) (string, error) {
	resp, err := c.doGet(ctx, http.MethodGet, endpoint)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	decoder := json.NewDecoder(resp.Body)
	if decoder.Decode(out) != nil || decoder.Decode(new(any)) != io.EOF {
		return "", errors.New("invalid GitLab response")
	}
	if _, isTree := out.(*[]TreeEntry); !isTree {
		return "", nil
	}
	token, err := extractPageToken(resp.Header.Values("Link"))
	if token == "" && resp.Header.Get("X-Next-Page") != "" {
		return "", errors.New("missing GitLab pagination token")
	}
	return token, err
}

// Follow only a unique keyset token. A malformed continuation must never
// turn a partial listing into an authoritative deletion.
func extractPageToken(headers []string) (string, error) {
	var token string
	for _, header := range headers {
		for _, part := range strings.Split(header, ",") {
			raw, params, ok := strings.Cut(strings.TrimSpace(part), ">")
			if !ok || !strings.HasPrefix(raw, "<") {
				return "", errors.New("invalid GitLab pagination link")
			}
			var rel string
			for _, param := range strings.Split(params, ";") {
				k, v, _ := strings.Cut(strings.TrimSpace(param), "=")
				if strings.EqualFold(strings.TrimSpace(k), "rel") {
					rel = strings.Trim(strings.TrimSpace(v), "\"")
				}
			}
			if rel == "" {
				return "", errors.New("missing GitLab pagination relation")
			}
			if rel != "next" {
				continue
			}
			u, err := url.Parse(raw[1:])
			if err != nil || token != "" || len(u.Query()["page_token"]) != 1 || u.Query().Get("page_token") == "" {
				return "", errors.New("invalid GitLab continuation")
			}
			token = u.Query().Get("page_token")
		}
	}
	return token, nil
}

// CommitAction represents a single file operation in a commit.
type CommitAction struct {
	Action   string `json:"action"` // "create", "update", "delete"
	FilePath string `json:"file_path"`
	Content  string `json:"content,omitempty"`
	// LastCommitID, for update/delete, makes GitLab reject the commit when
	// the file has changed since that commit (optimistic locking).
	LastCommitID string `json:"last_commit_id,omitempty"`
}

// CommitFiles creates a commit with one or more file actions (create/update/delete).
// Uses GitLab Commits API: POST /api/v4/projects/:id/repository/commits.
// Any status other than 201 is returned as *CommitError.
func (c *Client) CommitFiles(ctx context.Context, project, branch, commitMessage string, actions []CommitAction) error {
	payload := struct {
		Branch        string         `json:"branch"`
		CommitMessage string         `json:"commit_message"`
		Actions       []CommitAction `json:"actions"`
	}{
		Branch:        branch,
		CommitMessage: commitMessage,
		Actions:       actions,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal commit payload: %w", err)
	}

	endpoint := fmt.Sprintf("/api/v4/projects/%s/repository/commits", url.PathEscape(project))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid GitLab endpoint")
	}
	req.Header.Set("PRIVATE-TOKEN", c.token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return errors.New("GitLab commit request failed")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		return &CommitError{Status: resp.StatusCode}
	}
	return nil
}

// FileExists checks if a file exists in a repository at the given ref.
func (c *Client) FileExists(ctx context.Context, project, filePath, ref string) (bool, error) {
	endpoint := fmt.Sprintf("/api/v4/projects/%s/repository/files/%s?ref=%s",
		url.PathEscape(project),
		url.PathEscape(filePath),
		url.QueryEscape(ref))

	resp, err := c.doGet(ctx, http.MethodHead, endpoint)
	if err != nil {
		return false, fmt.Errorf("check file exists: %w", err)
	}
	resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		return true, nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return false, fmt.Errorf("check file exists %s: HTTP %d", filePath, resp.StatusCode)
}
