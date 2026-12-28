package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/vibak-mutant/vedasila/internal/auth"
	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/oidctest"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// headingHits adds heading search, which the store in memory lacks.
type headingHits struct {
	*store.MemoryStore
	hits []store.HeadingResult
}

func (s headingHits) SearchHeadings(_ context.Context, _ string, vec []float32, filter store.SearchFilter, _ int) ([]store.HeadingResult, bool, error) {
	var hits []store.HeadingResult
	for _, h := range s.hits {
		if filter.Matches(h.Repo, h.Path) {
			hits = append(hits, h)
		}
	}
	return hits, len(vec) == 0, nil
}

// toolCall holds valid arguments of a tool and what its answer to them contains
// and leaves out.
type toolCall struct {
	args         map[string]any
	want, absent []string
}

const (
	keyResearch = "Eleven experiments."
	keyArchive  = "Thirteen relics."
)

// newKeyFixture serves one indexed document of each corpus and one to delete.
func newKeyFixture(t *testing.T) *pushFixture {
	t.Helper()
	f := newRepoFixture(t, indexer.RepoConfig{
		Name: "docs", SourceType: "git", URL: fixtureURL, Branch: "main", Path: "docs",
		CorpusRoots: &store.CorpusRoots{Research: "docs/research/", Archive: "docs/archive/"},
	}, map[string]string{
		guide: guideFirst, "docs/other.md": "# Other\n",
		"docs/research/trial.md": "# Trial\n\n" + keyResearch + "\n",
		"docs/archive/relic.md":  "# Relic\n\n" + keyArchive + "\n",
	})
	if res := f.idx.IndexRepo(t.Context(), f.repo, false); res.Err != nil {
		t.Fatal(res.Err)
	}
	return f
}

// keyToolCalls has a call for every tool. The writes succeed one after another
// in the order create, update, patch, insert, delete.
func keyToolCalls() map[string]toolCall {
	const operational = "Seven divisions."
	query := map[string]any{"repo": "docs", "query": "divisions experiments relics"}
	write := func(status string, args map[string]any) toolCall {
		args["repo"], args["commit_message"] = "docs", "Synthetic change"
		return toolCall{args: args, want: []string{`"status":"` + status + `"`}}
	}
	return map[string]toolCall{
		"search_documents": {query, []string{operational}, []string{keyResearch, keyArchive}},
		"search_research":  {query, []string{keyResearch}, []string{operational, keyArchive}},
		"search_archive":   {query, []string{keyArchive}, []string{operational, keyResearch}},
		"search_all":       {query, []string{operational, keyResearch, keyArchive}, nil},
		"search_headings":  {map[string]any{"repo": "docs", "query": "guide"}, []string{`"heading_path":"# Guide"`, `"file":"guide.md"`}, nil},
		"get_document":     {map[string]any{"repo": "docs", "filename": "guide.md"}, []string{operational, blob(guideFirst)}, nil},
		"get_toc":          {map[string]any{"repo": "docs", "filename": "guide.md"}, []string{"- # Guide (lines 1"}, nil},
		"read_section":     {map[string]any{"repo": "docs", "filename": "guide.md", "heading_path": "# Guide"}, []string{operational}, nil},
		"browse_documents": {map[string]any{"repo": "docs", "prefix": "docs/research/"}, []string{"- docs/research/trial.md"}, []string{guide}},
		"list_documents":   {map[string]any{"repo": "docs", "prefix": "docs/archive/"}, []string{"- docs/archive/relic.md"}, []string{guide}},
		"regex_scan":       {map[string]any{"repo": "docs", "pattern": "Seven [a-z]+"}, []string{"Found 1 matches", "guide.md"}, nil},
		"create_document":  write("created", map[string]any{"path": "fresh.md", "content": freshDoc}),
		"update_document":  write("updated", map[string]any{"path": "guide.md", "content": "# Guide\n\nNine divisions.\n", "expected_revision": blob(guideFirst)}),
		"patch_section":    write("patched", map[string]any{"filename": "guide.md", "heading_path": "# Guide", "op": patchAppend, "content": "Appended."}),
		"insert_section":   write("inserted", map[string]any{"filename": "guide.md", "heading_path": "# Guide", "position": "after", "content": "# Next\n\nInserted."}),
		"delete_document":  write("deleted", map[string]any{"path": "other.md", "expected_revision": blob("# Other\n")}),
		"index_documents":  {map[string]any{"repo": "docs"}, []string{`"status":"accepted"`, `"docs"`}, nil},
		"clear_index":      {map[string]any{}, []string{"index cleared"}, nil},
	}
}

// Personal keys on the real MCP routes of a server on which every tool is
// switched on, beside the shared key and access tokens.
func TestMCPPersonalKeys(t *testing.T) {
	provider := oidctest.NewKeycloak(t)
	keyStore := store.NewMemoryPersonalKeys(time.Now)
	owner := personalkey.Owner{Issuer: provider.Issuer, Subject: oidctest.Subject}
	newService := func() *personalkey.Service {
		directory, err := personalkey.NewKeycloak(personalkey.KeycloakOptions{
			Issuer: provider.Issuer, GroupPath: oidctest.GroupPath, ClientID: provider.StatusID, ClientSecret: provider.StatusSecret,
		})
		if err != nil {
			t.Fatal(err)
		}
		return personalkey.NewService(keyStore, directory, provider.Issuer)
	}
	keys := newService()
	issue := func(name string, scopes ...personalkey.Scope) (string, string) {
		t.Helper()
		token, key, err := keys.Issue(t.Context(), owner, personalkey.Request{Name: name, Days: 1, Scopes: scopes, RequestID: name})
		if err != nil {
			t.Fatal(err)
		}
		return token, key.ID
	}

	const sharedKey = "synthetic-shared-key"
	f := newKeyFixture(t)
	embedding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "[[1,0]]") }))
	defer embedding.Close()
	searcher := newSearcher(t, headingHits{f.st, []store.HeadingResult{
		{Repo: "docs", Path: guide, Revision: blob(guideFirst), HeadingPath: "# Guide", Level: 1},
	}}, "")
	searcher.emb = embedder.New(embedder.Options{BaseURL: embedding.URL, Backend: embedder.BackendTEI, MaxDim: 2})
	cfg := config.Config{EnableWrites: true, EnableMaintenance: true}
	mcpServer := newMCPServer(cfg, searcher, f.idx, f.rx)
	personalServer := personalKeyMCPServer(cfg, searcher, f.idx, f.rx)
	authenticator, err := auth.New(t.Context(), auth.Config{
		Enabled: true, Issuer: provider.Issuer, JWKSURL: provider.Issuer + oidctest.JWKSPath, Audience: provider.Audience,
		LegacyAPIKey: sharedKey, PersonalKeys: keys,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerMCPRoutes(mux, authenticator, personalKeyRequests(personalServer, server.NewStreamableHTTPServer(mcpServer)))
	httpServer := httptest.NewServer(mux)
	defer httpServer.Close()

	send := func(method, body string, headers ...string) (*http.Response, string) {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), method, httpServer.URL+"/mcp", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		for i := 0; i < len(headers); i += 2 {
			r.Header.Add(headers[i], headers[i+1])
		}
		res, err := httpServer.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		out, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res, string(out)
	}
	const listCall = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	list := func(headers ...string) []string {
		t.Helper()
		res, body := send(http.MethodPost, listCall, headers...)
		var answer struct {
			Result struct{ Tools []struct{ Name string } }
		}
		if err := json.Unmarshal([]byte(body), &answer); err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("list: %d %s", res.StatusCode, body)
		}
		names := []string{}
		for _, tool := range answer.Result.Tools {
			names = append(names, tool.Name)
		}
		slices.Sort(names)
		return names
	}

	// Other credentials need the session which the server gives them.
	const start = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	listInSession := func(headers ...string) []string {
		t.Helper()
		res, _ := send(http.MethodPost, start, headers...)
		return list(append(headers, server.HeaderKeySessionID, res.Header.Get(server.HeaderKeySessionID))...)
	}

	calls := keyToolCalls()
	// call returns the text of a tool result. A JSON-RPC error is never one.
	call := func(tool string, task bool, headers ...string) (failed bool, text string) {
		t.Helper()
		params := map[string]any{"name": tool, "arguments": calls[tool].args}
		if task {
			params["task"] = map[string]any{"ttl": 1000}
		}
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
		if err != nil {
			t.Fatal(err)
		}
		res, out := send(http.MethodPost, string(body), headers...)
		var answer struct {
			Error  json.RawMessage
			Result *struct {
				IsError bool
				Content []struct{ Type, Text string }
			}
		}
		if err := json.Unmarshal([]byte(out), &answer); err != nil || res.StatusCode != http.StatusOK || answer.Error != nil ||
			answer.Result == nil || len(answer.Result.Content) != 1 || answer.Result.Content[0].Type != "text" {
			t.Fatalf("%s: no tool result: %d %s", tool, res.StatusCode, out)
		}
		return answer.Result.IsError, answer.Result.Content[0].Text
	}
	requireServed := func(who, tool string, failed bool, text string) {
		t.Helper()
		present := func(part string) bool { return strings.Contains(text, part) }
		missing := func(part string) bool { return !present(part) }
		if tc := calls[tool]; failed || len(tc.want) == 0 || slices.ContainsFunc(tc.want, missing) || slices.ContainsFunc(tc.absent, present) {
			t.Errorf("%s: %s: error %v, %s", who, tool, failed, text)
		}
	}

	search := []string{"search_all", "search_archive", "search_documents", "search_headings", "search_research"}
	read := []string{"browse_documents", "get_document", "get_toc", "list_documents", "read_section", "regex_scan"}
	denied := []string{"clear_index", "create_document", "delete_document", "index_documents", "insert_section", "patch_section", "update_document"}
	all := slices.Sorted(slices.Values(slices.Concat(search, read, denied)))
	both, bothID := issue("both", personalkey.DefaultScopes()...)
	searchOnly, _ := issue("search", personalkey.ScopeSearch)
	readOnly, _ := issue("read", personalkey.ScopeRead)
	head := f.head()
	chunks, err := f.st.Len(t.Context())
	if err != nil || chunks == 0 {
		t.Fatalf("%d chunks: %v", chunks, err)
	}
	for name, tc := range map[string]struct {
		key  string
		want []string
	}{"search": {searchOnly, search}, "read": {readOnly, read}, "both": {both, slices.Sorted(slices.Values(slices.Concat(search, read)))}} {
		if got := list("X-Api-Key", tc.key); !slices.Equal(got, tc.want) {
			t.Errorf("%s: lists %v", name, got)
		}
		for _, tool := range all {
			for _, task := range []bool{false, true} {
				failed, text := call(tool, task, "X-Api-Key", tc.key)
				if slices.Contains(tc.want, tool) {
					requireServed(name, tool, failed, text)
				} else if !failed || text != "this personal key does not permit the tool" {
					t.Errorf("%s: %s (task %v) is not refused: error %v, %s", name, tool, task, failed, text)
				}
			}
		}
	}
	if now, err := f.st.Len(t.Context()); err != nil || now != chunks || f.head() != head || f.pushes() != 0 {
		t.Errorf("refused calls left %d chunks of %d, %d pushes: %v", now, chunks, f.pushes(), err)
	}
	if got := listInSession("X-Api-Key", sharedKey); !slices.Equal(got, all) {
		t.Errorf("shared key: %v", got)
	}
	// The shared key succeeds with the same arguments: only the rights refused them.
	started, _ := send(http.MethodPost, start, "X-Api-Key", sharedKey)
	for _, tool := range slices.Concat(search, read, []string{
		"create_document", "update_document", "patch_section", "insert_section", "delete_document", "index_documents", "clear_index",
	}) {
		failed, text := call(tool, false, "X-Api-Key", sharedKey, server.HeaderKeySessionID, started.Header.Get(server.HeaderKeySessionID))
		requireServed("shared key", tool, failed, text)
	}
	bearer := "Bearer " + provider.AccessToken("")
	if got := listInSession("Authorization", bearer); !slices.Equal(got, all) {
		t.Errorf("access token: %v", got)
	}

	// No session carries rights from one credential to another.
	res, _ := send(http.MethodPost, start, "X-Api-Key", sharedKey)
	session := res.Header.Get(server.HeaderKeySessionID)
	if session == "" {
		t.Fatal("the shared key gets no session")
	}
	if got := list("X-Api-Key", readOnly, server.HeaderKeySessionID, session); !slices.Equal(got, read) {
		t.Errorf("in the session of the shared key: %v", got)
	}
	if res, _ := send(http.MethodPost, start, "X-Api-Key", both); res.StatusCode != http.StatusOK || res.Header.Get(server.HeaderKeySessionID) != "" {
		t.Errorf("initialize: %d, session %q", res.StatusCode, res.Header.Get(server.HeaderKeySessionID))
	}
	if res, _ := send(http.MethodPost, listCall, server.HeaderKeySessionID, session); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a session without a key: %d", res.StatusCode)
	}
	for _, method := range []string{http.MethodGet, http.MethodDelete, http.MethodPut} {
		if res, _ := send(method, "", "X-Api-Key", both, server.HeaderKeySessionID, session, "Accept", "text/event-stream"); res.StatusCode != http.StatusMethodNotAllowed || res.Header.Get("Allow") != http.MethodPost {
			t.Errorf("%s: %d, Allow %q", method, res.StatusCode, res.Header.Get("Allow"))
		}
	}
	if res, _ := send(http.MethodPost, listCall, "X-Api-Key", both, "Authorization", bearer); res.StatusCode != http.StatusBadRequest {
		t.Errorf("beside an access token: %d", res.StatusCode)
	}

	// A client which stays connected is checked with each request.
	client, err := connectSmokeMCP(t.Context(), httpServer.URL+"/mcp", both, httpServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if tools, err := client.ListTools(t.Context(), mcp.ListToolsRequest{}); err != nil || len(tools.Tools) != len(search)+len(read) {
		t.Fatalf("connected client: %v", err)
	}
	if err := keys.Revoke(t.Context(), owner, bothID); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListTools(t.Context(), mcp.ListToolsRequest{}); err == nil {
		t.Error("the connected client outlives its key")
	}
	if res, _ := send(http.MethodPost, listCall, "X-Api-Key", both); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("revoked: %d", res.StatusCode)
	}
	list("X-Api-Key", readOnly)
	provider.SetAccount(oidctest.Subject, &oidctest.Account{Groups: []string{"/staff"}})
	if res, _ := send(http.MethodPost, listCall, "X-Api-Key", readOnly); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("outside the group: %d", res.StatusCode)
	}
	// The group concerns personal keys. Access tokens keep their rules.
	if got := listInSession("Authorization", bearer); !slices.Equal(got, all) {
		t.Errorf("access token of the same account: %v", got)
	}
}

// A shared key from before personal keys may hold their prefix further in. It
// keeps every right when they are switched on.
func TestMCPLegacyKeyWithPersonalPrefixInside(t *testing.T) {
	const legacy = "synthetic-" + personalkey.Prefix + "shared"
	provider := oidctest.NewKeycloak(t)
	directory, err := personalkey.NewKeycloak(personalkey.KeycloakOptions{
		Issuer: provider.Issuer, GroupPath: oidctest.GroupPath, ClientID: provider.StatusID, ClientSecret: provider.StatusSecret,
	})
	if err != nil {
		t.Fatal(err)
	}
	authenticator, err := auth.New(t.Context(), auth.Config{
		Enabled: true, Issuer: provider.Issuer, JWKSURL: provider.Issuer + oidctest.JWKSPath, Audience: provider.Audience,
		LegacyAPIKey: legacy, PersonalKeys: personalkey.NewService(store.NewMemoryPersonalKeys(time.Now), directory, provider.Issuer),
	})
	if err != nil {
		t.Fatal(err)
	}
	f := newKeyFixture(t)
	cfg, searcher := config.Config{EnableWrites: true}, newSearcher(t, f.st, "")
	mcpServer := newMCPServer(cfg, searcher, f.idx, f.rx)
	personalServer := personalKeyMCPServer(cfg, searcher, f.idx, f.rx)
	mux := http.NewServeMux()
	registerMCPRoutes(mux, authenticator, personalKeyRequests(personalServer, server.NewStreamableHTTPServer(mcpServer)))
	httpServer := httptest.NewServer(mux)
	defer httpServer.Close()
	client, err := connectSmokeMCP(t.Context(), httpServer.URL+"/mcp", legacy, httpServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	calls := keyToolCalls()
	for _, tool := range []string{"get_document", "create_document"} { // no personal key opens the second
		request := mcp.CallToolRequest{}
		request.Params.Name, request.Params.Arguments = tool, calls[tool].args
		if result, err := client.CallTool(t.Context(), request); err != nil || result.IsError {
			t.Errorf("%s is not served: %v", tool, err)
		}
	}
}

// Without the switch a string of this form is a key like any other.
func TestMCPPersonalKeysOff(t *testing.T) {
	provider := oidctest.New(t)
	authenticator, err := auth.New(t.Context(), auth.Config{
		Enabled: true, Issuer: provider.Issuer, JWKSURL: provider.Issuer + oidctest.JWKSPath, Audience: provider.Audience,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerMCPRoutes(mux, authenticator, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for bearer, want := range map[string]int{"": http.StatusUnauthorized, "Bearer " + provider.AccessToken(""): http.StatusNoContent} {
		r := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		r.Header.Set("X-Api-Key", personalkey.Prefix+strings.Repeat("0", 16)+"_"+strings.Repeat("0", 64))
		if bearer != "" {
			r.Header.Set("Authorization", bearer)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("status %d, want %d", w.Code, want)
		}
	}
}
