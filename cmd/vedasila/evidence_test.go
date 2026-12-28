package main

import (
	"context"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/markdown"
	"github.com/vibak-mutant/vedasila/internal/store"
)

func TestEvidenceFollowsWinningChunk(t *testing.T) {
	first := chunk("docs/a.md", "unrelated", 1)
	winner := chunk("docs/a.md", "supporting detail", 0.8)
	winner.Hash = "revision@generation"
	st := &fakeStore{chunks: []store.SearchResult{first, winner}}
	srv := rerankServer(t, []int{1, 0}, 0)
	defer srv.Close()
	f := newSearcher(t, st, srv.URL)
	accurate, _, err := f.searchWithVector(t.Context(), "q", nil, 1, nil, modeAccurate)
	if err != nil || len(accurate) != 1 || accurate[0].Text != winner.Text || accurate[0].Revision != "revision" {
		t.Fatalf("accurate evidence: %+v %v", accurate, err)
	}
	fast, _, err := f.searchWithVector(t.Context(), "q", nil, 1, nil, modeFast)
	if err != nil || len(fast) != 1 || fast[0].Text != first.Text {
		t.Fatalf("fast evidence: %+v %v", fast, err)
	}
}

func TestRevisionPinnedSection(t *testing.T) {
	const body = "# Manual\n\n## Search\n\nExact detail.\n\n## Other\n\nDeleted detail."
	rev := fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(body), body))))
	repo := testRepo
	repo.Path = "docs"
	f := newRepoFixture(t, repo, map[string]string{"docs/guide.md": body})
	idx := f.idx
	results := []fusionResult{{Repo: testRepo.Name, Path: "docs/guide.md", Source: "chunk", Text: "Exact detail.", Revision: rev}, {Repo: testRepo.Name, Path: "docs/guide.md", Source: "heading", Text: "# Manual / ## Other"}}
	result := formatSearchResults(context.Background(), idx, corpusFilter(idx, "", store.ScopeAll), results, false)
	cited := result.StructuredContent.(map[string]any)["results"].([]searchCitation)
	if cited[1].Revision != rev || cited[1].Read == nil || !strings.Contains(result.Content[0].(mcp.TextContent).Text, "Result 2 is a heading-only") {
		t.Fatalf("heading reference %+v", cited[1])
	}
	ref := cited[0].Read
	if ref == nil || !ref.Root || ref.Filename != "docs/guide.md" {
		t.Fatal(ref)
	}
	req := mcp.CallToolRequest{}
	wire, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Structured struct {
			Results []struct {
				Read map[string]any `json:"read_section"`
			} `json:"results"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(wire, &decoded); err != nil || len(decoded.Structured.Results) != 2 {
		t.Fatalf("invalid MCP response: %s (%v)", wire, err)
	}
	req.Params.Arguments = decoded.Structured.Results[0].Read
	read := readSectionHandler(indexedParent{}, idx)
	got, err := read(t.Context(), req)
	if err != nil || got.IsError || !strings.Contains(got.Content[0].(mcp.TextContent).Text, "## Search") || strings.Contains(got.Content[0].(mcp.TextContent).Text, "Deleted detail.") {
		t.Fatal(got, err)
	}
	f.foreignCommit("docs/guide.md", strings.Replace(body, "Exact detail.", "New detail.", 1))
	f.freshClone()
	got, err = read(t.Context(), req)
	if err != nil || !got.IsError {
		t.Fatal("accepted changed revision", got, err)
	}
	f.sync()
	f.run(f.author, "rm", "-q", "docs/guide.md")
	f.run(f.author, "commit", "-qm", "remove")
	f.run(f.author, "push", "-q", "origin", "HEAD:main")
	f.freshClone()
	got, err = read(t.Context(), req)
	if err != nil || !got.IsError {
		t.Fatal("accepted deleted source", got, err)
	}
}

func TestExcerptBoundaries(t *testing.T) {
	const doc = "preamble\n# Top\n## First\ncommon\nbody one\n## Second\ncommon\nbody two"
	for _, tt := range []struct {
		excerpt, path string
		ambiguous     bool
	}{
		{"body one", "# Top / ## First", false}, {"body one\n## Second", "# Top", false}, {"common", "", true}, {"preamble", "", false}, {"absent", "", true},
	} {
		path, err := markdown.ExcerptHeading(doc, tt.excerpt)
		if path != tt.path || (err != nil) != tt.ambiguous {
			t.Errorf("%q -> %q %v", tt.excerpt, path, err)
		}
	}
}

func TestReadIndexedCodePassage(t *testing.T) {
	const body = "package sample\n"
	const excerpt = "# File: main.go\n\npackage sample"
	// The cited revision is a SHA-256 blob ID.
	t.Setenv("GIT_DEFAULT_HASH", "sha256")
	idx := newDocFixture(t, map[string]string{"main.go": body}).idx
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"filename": "main.go", "excerpt": excerpt, "expected_revision": indexer.GitBlobID([]byte(body), 64)}
	got, err := readSectionHandler(indexedParent{}, idx)(t.Context(), req)
	if err != nil || got.IsError || got.Content[0].(mcp.TextContent).Text != excerpt {
		t.Fatal(got, err)
	}
}
