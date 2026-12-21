package indexer

import (
	"crypto/sha256"
	"strings"
	"testing"
)

func TestBuildContextPrefixStable(t *testing.T) {
	t.Parallel()
	ctx := DocContext{
		Title:       "Catalog Service",
		HeadingPath: "# Catalog Service / ## Hybrid search",
		Intro:       "Hybrid semantic and full-text search over GitLab docs",
	}
	a := BuildContextPrefix(ctx)
	b := BuildContextPrefix(ctx)
	if a != b {
		t.Fatalf("prefix not stable:\n%q\n%q", a, b)
	}
	if !strings.Contains(a, "Catalog Service") {
		t.Errorf("missing title: %q", a)
	}
	if !strings.Contains(a, "# Catalog Service / ## Hybrid search") {
		t.Errorf("missing heading path: %q", a)
	}
	if !strings.Contains(a, "Hybrid semantic") {
		t.Errorf("missing intro: %q", a)
	}
}

func TestEnrichChunkKeepsOriginalAndChangesHash(t *testing.T) {
	t.Parallel()
	orig := "HNSW ef_search is set to 200."
	ctx := DocContext{
		Title:       "Search internals",
		HeadingPath: "# Search internals / ## HNSW",
		Intro:       "How hybrid search ranks chunks",
	}
	got := EnrichChunk(orig, ctx)
	if orig == got {
		t.Fatal("enriched text must differ from original")
	}
	if !strings.HasSuffix(got, orig) {
		t.Fatalf("original chunk must be appended unchanged, got %q", got)
	}
	if !strings.Contains(got, orig) {
		t.Fatal("original missing from enriched text")
	}

	hOrig := sha256.Sum256([]byte(orig))
	hEmbed := ContentHashOf(got)
	if hOrig == hEmbed {
		t.Fatal("cache key of enriched text must differ from sha256(original)")
	}
	if ContentHashOf(got) != ContentHashOf(EnrichChunk(orig, ctx)) {
		t.Fatal("reindex of unchanged docs must be a cache hit (same hash)")
	}
}

func TestEnrichChunkHashChangesWhenHeadingChanges(t *testing.T) {
	t.Parallel()
	orig := "AllowedIPs must include the leaf prefix."
	a := EnrichChunk(orig, DocContext{
		Title:       "WireGuard",
		HeadingPath: "# WireGuard / ## Leaf",
		Intro:       "Inventory tracking",
	})
	b := EnrichChunk(orig, DocContext{
		Title:       "WireGuard",
		HeadingPath: "# WireGuard / ## Spine",
		Intro:       "Inventory tracking",
	})
	if a == b {
		t.Fatal("different heading_path must change embed text")
	}
	if ContentHashOf(a) == ContentHashOf(b) {
		t.Fatal("different heading_path must change content_hash / cache key")
	}
}

func TestEnrichChunkDisabledEqualsOriginal(t *testing.T) {
	t.Parallel()
	orig := "plain chunk"
	c := makeChunk(orig, "x.md", "docs/x.md", "", DocContext{Title: "X"}, false)
	if c.text != orig {
		t.Errorf("original text = %q", c.text)
	}
	if c.embedText != orig {
		t.Errorf("embed text with enrich=false must equal original, got %q", c.embedText)
	}
	if c.contentHash != sha256.Sum256([]byte(orig)) {
		t.Fatal("cache key with enrich=false must be sha256(original)")
	}
}

func TestExtractFileContextH1AndIntro(t *testing.T) {
	t.Parallel()
	content := "---\ntitle: ignored\n---\n# Real Title\n\n" +
		strings.Repeat("alpha ", 50) + "\n\n## Later\nbody"
	ctx := extractFileContext("docs/services/foo.md", content)
	if ctx.Title != "Real Title" {
		t.Errorf("title = %q, want Real Title", ctx.Title)
	}
	words := strings.Fields(ctx.Intro)
	if len(words) != introWordLimit {
		t.Errorf("intro words = %d, want %d (%q)", len(words), introWordLimit, ctx.Intro)
	}
	if words[0] != "alpha" {
		t.Errorf("intro start = %q", ctx.Intro)
	}
}

func TestExtractFileContextFallsBackToFilename(t *testing.T) {
	t.Parallel()
	ctx := extractFileContext("docs/services/catalog-service.md", "no headings here, just words")
	if ctx.Title != "catalog-service" {
		t.Errorf("title = %q, want filename stem", ctx.Title)
	}
}

func TestMarkdownH1SkipsFrontMatter(t *testing.T) {
	t.Parallel()
	got := markdownH1("---\ntitle: Front\n---\n# Body Title\n")
	if got != "Body Title" {
		t.Errorf("got %q", got)
	}
}

func TestSplitMarkdownSectionsHeadingPath(t *testing.T) {
	t.Parallel()
	text := `# Title

Intro text.

## Section 1

Content 1.

### Subsection 1.1

Content 1.1.

## Section 2

Content 2.
`
	secs := splitMarkdownSections(text)
	if len(secs) != 4 {
		t.Fatalf("expected 4 sections, got %d", len(secs))
	}
	want := []string{
		"# Title",
		"# Title / ## Section 1",
		"# Title / ## Section 1 / ### Subsection 1.1",
		"# Title / ## Section 2",
	}
	for i, w := range want {
		if secs[i].headingPath != w {
			t.Errorf("section %d path = %q, want %q", i, secs[i].headingPath, w)
		}
	}
}

func TestEnrichHeadingIncludesDocumentTitle(t *testing.T) {
	t.Parallel()
	path := "docs/services/catalog-service.md"
	heading := "# MCP Knowledge Base Server / ## Hybrid search"
	got := EnrichHeading(path, heading)
	if !strings.Contains(got, "MCP Knowledge Base Server") {
		t.Errorf("missing document title: %q", got)
	}
	if !strings.Contains(got, heading) {
		t.Errorf("missing heading_path: %q", got)
	}
	isolated := heading
	if ContentHashOf(got) == ContentHashOf(isolated) {
		t.Fatal("heading embed text must not be the isolated title")
	}
	if EnrichHeading(path, heading) != got {
		t.Fatal("heading enrichment must be cache-stable")
	}
}

func TestEnrichHeadingFallsBackToFilename(t *testing.T) {
	t.Parallel()
	got := EnrichHeading("roles/nginx/tasks/main.yml", "## Configuration")
	if !strings.Contains(got, `"main"`) {
		t.Errorf("expected filename stem as document title in %q", got)
	}
	if !strings.Contains(got, "## Configuration") {
		t.Errorf("expected heading path in %q", got)
	}
}

func TestParseFileEnrichmentPreservesOriginal(t *testing.T) {
	t.Parallel()
	md := "# Runbook\n\nHow to restart CoreDNS.\n\n## Steps\n\nDrain the node then restart.\n"
	plain := parseFile("docs/runbooks/coredns.md", md, false)
	enriched := parseFile("docs/runbooks/coredns.md", md, true)
	if len(plain) == 0 || len(enriched) == 0 {
		t.Fatal("expected chunks")
	}
	if plain[0].text != enriched[0].text {
		t.Fatal("original chunk text must be identical with enrichment on or off")
	}
	if enriched[0].embedText == enriched[0].text {
		t.Fatal("enrich=true must change embed text")
	}
	if !strings.Contains(enriched[0].embedText, "Runbook") {
		t.Errorf("embed text missing title: %q", enriched[0].embedText)
	}
	if !strings.Contains(enriched[0].embedText, enriched[0].text) {
		t.Fatal("embed text must still contain the original chunk")
	}
	if enriched[0].contentHash == plain[0].contentHash {
		t.Fatal("content_hash must include the enrichment")
	}
	again := parseFile("docs/runbooks/coredns.md", md, true)
	if again[0].contentHash != enriched[0].contentHash {
		t.Fatal("unchanged document must produce the same cache key")
	}
}
