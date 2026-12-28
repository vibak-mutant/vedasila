package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// Readiness waits for the first confirmation of every public source and then
// keeps the pod in its Service. Anonymous search serves a source only while its
// last poll confirmed it.
func TestReadinessSurvivesLaterPublicSourceFailure(t *testing.T) {
	const blueText, orangeText = "# Blue\n\nPublished blue guidance.\n", "# Orange\n\nPublished orange guidance.\n"
	f := newRepoFixture(t, indexer.RepoConfig{Name: "blue", SourceType: "git", URL: fixtureURL, Branch: "main", Path: "docs"},
		map[string]string{"docs/blue.md": blueText, "outside.md": "# Outside\n"})
	blue, orange := f.repo, f.repo
	orange.Name, orange.Path = "orange", "manual"
	names := []string{blue.Name, orange.Name}

	embedding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[[1,0]]`))
	}))
	t.Cleanup(embedding.Close)
	emb := embedder.New(embedder.Options{Backend: embedder.BackendTEI, BaseURL: embedding.URL})
	idx := indexer.New(emb, f.st, []indexer.RepoConfig{blue, orange})
	idx.ConfigurePublicSearch(names)
	searcher := newSearcher(t, f.st, "")
	searcher.emb = emb
	search := restSearchHandler(searcher, names, idx.PublicSearchVersions)
	var ready atomic.Bool
	var index atomic.Pointer[store.PgvectorStore]
	readiness := readinessHandler(&ready, &index, idx.PublicSearchReady)

	poll := func(repo indexer.RepoConfig, failure string) {
		t.Helper()
		r := idx.IndexRepo(t.Context(), repo, false)
		if (failure == "") != (r.Err == nil) || !strings.Contains(r.Message, failure) {
			t.Fatalf("poll of %s, want failure %q: %+v", repo.Name, failure, r)
		}
		idx.UpdateReadiness(t.Context(), &ready, r)
	}
	get := func(h http.Handler, target string) (int, string) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		return w.Code, w.Body.String()
	}
	wantReady := func(status int, message string) {
		t.Helper()
		if code, body := get(readiness, "/readyz"); code != status || !strings.Contains(body, message) {
			t.Errorf("/readyz = %d %s, want %d %s", code, body, status, message)
		}
	}
	// wantSearch lists the sources whose rows anonymous search may serve now.
	// A request that includes any other source gets no rows at all.
	wantSearch := func(served ...string) {
		t.Helper()
		for query, needs := range map[string][]string{"": names, "&repo=blue": {"blue"}, "&repo=orange": {"orange"}} {
			allowed := true
			for _, name := range needs {
				allowed = allowed && strings.Contains(strings.Join(served, " "), name)
			}
			code, body := get(search, "/api/search?q=guidance"+query)
			if !allowed {
				if code != http.StatusServiceUnavailable || strings.Contains(body, "guidance") {
					t.Errorf("search%s = %d %s, want 503 without rows", query, code, body)
				}
				continue
			}
			for _, name := range needs {
				if code != http.StatusOK || !strings.Contains(body, "Published "+name+" guidance") {
					t.Errorf("search%s = %d %s, want rows of %s", query, code, body, name)
				}
			}
		}
	}
	commit := func(args ...string) {
		t.Helper()
		f.run(f.author, args...)
		f.run(f.author, "commit", "-qm", "change")
		f.run(f.author, "push", "-q", "origin", "main")
	}
	offline := func(on bool) {
		t.Helper()
		marker := filepath.Join(f.root, "offline")
		var err error
		if on {
			err = os.WriteFile(marker, nil, 0600)
		} else {
			err = os.Remove(marker)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	const missing = "configured path"
	const unreachable = "failed to"

	// Before every source has been confirmed once the process is not ready.
	wantReady(http.StatusServiceUnavailable, "indexing")
	wantSearch()
	poll(blue, "")
	poll(orange, missing)
	wantReady(http.StatusServiceUnavailable, "pending verification")
	wantSearch("blue")
	commit("mv", "docs", "handbook")
	poll(blue, missing)
	wantReady(http.StatusServiceUnavailable, "pending verification")
	wantSearch()

	// Each source has now been confirmed once, though never both at a time.
	f.write("manual/orange.md", orangeText)
	commit("add", "manual")
	poll(orange, "")
	wantReady(http.StatusOK, `"ok"`)
	wantSearch("orange")
	commit("mv", "handbook", "docs")
	poll(blue, "")
	wantReady(http.StatusOK, `"ok"`)
	wantSearch("blue", "orange")

	// A later missing path or unreachable server withdraws only the search.
	commit("mv", "docs", "handbook")
	poll(blue, missing)
	wantReady(http.StatusOK, `"ok"`)
	wantSearch("orange")
	commit("mv", "handbook", "docs")
	poll(blue, "")
	wantSearch("blue", "orange")
	offline(true)
	poll(blue, unreachable)
	poll(orange, unreachable)
	wantReady(http.StatusOK, `"ok"`)
	wantSearch()

	// The other reasons of 503 still apply.
	ready.Store(false)
	wantReady(http.StatusServiceUnavailable, "indexing")
	ready.Store(true)
	lost, err := pgxpool.New(t.Context(), "postgres://127.0.0.1:1/test?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lost.Close)
	index.Store(store.NewPgvectorStore(lost))
	wantReady(http.StatusServiceUnavailable, "database unavailable")
	index.Store(nil)

	offline(false)
	poll(blue, "")
	poll(orange, "")
	wantReady(http.StatusOK, `"ok"`)
	wantSearch("blue", "orange")
}
