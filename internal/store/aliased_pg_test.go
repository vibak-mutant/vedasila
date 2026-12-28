package store

import (
	"slices"
	"testing"
)

// The index which a source of the web interface built survives a configured
// source of the same name, restarts included, and returns when that one is gone.
func TestPgAliasedSourceKeepsTheFormerIndex(t *testing.T) {
	first, ctx := newSchemaTestStore(t)
	added := clientBinding("beta", "clients/beta")
	first.PinSources([]SourceBinding{added})
	mustClaim(t, first, added, true, false)
	seedBound(t, first, "kb", "clients/beta/a.md")

	configured := clientBinding("gamma", "clients/gamma")
	filter := SearchFilter{Scope: ScopeAll, Repos: []string{"kb"}}
	for start := range 2 {
		s := NewAliased(NewPgvectorStore(first.pool))
		s.SetAliases([]string{"kb"})
		s.PinSources([]SourceBinding{configured})
		if reset, err := s.ClaimSource(ctx, configured, true, 0); err != nil || reset {
			t.Fatalf("start %d: reset %v, %v", start, reset, err)
		}
		if start == 0 {
			d := doc("clients/gamma/b.md", GenerationHash("sha", "run"), "quartz configured", 1)
			cacheDocs(t, s.PgvectorStore, d)
			if err := s.Insert(ctx, "kb", []Document{d}); err != nil {
				t.Fatal(err)
			}
		}
		paths, err := s.ListPaths(ctx, "kb")
		if err != nil || !slices.Equal(paths, []string{"clients/gamma/b.md"}) {
			t.Fatalf("start %d: paths %v %v", start, paths, err)
		}
		found, err := s.SearchFullText(ctx, "quartz", 10, filter)
		if err != nil || len(found) != 1 || found[0].Repo != "kb" || found[0].Path != "clients/gamma/b.md" {
			t.Fatalf("start %d: found %+v %v", start, found, err)
		}
	}

	// Removing all of the configured source leaves the former one alone.
	s := NewAliased(NewPgvectorStore(first.pool))
	s.SetAliases([]string{"kb"})
	if err := s.DeleteRepo(ctx, "kb"); err != nil {
		t.Fatal(err)
	}

	again := NewPgvectorStore(first.pool)
	again.PinSources([]SourceBinding{added})
	mustClaim(t, again, added, true, false)
	paths, err := again.ListPaths(ctx, "kb")
	if err != nil || !slices.Equal(paths, []string{"clients/beta/a.md"}) {
		t.Fatalf("restored paths %v %v", paths, err)
	}
	headings, err := again.ListHeadingsForFile(ctx, "kb", "clients/beta/a.md", 0)
	if err != nil || len(headings) != 1 {
		t.Fatalf("restored headings %v %v", headings, err)
	}
}
