package webui

import (
	"context"
	"html"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/indexer"
)

// resultLink is the address which the results of a search give for the passage
// of a file which holds part.
func resultLink(t *testing.T, source *fakeSource, file, part, query string) string {
	t.Helper()
	searcher := &fakeSearcher{}
	for _, passage := range indexer.SourcePassages(file, source.files["r"][file]) {
		if strings.Contains(passage, part) {
			searcher.answer.Hits = []SearchHit{{Repo: "r", Path: file, File: file,
				Revision: revisionOf(source, "r", file), Passage: passage}}
			break
		}
	}
	if len(searcher.answer.Hits) == 0 {
		t.Fatalf("no passage with %q in %s", part, file)
	}
	b := visit(t, Options{Source: source, Searcher: searcher}).signIn()
	links := hitURLs(b.get("/ui/search/results?q=" + query).Body.String())
	if len(links) != 1 {
		t.Fatalf("%s: results %v", file, links)
	}
	return links[0]
}

// A passage is cut at "##" and "###" only, so it can run into the next chapter.
// It opens the section which holds the words of the query, and says so when
// that cannot be told.
func TestFoundAcrossSections(t *testing.T) {
	// A section of the same name as the passage goes on into.
	const chapters = "# One\n\n## A\n\nshort words\n\n# Two\n\nneedle\n"
	const preamble = "---\ntitle: quartz\n---\nintro lines\n\n# Guide\n\nbody\n\n# Next\n\nfar away\n"
	const nested = "# Top\n\n## Part\n\nalpha\n\n#### Detail\n\nomega\n"
	source := repository(map[string]string{
		"chapters.md": chapters, "preamble.md": preamble, "nested.md": nested,
		"crlf.md":   strings.ReplaceAll("\ufeff"+chapters, "\n", "\r\n"),
		"letter.md": strings.ReplaceAll(chapters, "short words", "voil\u00e0"),
		// Not cut as Markdown: paragraphs under a line which names the file.
		"long.markdown": "# Guide\n\n" + strings.Repeat("Filler words of a paragraph.\n\n\n\n", 200) +
			"## Deep part\n\n  needle below   \n",
		"short.markdown": "# Short\n\n## Part\n\nneedle\n",
	})
	b := visit(t, Options{Source: source, Searcher: &fakeSearcher{}}).signIn()
	en := b.handler.dictionaries["en"]
	for _, c := range []struct {
		file, part, query string
		// fragment is the anchor, "" the top and "warn" the top with a warning.
		fragment string
	}{
		{"chapters.md", "needle", "needle", "#two"},
		{"chapters.md", "needle", "short+words", "#a"},
		{"chapters.md", "needle", "two", "#two"},
		{"chapters.md", "needle", "short+needle", "warn"},
		{"chapters.md", "needle", "unrelated", "warn"},
		{"crlf.md", "needle", "needle", "#two"},
		{"letter.md", "needle", "%C3%A0+needle", "#two"}, // a single letter is no word
		{"preamble.md", "intro", "intro", ""},
		{"preamble.md", "intro", "quartz", ""},
		{"preamble.md", "intro", "unrelated", "warn"}, // runs into the second chapter
		{"preamble.md", "intro", "away", "#next"},
		{"nested.md", "omega", "omega", "#detail"},
		{"nested.md", "omega", "alpha+omega", "#part"},
		{"nested.md", "omega", "unrelated", "#part"},
		{"long.markdown", "needle", "needle", "#deep-part"},
		{"short.markdown", "needle", "needle", "#part"},
		{"short.markdown", "needle", "unrelated", "#short"},
	} {
		w := b.get(resultLink(t, source, c.file, c.part, c.query))
		page := "/ui/r/r/" + c.file
		if c.fragment == "warn" {
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), html.EscapeString(en["found_unmatched"])) {
				t.Errorf("%s %s: %d %q, want a warning", c.file, c.query, w.Code, w.Header().Get("Location"))
			}
			continue
		}
		if got := w.Header().Get("Location"); w.Code != http.StatusSeeOther || got != page+c.fragment {
			t.Errorf("%s %s: %d %q, want %q", c.file, c.query, w.Code, got, page+c.fragment)
		}
	}
}

// The address of a result can be written by hand.
func TestFoundIgnoresBadLines(t *testing.T) {
	source := repository(map[string]string{"a.md": "# One\n\n## A\n\nshort\n\n# Two\n\nneedle\n"})
	target := resultLink(t, source, "a.md", "needle", "needle")
	before, _, found := strings.Cut(target, "&w=")
	if !found {
		t.Fatalf("no lines in %s", target)
	}
	b := visit(t, Options{Source: source, Searcher: &fakeSearcher{}}).signIn()
	for _, value := range []string{"", "1", "-1-2", "3-1", "0-99", "a-b", "99999999999999999999-1"} {
		if w := b.get(before + "&w=" + value); w.Code != http.StatusOK {
			t.Errorf("%q: %d %q", value, w.Code, w.Header().Get("Location"))
		}
	}
}

// costly are files which indexing reads with time or memory far out of
// proportion to their size.
func costly() map[string]string {
	long := strings.Repeat("a", 200_000)
	return map[string]string{
		"empty documents.yaml": fill("", "\n---"),
		"tiny documents.yml":   fill("", "a: b\n---\n"),
		"deep documents.yaml":  strings.Repeat("a: "+strings.Repeat("[", 9000)+strings.Repeat("]", 9000)+"\n---\n", 100),
		"tasks.yaml":           fill("hosts: ansible.builtin\n", "- name:\n"),
		"functions.go":         fill("", "func a\n"),
		"definitions.py":       fill("", "def \n"),
		"lines.txt":            fill("", "a\n"),
		"headings.md":          fill("", "## a\n"),
		"headings in code.md":  fill("```\n", "## a\n"),
		"long title.md":        "# " + long + "\n\n" + strings.Repeat("## b\n\n", 3000),
		"long title.markdown":  "# " + long + "\n\n" + strings.Repeat("## b\n\n", 3000),
		"long declaration.md":  "# a\n<!-- kb-section " + strings.Repeat("kind=x ", 30000) + "-->\n" + strings.Repeat("## b\n", 2000),
		"nested quotes.md":     "# Deep\n\n" + strings.Repeat("> ", 200) + "bottom\n",
		// Headings are also found where a line does not look like one, and a
		// long title can stay above them although a later line seems to end it.
		"title after a mark.md":   "\ufeff# " + long + "\n\n" + strings.Repeat("## b\n\n", 3000),
		"title over code.md":      "# " + long + "\n\n```\n# x\n```\n" + strings.Repeat("## b\n\n", 3000),
		"title over returns.md":   "# a\r" + long + "\n" + strings.Repeat("## b\n\n", 3000),
		"headings after marks.md": "# " + long + "\n\n" + strings.Repeat("<!---->## b\n\n", 3000),
		"padded declaration.md":   "# a\n<!-- kb-section " + strings.Repeat("\f", 200_000) + "\n" + strings.Repeat("## b\n", 2000),
	}
}

// A costly file opens at its top with a warning, however many readers follow a
// result into it at once.
func TestFoundCostlyFilesAtOnce(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(16))
	source := repository(costly())
	b := visit(t, Options{Source: source, Searcher: &fakeSearcher{}}).signIn()
	en := b.handler.dictionaries["en"]
	// Each answer holds the file and shows it as source or as a page; the
	// parsers would take gigabytes.
	most := uint64(640 << 20)
	if raceDetector {
		most = 1280 << 20
	}
	for name := range costly() {
		target := foundURL(SearchHit{Repo: "r", Path: name, Revision: revisionOf(source, "r", name), Passage: "gone"})
		var responses [8]int
		n := allocated(func() {
			var waiting []<-chan int
			for range responses {
				done := make(chan int, 1)
				waiting = append(waiting, done)
				response := b.request(t.Context(), target)
				go func() {
					w := <-response
					if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), html.EscapeString(en["found_unmatched"])) {
						t.Errorf("%s: %d %q", name, w.Code, w.Header().Get("Location"))
					}
					done <- w.Code
				}()
			}
			for _, done := range waiting {
				<-done
			}
		})
		if n > most {
			t.Errorf("%s: %d MiB allocated by %d requests", name, n>>20, len(responses))
		}
		t.Logf("%s: %d MiB allocated by %d requests", name, n>>20, len(responses))
	}
}

// While the parser is busy a result is not opened by a parse of its own.
func TestFoundWaitsForTheParser(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))
	source := repository(map[string]string{
		"heavy.md": "# Heavy\n\ngate-marker\n",
		"a.yaml":   "a: b\n",
		"b.go":     "package b\n",
		"c.md":     "# C\n",
	})
	b := visit(t, Options{Source: source, Searcher: &fakeSearcher{}}).signIn()
	g := gated(t, b.handler)
	heavy := b.request(t.Context(), "/ui/r/r/heavy.md")
	waitFor(t, "parse", func() bool { return g.count("# Heavy") > 0 })
	for _, hit := range []SearchHit{
		{Path: "a.yaml", Passage: "gone"}, {Path: "b.go", Passage: "gone"}, {Path: "c.md", Passage: "gone"}, {Path: "c.md", Heading: "# C"},
	} {
		file := hit.Path
		hit.Repo, hit.Revision = "r", revisionOf(source, "r", file)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second/2)
		w := answer(t, file, b.request(ctx, foundURL(hit)))
		cancel()
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Errorf("%s: %d %q", file, w.Code, w.Header().Get("Location"))
		}
		contains(t, w.Body.String(), "The page is not ready yet")
	}
	g.release()
	answer(t, "heavy", heavy)
}
