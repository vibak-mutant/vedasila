package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// legacyAtlasStore holds chunks without headings for one Atlas source.
type legacyAtlasStore struct {
	store.VectorStore
	repo string
}

func (s legacyAtlasStore) ListPaths(_ context.Context, repo string) ([]string, error) {
	if repo == s.repo {
		return []string{"services/catalog.md"}, nil
	}
	return nil, nil
}

func (s legacyAtlasStore) CountHeadings(context.Context, string) (int, int, error) { return 0, 0, nil }

func TestWorkspaceBackfillStatus(t *testing.T) {
	started, release := make(chan struct{}, 1), make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer api.Close()
	defer close(release)

	repos := workspaceRepos()
	for i := range repos {
		if repos[i].IsAtlas() {
			repos[i].APIURL = api.URL
		}
	}
	repos = append(repos, indexer.RepoConfig{Name: "beta-catalog", SourceType: "atlas_api", APIURL: api.URL,
		WorkspaceID: "beta", WorkspaceName: "Beta", SourceOrder: 1})
	f := newWorkspaceFixture(t, repos)
	check := func(stage string, args map[string]any, want bool) {
		t.Helper()
		result, text := f.tool("search_headings", merged(args, map[string]any{"query": "access"}))
		if result.IsError || strings.Contains(text, `"backfill_in_progress":true`) != want {
			t.Errorf("%s %v: want backfill %v: %s", stage, args, want, text)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		backfillIfNeeded(ctx, f.idx, legacyAtlasStore{f.st, "gamma-catalog"})
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the backfill did not start")
	}
	check("running", map[string]any{"workspace": "gamma"}, true)
	check("running", map[string]any{"repo": "gamma-catalog"}, true)
	check("running", map[string]any{"all_workspaces": true}, true)
	check("running", map[string]any{"repo": "gamma-kb"}, false)
	check("running", map[string]any{"workspace": "beta"}, false) // has an Atlas source of its own
	cancel()
	<-finished
	check("stopped", map[string]any{"workspace": "gamma"}, false)
}

// Rows of an earlier path or extension setting stay until the next pass.
func TestTOCIgnoresRowsOutsideSelection(t *testing.T) {
	newDocFixture(t, map[string]string{"doc.MD": "# Live\n", "doc.txt": "# Live\n"})
	for name, tc := range map[string]struct {
		dir, file  string
		extensions []string
		served     bool
	}{
		"selected":          {"", "doc.MD", []string{".md"}, true},
		"path changed":      {"docs", "doc.MD", []string{".md"}, false},
		"extension changed": {"", "doc.MD", []string{".txt"}, false},
		"plain text":        {"", "doc.txt", []string{".md"}, false},
	} {
		for _, workspace := range []string{"", "alpha"} {
			repo := testRepo
			repo.Path, repo.Extensions, repo.WorkspaceID, repo.WorkspaceName = tc.dir, tc.extensions, workspace, workspace
			old := []store.HeadingRow{{HeadingPath: "# Old", Level: 1, LineEnd: 1}}
			st := &tocTestStore{legacy: old, current: old}
			req := mcp.CallToolRequest{}
			req.Params.Arguments = map[string]any{"repo": repo.Name, "filename": tc.file, "root": true, "max_depth": float64(2)}
			result, err := getTOCHandler(st, indexer.New(nil, st, []indexer.RepoConfig{repo}))(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			text := result.Content[0].(mcp.TextContent).Text
			if result.IsError == tc.served || strings.Contains(text, "# Old") != tc.served || (st.verified+st.unverified > 0) != tc.served {
				t.Errorf("%s, workspace %q: %s", name, workspace, text)
			}
		}
	}
}
