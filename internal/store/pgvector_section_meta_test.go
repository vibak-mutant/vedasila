package store

import (
	"crypto/sha256"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/sectionmeta"
)

func TestFTSRetainsSectionScopes(t *testing.T) {
	s, ctx := newHeadingsTestStore(t)
	const repo = "section-scope-test"
	t.Cleanup(func() { _ = s.DeleteRepo(ctx, repo) })
	for _, scope := range []string{"prod", "test", ""} {
		body := "quartzreserve " + scope
		doc := Document{Path: "docs/section.md", Filename: "section.md", Hash: "rev", Text: body, ContentHash: sha256.Sum256([]byte(body)), Vector: vec(0, 1, 0, 0)}
		if scope != "" {
			doc.SectionMeta = &sectionmeta.Meta{Environment: scope}
		}
		if err := s.Insert(ctx, repo, []Document{doc}); err != nil {
			t.Fatal(err)
		}
	}
	hits, err := s.SearchFullTextSections(ctx, "quartzreserve", 5, SearchFilter{Repos: []string{repo}})
	if err != nil || len(hits) != 3 {
		t.Fatalf("section results %d: %v", len(hits), err)
	}
	hits, err = s.SearchFullText(ctx, "quartzreserve", 5, SearchFilter{Repos: []string{repo}})
	if err != nil || len(hits) != 1 {
		t.Fatalf("file results %d: %v", len(hits), err)
	}
	pending, err := s.PendingSectionMetadata(ctx, repo, 1)
	if err != nil || !pending["docs/section.md"] {
		t.Fatalf("pending %v: %v", pending, err)
	}
}
