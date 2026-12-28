package webui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/markdown"
)

// What a search hit found: a heading or a passage of text.
const (
	byHeading = "h"
	byPassage = "p"
)

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:16])
}

// What became of the text which a search found.
type foundState int

const (
	foundThere     foundState = iota // the page holds it, at the fragment if any
	foundChanged                     // the file is not the indexed revision
	foundUnmatched                   // it cannot be told where it is
	foundBusy                        // the file is not parsed yet
)

// found opens the current page of a search hit at the found section. It goes to
// the section only if the file is the revision the hit was taken from and holds
// what was found; otherwise the page says that it may not.
func (h *Handler) found(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.find(r.PathValue("repo"))
	if !ok {
		h.missing(w, r)
		return
	}
	data, documents, ok := h.load(w, r, repo)
	if !ok {
		return
	}
	rel := r.PathValue("path")
	file, isFile, _ := lookup(documents, rel)
	if !cleanPath(rel) || !isFile {
		h.notFound(w, r, data, repo, documents)
		return
	}
	fragment, state := h.locate(r.Context(), repo, documents, file.file.Path, r.URL.Query())
	switch state {
	case foundThere:
		target := pageURL(repo.Name, file.rel)
		if fragment != "" {
			// Not through http.Redirect, which cleans the fragment as a path.
			target += "#" + (&url.URL{Fragment: fragment}).EscapedFragment()
		}
		w.Header().Set("Location", target)
		w.WriteHeader(http.StatusSeeOther)
		return
	case foundBusy:
		// The page would have to wait for the parser again, or show what was
		// not checked.
		w.Header().Set("Retry-After", "10")
		h.warn(r.Context(), "web search result busy", repo.Name, file.file.Path)
		h.message(w, r, data, http.StatusServiceUnavailable, "busy")
		return
	case foundChanged:
		data.Notices = append(data.Notices, data.T["found_changed"])
	case foundUnmatched:
		data.Notices = append(data.Notices, data.T["found_unmatched"])
	}
	h.document(w, r, data, repo, documents, file)
}

// locate returns the anchor of the found section. The revision is checked as
// read_section checks expected_revision. Everything which parses the file goes
// through parses.go.
func (h *Handler) locate(ctx context.Context, repo indexer.RepoConfig, documents []document, file string, query url.Values) (string, foundState) {
	revision := query.Get("rev")
	if revision == "" {
		return "", foundUnmatched
	}
	doc, err := h.source.ReadDocument(ctx, repo.Name, file, revision)
	if err != nil {
		current, err := h.source.ReadDocument(ctx, repo.Name, file, "")
		if err == nil && !current.Truncated && current.Revision != revision {
			return "", foundChanged
		}
		return "", foundUnmatched
	}
	wait, cancel := context.WithTimeout(ctx, parseWait)
	defer cancel()
	// The page comes first: a document which is not formatted has no anchor and
	// is not parsed any further.
	var page *parsed
	if isMarkdown(file) {
		if page, err = h.parse(wait, repo, attachmentFolders(documents), file, doc.Content); err != nil {
			return "", foundBusy
		}
		if page.err != nil {
			return "", foundUnmatched
		}
	}
	index, err := h.indexOf(wait, repo, file, doc.Content)
	if err != nil {
		return "", foundBusy
	}
	if index.err != nil {
		return "", foundUnmatched
	}
	line, ok := index.found.line(file, query.Get("by"), query.Get("at"), query.Get("w"))
	switch {
	case !ok:
		return "", foundUnmatched
	case line < 0:
		return "", foundThere
	}
	for _, heading := range page.headings {
		if heading.Line == line {
			return heading.ID, foundThere
		}
	}
	return "", foundUnmatched
}

// foundIndex is what one parse of a file tells about everything a search can
// have found in it. It is kept and shared as a page is.
type foundIndex struct {
	// Of Markdown only: its sections, and its text without the indentation and
	// the blank lines, with the line of the file for each of its lines.
	sections []foundSection
	text     string
	lines    []int32
	// passages are the places in text of the passages, by their digests.
	passages map[string]passagePlace
}

type foundSection struct {
	start, end int32
	path       string // digest of the heading path
}

// passagePlace is the range of a passage in the text, negative if it has none.
type passagePlace struct{ from, to int32 }

func (f *foundIndex) size() int {
	if f == nil {
		return 0
	}
	return len(f.text) + 4*len(f.lines) + 56*len(f.sections) + 128*len(f.passages)
}

// indexOf returns the index of a file, or an error if the request ends before
// it is there.
func (h *Handler) indexOf(ctx context.Context, repo indexer.RepoConfig, file string, content []byte) (*parsed, error) {
	key := parseKey{repo: repo.Name, path: file, content: sha256.Sum256(content), found: true}
	return h.parses.get(ctx, key, func() *parsed {
		index, err := h.index(file, content)
		return &parsed{found: index, err: err}
	})
}

// index reads a file as indexing does, within the bounds of limits.go.
func (h *Handler) index(file string, content []byte) (index *foundIndex, err error) {
	// The value of a panic can quote the document.
	defer func() {
		if recover() != nil {
			index, err = nil, errors.New("source parser panicked")
		}
	}()
	if !utf8.Valid(content) {
		return nil, errors.New("not UTF-8")
	}
	if err := checkSource(file, content); err != nil {
		return nil, err
	}
	source := string(content)
	index = &foundIndex{passages: make(map[string]passagePlace)}
	sectioned := isMarkdown(file)
	if sectioned {
		for _, s := range markdown.ParseHeadings(source) {
			index.sections = append(index.sections,
				foundSection{start: int32(s.LineStart), end: int32(s.LineEnd), path: digest(s.Path)})
		}
		index.text, index.lines = squash(source)
	}
	cursor := 0
	for _, passage := range h.passages(file, source) {
		place := passagePlace{-1, -1}
		if sectioned {
			// The passages come in the order of the text, so one pass finds
			// them all. One which stands twice is told apart when asked for.
			needle, _ := squash(withoutFileHeader(file, passage))
			if at := strings.Index(index.text[cursor:], needle); needle != "" && at >= 0 {
				cursor += at
				place = passagePlace{int32(cursor), int32(cursor + len(needle))}
			}
		}
		index.passages[digest(passage)] = place
	}
	return index, nil
}

// withoutFileHeader drops the line which indexing puts before the first passage
// of a file which it does not cut as Markdown, such as a .markdown one.
func withoutFileHeader(file, passage string) string {
	if indexer.IsMarkdownPath(file) {
		return passage
	}
	return strings.TrimPrefix(passage, "# File: "+file+"\n\n")
}

// squash drops the indentation and the blank lines of a text, which the cutting
// of passages does not keep, and tells the line each remaining one came from.
// Lines are counted as markdown.ParseHeadings counts them.
func squash(text string) (string, []int32) {
	text = strings.TrimPrefix(text, "\ufeff")
	var out strings.Builder
	var lines []int32
	for n := int32(0); text != ""; n++ {
		line := text
		if end := strings.IndexAny(text, "\r\n"); end < 0 {
			text = ""
		} else {
			line = text[:end]
			if strings.HasPrefix(text[end:], "\r\n") {
				end++
			}
			text = text[end+1:]
		}
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		if len(lines) > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(line)
		lines = append(lines, n)
	}
	return out.String(), lines
}

// line is the line of the heading of the section which holds what was found, or
// -1 for the top of the file. words is the range of the lines of a passage
// which hold words of the query, if it is known.
func (f *foundIndex) line(file, by, at, words string) (int, bool) {
	switch by {
	case byHeading:
		for _, s := range f.sections {
			if s.path == at {
				return int(s.start), true
			}
		}
	case byPassage:
		place, ok := f.passages[at]
		switch {
		case !ok:
			return 0, false
		case !isMarkdown(file):
			return -1, true
		case place.from < 0:
			return 0, false
		}
		// As read_section: a passage which stands twice names no section.
		passage := f.text[place.from:place.to]
		if strings.Index(f.text, passage) != int(place.from) || strings.LastIndex(f.text, passage) != int(place.from) {
			return 0, false
		}
		start := strings.Count(f.text[:place.from], "\n")
		count := strings.Count(passage, "\n")
		first, last := f.lines[start], f.lines[start+count]
		if a, b, ok := lineRange(words); ok && b <= count {
			first, last = f.lines[start+a], f.lines[start+b]
		}
		return f.section(first, last)
	}
	return 0, false
}

// section chooses where to open for the lines first to last: the innermost
// section which holds them all, or the top of the file for what stands before
// the first heading. Lines of several sections name none.
func (f *foundIndex) section(first, last int32) (int, bool) {
	line := -1
	for _, s := range f.sections {
		if s.start <= first && last < s.end {
			line = int(s.start)
		}
	}
	switch {
	case line >= 0:
		return line, true
	case len(f.sections) == 0 || last < f.sections[0].start:
		return -1, true
	// The preamble runs into the first section, which is at the top too.
	case first < f.sections[0].start && (len(f.sections) == 1 || last < f.sections[1].start):
		return -1, true
	}
	return 0, false
}

// formatRange and lineRange write and read the lines of a passage in the address
// of a result.
func formatRange(first, last int) string { return strconv.Itoa(first) + "-" + strconv.Itoa(last) }

func lineRange(value string) (first, last int, ok bool) {
	a, b, found := strings.Cut(value, "-")
	first, errFirst := strconv.Atoi(a)
	last, errLast := strconv.Atoi(b)
	return first, last, found && errFirst == nil && errLast == nil && 0 <= first && first <= last
}
