package store

import (
	"context"
	"fmt"
	"testing"

	pgvector "github.com/pgvector/pgvector-go"
)

func TestCorpusCategory(t *testing.T) {
	filter := SearchFilter{Roots: map[string]CorpusRoots{"main-kb": {Research: "docs/research/", Archive: "docs/archive/"}}}
	for _, tc := range []struct {
		repo, path string
		want       SearchScope
	}{
		{"main-kb", "docs/research/nested/topic.md", ScopeResearch},
		{"main-kb", "docs/archive/nested/topic.md", ScopeArchive},
		{"main-kb", "docs/archive/research/topic.md", ScopeArchive},
		{"main-kb", "docs/research/archive/topic.md", ScopeResearch},
		{"main-kb", "docs/archive.md", ScopeOperational},
		{"main-kb", "docs/archive-old/topic.md", ScopeOperational},
		{"main-kb", "docs/runbooks/archive/topic.md", ScopeOperational},
		{"main-kb", "docs/researcher/topic.md", ScopeOperational},
		{"main-kb", "other/docs/research/topic.md", ScopeOperational},
		{"support", "docs/research/nested/topic.md", ScopeOperational},
		{"support", "docs/archive/nested/topic.md", ScopeOperational},
	} {
		if got := filter.Category(tc.repo, tc.path); got != tc.want {
			t.Errorf("%s:%s = %s, want %s", tc.repo, tc.path, got, tc.want)
		}
	}
}

type scopeFixture struct {
	filter     SearchFilter
	repo, path string
	vector     []float32
}

func corpusSearchFixtures(t *testing.T, ctx context.Context, st VectorStore) []scopeFixture {
	t.Helper()
	const source = "main-kb"
	const support = "support"
	queryVector := vec(1)
	var distractions []Document
	for i := range 120 {
		// Every distractor is closer than the rare target, and its lexical
		// match ties at rank 1 without scope filtering.
		distractions = append(distractions, doc(fmt.Sprintf("docs/archive/%03d.md", i), "archive", "quartz", 1))
	}
	if err := st.Insert(ctx, source, distractions); err != nil {
		t.Fatal(err)
	}
	operational := doc("docs/runbooks/archive/ops.md", "ops", "quartz", 0.6, 0.8)
	research := doc("docs/research/collision.md", "research", "quartz", 0.8, 0.6)
	for _, d := range []Document{operational, research} {
		if err := st.Insert(ctx, source, []Document{d}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Insert(ctx, support, []Document{doc(research.Path, "support", "quartz", 1)}); err != nil {
		t.Fatal(err)
	}
	for _, d := range append(distractions, operational, research) {
		if err := st.SaveHeadings(ctx, source, d.Path, []HeadingRow{makeHeading(1, 2, 1, "Quartz", "# Quartz", d.Vector)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SaveHeadings(ctx, support, research.Path, []HeadingRow{makeHeading(1, 2, 1, "Quartz", "# Quartz", queryVector)}); err != nil {
		t.Fatal(err)
	}

	filter := func(scope SearchScope, repos ...string) SearchFilter {
		return SearchFilter{Scope: scope, Repos: repos, Roots: map[string]CorpusRoots{source: {Research: "docs/research/", Archive: "docs/archive/"}}}
	}
	mixed := filter(ScopeArchive, source, support)
	mixed.Roots[source] = CorpusRoots{Research: "docs/research/", Archive: "retired/"}
	mixed.Roots[support] = CorpusRoots{Research: "labs/", Archive: "docs/research/"}
	moved := filter(ScopeAll, source, support)
	moved.Prefixes = map[string]string{source: "docs/runbooks", support: "other"}
	narrowed := filter(ScopeOperational, source)
	narrowed.Prefixes = map[string]string{source: "docs/runbooks"}
	return []scopeFixture{
		{moved, source, operational.Path, queryVector},
		{narrowed, source, operational.Path, queryVector},
		{mixed, support, research.Path, queryVector},
		{filter(ScopeOperational, source), source, operational.Path, queryVector},
		{filter(ScopeResearch, source, support), source, research.Path, queryVector},
		{filter(ScopeArchive, source), source, distractions[0].Path, queryVector},
		{filter(ScopeOperational, support), support, research.Path, queryVector},
		{filter(ScopeAll, support), support, research.Path, queryVector},
		{filter(ScopeResearch, support), "", "", queryVector},
		{filter(ScopeArchive, support), "", "", queryVector},
		{SearchFilter{Scope: ScopeAll, Repos: []string{}}, "", "", queryVector},
	}
}

func assertScopeHit(t *testing.T, tc scopeFixture, rows []SearchResult, err error, match func(SearchResult) bool) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if tc.path == "" {
		if len(rows) != 0 {
			t.Fatalf("empty intersection returned %d hits", len(rows))
		}
		return
	}
	if len(rows) != 1 || rows[0].Repo != tc.repo || !match(rows[0]) {
		t.Fatalf("got %v, expected %s:%s", rows, tc.repo, tc.path)
	}
}

func verifyCorpusChunkSearch(t *testing.T, ctx context.Context, st VectorStore, tc scopeFixture) {
	t.Helper()
	rows, err := st.Search(ctx, tc.vector, 1, tc.filter, "quartz")
	assertScopeHit(t, tc, rows, err, func(r SearchResult) bool {
		// The archive fixtures tie; every tied result is eligible.
		return r.Path == tc.path || tc.filter.Scope == ScopeArchive && tc.filter.Matches(r.Repo, r.Path)
	})
	for _, call := range []func(context.Context, string, int, SearchFilter) ([]SearchResult, error){st.SearchFullText, st.SearchFullTextSections} {
		rows, err = call(ctx, "quartz", 1, tc.filter)
		assertScopeHit(t, tc, rows, err, func(r SearchResult) bool { return r.Path == tc.path })
	}
	rows, err = st.RegexScan(ctx, "quartz", tc.filter, 1)
	assertScopeHit(t, tc, rows, err, func(r SearchResult) bool { return r.Path == tc.path })
}

func TestMemory_CorpusScopeCandidates(t *testing.T) {
	st := NewMemoryStore()
	for i, tc := range corpusSearchFixtures(t, t.Context(), st) {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			verifyCorpusChunkSearch(t, t.Context(), st, tc)
		})
	}
}

func TestPg_CorpusScopeCandidates(t *testing.T) {
	st, ctx := newSchemaTestStore(t)
	for _, tc := range corpusSearchFixtures(t, ctx, st) {
		verifyCorpusChunkSearch(t, ctx, st, tc)
		for _, v := range [][]float32{tc.vector, nil} {
			headings, degraded, err := st.SearchHeadings(ctx, "quartz", v, tc.filter, 1)
			if err != nil || degraded != (v == nil) {
				t.Fatalf("heading lookup degraded=%t: %v", degraded, err)
			}
			matches := make([]SearchResult, 0, len(headings))
			for _, h := range headings {
				matches = append(matches, SearchResult{Document: Document{Repo: h.Repo, Path: h.Path}})
			}
			assertScopeHit(t, tc, matches, nil, func(r SearchResult) bool { return r.Path == tc.path })
		}
	}
	// An independent, exact distance query supplies the vector-only oracle.
	// These terms have no lexical match, so heading results must also come
	// from the vector leg. Force HNSW's initial pool to exclude the rare
	// operational hit to exercise the exact completion path.
	conn, err := st.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(ctx, "SET hnsw.iterative_scan=off; SET hnsw.ef_search=4; SET enable_sort=off; SET jit=off")
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	filter := SearchFilter{Scope: ScopeOperational, Repos: []string{"main-kb"}, Roots: map[string]CorpusRoots{"main-kb": {Research: "docs/research/", Archive: "docs/archive/"}}}
	var want string
	err = st.pool.QueryRow(ctx, `SELECT path FROM chunks
		WHERE repo='main-kb' AND path NOT LIKE 'docs/archive/%' AND path NOT LIKE 'docs/research/%'
		ORDER BY (embedding <=> $1::vector) + 0 LIMIT 1`, pgvector.NewVector(vec(1))).Scan(&want)
	if err != nil {
		t.Fatal(err)
	}
	where, args := filter.predicate(pgvector.NewVector(vec(1)))
	for _, table := range []string{"chunks", "document_headings"} {
		var approximate int
		err := st.pool.QueryRow(ctx, "SELECT count(*) FROM (SELECT path FROM "+table+
			" WHERE embedding IS NOT NULL"+where+" ORDER BY embedding <=> $1::vector LIMIT 5) AS candidates", args...).Scan(&approximate)
		if err != nil || approximate != 0 {
			t.Fatalf("%s: need an exhausted HNSW scan with zero eligible hits, got %d: %v", table, approximate, err)
		}
	}
	rows, err := st.Search(ctx, vec(1), 1, filter, "zznolexmatch")
	assertScopeHit(t, scopeFixture{repo: "main-kb", path: want}, rows, err, func(r SearchResult) bool { return r.Path == want })
	headings, degraded, err := st.SearchHeadings(ctx, "zznolexmatch", vec(1), filter, 1)
	if err != nil || degraded || len(headings) != 1 || headings[0].Path != want {
		t.Fatalf("vector-only headings returned %v, want %s: %v", headings, want, err)
	}
}

func TestPg_VerifiedHeadingCandidates(t *testing.T) {
	st, ctx := newSchemaTestStore(t)
	const repo = "blue"
	const visible = "docs/visible.md"
	confirmed := SearchVersions{repo: {visible: "current", "docs/stale.md": "current", "docs/unversioned.md": "current"}}
	for i := range 64 {
		path := fmt.Sprintf("docs/distractor-%02d.md", i)
		if err := st.SaveHeadings(ctx, repo, path, []HeadingRow{makeHeading(1, 2, 1, "Quartz", "# Quartz", vec(1))}); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{visible, "docs/stale.md", "docs/unversioned.md"} {
		if err := st.SaveHeadings(ctx, repo, path, []HeadingRow{makeHeading(1, 2, 1, "Quartz", "# Quartz", vec(0.8, 0.6))}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO heading_file_versions (repo, path, blob_sha, parser_version, heading_count)
		VALUES ($1, $2, 'current', 1, 1), ($1, 'docs/stale.md', 'old', 1, 1)`, repo, visible); err != nil {
		t.Fatal(err)
	}
	filter := SearchFilter{Repos: []string{repo}, Versions: confirmed}
	for _, tc := range []struct {
		query  string
		vector []float32
	}{
		{"quartz", nil},
		{"zznolexmatch", vec(1)},
	} {
		rows, degraded, err := st.SearchHeadings(ctx, tc.query, tc.vector, filter, 3)
		if err != nil || degraded != (tc.vector == nil) || len(rows) != 1 || rows[0].Path != visible || rows[0].Revision != "current" {
			t.Fatalf("query %q: expected only the verified heading, got %v, degraded=%t: %v", tc.query, rows, degraded, err)
		}
	}
}
