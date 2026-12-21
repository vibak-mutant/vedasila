package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/store"
)

func TestWebSearchCORS(t *testing.T) {
	for _, origin := range []string{"", "https://docs.example.org"} {
		for _, method := range []string{http.MethodGet, http.MethodOptions} {
			record := httptest.NewRecorder()
			handler := corsMiddleware(origin, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			handler.ServeHTTP(record, httptest.NewRequest(method, "/api/search", nil))
			if got := record.Header().Get("Access-Control-Allow-Origin"); got != origin {
				t.Fatalf("%s: origin %q, want %q", method, got, origin)
			}
			if method == http.MethodOptions && record.Code != http.StatusNoContent {
				t.Fatalf("preflight returned %d", record.Code)
			}
		}
	}
}

func TestRESTSearchPathsAndRanking(t *testing.T) {
	embedding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"embeddings":[[1,0]]}`)
	}))
	t.Cleanup(embedding.Close)

	// Fast scores include a full-text match bonus. Keep those raw scores and
	// the order supplied by the store when formatting paths for the REST API.
	chunks := []store.SearchResult{
		chunk("docs/index.md", "Home", 1.39),
		chunk("docs/services/index.md", "Service directory", 1.35),
		chunk("docs/infrastructure/dns.md", "DNS notes", 0.81),
	}
	formattedVersions := store.SearchVersions{"handbook": {}}
	for i := range chunks {
		chunks[i].Hash = "current"
		formattedVersions["handbook"][chunks[i].Path] = "current"
	}
	searcher := &fusionSearcher{
		emb: embedder.New(embedder.Options{BaseURL: embedding.URL}),
		st:  &fakeStore{chunks: chunks},
	}
	record := httptest.NewRecorder()
	formattingView := func([]string) store.SearchVersions { return formattedVersions }
	restSearchHandler(searcher, []string{"handbook"}, formattingView).ServeHTTP(record, httptest.NewRequest(http.MethodGet, "/api/search?q=knowledge+base", nil))
	if record.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", record.Code, http.StatusOK)
	}

	var response map[string]json.RawMessage
	if err := json.Unmarshal(record.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	var results []map[string]any
	if err := json.Unmarshal(response["results"], &results); err != nil {
		t.Fatalf("decode results: %v", err)
	}
	wantPaths := []string{".", "services", "infrastructure/dns"}
	if len(results) != len(wantPaths) {
		t.Fatalf("result count = %d, want %d", len(results), len(wantPaths))
	}
	for i, result := range results {
		title, ok := result["title"].(string)
		if !ok || strings.TrimSpace(title) == "" {
			t.Errorf("results[%d].title = %v, want a non-empty string", i, result["title"])
		}
		if i == 0 && title != "Index" {
			t.Errorf("results[0].title = %q, want %q", title, "Index")
		}
		if path := result["path"]; path != wantPaths[i] {
			t.Errorf("results[%d].path = %v, want %q", i, path, wantPaths[i])
		}
		if snippet := result["snippet"]; snippet != chunks[i].Text {
			t.Errorf("results[%d].snippet = %v, want %q", i, snippet, chunks[i].Text)
		}
		if score := result["score"]; score != float64(chunks[i].Score) {
			t.Errorf("results[%d].score = %v, want %v", i, score, chunks[i].Score)
		}
	}
}
