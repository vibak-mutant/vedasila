package main

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/store"
	"github.com/vibak-mutant/vedasila/internal/webui"
)

// Heading rows of an older index and of Atlas can lack a revision. A search of
// the web interface pins them without parsing the file: that is left to opening
// the result, which has the pool and the bounds for it.
func TestWebSearchHeadingWithoutRevision(t *testing.T) {
	const text = "# Guide\n\nIntro.\n\n## Storage\n\nDry shelf.\n"
	// The path of every heading holds the title, so parsing this file takes
	// some 600 MB. Opening it is refused by the bounds.
	costly := "# " + strings.Repeat("a", 200_000) + "\n\n" + strings.Repeat("## b\n\n", 3000)
	repo := indexer.RepoConfig{Name: "manual", SourceType: "git", URL: fixtureURL, Branch: "main", Path: "docs",
		Extensions: []string{".md"}}
	f := newRepoFixture(t, repo, map[string]string{"docs/guide.md": text})
	// The interface opens pages after a first pass. Indexing has no bounds, so
	// the other files come later.
	if r := f.idx.IndexRepo(t.Context(), f.repo, false); r.Err != nil {
		t.Fatal(r.Err)
	}
	f.foreignCommit("docs/moved.md", text)
	f.foreignCommit("docs/costly.md", costly)
	f.foreignCommit("docs/large.md", "# Large\n\n## Storage\n\n"+strings.Repeat("Ordinary words.\n\n", 150_000))
	f.freshClone()
	// The first read makes the clone, which is not measured below.
	if _, err := f.idx.ReadDocument(t.Context(), "manual", "docs/guide.md", ""); err != nil {
		t.Fatal(err)
	}
	embedding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("[[1,0]]"))
	}))
	defer embedding.Close()
	const missing = "# Guide / ## Removed"
	st := &fakeStore{VectorStore: f.st}
	for _, h := range [][2]string{
		{"guide", "# Guide / ## Storage"}, {"moved", missing}, {"costly", missing}, {"large", "# Large / ## Storage"},
	} {
		st.headings = append(st.headings, store.HeadingResult{Repo: "manual", Path: "docs/" + h[0] + ".md", HeadingPath: h[1]})
	}
	// Headings are searched only with a reranker, which has no passage to rank.
	searcher := newSearcher(t, st, "http://127.0.0.1:1")
	searcher.emb = embedder.New(embedder.Options{Backend: embedder.BackendTEI, BaseURL: embedding.URL})
	search := webSearch{searcher: searcher, idx: f.idx}

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	answer, err := search.Search(t.Context(), webui.SearchQuery{Text: "storage", Scope: store.ScopeAll, Limit: 10})
	runtime.ReadMemStats(&after)
	if err != nil || len(answer.Hits) != len(st.headings) {
		t.Fatalf("search: %+v %v", answer, err)
	}
	if n := (after.TotalAlloc - before.TotalAlloc) >> 20; n > 64 {
		t.Errorf("the search allocated %d MiB: it parsed the files", n)
	}
	revisions := map[string]string{}
	for _, hit := range answer.Hits {
		revisions[hit.Path] = hit.Revision
	}
	if want := indexer.GitBlobID([]byte(text), 40); revisions["guide.md"] != want {
		t.Errorf("guide.md: revision %q, want %q", revisions["guide.md"], want)
	}
	if revisions["large.md"] != "" {
		t.Errorf("large.md: revision %q of a file which is not read whole", revisions["large.md"])
	}

	// MCP still pins only a heading which the file holds.
	var results []fusionResult
	for _, h := range st.headings[:2] {
		results = append(results, fusionResult{Repo: h.Repo, Path: h.Path, Text: h.HeadingPath, Source: "heading"})
	}
	cited := citations(t, f.idx, results)
	if len(cited) != 2 || cited[0].Read == nil || cited[0].Revision != revisions["guide.md"] {
		t.Errorf("MCP: heading in the file: %+v", cited)
	} else if cited[1].Read != nil || cited[1].Revision != "" {
		t.Errorf("MCP: heading not in the file: %+v", cited[1])
	}

	mux := http.NewServeMux()
	if err := registerWeb(mux, config.Config{Web: true, AuthDisabled: true}, nil, f.idx, search, nil); err != nil {
		t.Fatal(err)
	}
	get := func(target string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
		return w
	}
	w := get("/ui/search/results?q=storage&scope=all")
	links := map[string]string{}
	for _, match := range webHit.FindAllStringSubmatch(w.Body.String(), -1) {
		link := strings.ReplaceAll(match[1], "&amp;", "&")
		name, _, _ := strings.Cut(strings.TrimPrefix(link, "/ui/found/manual/"), "?")
		links[name] = link
	}
	if w.Code != http.StatusOK || len(links) != len(st.headings) {
		t.Fatalf("results: %d %v", w.Code, links)
	}
	if w := get(links["guide.md"]); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/ui/r/manual/guide.md#storage" {
		t.Errorf("guide.md: %d %q", w.Code, w.Header().Get("Location"))
	}
	for _, name := range []string{"moved.md", "costly.md", "large.md"} {
		if w := get(links[name]); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `<p class="notice">`) {
			t.Errorf("%s: %d %q, want the page with a warning", name, w.Code, w.Header().Get("Location"))
		}
	}

	// The file changes between the search and the click.
	f.foreignCommit("docs/guide.md", strings.Replace(text, "Dry", "Cold", 1))
	f.freshClone()
	if w := get(links["guide.md"]); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "changed since it was indexed") {
		t.Errorf("changed guide.md: %d %q", w.Code, w.Header().Get("Location"))
	}
}

func citations(t *testing.T, idx *indexer.Indexer, results []fusionResult) []searchCitation {
	t.Helper()
	result := formatSearchResults(t.Context(), idx, corpusFilter(idx, "", store.ScopeAll), results, false)
	return result.StructuredContent.(map[string]any)["results"].([]searchCitation)
}
