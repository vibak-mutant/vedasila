package webui

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// Searcher runs a search of the index. It applies the repository visibility,
// exclusions and areas of the MCP search tools.
type Searcher interface {
	Search(ctx context.Context, q SearchQuery) (SearchAnswer, error)
}

// SearchQuery is one search of a reader.
type SearchQuery struct {
	Text  string
	Repo  string // empty searches every repository
	Scope store.SearchScope
	Limit int
	// Workspace is the ID of the searched workspace. AllWorkspaces is the
	// explicit choice to search all of them, with neither Workspace nor Repo.
	// Both stay zero without configured workspaces.
	Workspace     string
	AllWorkspaces bool
}

// SearchHit is one found document. Heading or Passage is what was found in it,
// as the index holds it.
type SearchHit struct {
	Repo string
	Path string // below the configured path of the source, as in page addresses
	File string // from the root of the repository
	// Category is the area of the document.
	Category store.SearchScope
	// Revision names the content the hit was taken from, empty if unknown.
	Revision string
	Heading  string // heading path of a heading match
	Passage  string // text of a passage match
}

// SourceNote is a searched source whose index may be out of date. A zero
// LastSuccess means that its state is unknown.
type SourceNote struct {
	Repo        string
	LastSuccess time.Time
}

// SearchAnswer is the outcome of a search.
type SearchAnswer struct {
	Hits []SearchHit
	// FullTextOnly reports that the query could not be embedded.
	FullTextOnly      bool
	RerankUnavailable bool
	Sources           []SourceNote
}

// The cost of searches: the length of a query, the number of results and how
// many searches of the interface run at once. A search waits shortly for its
// turn, so that the one which a reader has just dropped can end.
const (
	maxQueryRunes       = 200
	maxSearchResults    = 10
	maxParallelSearches = 4
	searchSlotWait      = 3 * time.Second
	snippetRunes        = 220
	// statusClientClosed records a search whose reader left before the answer.
	statusClientClosed = 499
)

type searchScope struct {
	scope store.SearchScope
	key   string
}

var searchScopes = []searchScope{
	{store.ScopeOperational, "scope_operational"},
	{store.ScopeResearch, "scope_research"},
	{store.ScopeArchive, "scope_archive"},
	{store.ScopeAll, "scope_all"},
}

type choice struct {
	Value, Title string
	Selected     bool
}

// searchForm is the search line of a page and its filters.
type searchForm struct {
	T      dictionary
	Query  string
	Scopes []choice
	Repos  []choice // empty with a single repository
	Limit  int
	// Panel adds the dropdown of the header. The page of results shows the
	// filters in its text instead.
	Panel bool
	// Workspaces are set where there are several. Workspace is that of the
	// page: outside of all the reader chooses one.
	Workspaces []workspace
	Workspace  *workspace
	All        bool // searches all workspaces
}

type hitView struct {
	URL, Title, Where, Section, Snippet, Label string
	Workspace                                  string // its name, if there are several
}

// searchResults is what a search shows, in the dropdown and on its page.
type searchResults struct {
	Notices []string
	Message string
	Hits    []hitView
}

// searchForm is the form for a query in the workspace of the page.
func (h *Handler) searchForm(t dictionary, q SearchQuery, ws *workspace) *searchForm {
	form := &searchForm{T: t, Query: q.Text, Limit: maxQueryRunes, Panel: true, All: q.AllWorkspaces}
	for _, s := range searchScopes {
		form.Scopes = append(form.Scopes, choice{Value: string(s.scope), Title: t[s.key], Selected: s.scope == q.Scope})
	}
	repos := h.repos()
	if list := localize(h.workspaces(), t); len(list) > 1 {
		if ws != nil && ws.unnamed {
			ws.Name = t["workspace_default"]
		}
		form.Workspaces, form.Workspace, repos = list, ws, nil
		if ws != nil {
			repos = ws.Repos
		}
	}
	if len(repos) > 1 {
		for _, r := range repos {
			form.Repos = append(form.Repos, choice{Value: r.Name, Title: r.Name, Selected: r.Name == q.Repo})
		}
	}
	return form
}

// cleanQuery drops what neither the embedder nor the database takes.
func cleanQuery(value string) string {
	value = strings.ToValidUTF8(value, " ")
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value))
}

// The strings which say why a query is not run.
const (
	badScope        = "search_bad_scope"
	badWorkspace    = "search_bad_workspace"
	chooseWorkspace = "search_choose_workspace"
)

// readQuery reads the query of a request and the workspace of its page. Neither
// an area other than the four nor a workspace is guessed: problem names what is
// wrong or missing.
func (h *Handler) readQuery(r *http.Request) (q SearchQuery, ws *workspace, problem string) {
	values := r.URL.Query()
	q = SearchQuery{Text: cleanQuery(values.Get("q")), Repo: values.Get("repo"),
		Scope: store.SearchScope(values.Get("scope")), Limit: maxSearchResults}
	if q.Scope == "" {
		q.Scope = store.ScopeOperational
	}
	if !slices.ContainsFunc(searchScopes, func(s searchScope) bool { return s.scope == q.Scope }) {
		problem = badScope
	}
	list := h.workspaces()
	if len(list) == 0 {
		return q, nil, problem
	}
	if id := values.Get("workspace"); id != "" {
		if ws = workspaceByID(list, id); ws == nil {
			return q, nil, cmp.Or(problem, badWorkspace)
		}
	}
	if values.Get("all_workspaces") == "true" {
		// The wider choice counts: the form still holds the source chosen before.
		q.AllWorkspaces, q.Repo = true, ""
		return q, ws, problem
	}
	if q.Repo != "" {
		owner := workspaceOf(list, q.Repo)
		if owner == nil || ws != nil && ws.ID != owner.ID {
			return q, ws, cmp.Or(problem, badWorkspace)
		}
		ws = owner
	}
	if ws == nil {
		if len(list) > 1 {
			return q, nil, cmp.Or(problem, chooseWorkspace)
		}
		ws = &list[0]
	}
	q.Workspace = ws.ID
	return q, ws, problem
}

// search answers one query of the interface within the bounds. Neither the
// query nor what it finds is logged.
func (h *Handler) search(w http.ResponseWriter, r *http.Request, t dictionary, q SearchQuery) (searchResults, int) {
	count := func(outcome string) { metrics.UISearches.WithLabelValues(string(q.Scope), outcome).Inc() }
	if utf8.RuneCountInString(q.Text) > maxQueryRunes {
		count("too_long")
		message := strings.ReplaceAll(t["search_too_long"], "{limit}", strconv.Itoa(maxQueryRunes))
		return searchResults{Message: message}, http.StatusBadRequest
	}
	wait, cancel := context.WithTimeout(r.Context(), searchSlotWait)
	defer cancel()
	if err := h.searches.Acquire(wait, 1); err != nil {
		if r.Context().Err() != nil {
			count("cancelled")
			return searchResults{}, statusClientClosed
		}
		count("busy")
		w.Header().Set("Retry-After", "2")
		return searchResults{Message: t["search_busy"]}, http.StatusServiceUnavailable
	}
	started := time.Now()
	answer, err := func() (SearchAnswer, error) {
		defer h.searches.Release(1)
		return h.searcher.Search(r.Context(), q)
	}()
	outcome := "ok"
	switch {
	case errors.Is(r.Context().Err(), context.Canceled):
		outcome = "cancelled"
	case err != nil:
		outcome = "failed"
	case answer.FullTextOnly:
		outcome = "full_text"
	}
	count(outcome)
	metrics.UISearchDuration.WithLabelValues(outcome).Observe(time.Since(started).Seconds())
	switch outcome {
	case "cancelled":
		return searchResults{}, statusClientClosed
	case "failed":
		// The error can quote the query or a remote address.
		slog.WarnContext(r.Context(), "web search unavailable", "scope", q.Scope)
		return searchResults{Message: t["search_failed"]}, http.StatusServiceUnavailable
	}
	results := searchResults{Notices: h.searchNotices(t, answer)}
	hits := answer.Hits[:min(len(answer.Hits), maxSearchResults)]
	if results.Hits = h.hitViews(r.Context(), t, q.Text, hits); len(results.Hits) == 0 {
		results.Message = t["search_none"]
	}
	return results, http.StatusOK
}

// searchNotices tells what MCP tells about the quality of its answer.
func (h *Handler) searchNotices(t dictionary, answer SearchAnswer) []string {
	var notices []string
	list := h.workspaces()
	for _, source := range answer.Sources {
		text := t["source_unknown"]
		if !source.LastSuccess.IsZero() {
			text = strings.ReplaceAll(t["source_stale"], "{time}", source.LastSuccess.UTC().Format(time.RFC3339))
		}
		name := source.Repo
		if ws := workspaceOf(list, name); ws != nil && len(list) > 1 {
			name = ws.Name + " · " + name
		}
		notices = append(notices, strings.ReplaceAll(text, "{repo}", name))
	}
	if answer.FullTextOnly {
		notices = append(notices, t["search_fts"])
	}
	if answer.RerankUnavailable {
		notices = append(notices, t["search_rerank"])
	}
	return notices
}

// hitViews names the found documents as the tree does and addresses them.
func (h *Handler) hitViews(ctx context.Context, t dictionary, query string, hits []SearchHit) []hitView {
	views := make([]hitView, len(hits))
	byRepo := make(map[string][]int)
	list := localize(h.workspaces(), t)
	for i, hit := range hits {
		view := hitView{URL: foundURL(hit) + wordLines(hit, query), Title: fileTitle(hit.Path), Where: hit.Repo + " · " + hit.Path,
			Label: corpusLabel(t, string(hit.Category))}
		if ws := workspaceOf(list, hit.Repo); ws != nil && len(list) > 1 {
			view.Workspace = ws.Name
		}
		if hit.Heading != "" {
			view.Section = headingLabel(hit.Heading)
		} else {
			view.Section, view.Snippet = snippet(hit.Passage, query, indexer.IsMarkdownPath(hit.Path))
		}
		views[i] = view
		byRepo[hit.Repo] = append(byRepo[hit.Repo], i)
	}
	for _, repo := range h.source.Repos() {
		found := byRepo[repo.Name]
		if len(found) == 0 {
			continue
		}
		files, err := h.source.BrowseFiles(ctx, repo.Name)
		if err != nil {
			h.warn(ctx, "web source unavailable", repo.Name, "")
			continue
		}
		documents := documentsOf(repo, files)
		b := &treeBuilder{h: h, t: t, repo: repo, documents: documents}
		var named []int
		for _, i := range found {
			if d, isFile, _ := lookup(documents, hits[i].Path); isFile {
				b.pages = append(b.pages, &node{doc: d})
				named = append(named, i)
			}
		}
		b.fillTitles(ctx)
		for n, i := range named {
			views[i].Title = b.pages[n].Title
		}
	}
	return views
}

var headingMarks = regexp.MustCompile(`(^| / )#{1,6} `)

// headingLabel shows a heading path without the marks of its levels.
func headingLabel(path string) string { return shortTitle(headingMarks.ReplaceAllString(path, "$1")) }

// snippet returns the heading which opens a passage and the text around the
// first word of the query which it holds. Both are plain text.
func snippet(passage, query string, markdownText bool) (section, excerpt string) {
	text := strings.TrimSpace(passage)
	if first, rest, _ := strings.Cut(text, "\n"); markdownText && headingMarks.MatchString(first) && strings.HasPrefix(first, "#") {
		section = shortTitle(strings.TrimSpace(strings.TrimLeft(first, "#")))
		text = rest
	}
	runes := []rune(strings.Join(strings.Fields(text), " "))
	start := 0
	if at := firstWord(runes, query); at > snippetRunes/3 {
		start = at - snippetRunes/3
	}
	end := min(start+snippetRunes, len(runes))
	excerpt = string(runes[start:end])
	if start > 0 {
		excerpt = "…" + excerpt
	}
	if end < len(runes) {
		excerpt += "…"
	}
	return section, excerpt
}

// queryWords are the words of a query which are looked for in a passage, in
// lower case.
func queryWords(query string) []string {
	words := strings.FieldsFunc(strings.Map(unicode.ToLower, query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
	// A single letter is in nearly every line, also one of two bytes.
	return slices.DeleteFunc(words, func(word string) bool { return utf8.RuneCountInString(word) < 2 })
}

// wordLines adds to the address of a passage of Markdown which of its lines hold
// words of the query. A passage can run over a heading, and this tells which
// section to open. Lines are those of squash.
func wordLines(hit SearchHit, query string) string {
	words := queryWords(query)
	if hit.Heading != "" || !isMarkdown(hit.Path) || len(words) == 0 {
		return ""
	}
	text, _ := squash(withoutFileHeader(hit.File, hit.Passage))
	first, last := -1, -1
	for n, line := range strings.Split(strings.Map(unicode.ToLower, text), "\n") {
		if slices.ContainsFunc(words, func(word string) bool { return strings.Contains(line, word) }) {
			if first < 0 {
				first = n
			}
			last = n
		}
	}
	if first < 0 {
		return ""
	}
	return "&w=" + formatRange(first, last)
}

// firstWord is the place in runes of the first word of the query in the text,
// or zero.
func firstWord(text []rune, query string) int {
	lower := strings.Map(unicode.ToLower, string(text))
	best := -1
	for _, word := range queryWords(query) {
		if i := strings.Index(lower, word); i >= 0 && (best < 0 || i < best) {
			best = i
		}
	}
	if best < 0 {
		return 0
	}
	return utf8.RuneCountInString(lower[:best])
}

// searchPage is the page of results, which needs no script.
func (h *Handler) searchPage(w http.ResponseWriter, r *http.Request) {
	q, ws, problem := h.readQuery(r)
	data := h.shell(w, r, "")
	data.enter(h.workspaces(), ws)
	data.Title, data.Heading = data.T["search_title"], data.T["search_title"]
	data.Filters = h.searchForm(data.T, q, ws)
	data.Search = h.searchForm(data.T, q, ws)
	data.Search.Panel = false
	status := http.StatusOK
	switch {
	case problem == chooseWorkspace:
		data.Message = data.T[problem]
	case problem != "":
		status, data.Message = http.StatusBadRequest, data.T[problem]
	case q.Text != "":
		results, code := h.search(w, r, data.T, q)
		if code == statusClientClosed {
			w.WriteHeader(code)
			return
		}
		data.Results, status = &results, code
	}
	h.sideTree(r, &data, q.Repo)
	h.render(w, r, status, "page", data)
}

// searchFragment is the list of the dropdown.
func (h *Handler) searchFragment(w http.ResponseWriter, r *http.Request) {
	q, _, problem := h.readQuery(r)
	if problem != "" && problem != chooseWorkspace {
		http.Error(w, "unknown search area or workspace", http.StatusBadRequest)
		return
	}
	_, t := h.language(w, r)
	var results searchResults
	status := http.StatusOK
	if problem != "" {
		results.Message = t[problem]
	} else if q.Text != "" {
		results, status = h.search(w, r, t, q)
	}
	if status == statusClientClosed {
		w.WriteHeader(status)
		return
	}
	h.render(w, r, status, "results", results)
}

// foundURL opens a hit. The address holds a digest of what was found, never its
// text: addresses can end up in the log of a proxy.
func foundURL(hit SearchHit) string {
	values := url.Values{}
	if hit.Revision != "" {
		values.Set("rev", hit.Revision)
	}
	if hit.Heading != "" {
		values.Set("by", byHeading)
		values.Set("at", digest(hit.Heading))
	} else {
		values.Set("by", byPassage)
		values.Set("at", digest(hit.Passage))
	}
	return "/ui/found/" + url.PathEscape(hit.Repo) + "/" + escapedPath(hit.Path) + "?" + values.Encode()
}
