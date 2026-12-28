package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/vibak-mutant/vedasila/internal/auth"
	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/webui"
)

// registerWeb mounts the read-only web interface. It grants no more than the
// MCP endpoint: without a session nothing is shown unless /mcp is open too, and
// a sign-in through OIDC needs an access token which authenticator accepts.
func registerWeb(mux *http.ServeMux, cfg config.Config, authenticator *auth.Authenticator, source webui.Source, search webui.Searcher, keys *personalkey.Service, workspaces ...webui.WorkspaceManager) error {
	open := cfg.AuthDisabled && cfg.APIKey == "" && !cfg.OAuthEnabled
	var oidc *webui.OIDCOptions
	if cfg.WebOIDCClientID != "" {
		oidc = &webui.OIDCOptions{
			Issuer: cfg.OAuthIssuer, ClientID: cfg.WebOIDCClientID, ClientSecret: cfg.WebOIDCClientSecret,
			RedirectURL: cfg.WebOIDCRedirectURL, Audience: cfg.OAuthAudience, Scopes: cfg.OAuthRequiredScopes,
			Group: cfg.WebOIDCGroup, Authorize: authenticator.Authorize,
		}
	}
	options := webui.Options{
		Source: source, Searcher: search, APIKey: cfg.APIKey, OIDC: oidc, Open: open,
		SessionKey: cfg.WebSessionKey, SessionTTL: cfg.WebSessionTTL,
		TrustedProxies: cfg.WebTrustedProxies,
	}
	if keys != nil {
		options.Keys = keys
		if len(workspaces) > 0 {
			options.Workspaces, options.GlobalWrites = workspaces[0], cfg.EnableWrites
		}
	}
	handler, err := webui.New(options)
	if err != nil {
		return err
	}
	switch {
	case open:
	case cfg.APIKey == "" && oidc == nil:
		slog.Warn("web interface has no sign-in method: set MCP_API_KEY or VEDASILA_WEB_OIDC_CLIENT_ID")
	case cfg.WebSessionKey == "":
		slog.Warn("VEDASILA_WEB_SESSION_KEY is not set: sessions end on restart and are not shared between replicas")
	}
	mux.Handle("/ui/", handler)
	return nil
}

// webSearch answers the web interface with the search of the MCP tools: the
// same ranking, repositories, exclusions and areas.
type webSearch struct {
	searcher *fusionSearcher
	idx      *indexer.Indexer
}

func (s webSearch) Search(ctx context.Context, q webui.SearchQuery) (webui.SearchAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, searchDeadline)
	defer cancel()
	// The interface can keep the open workspace while the reader widens the
	// search, or name a source found in another one.
	if q.AllWorkspaces {
		q.Workspace, q.AllWorkspaces = "", q.Repo == ""
	}
	selection, err := selectSources(s.idx, q.Repo, q.Workspace, q.AllWorkspaces)
	if err != nil {
		return webui.SearchAnswer{}, err
	}
	filter := selection.filter(q.Scope)
	started := time.Now()
	results, stats, err := s.searcher.searchDocuments(ctx, q.Text, q.Limit, filter, modeAccurate)
	if err != nil {
		if !errors.Is(ctx.Err(), context.Canceled) {
			metrics.FusionSearchFailures.WithLabelValues(stats.Mode).Inc()
			slog.Error("web search failed", "reason", lookupFailure(err), "mode", stats.Mode)
		}
		return webui.SearchAnswer{}, err
	}
	metrics.FusionSearchDuration.WithLabelValues(stats.Mode).Observe(time.Since(started).Seconds())
	answer := webui.SearchAnswer{
		FullTextOnly: stats.FTSReason != "",
		// An installation without a reranker has nothing to miss.
		RerankUnavailable: len(results) > 0 && stats.FTSReason == "" && !stats.RerankOK && s.searcher.rerankEnabled(),
	}
	// Opening a hit checks its heading, in the pool and within the bounds of
	// the interface. The search itself parses nothing.
	for _, c := range citeResults(ctx, s.idx, filter, results, false) {
		hit := webui.SearchHit{
			Repo: c.result.Repo, Path: c.entry.Filename, File: c.result.Path,
			Category: c.entry.Category, Revision: c.ref.Revision,
		}
		if c.result.Source == "heading" {
			hit.Heading = c.result.Text
		} else {
			hit.Passage = c.result.Text
		}
		answer.Hits = append(answer.Hits, hit)
	}
	for _, source := range sourceStates(ctx, s.searcher.st, s.idx, filter, q.Repo, results) {
		if source.state.Status == "fresh" {
			continue
		}
		note := webui.SourceNote{Repo: source.repo.Name}
		if source.state.Status == "stale" {
			note.LastSuccess = *source.state.LastSuccess
		}
		answer.Sources = append(answer.Sources, note)
	}
	return answer, nil
}
