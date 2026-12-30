package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/catalog"
	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/store"
	"github.com/vibak-mutant/vedasila/internal/testdb"
	"github.com/vibak-mutant/vedasila/internal/webui"
)

func TestMCPWorkspaceLifecycle(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		verifyMCPWorkspaceLifecycle(t, store.NewMemoryCatalog(), nil, nil)
	})
	t.Run("postgres", func(t *testing.T) {
		db := testdb.NewPool(t)
		if err := store.RunMigrations(t.Context(), db, 2); err != nil {
			t.Fatal(err)
		}
		if err := store.MigrateCatalog(t.Context(), db); err != nil {
			t.Fatal(err)
		}
		if err := store.MigratePersonalKeys(t.Context(), db); err != nil {
			t.Fatal(err)
		}
		verifyMCPWorkspaceLifecycle(t, store.NewPgCatalog(db), store.NewPgvectorStore(db), store.NewPersonalKeys(db))
	})
}

func verifyMCPWorkspaceLifecycle(t *testing.T, rows store.CatalogStore, indexed store.VectorStore, keyStore personalkey.Store) {
	f := newPersonalEditFixture(t)
	if keyStore != nil {
		f.keyStore = keyStore
	}
	if indexed == nil {
		indexed = f.st
	}
	keys := f.service(f.owner.Subject)
	reader, _ := f.issue(keys, personalkey.ScopeRead, personalkey.ScopeSearch)
	editor, _ := f.issue(keys, personalkey.ScopeEdit)
	revoked, revokedID := f.issue(keys, personalkey.ScopeEdit)
	var probes atomic.Int32
	static := []indexer.RepoConfig{implicitRepo("existing", "docs/research", 0)}
	embed := f.useSources(nil)
	start := func() (*catalog.Service, *indexer.Indexer, string) {
		service := catalog.New(catalog.Options{Store: rows, Static: static, Editors: keys,
			Probe: func(ctx context.Context, r indexer.RepoConfig) error {
				probes.Add(1)
				if r.URL != fixtureURL {
					return indexer.ErrProbeUnreachable
				}
				if r.Path == "docs/archive/revoked" {
					if err := keys.Revoke(ctx, f.owner, revokedID); err != nil {
						return err
					}
					return nil
				}
				return indexer.ProbeGit(ctx, r)
			}})
		repos, err := service.Start(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		idx := indexer.New(embed, indexed, repos)
		connectCatalog(service, idx)
		mux := http.NewServeMux()
		cfg := f.configure(config.Config{PersonalKeyEditors: []string{f.owner.Subject}})
		if _, err := mountMCP(t.Context(), t.Context(), mux, cfg, keys, &fusionSearcher{emb: embed, st: indexed, pool: 20, headingPool: 10}, idx, nil, service); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		return service, idx, server.URL + "/mcp"
	}
	service, idx, endpoint := start()
	second, secondIdx, other := start()
	answers := func(url string, caller editCaller, tool string, args map[string]any) string {
		t.Helper()
		answer := f.call(url, caller, tool, args)
		if !answer.served() {
			t.Fatalf("%s failed: %s", tool, answer.text())
		}
		return answer.text()
	}
	create := map[string]any{"name": "Archive copy", "url": fixtureURL, "folder": "docs/archive"}
	editorTools := f.list(endpoint, editor)
	readerTools := f.list(endpoint, reader)
	for _, name := range []string{"create_workspace", "delete_workspace"} {
		if !slices.Contains(editorTools, name) || slices.Contains(readerTools, name) {
			t.Fatalf("incorrect workspace authorization for %s", name)
		}
	}
	if slices.Contains(f.list(endpoint, f.connect(endpoint, "X-Api-Key", editSharedKey)), "create_workspace") ||
		!f.call(endpoint, reader, "create_workspace", create).refused() || probes.Load() != 0 {
		t.Fatal("incorrect workspace authorization before Git")
	}
	for _, tc := range []struct {
		caller editCaller
		args   map[string]any
	}{
		{editor, map[string]any{"name": "Overlap", "url": fixtureURL, "folder": "docs/research"}},
		{editor, map[string]any{"name": "Bad URL", "url": "https://fixture.example/missing"}},
		{editor, map[string]any{"name": "Bad branch", "url": fixtureURL, "branch": "missing", "folder": "docs/archive"}},
		{editor, map[string]any{"name": "Bad folder", "url": fixtureURL, "folder": "missing"}},
		{revoked, map[string]any{"name": "Revoked", "url": fixtureURL, "folder": "docs/archive/revoked"}},
	} {
		if !f.call(endpoint, tc.caller, "create_workspace", tc.args).refused() {
			t.Fatal("invalid workspace request was accepted")
		}
	}
	content, err := rows.LoadCatalog(t.Context())
	if err != nil || len(content.Sources) != 1 {
		t.Fatalf("catalog changed after refusal: %d sources, %v", len(content.Sources), err)
	}
	var parallel sync.WaitGroup
	replies := make([]editAnswer, 2)
	for i, target := range []string{endpoint, other} {
		parallel.Go(func() { replies[i] = f.call(target, editor, "create_workspace", create) })
	}
	parallel.Wait()
	for _, reply := range replies {
		if !reply.served() || !strings.Contains(reply.text(), "archive-copy") || !strings.Contains(reply.text(), "Indexing: pending") {
			t.Fatalf("parallel registration: %s", reply.text())
		}
	}
	content, err = rows.LoadCatalog(t.Context())
	if err != nil || len(content.Sources) != 2 {
		t.Fatalf("parallel creation stored %d sources: %v", len(content.Sources), err)
	}
	added := content.Sources[1]
	repo, ok := idx.FindRepo(added.Name)
	if !ok {
		t.Fatal("creating replica does not see the source")
	}
	if result := idx.IndexRepo(t.Context(), repo, false); result.Err != nil {
		t.Fatal(result.Err)
	}
	if got := answers(endpoint, editor, "create_workspace", create); !strings.Contains(got, "Indexing: ready") {
		t.Fatalf("ready registration: %s", got)
	}
	_, restarted, afterRestart := start()
	for _, url := range []string{endpoint, other, afterRestart} {
		if got := answers(url, reader, "get_document", map[string]any{"workspace": added.Workspace, "filename": "relic.md"}); !strings.Contains(got, keyArchive) {
			t.Fatalf("workspace document not found: %s", got)
		}
	}
	if got := answers(afterRestart, reader, "search_documents", map[string]any{"workspace": added.Workspace, "query": keyArchive}); !strings.Contains(got, added.Name) {
		t.Fatalf("workspace search: %s", got)
	}
	web, err := webui.New(webui.Options{Source: restarted, Open: true})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	web.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui/", nil))
	if !strings.Contains(w.Body.String(), "Archive copy") {
		t.Fatal("web catalog does not display the added workspace")
	}
	if f.call(endpoint, reader, "delete_workspace", map[string]any{"workspace_id": added.Workspace}).served() ||
		f.call(endpoint, editor, "delete_workspace", map[string]any{"workspace_id": "default"}).served() {
		t.Fatal("deleted a workspace without authorization")
	}
	for range 2 {
		answers(endpoint, editor, "delete_workspace", map[string]any{"workspace_id": added.Workspace})
	}
	if err := second.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := service.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := secondIdx.FindRepo(added.Name); ok {
		t.Fatal("second replica still serves deleted workspace")
	}
	_, _, afterDelete := start()
	for _, url := range []string{endpoint, other, afterDelete} {
		var listing struct{ Workspaces []workspaceRef }
		if err := json.Unmarshal([]byte(answers(url, reader, "list_workspaces", nil)), &listing); err != nil ||
			len(listing.Workspaces) != 1 || listing.Workspaces[0].ID != "default" {
			t.Fatalf("workspace remains after deletion: %v, %v", listing, err)
		}
	}
	if !f.call(endpoint, editor, "create_workspace", create).refused() ||
		!strings.Contains(f.run(f.remote, "show", "main:docs/archive/relic.md"), keyArchive) {
		t.Fatal("a deleted workspace was restored or the repository was modified")
	}
}
