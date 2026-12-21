package store

import (
	"crypto/sha256"
	"strings"
	"testing"
)

// TestSearch_FTSUsesEmbedTextReturnsOriginal verifies the enriched full-text search contract:
// FTS matches against embed_text, SELECT still returns the original text.
func TestSearch_FTSUsesEmbedTextReturnsOriginal(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)
	repo := "enrich-test-repo"
	t.Cleanup(func() {
		_ = s.DeleteRepo(ctx, repo)
	})

	orig := "unrelated body about widgets and nothing else"
	embed := "This chunk is from the document \"zxqvembedonly\".\n\n" + orig
	sum := sha256.Sum256([]byte(embed))
	if err := s.Insert(ctx, repo, []Document{{
		Vector:      vec(0, 1, 0, 0),
		Text:        orig,
		EmbedText:   embed,
		Filename:    "a.md",
		Path:        "docs/a.md",
		Hash:        "h1",
		ContentHash: sum,
	}}); err != nil {
		t.Fatalf("Insert: %v", err)
	}

	results, err := s.Search(ctx, vec(1, 0, 0, 0), 5, SearchFilter{Repos: []string{repo}}, "zxqvembedonly")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("expected FTS hit on embed_text token zxqvembedonly")
	}
	if results[0].Text != orig {
		t.Errorf("Search must return original text, got %q", results[0].Text)
	}
	if strings.Contains(results[0].Text, "zxqvembedonly") {
		t.Error("original text must not contain the enrichment token")
	}
}

func TestSearch_FTSFallsBackToTextWhenEmbedTextNull(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)
	repo := "enrich-fallback-repo"
	t.Cleanup(func() {
		_ = s.DeleteRepo(ctx, repo)
	})

	orig := "legacy chunk mentioning zxqvlegacytoken"
	sum := sha256.Sum256([]byte(orig))
	if err := s.Insert(ctx, repo, []Document{{
		Vector:      vec(0, 1, 0, 0),
		Text:        orig,
		Filename:    "b.md",
		Path:        "docs/b.md",
		Hash:        "h2",
		ContentHash: sum,
	}}); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if _, err := s.pool.Exec(ctx, "UPDATE chunks SET embed_text = NULL WHERE repo = $1", repo); err != nil {
		t.Fatalf("null embed_text: %v", err)
	}

	results, err := s.Search(ctx, vec(1, 0, 0, 0), 5, SearchFilter{Repos: []string{repo}}, "zxqvlegacytoken")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("expected FTS hit on original text when embed_text is unset")
	}
	if results[0].Text != orig {
		t.Errorf("got %q", results[0].Text)
	}
}

func TestFullTextRepoFilterAndBestPassage(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)
	const a, b = "kb314-a", "kb314-b"
	for _, repo := range []string{a, b} {
		t.Cleanup(func() { _ = s.DeleteRepo(ctx, repo) })
		for _, row := range []struct{ path, body, terms string }{
			{"same.md", "full", "zxqvfirst zxqvsecond"},
			{"same.md", "duplicate", "zxqvfirst"},
			{"partial.md", "partial", "zxqvsecond"},
		} {
			if err := s.Insert(ctx, repo, []Document{{Path: row.path, Filename: row.path, Hash: "rev", Text: row.body, EmbedText: row.terms, ContentHash: sha256.Sum256([]byte(row.terms)), Vector: vec(1, 0, 0, 0)}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		query   string
		repos   []string
		k, want int
	}{
		{"zxqvfirst zxqvsecond", nil, 10, 4}, {"zxqvfirst zxqvsecond", []string{a, b}, 10, 4},
		{"zxqvfirst zxqvsecond", []string{b}, 1, 1}, {"zxqvfirst", []string{"absent"}, 1, 0}, {"! | :", nil, 5, 0},
	} {
		rows, err := s.SearchFullText(ctx, tc.query, tc.k, SearchFilter{Repos: tc.repos})
		if err != nil || len(rows) != tc.want {
			t.Fatalf("%+v got=%v err=%v", tc, rows, err)
		}
		if tc.want > 0 && (rows[0].Text != "full" || rows[0].Hash != "rev") {
			t.Fatalf("wrong winning passage %+v", rows[0])
		}
		if len(tc.repos) == 1 && tc.want == 1 && rows[0].Repo != b {
			t.Fatalf("wrong repository %+v", rows[0])
		}
	}
}
