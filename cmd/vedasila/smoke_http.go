package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

func smokeGet(ctx context.Context, c *http.Client, endpoint string) ([]byte, http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, smokeRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, errors.New("invalid GET endpoint")
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, nil, smokeRequestError(ctx, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	body, err := io.ReadAll(http.MaxBytesReader(nil, res.Body, smokeReadLimit))
	if err != nil {
		return nil, nil, errors.New("could not read response within time and size limits")
	}
	return body, res.Header, nil
}

func checkSmokeSourceFreshness(ctx context.Context, c *http.Client, endpoint, repo string, now time.Time) error {
	body, _, err := smokeGet(ctx, c, endpoint)
	if err != nil {
		return err
	}
	return checkSmokeSourceMetric(body, repo, now)
}

func checkSmokeSourceMetric(body []byte, repo string, now time.Time) error {
	var lastPoll float64
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid Prometheus response")
	}
	for _, metric := range families["mcp_kb_source_last_success_timestamp_seconds"].GetMetric() {
		for _, label := range metric.GetLabel() {
			if label.GetName() == "repo" && label.GetValue() == repo {
				lastPoll = metric.GetGauge().GetValue()
			}
		}
	}
	if lastPoll <= 0 || math.IsNaN(lastPoll) || math.IsInf(lastPoll, 0) {
		return errors.New("no confirmed source poll")
	}
	age := float64(now.Unix()) - lastPoll
	if age < -time.Minute.Seconds() {
		return errors.New("source poll timestamp is ahead of the smoke clock")
	}
	if age > smokePollMaxAge.Seconds() {
		return fmt.Errorf("stale source poll: age %.0fs, limit %.0fs", age, smokePollMaxAge.Seconds())
	}
	return nil
}

var smokeResourceMetadata = regexp.MustCompile(`(?:^|[, ])resource_metadata="([^"]+)"(?:,|$)`)

func checkSmokeOAuth(ctx context.Context, c *http.Client, origin, issuer, scope string) error {
	ctx, cancel := context.WithTimeout(ctx, 4*smokeRequestTimeout)
	defer cancel()
	resource := origin + "/mcp"
	requestCtx, stopRequest := context.WithTimeout(ctx, smokeRequestTimeout)
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, resource, strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"vedasila-smoke","version":"1"}}}`,
	))
	if err != nil {
		stopRequest()
		return errors.New("invalid OAuth resource")
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	res, err := c.Do(req)
	if err != nil {
		defer stopRequest()
		return smokeRequestError(requestCtx, err)
	}
	res.Body.Close()
	stopRequest()
	if res.StatusCode != http.StatusUnauthorized {
		return fmt.Errorf("unauthenticated MCP challenge: HTTP %d, wanted 401", res.StatusCode)
	}

	challenge := res.Header.Get("WWW-Authenticate")
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		return errors.New("MCP challenge did not advertise Bearer")
	}
	match := smokeResourceMetadata.FindStringSubmatch(challenge)
	if len(match) != 2 {
		return errors.New("MCP challenge did not advertise resource_metadata")
	}
	metadataURL, err := url.Parse(match[1])
	if err != nil || !smokeSameOrigin(metadataURL, origin) || metadataURL.RawQuery != "" || metadataURL.Fragment != "" {
		return errors.New("unexpected resource_metadata destination")
	}
	switch metadataURL.EscapedPath() {
	case "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp",
		"/mcp/.well-known/oauth-protected-resource":
		// Probe the historical broken URL as well, to report the actual 404.
	default:
		return errors.New("unexpected resource_metadata path")
	}
	metadata, _, err := smokeGet(ctx, c, metadataURL.String())
	if err != nil {
		return fmt.Errorf("advertised resource_metadata: %w", err)
	}
	var protected struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		Scopes               []string `json:"scopes_supported"`
	}
	if json.Unmarshal(metadata, &protected) != nil || protected.Resource != resource ||
		!slices.Equal(protected.AuthorizationServers, []string{issuer}) || !slices.Contains(protected.Scopes, scope) {
		return errors.New("protected resource has unexpected resource, issuer, or scope")
	}

	discovery, _, err := smokeGet(ctx, c, origin+"/.well-known/oauth-authorization-server")
	if err != nil {
		return fmt.Errorf("authorization server discovery: %w", err)
	}
	var server struct {
		Issuer                string `json:"issuer"`
		AuthorizationEndpoint string `json:"authorization_endpoint"`
		TokenEndpoint         string `json:"token_endpoint"`
	}
	if json.Unmarshal(discovery, &server) != nil || server.Issuer != issuer ||
		!strings.HasPrefix(server.AuthorizationEndpoint, issuer+"/") ||
		!strings.HasPrefix(server.TokenEndpoint, issuer+"/") {
		return errors.New("authorization server discovery has unexpected issuer or endpoints")
	}
	return nil
}

func smokeSameOrigin(target *url.URL, origin string) bool {
	return target.User == nil && target.Scheme+"://"+target.Host == origin
}

func checkSmokePublication(ctx context.Context, c *http.Client, profile smokeProfile) error {
	params := url.Values{"q": {profile.PublicationQuery}, "k": {"10"}, "mode": {modeFast}}
	body, _, err := smokeGet(ctx, c, profile.API+"/api/search?"+params.Encode())
	if err != nil {
		return fmt.Errorf("browser search API: %w", err)
	}
	var result struct {
		Results []struct {
			Path string `json:"path"`
		} `json:"results"`
	}
	if json.Unmarshal(body, &result) != nil || len(result.Results) == 0 {
		return errors.New("browser search API returned no results")
	}
	for _, item := range result.Results {
		if !profile.RequireHomepage || item.Path == "." {
			return checkSmokePublishedResult(ctx, c, profile.Site, item.Path)
		}
	}
	return errors.New("homepage missing from browser search API results")
}

func checkSmokePublishedResult(ctx context.Context, c *http.Client, site, resultPath string) error {
	destination, err := url.Parse(site)
	if err != nil {
		return errors.New("invalid publication origin")
	}
	switch {
	case resultPath == ".":
		destination.Path = "/"
	case resultPath == "" || resultPath == ".." || len(resultPath) > 300 ||
		strings.HasPrefix(resultPath, "/") || strings.HasPrefix(resultPath, "../") ||
		strings.ContainsAny(resultPath, "\\%?#") || path.Clean(resultPath) != resultPath:
		return errors.New("invalid publication path in search result")
	default:
		destination.Path = "/" + resultPath + "/"
	}

	body, headers, err := smokeGet(ctx, c, destination.String())
	if err != nil {
		return fmt.Errorf("published search result: %w", err)
	}
	contentType, _, _ := mime.ParseMediaType(headers.Get("Content-Type"))
	if contentType != "text/html" {
		return errors.New("published search result is not HTML")
	}
	if !bytes.Contains(body, []byte(`class="document"`)) || !bytes.Contains(body, []byte("<h1")) {
		return errors.New("published document missing")
	}
	return nil
}
