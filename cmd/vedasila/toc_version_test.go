package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
	"github.com/vibak-mutant/vedasila/internal/store"
)

type tocTestStore struct {
	store.VectorStore
	legacy, current      []store.HeadingRow
	err                  error
	verified, unverified int
}

func (s *tocTestStore) ListHeadingsForFile(context.Context, string, string, int) ([]store.HeadingRow, error) {
	s.unverified++
	return s.legacy, nil
}

func (s *tocTestStore) ListCurrentHeadingsForFile(_ context.Context, repo, path string, depth, version int) ([]store.HeadingRow, error) {
	s.verified++
	if repo != "knowledge-base" || path != "doc.MD" || depth != 2 || version != indexer.HeadingParserVersion {
		return nil, errors.New("unexpected TOC arguments")
	}
	return s.current, s.err
}

func testTOC(t *testing.T, s store.VectorStore, repo indexer.RepoConfig, file string) *mcp.CallToolResult {
	t.Helper()
	idx := indexer.New(nil, s, []indexer.RepoConfig{repo})
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"filename": file, "repo": repo.Name, "max_depth": float64(2)}
	result, err := getTOCHandler(s, idx)(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestExcludedPathsRefusedBeforeCacheOrSource(t *testing.T) {
	f := newDocFixture(t, map[string]string{
		"docs/private/file.md": "# Hidden\n", "docs/private/file.txt": "# Hidden\n", "docs/private-team/file.md": "# Team\n",
	})
	for _, source := range []string{"git", ""} {
		repo := indexer.RepoConfig{Name: "manual", SourceType: source, URL: fixtureURL, Branch: "main", Path: "docs", Exclude: []string{"docs/private"}}
		st := &tocTestStore{VectorStore: store.NewMemoryStore(), legacy: []store.HeadingRow{{HeadingPath: "# Hidden", Level: 1}}}
		idx := indexer.New(nil, st, []indexer.RepoConfig{repo})
		connects := f.connects()
		for _, file := range []string{"private/file.md", "docs/private/file.md", "public/../private/file.txt"} {
			req := mcp.CallToolRequest{}
			req.Params.Arguments = map[string]any{"repo": repo.Name, "filename": file, "root": strings.HasPrefix(file, "docs/"), "heading_path": "# Hidden"}
			for name, handler := range map[string]server.ToolHandlerFunc{
				"get_document": getDocumentHandler(idx), "get_toc": getTOCHandler(st, idx), "read_section": readSectionHandler(st, idx),
			} {
				res, err := handler(t.Context(), req)
				if err != nil || !res.IsError || !strings.Contains(res.Content[0].(mcp.TextContent).Text, "excluded") {
					t.Errorf("%q %s did not reject %s: %+v, %v", source, name, file, res, err)
				}
			}
		}
		if f.connects() != connects || st.verified+st.unverified != 0 {
			t.Errorf("%q touched excluded content", source)
		}
		// The sibling is read from the source, which proves that it was reachable.
		if failed, text := f.call(getDocumentHandler(idx), map[string]any{"repo": repo.Name, "filename": "private-team/file.md"}); failed || !strings.HasSuffix(text, "# Team\n") {
			t.Errorf("%q: similarly named sibling rejected: %s", source, text)
		}
		f.freshClone()
	}
}

func TestTOCRejectsLegacyDuplicatePaths(t *testing.T) {
	const doc = "# A\n  ## Plan\nfirst\n## Plan\nsecond\n### Hidden\nchild\n## Plan\nthird"
	const key = "# A / ## Plan"
	const want = "- # A (lines 1–9)\n  - " + key + " (lines 4–7)\n  - " + key + " [2] (lines 8–9)\n"
	legacy := []store.HeadingRow{
		{HeadingPath: key, Level: 2, LineStart: 1, LineEnd: 3},
		{HeadingPath: key + " [2]", Level: 2, LineStart: 3, LineEnd: 7},
		{HeadingPath: key + " [3]", Level: 2, LineStart: 7, LineEnd: 9},
	}
	newDocFixture(t, map[string]string{"doc.MD": doc})
	for _, failure := range []error{nil, errors.New("unavailable")} {
		s := &tocTestStore{legacy: legacy, err: failure}
		if failure != nil {
			s.current = legacy // rows accompanying an error are untrusted
		}
		r := testTOC(t, s, testRepo, "doc.MD")
		if r.IsError || r.Content[0].(mcp.TextContent).Text != want || s.unverified != 0 || s.verified != 1 {
			t.Fatalf("unsafe TOC during migration: %+v, lookups %+v", r, s)
		}
	}
	// A store with no version support must not bypass the check.
	plain := struct{ store.VectorStore }{&tocTestStore{legacy: legacy}}
	if r := testTOC(t, plain, testRepo, "doc.MD"); r.IsError || r.Content[0].(mcp.TextContent).Text != want {
		t.Fatalf("unverified store returned stale TOC: %+v", r)
	}
	f := newEditFixture(t)
	if got := editAtHeading(t, f, doc, key+" [2]", "delete", "", false, ""); got != "# A\n  ## Plan\nfirst\n## Plan\nsecond\n### Hidden\nchild" {
		t.Fatalf("new suffix targets wrong heading: %q", got)
	}
	editAtHeading(t, f, doc, key+" [3]", "delete", "", false, "heading not found")
}

func TestTOCVersionScope(t *testing.T) {
	newDocFixture(t, map[string]string{"doc.MD": "# fallback", "doc.txt": "# fallback"})
	for _, tc := range []struct {
		repo       indexer.RepoConfig
		file, path string
	}{
		{testRepo, "doc.MD", "# current"},
		{testRepo, "doc.txt", "# legacy"},
		{indexer.RepoConfig{Name: "atlas", SourceType: "atlas_api"}, "doc.MD", "# legacy"},
	} {
		s := &tocTestStore{legacy: []store.HeadingRow{{HeadingPath: "# legacy", Level: 1, LineEnd: 3}}, current: []store.HeadingRow{{HeadingPath: "# current", Level: 1, LineEnd: 3}}}
		r := testTOC(t, s, tc.repo, tc.file)
		if r.IsError || r.Content[0].(mcp.TextContent).Text != "- "+tc.path+" (lines 1–3)\n" {
			t.Errorf("wrong source for %s/%s: %+v", tc.repo.Name, tc.file, r)
		}
	}
	newDocFixture(t, map[string]string{"doc.MD": "# prefix\n" + strings.Repeat("x", sourcetree.MaxFileSize)})
	if r := testTOC(t, &tocTestStore{}, testRepo, "doc.MD"); !r.IsError || !strings.Contains(r.Content[0].(mcp.TextContent).Text, "size limit") {
		t.Errorf("accepted truncated TOC: %+v", r)
	}
}

func TestTOCLookupFailure(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&pgconn.PgError{Code: "42P01", Message: "private"}, "missing_table"},
		{&pgconn.PgError{Code: "08006", Detail: "private"}, "connection"},
		{&pgconn.PgError{Code: "57014"}, "timeout"},
		{&pgconn.PgError{Code: "private"}, "database"},
		{&net.OpError{Op: "dial", Err: errors.New("private")}, "connection"},
		{context.Canceled, "cancelled"},
		{errors.New("private"), "unknown"},
	} {
		if got := lookupFailure(fmt.Errorf("private: %w", tc.err)); got != tc.want {
			t.Errorf("reason %q, want %q", got, tc.want)
		}
	}
}

func TestSectionHandlersRejectAmbiguousListBody(t *testing.T) {
	f := newEditFixture(t)
	for _, body := range []string{
		"- item\n\n  ~~~\n  example\n # B\nkeep\n\n~~~text\nother\n~~~",
		"- item\n #123\n  ~~~\n # Section\ntext\n~~~md\nexample\n~~~",
		"- item\n  ~~~\n- ## Decisions\n  ~~~md\n  example\n  ~~~",
		"- one\n  ~~~~\n- two\n    ~~~\n  ~~~\n  ## B\n  ~~~text\n  example\n  ~~~~",
		"- one\n  ~~~\n- two\n  <!--\n # B\n  -->\n~~~md\nexample\n~~~",
		"- one\n  ~~~\noutside\n\n    # comment\n\n~~~md\nexample\n~~~",
		"- item\n  ~~~\n\n<div>\ntext\n</div>\n# B\nkeep\n\n~~~md\nexample\n~~~",
		"1. item\n   ~~~\n\n <details>text</details>  \n# B\nkeep\n\n~~~md\nexample\n~~~",
		"- one\n  ~~~\n- two\n\n<pre />\n# B\nkeep\n\n~~~md\nexample\n~~~",
		"- item\n  ~~~\n\n<div></div>\n<!--\n<pre>\n-->\n# B\nkeep\n\n    </pre>\n\n~~~md\nexample\n~~~",
		"> ~~~xml\n> <![CDATA[\n> ~~~\n\n- item\n  ~~~\n\n<div></div>\n<!--\n]]>\n<pre>\n-->\n# B\nkeep\n\n    </pre>\n\n~~~md\nexample\n~~~",
	} {
		for _, op := range []string{"replace_body", "replace", "delete"} {
			editAtHeading(t, f, "# A\n"+body, "# A", op, "new", true, "possible heading")
		}
		editAtHeading(t, f, "# A\nold\n# End\ntail", "# A", "replace_body", body, false, "heading")
	}
	for _, input := range []string{"  ## Plan", "# A\n\n  ## Plan"} {
		editAtHeading(t, f, "# A\nold\n# End\ntail", "# A", "replace_body", input, false, "heading")
	}
}

func TestSectionHandlersAllowListCodeAfterExit(t *testing.T) {
	f := newEditFixture(t)
	const closed = "- item\n\n    ~~~text\n    example\n    ~~~\n\n"
	const comment = "\n\n<!--\n# B\n-->"
	for _, body := range []string{
		closed + "<hr>" + comment,
		closed + "Press <kbd>Enter</kbd>." + comment,
		"- one\n  ~~~\noutside\n\n     # comment\n\n~~~md\nexample\n~~~",
		"- item\n  ~~~\nplain\n<!--\nx < y\n# B\n-->\n~~~md\nexample\n~~~",
		"> ~~~xml\n> <![CDATA[\n> ~~~\n\n- item\n  ~~~\n\n<div></div>\n<!--\nx < y\n# B\n-->\n~~~md\nexample\n~~~",
	} {
		checkSafeListBody(t, f, body)
	}
}

func checkSafeListBody(t *testing.T, f *pushFixture, body string) {
	t.Helper()
	const tail = "\n\n# End\ntail"
	doc := editAtHeading(t, f, "# A\nold"+tail, "# A", "replace_body", body, false, "")
	if doc != "# A\n\n"+body+tail {
		t.Fatalf("inserted body or neighbor changed: %q", doc)
	}
	for _, tc := range []struct{ op, replacement, want string }{
		{"replace_body", "new", "# A\n\nnew" + tail},
		{"replace", "# New", "# New" + tail},
		{"delete", "", "# End\ntail"},
	} {
		if got := editAtHeading(t, f, doc, "# A", tc.op, tc.replacement, false, ""); got != tc.want {
			t.Errorf("%s changed neighboring section: %q", tc.op, got)
		}
	}
}
