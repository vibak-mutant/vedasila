package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	smokePollMaxAge     = 15 * time.Minute
	smokeTimeout        = 180 * time.Second
	smokeRequestTimeout = 8 * time.Second
	smokeReadLimit      = 4 << 20
)

func runSmokeCommand(args []string) int {
	flags := flag.NewFlagSet("vedasila smoke", flag.ContinueOnError)
	profileName := flags.String("profile", "", "required profile name")
	profilesFile := flags.String("profiles-file", os.Getenv("MCP_SMOKE_PROFILES_FILE"), "trusted JSON profile map")
	keyFile := flags.String("key-file", "", "read the key from a file instead of the local server environment")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *profileName == "" || flags.NArg() != 0 {
		flags.Usage()
		return 2
	}
	profile, err := loadSmokeProfile(*profilesFile, *profileName)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	key := strings.TrimSpace(os.Getenv("MCP_API_KEY"))
	if *keyFile != "" {
		keyBytes, err := os.ReadFile(*keyFile)
		if err != nil {
			fmt.Println("FAIL check=mcp-auth reason=cannot-read-key-file")
			return 1
		}
		key = strings.TrimSpace(string(keyBytes))
	} else {
		// The CLI runs in the server container. Never forward its environment
		// credential to a different corpus selected with --profile.
		profile = profile.loopback(8000)
	}
	if key == "" || strings.ContainsAny(key, "\r\n") {
		fmt.Println("FAIL check=mcp-auth reason=invalid-key-file")
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, smokeTimeout)
	defer cancel()
	return smokeRun(ctx, *profileName, profile, key, os.Stdout)
}

type smokeProbe struct {
	name string
	run  func() error
}

func smokeRun(ctx context.Context, name string, profile smokeProfile, key string, out io.Writer) int {
	httpClient := newSmokeHTTPClient()
	defer httpClient.CloseIdleConnections()

	probes := []smokeProbe{}
	mcpClient, err := connectSmokeMCP(ctx, profile.API+"/mcp", key, httpClient)
	if err != nil {
		probes = append(probes, smokeProbe{"mcp-initialize", func() error { return err }})
	} else {
		defer mcpClient.Close()
		probes = append(probes, smokeMCPProbes(ctx, mcpClient, profile)...)
	}
	if profile.FreshnessRepo != "" {
		probes = append(probes, smokeProbe{profile.FreshnessRepo + "-freshness", func() error {
			return checkSmokeSourceFreshness(ctx, httpClient, profile.Metrics, profile.FreshnessRepo, time.Now())
		}})
	}
	if profile.Public != "" {
		probes = append(probes, smokeProbe{"oauth-discovery", func() error {
			return checkSmokeOAuth(ctx, httpClient, profile.Public, profile.Issuer, profile.Scope)
		}})
	} else {
		fmt.Fprintf(out, "SKIP profile=%s check=oauth-discovery reason=oauth-disabled\n", name)
	}
	if profile.Site != "" {
		probes = append(probes, smokeProbe{"publication", func() error {
			return checkSmokePublication(ctx, httpClient, profile)
		}})
	} else {
		fmt.Fprintf(out, "SKIP profile=%s check=publication reason=no-site\n", name)
	}

	failed := 0
	for _, probe := range probes {
		started := time.Now()
		if err := probe.run(); err != nil {
			fmt.Fprintf(out, "FAIL profile=%s check=%s elapsed_ms=%d reason=%v\n", name, probe.name, time.Since(started).Milliseconds(), err)
			failed++
		} else {
			fmt.Fprintf(out, "OK profile=%s check=%s elapsed_ms=%d\n", name, probe.name, time.Since(started).Milliseconds())
		}
	}
	fmt.Fprintf(out, "SUMMARY profile=%s failed=%d ran=%d\n", name, failed, len(probes))
	if failed != 0 {
		return 1
	}
	return 0
}

func newSmokeHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext:            (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
			TLSHandshakeTimeout:    3 * time.Second,
			IdleConnTimeout:        30 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type smokeMCPTransport struct {
	http.RoundTripper
	endpoint string
	key      string
}

type smokeHTTPStatus int

func (status smokeHTTPStatus) Error() string {
	return fmt.Sprintf("HTTP %d", status)
}

func (t smokeMCPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() != t.endpoint || (req.Method != http.MethodPost && req.Method != http.MethodDelete) {
		return nil, errors.New("unexpected MCP destination or method")
	}
	req = req.Clone(req.Context())
	req.Header.Set("X-Api-Key", t.key)
	res, err := t.RoundTripper.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		res.Body.Close()
		return nil, smokeHTTPStatus(res.StatusCode)
	}
	res.Body = http.MaxBytesReader(nil, res.Body, smokeReadLimit)
	return res, nil
}

// Prevent SDK logging of remote messages, including session details or documents.
type smokeMCPLogger struct{}

func (smokeMCPLogger) Infof(string, ...any)  {}
func (smokeMCPLogger) Errorf(string, ...any) {}

func connectSmokeMCP(ctx context.Context, endpoint, key string, httpClient *http.Client) (*client.Client, error) {
	authClient := *httpClient
	authClient.Transport = smokeMCPTransport{httpClient.Transport, endpoint, key}
	c, err := client.NewStreamableHttpClient(endpoint, transport.WithHTTPBasicClient(&authClient), transport.WithHTTPLogger(smokeMCPLogger{}))
	if err != nil {
		return nil, errors.New("invalid MCP endpoint")
	}
	ctx, cancel := context.WithTimeout(ctx, smokeRequestTimeout)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		return nil, smokeRequestError(ctx, err)
	}
	_, err = c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{
		ClientInfo: mcp.Implementation{Name: "vedasila-smoke", Version: "1"},
	}})
	if err != nil {
		_ = c.Close()
		return nil, smokeRequestError(ctx, err)
	}
	return c, nil
}

var errSmokeEmbeddingTimeout = errors.New("embedding timeout (full-text fallback)")

// The demo may start while the CPU model is still embedding headings.
// Only a subsequent successful search can satisfy the probe.
func smokeSearchProbe(ctx context.Context, retry bool, search func() error) error {
	for attempt := 1; ; attempt++ {
		err := search()
		if !retry || !errors.Is(err, errSmokeEmbeddingTimeout) || attempt >= 6 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func smokeMCPProbes(ctx context.Context, c *client.Client, profile smokeProfile) []smokeProbe {
	canaries := profile.Canaries
	probes := make([]smokeProbe, 0, len(canaries)+3)
	for _, canary := range canaries {
		probes = append(probes, smokeProbe{"fast-" + canary.Repo, func() error {
			return smokeSearchProbe(ctx, profile.RetryEmbeddingTimeout, func() error {
				return checkSmokeSearch(ctx, c, canary, modeFast, false)
			})
		}})
	}
	probes = append(probes, smokeProbe{"accurate-" + canaries[0].Repo, func() error {
		return smokeSearchProbe(ctx, profile.RetryEmbeddingTimeout, func() error {
			return checkSmokeSearch(ctx, c, canaries[0], modeAccurate, profile.AllowRerankFallback)
		})
	}})
	if profile.Document != nil {
		probes = append(probes, smokeProbe{profile.Document.Repo + "-document", func() error {
			body, _, err := smokeTool(ctx, c, "get_document", map[string]any{"repo": profile.Document.Repo, "filename": profile.Document.Path}, 20*time.Second)
			if err != nil {
				return err
			}
			return checkSmokeDocument(body, profile.Document.Path)
		}})
	}
	if profile.TOC != nil {
		probes = append(probes, smokeProbe{"document-toc", func() error {
			body, _, err := smokeTool(ctx, c, "get_toc", map[string]any{"repo": profile.TOC.Repo, "filename": profile.TOC.Path}, smokeRequestTimeout)
			if err != nil {
				return err
			}
			return checkSmokeTOC(body, profile.TOC.Headings)
		}})
	}
	return probes
}

func smokeTool(ctx context.Context, c *client.Client, name string, args map[string]any, timeout time.Duration) (string, any, error) {
	switch name {
	case "search_documents", "get_document", "get_toc":
	default:
		return "", nil, errors.New("MCP tool is outside the smoke allowlist")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := c.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: name, Arguments: args},
	})
	if err != nil {
		return "", nil, smokeRequestError(ctx, err)
	}
	if result.IsError {
		return "", nil, errors.New("MCP tool returned an error")
	}
	if len(result.Content) == 1 {
		if content, ok := result.Content[0].(mcp.TextContent); ok {
			return content.Text, result.StructuredContent, nil
		}
	}
	return "", nil, errors.New("unexpected MCP result format")
}

func checkSmokeSearch(ctx context.Context, c *client.Client, canary smokeCanary, mode string, allowRerankFallback bool) error {
	timeout := smokeRequestTimeout
	if mode == modeAccurate {
		timeout = searchDeadline + 5*time.Second
	}
	body, structured, err := smokeTool(ctx, c, "search_documents",
		map[string]any{"repo": canary.Repo, "query": canary.Query, "mode": mode, "k": 10}, timeout)
	if err != nil {
		return err
	}
	if meta, ok := structured.(map[string]any); ok && meta["retrieval_mode"] == "fts_only" {
		if meta["reason"] == "embedding_timeout" {
			return errSmokeEmbeddingTimeout
		}
		return errors.New("embedding unavailable (full-text fallback)")
	}
	if rest, degraded := strings.CutPrefix(body, searchRerankUnavailable+"\n\n"); mode == modeAccurate && degraded {
		if !allowRerankFallback {
			return errors.New("reranking unavailable")
		}
		body = rest
	}
	return checkSmokeResult(body, structured, canary)
}

// formatSearchResults emits one such line per heading-only match before the records.
var smokeHeadingNotices = regexp.MustCompile(`^(Result [1-9][0-9]* is a heading-only match; read the section before citing it\.\n)+`)

func checkSmokeResult(body string, structured any, canary smokeCanary) error {
	body = strings.TrimPrefix(body, smokeHeadingNotices.FindString(body))
	prefix := "Repo: " + canary.Repo + " | File: **"
	records := strings.Split(strings.TrimSuffix(body, "\n\n"), "\n---\n\nRepo: ")
	var response struct {
		Results []struct {
			Repo     string  `json:"repo"`
			Path     string  `json:"path"`
			Filename *string `json:"filename"`
		} `json:"results"`
	}
	if structured != nil {
		raw, err := json.Marshal(structured)
		if err != nil || json.Unmarshal(raw, &response) != nil || len(response.Results) != len(records) {
			return errors.New("malformed structured search results")
		}
	}
	found := false
	for i, result := range records {
		if i > 0 {
			result = "Repo: " + result
		}
		headerBlock, _, ok := strings.Cut(result, "\n---\nText: ")
		header, _, _ := strings.Cut(headerBlock, "\n")
		file, scoped := strings.CutPrefix(header, prefix)
		file, closed := strings.CutSuffix(file, "**")
		if !ok || !scoped || !closed || file == "" {
			return errors.New("malformed or out-of-scope result")
		}
		// Older servers use the repository path for both the label and the canary.
		canonical := file
		if structured != nil {
			row := response.Results[i]
			expected := row.Path
			if row.Filename != nil {
				expected = *row.Filename
			}
			if row.Repo != canary.Repo || row.Path == "" || file != expected {
				return errors.New("inconsistent search result paths")
			}
			canonical = row.Path
		}
		found = found || canary.Path == "" || canary.Path == canonical
	}
	if found {
		return nil
	}
	return errors.New("expected search result missing")
}

var smokeCommitHeader = regexp.MustCompile("^ [|] last_commit_id: `([0-9a-f]{40}|[0-9a-f]{64})`$")

func checkSmokeDocument(body, filename string) error {
	header, content, ok := strings.Cut(body, "\n---\n")
	suffix, exactFile := strings.CutPrefix(header, "File: **"+filename+"**")
	if !ok || !exactFile || strings.TrimSpace(content) == "" || (suffix != "" && !smokeCommitHeader.MatchString(suffix)) {
		return errors.New("unexpected document")
	}
	return nil
}

func checkSmokeTOC(body string, headings []string) error {
	found := 0
	for _, line := range strings.Split(body, "\n") {
		item, _, ok := strings.Cut(strings.TrimSpace(line), " (lines ")
		if !ok || !strings.HasPrefix(item, "- #") {
			continue
		}
		// Compare only the last component of the opaque heading path.
		if i := strings.LastIndex(item, " / "); i >= 0 {
			item = item[i+3:]
		}
		title := strings.TrimLeft(item, "-# ")
		title, _, _ = strings.Cut(title, " {:")
		if title == headings[found] {
			found++
			if found == len(headings) {
				return nil
			}
		}
	}
	return fmt.Errorf("incomplete table of contents: %d/%d expected headings in order", found, len(headings))
}

func smokeRequestError(ctx context.Context, requestErr error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var status smokeHTTPStatus
	if errors.As(requestErr, &status) {
		return status
	}
	var networkErr net.Error
	if errors.As(requestErr, &networkErr) && networkErr.Timeout() {
		return errors.New("network timeout")
	}
	return errors.New("request or protocol failed")
}
