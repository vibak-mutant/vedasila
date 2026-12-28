package indexer

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
)

const oversizedMetric = "mcp_kb_source_oversized_files_total"

func oversizedCount(t *testing.T, repo string) float64 {
	t.Helper()
	return sourceSample(t, oversizedMetric, repo, "", "").GetCounter().GetValue()
}

func TestGitOversizedFile(t *testing.T) {
	for _, backend := range []string{"memory", "pgvector"} {
		t.Run(backend, func(t *testing.T) {
			var st store.VectorStore = store.NewMemoryStore()
			count := func(string) int { return 0 }
			if backend == "pgvector" {
				st, count = newPgIndexerStore(t)
			}
			g := newGitFixture(t)
			const grown, empty, neighbor = "docs/grown.md", "docs/empty.md", "docs/neighbor.md"
			g.write(grown, "# Grown\n\noldmarker")
			g.write(empty, "")
			g.commit(neighbor, "# Neighbor\n\nfirstmarker")
			r := g.repo()
			r.Name = t.Name()
			cleanSourceMetrics(t, r.Name)
			names := []string{r.Name}
			replica := func() *Indexer {
				idx := newTestIndexer(st, nil, &fakeEmbedder{}, r)
				idx.ConfigurePublicSearch(names)
				idx.initializeSourceMetrics()
				return idx
			}
			idx := replica()
			mustIndex(t, idx, r)
			if len(trackingOf(t, st, r.Name)) != 3 {
				t.Fatal("incomplete first index")
			}

			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })

			exact := strings.Repeat("x", sourcetree.MaxFileSize)
			large := exact + "y"
			const updated = "# Neighbor\n\nsecondmarker"
			g.write(grown, large)
			g.write(empty, large)
			g.commit(neighbor, updated)
			want := map[string]string{neighbor: blobOf(updated)}
			check := func(idx *Indexer) {
				t.Helper()
				if got := trackingOf(t, st, r.Name); !maps.Equal(got, want) {
					t.Fatalf("tracking %v, want %v", got, want)
				}
				versions := idx.PublicSearchVersions(names)
				if versions == nil {
					t.Fatal("anonymous search withdrawn")
				}
				for q, n := range map[string]int{"oldmarker": 0, "firstmarker": 0, "secondmarker": 1} {
					rows, err := st.SearchFullText(t.Context(), q, 10, store.SearchFilter{Versions: versions})
					if err != nil || len(rows) != n {
						t.Fatalf("%s: %d rows, want %d: %v", q, len(rows), n, err)
					}
				}
				for _, table := range []string{"chunks", "document_headings", "heading_file_versions", "indexed_empty_files"} {
					if n := count("SELECT count(*) FROM " + table + " WHERE path <> '" + neighbor + "'"); n != 0 {
						t.Fatalf("%d stale rows in %s", n, table)
					}
				}
			}
			if res := idx.IndexRepo(t.Context(), r, false); res.Err != nil || res.ProcessedFiles != 1 {
				t.Fatalf("poll with oversized files: %+v", res)
			}
			check(idx)
			if n := oversizedCount(t, r.Name); n != 2 {
				t.Fatalf("oversized files counted: %v", n)
			}
			for _, path := range []string{grown, empty} {
				if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "repo="+r.Name+" path="+path) {
					t.Fatalf("no warning for %s: %s", path, out)
				}
			}
			if sourceSample(t, pollErrorsMetric, r.Name, "", "").GetCounter().GetValue() != 0 {
				t.Fatal("oversized file counted as a failed poll")
			}

			// Unchanged and forced polls, also of a replica that starts now.
			success := sourceGauge(t, lastSuccessMetric, r.Name)
			mustIndex(t, idx, r)
			if sourceGauge(t, lastSuccessMetric, r.Name) <= success {
				t.Fatal("last success did not advance")
			}
			if res := idx.IndexRepo(t.Context(), r, true); res.Err != nil {
				t.Fatalf("forced poll: %+v", res)
			}
			check(idx)
			peer := replica()
			mustIndex(t, peer, r)
			check(peer)
			var wg sync.WaitGroup
			for _, each := range []*Indexer{idx, peer} {
				wg.Go(func() {
					if res := each.IndexRepo(t.Context(), r, false); res.Err != nil {
						t.Errorf("parallel poll: %+v", res)
					}
				})
			}
			wg.Wait()
			check(idx)
			check(peer)

			if doc, err := idx.ReadDocument(t.Context(), r.Name, grown, ""); err != nil || !doc.Truncated || doc.Revision != "" || string(doc.Content) != exact {
				t.Fatalf("preview: truncated=%v revision=%q: %v", doc.Truncated, doc.Revision, err)
			}

			// A file of exactly the limit is complete.
			const small = "# Grown\n\nnewmarker"
			g.write(empty, exact)
			g.commit(grown, small)
			counted := oversizedCount(t, r.Name)
			mustIndex(t, idx, r)
			want[grown], want[empty] = blobOf(small), blobOf(exact)
			if got := trackingOf(t, st, r.Name); !maps.Equal(got, want) || oversizedCount(t, r.Name) != counted {
				t.Fatalf("files within the limit not indexed again: %v", got)
			}
			if rows, err := st.SearchFullText(t.Context(), "newmarker", 10, store.SearchFilter{Versions: idx.PublicSearchVersions(names)}); err != nil || len(rows) != 1 {
				t.Fatalf("shrunk file: %d rows, %v", len(rows), err)
			}
		})
	}
}

type failingDelete struct {
	store.VectorStore
	fail bool
}

func (s *failingDelete) Delete(ctx context.Context, repo, path string) error {
	if s.fail {
		return errors.New("injected delete failure")
	}
	return s.VectorStore.Delete(ctx, repo, path)
}

// Rows that could not be removed keep the poll failed until a retry removes them.
func TestGitOversizedFileDeleteFailure(t *testing.T) {
	g := newGitFixture(t)
	g.commit(gitDoc, gitFirst)
	r := g.repo()
	r.Name = t.Name()
	cleanSourceMetrics(t, r.Name)
	st := &failingDelete{VectorStore: store.NewMemoryStore()}
	idx := newTestIndexer(st, nil, &fakeEmbedder{}, r)
	idx.ConfigurePublicSearch([]string{r.Name})
	mustIndex(t, idx, r)
	g.commit(gitDoc, strings.Repeat("x", sourcetree.MaxFileSize+1))
	for _, force := range []bool{false, true} {
		st.fail = true
		if res := idx.IndexRepo(t.Context(), r, force); res.Err == nil || oversizedCount(t, r.Name) != 0 ||
			idx.PublicSearchVersions([]string{r.Name}) != nil || trackingOf(t, st, r.Name)[gitDoc] != blobOf(gitFirst) {
			t.Fatalf("failed removal accepted, force=%v: %+v", force, res)
		}
	}
	st.fail = false
	mustIndex(t, idx, r)
	if len(trackingOf(t, st, r.Name)) != 0 || oversizedCount(t, r.Name) != 1 || idx.PublicSearchVersions([]string{r.Name}) == nil {
		t.Fatal("retry did not remove the stale document")
	}
}

// Only a size known to exceed the limit may remove a document from the index.
func TestGitBlobSize(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\necho \"$FAKE_GIT_SIZE\"\nexit $FAKE_GIT_EXIT\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tc := range []struct {
		size, exit    string
		fails, tooBig bool
	}{
		{strconv.Itoa(sourcetree.MaxFileSize), "0", false, false},
		{strconv.Itoa(sourcetree.MaxFileSize + 1), "0", true, true},
		{strconv.Itoa(sourcetree.MaxFileSize + 1), "1", true, false},
		{"", "0", true, false},
		{"unknown", "0", true, false},
		{"-1", "0", true, false},
	} {
		t.Setenv("FAKE_GIT_SIZE", tc.size)
		t.Setenv("FAKE_GIT_EXIT", tc.exit)
		_, err := gitBlob(t.Context(), dir, "object")
		if (err != nil) != tc.fails || errors.Is(err, sourcetree.ErrFileTooLarge) != tc.tooBig {
			t.Errorf("size %q, exit %s: %v", tc.size, tc.exit, err)
		}
	}
}
