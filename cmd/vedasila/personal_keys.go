package main

import (
	"context"
	"net/http"
	"slices"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
)

// newPersonalKeyService returns the service for the keys in keyStore with the
// directory, issuer and editors of cfg.
func newPersonalKeyService(cfg config.Config, keyStore personalkey.Store) (*personalkey.Service, error) {
	directory, err := personalkey.NewKeycloak(cfg.PersonalKeysDirectory)
	if err != nil {
		return nil, err
	}
	return personalkey.NewService(keyStore, directory, cfg.OAuthIssuer, cfg.PersonalKeyEditors...), nil
}

// personalKeyTools lists for a personal key the tools which it opens. Other
// callers see all of them.
func personalKeyTools(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
	principal, ok := personalkey.FromContext(ctx)
	if !ok {
		return tools
	}
	return slices.DeleteFunc(slices.Clone(tools), func(tool mcp.Tool) bool { return !principal.Allows(tool.Name) })
}

// personalKeyGuard refuses a call which the list would not show.
func personalKeyGuard(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if principal, ok := personalkey.FromContext(ctx); ok && !principal.Allows(request.Params.Name) {
			return mcp.NewToolResultError("this personal key does not permit the tool"), nil
		}
		return next(ctx, request)
	}
}

// personalKeyInstructions go to every personal key, whatever it opens. They are
// fixed for the server while the tools depend on the key, so they name no tool.
const personalKeyInstructions = `The scopes of this personal key decide which tools it opens. Use only the tools which tools/list returns, and follow their descriptions and argument schemas. A description can refer to a tool which this key does not open: do not call it. If a task needs such a tool, tell the user which one is missing.

If this key opens search tools, choose the one for the category of the question: operational guidance (current runbooks, configuration and procedures), research (investigations, experiments and evaluations) or archive (historical records and retired procedures). Search all categories together only when the question explicitly spans them. A tool with a scope argument covers operational material unless you set scope to research, archive or all. Categories never expand access to repositories. ` + personalSearchRepos + ` Search supports Russian and English stemming. An answer with degraded set to true comes from full-text search only, and results can be partial while backfill_in_progress is true.

A search result can carry a nested object with the arguments for reading its section, among them root, filename and expected_revision. If this key opens the tool which reads one section, pass that entire object to it unchanged: do not drop, add or rewrite a field. Its filename is relative to the repository root and belongs together with its root=true. The repo and filename at the top level of a result (File in text, file in a heading result) are another form: copy them without root=true into tools which take one document. Never mix the two forms. The path field is relative to the repository root as well. Read a heading-only match before you cite it. If this key cannot read it, say that the text was not checked.

Other document paths are relative to the configured source prefix unless root=true. Use root=true for top-level files such as README.md. ` + personalDocumentRepo + `

Pass heading_path verbatim and in full, for example "# Title / ## Section / ### Subsection". Do not guess it. A revision identifies the content which was actually read: pass it unchanged as expected_revision where a tool takes one. If a read is refused because the revision has changed, repeat the original search in the same scope where this key can search. If a change is refused for that reason, look at the current content before you go on. Never repeat a refused change only with the newer revision from the refusal, because that would discard the change of somebody else. If this key opens no tool which supplies a heading path, a revision or the current content, ask the user for it.

Where this key opens tools which change documents, every change is a commit to the configured branch of a Git source, and the search index follows shortly after. Prefer an edit of one section to a replacement of the whole file.`

// personalKeyMCPServer returns the server for requests made with a personal key,
// a second one over the same index. Its instructions suit every set of scopes,
// and editors get the write tools even where MCP_ENABLE_WRITES keeps them from
// everybody else. Only personalKeyRequests may serve it: the filter and the guard
// let callers without a personal key pass.
func personalKeyMCPServer(cfg config.Config, searcher *fusionSearcher, idx *indexer.Indexer, rx *reindexer) *server.MCPServer {
	cfg.EnableWrites = cfg.EnableWrites || len(cfg.PersonalKeyEditors) > 0 // of this copy only
	return newMCPServerWithInstructions(cfg, personalKeyInstructions, searcher, idx, rx)
}

// personalKeyRequests serves requests made with a personal key on their own,
// without a session: every one is checked and stands for itself, and an
// Mcp-Session-Id of another caller means nothing. There is no stream which could
// outlive the key. Everything else goes to next.
func personalKeyRequests(mcpServer *server.MCPServer, next http.Handler) http.Handler {
	stateless := server.NewStreamableHTTPServer(mcpServer, server.WithStateLess(true), server.WithDisableStreaming(true))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := personalkey.FromContext(r.Context()); !ok {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		r = r.Clone(r.Context())
		r.Header.Del(server.HeaderKeySessionID)
		stateless.ServeHTTP(w, r)
	})
}
