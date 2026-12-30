package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/server"

	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
)

// defaultFixture serves the indexed sources on the real MCP routes.
type defaultFixture struct {
	*personalEditFixture
	url              string
	personal, shared editCaller
}

func newDefaultFixture(t *testing.T, repos []indexer.RepoConfig) *defaultFixture {
	t.Helper()
	f := &defaultFixture{personalEditFixture: newPersonalEditFixture(t)}
	for _, repo := range repos {
		if repo.IsGit() {
			f.foreignCommit(repo.Path+"/"+clusterFile, clusterDoc(repo.Name))
		}
	}
	emb := f.useSources(repos)
	for _, repo := range repos {
		if !repo.IsGit() {
			continue
		}
		if result := f.idx.IndexRepo(t.Context(), repo, false); result.Err != nil {
			t.Fatalf("index %s: %v", repo.Name, result.Err)
		}
	}
	searcher := newSearcher(t, f.st, "")
	searcher.emb = emb
	cfg := f.configure(config.Config{EnableWrites: true, PersonalKeyEditors: []string{f.owner.Subject}})
	keys, err := newPersonalKeyService(cfg, f.keyStore)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if _, err := mountMCP(t.Context(), t.Context(), mux, cfg, keys, searcher, f.idx, f.rx, nil); err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(mux)
	t.Cleanup(httpServer.Close)
	f.url = httpServer.URL + "/mcp"
	f.personal, _ = f.issue(keys, personalkey.ScopeSearch, personalkey.ScopeRead, personalkey.ScopeEdit)
	f.shared = f.connect(f.url, "X-Api-Key", editSharedKey)
	return f
}

// callWith makes a tool call with each of the defaults as a header of its own.
func (f *defaultFixture) callWith(caller editCaller, defaults []string, tool string, args map[string]any) (failed bool, text string) {
	f.t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	if err != nil {
		f.t.Fatal(err)
	}
	r, err := http.NewRequestWithContext(f.t.Context(), http.MethodPost, f.url, strings.NewReader(string(body)))
	if err != nil {
		f.t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(caller.header, caller.value)
	if caller.session != "" {
		r.Header.Set(server.HeaderKeySessionID, caller.session)
	}
	for _, workspace := range defaults {
		r.Header.Add("X-VedaSila-Workspace", workspace)
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	answer := editAnswer{status: res.StatusCode}
	if err := json.NewDecoder(res.Body).Decode(&answer); err != nil || !answer.served() && !answer.refused() || answer.text() == "" {
		f.t.Fatalf("%s: no tool result: status %d: %v", tool, res.StatusCode, err)
	}
	return answer.Result.IsError, answer.text()
}

// The default of a connection completes calls without a context and no others.
func TestWorkspaceDefaultOfConnection(t *testing.T) {
	f := newDefaultFixture(t, workspaceRepos())
	callers := map[string]editCaller{"personal key": f.personal, "shared key": f.shared}
	beta := []string{"beta"}
	all := []string{"beta-kb", "gamma-kb", "delta-infra", "delta-ops"}

	// The callers keep their key and session, so that an earlier default would show.
	for who, caller := range callers {
		for _, tc := range []struct {
			label    string
			defaults []string
			args     map[string]any
			want     []string // the sources found, or
			refuse   string
		}{
			{"default", beta, nil, []string{"beta-kb"}, ""},
			{"another default", []string{"delta"}, nil, []string{"delta-infra", "delta-ops"}, ""},
			{"no default", nil, nil, nil, "several workspaces"},
			{"empty default", []string{""}, nil, nil, "several workspaces"},
			{"empty arguments", beta, map[string]any{"repo": "", "workspace": ""}, []string{"beta-kb"}, ""},
			{"all_workspaces false", beta, map[string]any{"all_workspaces": false}, []string{"beta-kb"}, ""},
			{"workspace wins", beta, map[string]any{"workspace": "gamma"}, []string{"gamma-kb"}, ""},
			{"repo wins", beta, map[string]any{"repo": "gamma-kb"}, []string{"gamma-kb"}, ""},
			{"all_workspaces wins", beta, map[string]any{"all_workspaces": true}, all, ""},
			{"unknown", []string{"omega"}, nil, nil, "unknown workspace"},
			{"display name", []string{"Beta"}, nil, nil, "unknown workspace"},
			{"list in one header", []string{"beta, gamma"}, nil, nil, "unknown workspace"},
			{"repeated", []string{"beta", "gamma"}, nil, nil, "more than once"},
			{"repeated and equal", []string{"beta", "beta"}, nil, nil, "more than once"},
			{"unknown but unused", []string{"omega"}, map[string]any{"workspace": "gamma"}, []string{"gamma-kb"}, ""},
			{"repeated but unused", []string{"beta", "gamma"}, map[string]any{"repo": "delta-ops"}, []string{"delta-ops"}, ""},
			{"unknown argument", beta, map[string]any{"workspace": "omega"}, nil, "unknown workspace"},
			{"wrong type", beta, map[string]any{"workspace": 7}, nil, "workspace must be"},
		} {
			for tool, base := range map[string]map[string]any{
				"search_all":     {"query": "quartz access", "k": 10},
				"list_documents": {},
			} {
				failed, text := f.callWith(caller, tc.defaults, tool, merged(base, tc.args))
				if failed != (tc.refuse != "") || !strings.Contains(text, tc.refuse) {
					t.Errorf("%s, %s, %s: error %v, %s", who, tool, tc.label, failed, text)
					continue
				}
				for _, repo := range all {
					if found := strings.Contains(text, "Repo: "+repo); found != slices.Contains(tc.want, repo) {
						t.Errorf("%s, %s, %s: %s found %v, want %v", who, tool, tc.label, repo, found, tc.want)
					}
				}
			}
		}
		document := map[string]any{"filename": clusterFile}
		if failed, text := f.callWith(caller, beta, "get_document", document); failed || !strings.Contains(text, "Quartz access of beta-kb.") {
			t.Errorf("%s: read by default: %s", who, text)
		}
		if failed, text := f.callWith(caller, beta, "get_document", merged(document, map[string]any{"repo": "gamma-kb"})); failed || !strings.Contains(text, "Quartz access of gamma-kb.") {
			t.Errorf("%s: read of another client: %s", who, text)
		}

		// Refused writes leave Git alone, whatever the default.
		head, pushes := f.head(), f.pushes()
		for tool, args := range writeCalls("beta-kb") {
			for want, defaults := range map[string][]string{
				"several workspaces":     nil,
				"unknown workspace":      {"omega"},
				"more than once":         {"beta", "gamma"},
				"delta-infra, delta-ops": {"delta"},
			} {
				failed, text := f.callWith(caller, defaults, tool, args)
				f.refusedUnchanged(head, failed, text, want)
			}
			failed, text := f.callWith(caller, beta, tool, merged(args, map[string]any{"all_workspaces": true}))
			f.refusedUnchanged(head, failed, text, "does not apply")
		}
		if n := f.pushes(); n != pushes {
			t.Fatalf("%s: refused writes made %d pushes", who, n-pushes)
		}
	}

	// A write goes to the default client, and to another one when it is named.
	number := 0
	for who, caller := range callers {
		number++
		name := "new-" + string(rune('0'+number)) + ".md"
		for _, tc := range []struct {
			dir    string
			target map[string]any
		}{
			{"clients/beta/docs/", nil},
			{"clients/gamma/docs/", map[string]any{"repo": "gamma-kb"}},
			{"clients/delta/handbook/", map[string]any{"repo": "delta-ops", "workspace": "delta"}},
		} {
			before := f.head()
			args := merged(writeCalls("beta-kb")["create_document"], map[string]any{"path": name}, tc.target)
			if failed, text := f.callWith(caller, beta, "create_document", args); failed {
				t.Fatalf("%s: create in %s: %s", who, tc.dir, text)
			}
			f.rx.wg.Wait()
			if changed := f.run(f.remote, "diff", "--name-only", before, "refs/heads/main"); changed != tc.dir+name {
				t.Errorf("%s changed %q, want %q", who, changed, tc.dir+name)
			}
		}
	}
}

// An installation without workspaces answers as if the header were not there.
func TestWorkspaceDefaultIsIgnoredWithoutWorkspaces(t *testing.T) {
	repos := workspaceRepos()
	for i := range repos {
		repos[i].WorkspaceID, repos[i].WorkspaceName, repos[i].WorkspaceOrder, repos[i].SourceOrder = "", "", 0, 0
	}
	f := newDefaultFixture(t, repos)
	for tool, args := range map[string]map[string]any{
		"list_documents": {},
		"get_document":   {"repo": "beta-kb", "filename": clusterFile},
	} {
		failed, want := f.callWith(f.personal, nil, tool, args)
		if failed {
			t.Fatalf("%s: %s", tool, want)
		}
		for _, defaults := range [][]string{{"beta"}, {"omega"}, {"beta", "gamma"}} {
			if failed, text := f.callWith(f.personal, defaults, tool, args); failed || text != want {
				t.Errorf("%s with %v: %s", tool, defaults, text)
			}
		}
	}
}
