package indexer

import (
	"context"
	"errors"
	"maps"
	"sync/atomic"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/atlas"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// This provider has no Git cache or snapshot implementation.
// Only registration is specific to the fixture.
func TestAdditionalFileSource(t *testing.T) {
	ctx := t.Context()
	r := RepoConfig{Name: "handbook", SourceType: "fixture", Path: "docs", Exclude: []string{"docs/private"}}
	pg, _, _ := newPgIndexerFixture(t)
	emb := &fakeEmbedder{}
	idx := New(nil, pg, []RepoConfig{r})
	idx.embedder = emb
	if res := idx.IndexRepo(ctx, r, false); res.Err == nil {
		t.Fatal("unregistered source read another source")
	}
	var partial error
	var entries []sourcetree.Entry
	var body string
	var calls atomic.Int32
	idx.sources[r.SourceType] = sourceDefinition{open: func(*Indexer) sourceAdapter {
		return fileSource{
			list: func(context.Context, RepoConfig) ([]sourcetree.Entry, error) { return entries, partial },
			documentReader: func(_ context.Context, _ RepoConfig, name, _ string) (Document, error) {
				calls.Add(1)
				if len(entries) == 0 || entries[0].Path != name {
					return Document{}, errors.New("missing")
				}
				return Document{Content: []byte(body), Revision: GitBlobID([]byte(body), 40)}, nil
			},
		}
	}}
	set := func(name, text string) {
		body = text
		entries = []sourcetree.Entry{{ID: GitBlobID([]byte(text), 40), Path: name}}
	}
	sync := func() {
		t.Helper()
		if res := idx.RequestReindex(ctx, r); res.Err != nil || res.Locked {
			t.Fatalf("sync: %+v", res)
		}
	}
	const name = "docs/page.md"
	set(name, "# Title\nPublished material")
	sync()
	before := trackingOf(t, pg, r.Name)
	first := before[name]
	doc, err := idx.ReadDocument(ctx, r.Name, name, first)
	if err != nil || string(doc.Content) != body || doc.Revision == "" {
		t.Fatalf("read %v: %v", doc, err)
	}
	reads, embeds := calls.Load(), emb.calls.Load()
	sync()
	if calls.Load() != reads || emb.calls.Load() != embeds || embeds == 0 {
		t.Fatal("unexpected work on unchanged tree")
	}
	for _, bad := range []string{"../page.md", "/page.md", "docs/private/page.md", "docs/n/../private/page.md"} {
		if _, err := idx.ReadDocument(ctx, r.Name, bad, first); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	if calls.Load() != reads {
		t.Fatal("read forbidden paths before checking policy")
	}
	checkRejected := func() {
		t.Helper()
		if res := idx.IndexRepo(ctx, r, true); res.Err == nil || !maps.Equal(before, trackingOf(t, pg, r.Name)) {
			t.Fatalf("invalid listing changed published state: %+v", res)
		}
	}
	entries = nil
	partial = errors.New("lost next page")
	checkRejected()
	partial = nil
	set("docs/replacement.md", "# New")
	entries = append(entries, entries[0])
	checkRejected()
	set("docs/private/secret.md", "# Forbidden")
	checkRejected()
	set(name, "# Title\nUpdated material")
	if _, err := idx.ReadDocument(ctx, r.Name, name, first); err == nil {
		t.Fatal("old revision silently substituted")
	}
	sync()
	if trackingOf(t, pg, r.Name)[name] == first {
		t.Fatal("update missing")
	}
	set("docs/renamed.md", body)
	sync()
	tracked := trackingOf(t, pg, r.Name)
	if len(tracked) != 1 || tracked["docs/renamed.md"] == "" {
		t.Fatalf("rename: %v", tracked)
	}
	rows, err := pg.SearchFullText(ctx, "updated", 1, store.SearchFilter{Repos: []string{r.Name}})
	if err != nil || len(rows) != 1 || rows[0].Path != "docs/renamed.md" {
		t.Fatalf("search after rename: %v %v", rows, err)
	}
	entries = nil
	sync()
	if len(trackingOf(t, pg, r.Name)) != 0 {
		t.Fatal("authoritative deletion ignored")
	}
}

func TestPgPublishedRevisionOverridesLocalTTL(t *testing.T) {
	pg, _, _ := newPgIndexerFixture(t)
	r := RepoConfig{Name: "atlas", SourceType: "atlas_api", APIURL: "https://atlas.example", Interval: "1h"}
	f := &atlasFixture{}
	reader := func() *Indexer {
		idx := newTestIndexer(pg, nil, &fakeEmbedder{}, r)
		idx.atlasClients[r.Name] = atlas.NewWithTransport(r.APIURL, "fixture", f)
		return idx
	}
	a, b := reader(), reader()
	for _, tc := range []struct {
		idx *Indexer
		rev string
	}{{a, "old"}, {b, "new"}} {
		f.revision.Store(tc.rev)
		if res := tc.idx.IndexRepo(t.Context(), r, false); res.Err != nil {
			t.Fatal(res.Err)
		}
		checkAtlasRead(t, tc.idx, tc.rev)
	}
	f.revision.Store("short")
	want := trackingOf(t, pg, r.Name)[atlasCard]
	got, err := a.ReadDocument(t.Context(), r.Name, atlasCard, want)
	if err != nil || got.Revision != want {
		t.Fatalf("hot replica could not read peer revision: %v", err)
	}
	checkAtlasCard(t, string(got.Content), "new")
}

func TestSnapshotRevisionRead(t *testing.T) {
	ctx := t.Context()
	r := RepoConfig{Name: "atlas", SourceType: "atlas_api", APIURL: "https://atlas.example"}
	f := &atlasFixture{}
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, r)
	idx.atlasClients[r.Name] = atlas.NewWithTransport(r.APIURL, "fixture", f)
	var previous string
	for _, phase := range []string{"old", "short", "new"} {
		f.revision.Store(phase)
		res := idx.IndexRepo(ctx, r, false)
		if (res.Err != nil) != (phase == "short") {
			t.Fatalf("%s: %+v", phase, res)
		}
		current := trackingOf(t, idx.store, r.Name)[atlasCard]
		doc, err := idx.ReadDocument(ctx, r.Name, atlasCard, current)
		if err != nil || current == "" || doc.Revision != current {
			t.Fatalf("revision %q: %v", current, err)
		}
		if phase == "short" {
			if previous != current {
				t.Fatal("incomplete model replaced previous snapshot")
			}
			checkAtlasCard(t, string(doc.Content), "old")
		} else {
			checkAtlasCard(t, string(doc.Content), phase)
		}
		if phase == "new" {
			if _, err := idx.ReadDocument(ctx, r.Name, atlasCard, previous); err == nil {
				t.Fatal("old citation silently rebound")
			}
		}
		previous = current
	}
}
