package webui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/store"
)

type link struct {
	Title, Name, URL string
	Current, Folder  bool
	Label            string // of its collection, as in the tree
}

// contentMark stands in an executed page for its document. Only the template
// itself can write it: every value of a page is escaped.
const contentMark = "<!--content-->"

// view is the data of a page.
type view struct {
	Lang           string
	LanguageReturn string
	T              dictionary
	Title          string
	SignedIn       bool   // shows the reader and the sign-out
	User           string // how the header names the reader
	Account        bool   // links to the profile of the reader
	// OIDC is the address which starts the sign-in through a provider, empty
	// when that is not offered.
	OIDC string
	// Continue is where the browser goes on its own after the form for a key, and
	// Confirming what it says meanwhile, if not the text for keys.
	Continue   string
	Confirming string
	// AddWorkspace links the form for a workspace, empty for a reader who cannot
	// add one. NewWorkspace and Status are the pages of that form and its result,
	// and SignIn starts the sign-in which the form needs.
	AddWorkspace string
	NewWorkspace *workspaceForm
	Status       *workspaceStatus
	SignIn       string
	// Unconnected tells that no repository is connected yet.
	Unconnected bool
	// CanSignIn offers the key form of the login page.
	CanSignIn bool
	Repos     []link
	Repo      string // the shown one, empty outside of all
	Tree      []*node
	Label     string // of the collection of the page
	Crumbs    []link
	Outline   []heading
	Notices   []string
	Heading   string
	Message   string
	Listing   []link
	Home      string
	// Search is the search line of the header, nil without one. Filters and
	// Results make the page of results.
	Search  *searchForm
	Filters *searchForm
	Results *searchResults
	Profile *profile
	// Diagrams loads the script which draws them.
	Diagrams bool
	// Workspaces are set where there are several to choose from, and Workspace
	// is that of the page, nil outside of all.
	Workspaces []workspace
	Workspace  *workspace
	// Catalogue lists the workspaces in the page.
	Catalogue bool
	// Shelf names the workspace whose favourites and history the page keeps. It
	// is nil without workspaces and empty outside of all, where none are kept.
	Shelf *string
	// Reader names the session for the scripts, see sessions.reader. Address is
	// the permanent address of the shown document.
	Reader  string
	Address string
	// Lead is the level one heading which begins the document.
	Lead template.HTML
	Body template.HTML
	// content writes the document in the place of Body. It goes out as it is
	// made: a page of the largest file is many times its size, too much to hold
	// once more for every request.
	content func(io.Writer)
}

func repoURL(repo string) string { return "/ui/r/" + url.PathEscape(repo) + "/" }

func escapedPath(rel string) string {
	segments := strings.Split(rel, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/")
}

// pageURL is the permanent address of a document by its path below the
// configured path of the source.
func pageURL(repo, rel string) string { return repoURL(repo) + escapedPath(rel) }

func treeURL(repo, dir string) string {
	return "/ui/tree/" + url.PathEscape(repo) + "/" + escapedPath(dir)
}

// rootOf is the configured path of a source, which page addresses leave out.
func rootOf(repo indexer.RepoConfig) string {
	if repo.UsesSnapshot() || repo.Path == "." {
		return ""
	}
	return repo.Path
}

func (h *Handler) language(w http.ResponseWriter, r *http.Request) (string, dictionary) {
	lang := language(r.Header.Get("Accept-Language"))
	if c, err := r.Cookie(languageCookie); err == nil && h.dictionaries[c.Value] != nil {
		lang = c.Value
	}
	w.Header().Set("Content-Language", lang)
	w.Header().Add("Vary", "Accept-Language, Cookie")
	return lang, h.dictionaries[lang]
}

func (h *Handler) view(lang string, t dictionary, title string) view {
	return view{Lang: lang, T: t, Title: title}
}

// shell is a page with the header of a signed-in reader.
func (h *Handler) shell(w http.ResponseWriter, r *http.Request, current string) view {
	lang, t := h.language(w, r)
	data := h.view(lang, t, "")
	data.SignedIn, data.Reader = !h.open, h.sessions.reader(r)
	if current, ok, _ := h.sessions.read(r); ok {
		data.User = current.User
		data.Account = h.keys != nil && current.Method == methodOIDC
		if data.User == "" {
			data.User = t[map[string]string{methodAPIKey: "user_api_key", methodOIDC: "user_oidc"}[current.Method]]
		}
	}
	if session, ok, _ := h.sessions.read(r); ok && h.creator(session) {
		data.AddWorkspace = newWorkspacePath
	}
	list := h.workspaces()
	data.enter(list, workspaceOf(list, current))
	if h.searcher != nil {
		data.Search = h.searchForm(t, SearchQuery{Scope: store.ScopeOperational}, data.Workspace)
	}
	// Several workspaces show their sources in the tree.
	if repos := h.repos(); len(repos) > 1 && len(list) < 2 {
		for _, repo := range repos {
			if repo.Name == current {
				data.Repo = current
			}
			data.Repos = append(data.Repos, link{Name: repo.Name, URL: repoURL(repo.Name), Current: repo.Name == current})
		}
	}
	return data
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, status int, name string, data any) {
	var content func(io.Writer)
	if page, ok := data.(view); ok {
		switch {
		case page.Profile != nil && page.Profile.NewKey != "":
			// The token can only be read on this response.
		case status == http.StatusNotFound:
			page.LanguageReturn = "/ui/"
		case page.Profile != nil && r.URL.Path != profilePath:
			page.LanguageReturn = profilePath
		case page.NewWorkspace != nil && r.URL.Path != newWorkspacePath:
			page.LanguageReturn = newWorkspacePath
		default:
			page.LanguageReturn = languageReturn(r.URL.RequestURI())
		}
		if page.content != nil {
			content, page.Body = page.content, template.HTML(contentMark)
		}
		data = page
	}
	var out bytes.Buffer
	if err := h.templates.ExecuteTemplate(&out, name, data); err != nil {
		metrics.UIRenderErrors.WithLabelValues("").Inc()
		// A template error can quote the value it failed on.
		slog.ErrorContext(r.Context(), "web template failed", "template", name)
		http.Error(w, "page unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if content == nil {
		_, _ = w.Write(out.Bytes())
		return
	}
	before, after, _ := bytes.Cut(out.Bytes(), []byte(contentMark))
	_, _ = w.Write(before)
	content(w)
	_, _ = w.Write(after)
}

// message shows a page which is about the state of a source and has no tree.
func (h *Handler) message(w http.ResponseWriter, r *http.Request, data view, status int, state string) {
	data.Title, data.Heading, data.Message = data.T[state+"_title"], data.T[state+"_title"], data.T[state+"_text"]
	h.render(w, r, status, "page", data)
}

// documentsOf keeps the files below the configured path, by their page path.
func documentsOf(repo indexer.RepoConfig, files []indexer.File) []document {
	root := rootOf(repo)
	documents := make([]document, 0, len(files))
	for _, file := range files {
		rel, under := file.Path, true
		if root != "" {
			rel, under = strings.CutPrefix(file.Path, root+"/")
		}
		if under {
			documents = append(documents, document{rel: rel, file: file})
		}
	}
	return documents
}

// load prepares the page of a source: its documents or the page which says why
// there are none.
func (h *Handler) load(w http.ResponseWriter, r *http.Request, repo indexer.RepoConfig) (view, []document, bool) {
	data := h.shell(w, r, repo.Name)
	// A source without a page to show does not hide the others.
	data.Tree = h.rootsOf(repo.Name, "", nil)
	if h.source.FirstPassPending(r.Context(), repo.Name) {
		h.message(w, r, data, http.StatusOK, "indexing")
		return data, nil, false
	}
	files, err := h.source.BrowseFiles(r.Context(), repo.Name)
	if err != nil {
		h.warn(r.Context(), "web source unavailable", repo.Name, "")
		h.message(w, r, data, http.StatusServiceUnavailable, "unavailable")
		return data, nil, false
	}
	documents := documentsOf(repo, files)
	if len(documents) == 0 {
		h.message(w, r, data, http.StatusOK, "empty")
		return data, nil, false
	}
	return data, documents, true
}

func (h *Handler) find(name string) (indexer.RepoConfig, bool) {
	for _, repo := range h.source.Repos() {
		if repo.Name == name {
			return repo, true
		}
	}
	return indexer.RepoConfig{}, false
}

// start offers the workspaces if there are several, and otherwise opens the
// first repository.
func (h *Handler) start(w http.ResponseWriter, r *http.Request) {
	if len(h.workspaces()) > 1 {
		h.catalogue(w, r)
		return
	}
	repos := h.repos()
	if len(repos) == 0 && h.manager != nil {
		// A source may have been connected on another replica a moment ago.
		if err := h.manager.Refresh(r.Context()); err == nil {
			repos = h.repos()
		}
	}
	if len(repos) == 0 {
		data := h.shell(w, r, "")
		if h.manager == nil {
			h.message(w, r, data, http.StatusOK, "empty")
			return
		}
		data.Unconnected = true
		h.message(w, r, data, http.StatusOK, "connect")
		return
	}
	h.openRepository(w, r, repos[0])
}

// findKnown is find which asks the catalog once before it gives up.
func (h *Handler) findKnown(r *http.Request, name string) (indexer.RepoConfig, bool) {
	repo, ok := h.find(name)
	if !ok && h.manager != nil && h.manager.Refresh(r.Context()) == nil {
		repo, ok = h.find(name)
	}
	return repo, ok
}

func (h *Handler) repository(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.findKnown(r, r.PathValue("repo"))
	if !ok {
		h.missing(w, r)
		return
	}
	http.Redirect(w, r, repoURL(repo.Name), http.StatusSeeOther)
}

// openRepository redirects to the page which introduces a repository: its index.md or
// README.md, otherwise the first page of the tree.
func (h *Handler) openRepository(w http.ResponseWriter, r *http.Request, repo indexer.RepoConfig) {
	_, documents, ok := h.load(w, r, repo)
	if !ok {
		return
	}
	page, found := indexPage(documents, "")
	if !found {
		if menu := h.menuOf(r.Context(), repo, documents); menu != nil {
			page = menu.first
		} else {
			page, _ = firstPage(documents, "")
		}
	}
	http.Redirect(w, r, pageURL(repo.Name, page.rel), http.StatusSeeOther)
}

// cleanPath accepts the canonical form of a path below a source only.
func cleanPath(rel string) bool {
	return rel == "" || rel == path.Clean(rel) && rel != "." && rel != ".." &&
		!strings.HasPrefix(rel, "../") && !strings.HasPrefix(rel, "/") && !strings.ContainsRune(rel, 0)
}

func lookup(documents []document, rel string) (found document, isFile, isFolder bool) {
	for _, d := range documents {
		if d.rel == rel {
			found, isFile = d, true
		} else if rel == "" || strings.HasPrefix(d.rel, rel+"/") {
			isFolder = true
		}
	}
	return found, isFile, isFolder
}

// folderNames are the folders of a source which are named like an attachment.
// Only they change how the links of an unchanged document are written, so their
// digest is a part of the key of its parse. It is empty without such folders.
type folderNames struct {
	names  map[string]bool
	digest string
}

func attachmentFolders(documents []document) folderNames {
	var found folderNames
	last := ""
	for _, d := range documents {
		dir := path.Dir(d.rel)
		if dir == last {
			continue
		}
		last = dir
		for ; dir != "." && dir != "/"; dir = path.Dir(dir) {
			if attachmentName(dir) {
				if found.names == nil {
					found.names = make(map[string]bool)
				}
				found.names[dir] = true
			}
		}
	}
	if len(found.names) > 0 {
		// No path of Git holds a zero byte.
		found.digest = digest(strings.Join(slices.Sorted(maps.Keys(found.names)), "\x00"))
	}
	return found
}

func (h *Handler) page(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.findKnown(r, r.PathValue("repo"))
	if !ok {
		h.missing(w, r)
		return
	}
	rel := r.PathValue("path")
	folder := rel == "" || strings.HasSuffix(rel, "/")
	rel = strings.TrimSuffix(rel, "/")
	if rel == "" && folder {
		h.openRepository(w, r, repo)
		return
	}
	data, documents, ok := h.load(w, r, repo)
	if !ok {
		return
	}
	if !cleanPath(rel) {
		h.notFound(w, r, data, repo, documents)
		return
	}
	found, isFile, isFolder := lookup(documents, rel)
	switch {
	case folder && isFolder:
		if index, ok := indexPage(documents, rel); ok {
			http.Redirect(w, r, pageURL(repo.Name, index.rel), http.StatusSeeOther)
			return
		}
		h.folder(w, r, data, repo, documents, rel)
	case !folder && isFile:
		h.document(w, r, data, repo, documents, found)
	case !folder && isFolder:
		http.Redirect(w, r, pageURL(repo.Name, rel)+"/", http.StatusSeeOther)
	default:
		h.notFound(w, r, data, repo, documents)
	}
}

// tree builds the navigation with the way to current open.
func (h *Handler) tree(r *http.Request, t dictionary, repo indexer.RepoConfig, documents []document, current string) []*node {
	b := &treeBuilder{h: h, t: t, repo: repo, documents: documents, current: current,
		menu: h.menuOf(r.Context(), repo, documents)}
	nodes := b.root()
	b.fillTitles(r.Context())
	if sources := h.rootsOf(repo.Name, repo.Name, nodes); sources != nil {
		return sources
	}
	return nodes
}

// crumbs lead to a page: from its workspace, if there are several, through its
// source, unless that is the only one of the workspace.
func crumbs(ws *workspace, repo indexer.RepoConfig, rel string) []link {
	var out []link
	if ws != nil {
		out = append(out, link{Title: ws.Name, URL: ws.URL()})
	}
	if ws == nil || len(ws.Repos) > 1 {
		out = append(out, link{Title: repo.Name, URL: repoURL(repo.Name)})
	}
	segments := strings.Split(rel, "/")
	for i, segment := range segments[:len(segments)-1] {
		out = append(out, link{Title: shortTitle(segment), URL: pageURL(repo.Name, strings.Join(segments[:i+1], "/")) + "/"})
	}
	return out
}

func (h *Handler) notFound(w http.ResponseWriter, r *http.Request, data view, repo indexer.RepoConfig, documents []document) {
	data.Title, data.Heading, data.Message = data.T["not_found_title"], data.T["not_found_title"], data.T["not_found_text"]
	data.Tree, data.Home = h.tree(r, data.T, repo, documents, ""), repoURL(repo.Name)
	h.render(w, r, http.StatusNotFound, "page", data)
}

// missing answers an address which belongs to no repository, with the
// navigation of the first one or the list of workspaces.
func (h *Handler) missing(w http.ResponseWriter, r *http.Request) {
	data := h.shell(w, r, "")
	data.Title, data.Heading, data.Message = data.T["not_found_title"], data.T["not_found_title"], data.T["not_found_text"]
	data.Home = "/ui/"
	h.sideTree(r, &data, "")
	h.render(w, r, http.StatusNotFound, "page", data)
}

// sideTree adds the navigation of the named repository, or else of the first,
// to a page which shows no document. Among several workspaces it is that of the
// page, or the list of them outside of all. A name from another workspace counts
// as none: the page must not show the tree of another client.
func (h *Handler) sideTree(r *http.Request, data *view, name string) {
	repos := h.repos()
	if len(data.Workspaces) > 0 {
		if data.Workspace == nil {
			for _, ws := range data.Workspaces {
				data.Tree = append(data.Tree, &node{Title: ws.Name, URL: ws.URL()})
			}
			return
		}
		repos = data.Workspace.Repos
	}
	if len(repos) == 0 {
		return
	}
	named := slices.IndexFunc(repos, func(r indexer.RepoConfig) bool { return r.Name == name })
	if data.Workspace != nil {
		if data.Tree = h.rootsOf(repos[0].Name, "", nil); data.Tree != nil && named < 0 {
			return
		}
	}
	repo := repos[max(named, 0)]
	if h.source.FirstPassPending(r.Context(), repo.Name) {
		return
	}
	if files, err := h.source.BrowseFiles(r.Context(), repo.Name); err == nil {
		data.Tree = h.tree(r, data.T, repo, documentsOf(repo, files), "")
	}
}

// folder lists a folder which has no page of its own.
func (h *Handler) folder(w http.ResponseWriter, r *http.Request, data view, repo indexer.RepoConfig, documents []document, rel string) {
	listing := &treeBuilder{h: h, t: data.T, repo: repo, documents: documents}
	entries := listing.build(rel)
	listing.fillTitles(r.Context())
	for _, n := range entries {
		data.Listing = append(data.Listing, link{Title: n.Title, URL: n.URL, Folder: n.Folder, Label: n.Label})
	}
	data.Title, data.Heading = shortTitle(path.Base(rel)), path.Base(rel)
	data.Crumbs = append(crumbs(data.Workspace, repo, rel), link{Title: data.Title})
	data.Label = listing.folderLabel(rel)
	data.Tree = h.tree(r, data.T, repo, documents, rel)
	h.render(w, r, http.StatusOK, "page", data)
}

func (h *Handler) document(w http.ResponseWriter, r *http.Request, data view, repo indexer.RepoConfig, documents []document, found document) {
	doc, err := h.source.ReadDocument(r.Context(), repo.Name, found.file.Path, "")
	if errors.Is(err, indexer.ErrDocumentNotFound) {
		// It went after the listing.
		documents = slices.DeleteFunc(documents, func(d document) bool { return d.rel == found.rel })
		h.notFound(w, r, data, repo, documents)
		return
	}
	if err != nil {
		h.warn(r.Context(), "web document unavailable", repo.Name, found.file.Path)
		h.message(w, r, data, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if doc.Truncated {
		data.Notices = append(data.Notices, data.T["truncated"])
	}
	title, heading, status := fileTitle(found.rel), fileHeading(found.rel), http.StatusOK
	switch {
	case isMarkdown(found.rel):
		wait, cancel := context.WithTimeout(r.Context(), parseWait)
		page, err := h.parse(wait, repo, attachmentFolders(documents), found.file.Path, doc.Content)
		cancel()
		if err != nil {
			// The formatting is queued behind others or takes long.
			w.Header().Set("Retry-After", "10")
			h.warn(r.Context(), "web page formatting busy", repo.Name, found.file.Path)
			status, data.Heading, data.Message = http.StatusServiceUnavailable, data.T["busy_title"], data.T["busy_text"]
			break
		}
		if page.err != nil {
			metrics.UIRenderErrors.WithLabelValues(repo.Name).Inc()
			h.warn(r.Context(), "web page render failed", repo.Name, found.file.Path)
			data.Notices = append(data.Notices, data.T["render_failed"])
			data.Heading, data.content = heading, preformatted(doc.Content)
			break
		}
		lead, rest := leadingTitle(page.body)
		var title1 strings.Builder
		h.formatted(lead, data.T["section_link"])(&title1)
		data.Lead, data.content = template.HTML(title1.String()), h.formatted(rest, data.T["section_link"])
		if page.diagrams {
			data.Diagrams = true
			w.Header().Set("Content-Security-Policy", diagramContentPolicy)
		}
		if page.title != "" {
			title = page.title
		} else {
			data.Heading = heading
		}
		data.Outline = outline(page.headings)
	case bytes.IndexByte(doc.Content, 0) >= 0 || !utf8.Valid(doc.Content) && !doc.Truncated:
		data.Heading, data.Message = heading, data.T["binary"]
	default:
		data.Heading, data.content = heading, preformatted(doc.Content)
	}
	data.Title = title
	data.Address = pageURL(repo.Name, found.rel)
	data.Crumbs = append(crumbs(data.Workspace, repo, found.rel), link{Title: title, URL: pageURL(repo.Name, found.rel)})
	data.Label = corpusLabel(data.T, corpusOf(repo, found.file.Path))
	data.Tree = h.tree(r, data.T, repo, documents, found.rel)
	h.render(w, r, status, "page", data)
}

// parse returns the formatted form of a Markdown document, or an error if the
// request ends before it is there.
func (h *Handler) parse(ctx context.Context, repo indexer.RepoConfig, folders folderNames, filePath string, content []byte) (*parsed, error) {
	key := parseKey{repo: repo.Name, path: filePath, content: sha256.Sum256(content), folders: folders.digest}
	return h.parses.get(ctx, key, func() *parsed {
		dir := path.Dir(filePath)
		if dir == "." {
			dir = ""
		}
		var image func(string) string
		if !repo.UsesSnapshot() {
			image = func(rel string) string { return pictureURL(repo.Name, rel) }
		}
		rc := &renderContext{anchorLabel: h.labelMark, links: linker{
			dir: dir, root: rootOf(repo), client: clientRoot(repo), image: image, extensions: repo.Extensions, folders: folders.names,
			page: func(rel string, folder bool) string {
				if folder && rel != "" {
					return pageURL(repo.Name, rel) + "/"
				}
				return pageURL(repo.Name, rel)
			},
		}}
		body, err := h.markdown.render(content, rc)
		if err != nil {
			return &parsed{err: err}
		}
		return &parsed{body: body, title: pageTitle(rc.headings), headings: rc.headings, diagrams: rc.diagrams}
	})
}

// formatted writes a kept page with the name of its section links. It is safe
// to send as it is: goldmark escapes text, drops raw HTML, and the transformer
// has rewritten or removed every link and picture address.
func (h *Handler) formatted(body []byte, sectionLink string) func(io.Writer) {
	mark, label := []byte(h.labelMark), []byte(template.HTMLEscapeString(sectionLink))
	return func(w io.Writer) {
		rest := body
		for {
			before, after, found := bytes.Cut(rest, mark)
			_, _ = w.Write(before)
			if !found {
				return
			}
			_, _ = w.Write(label)
			rest = after
		}
	}
}

// leadingTitle splits a formatted page after the level one heading which it
// begins with, if it does. Former names of the section can stand before it.
// Text cannot hold the end tag: it is escaped.
func leadingTitle(body []byte) (title, rest []byte) {
	const alias, end = `<div class="alias" `, "</h1>\n"
	at := 0
	for bytes.HasPrefix(body[at:], []byte(alias)) {
		line := bytes.IndexByte(body[at:], '\n')
		if line < 0 {
			return nil, body
		}
		at += line + 1
	}
	if bytes.HasPrefix(body[at:], []byte("<h1 ")) {
		if length := bytes.Index(body[at:], []byte(end)); length >= 0 {
			at += length + len(end)
			return body[:at], body[at:]
		}
	}
	return nil, body
}

// preformatted writes a file as source text.
func preformatted(content []byte) func(io.Writer) {
	return func(w io.Writer) {
		_, _ = io.WriteString(w, "<pre><code>")
		template.HTMLEscape(w, content)
		_, _ = io.WriteString(w, "</code></pre>")
	}
}

// outline lists the sections below the title of a page, with long names cut:
// every entry is written twice.
func outline(headings []heading) []heading {
	out := make([]heading, 0, len(headings))
	titled := false
	for _, h := range headings {
		if h.Level == 1 && !titled {
			titled = true
			continue
		}
		h.Text = shortTitle(h.Text)
		out = append(out, h)
	}
	return out
}

// treeLevel is the part of the tree which a reader opens: a source of a
// workspace, a folder, a section of the nav or a folder of the documents which
// the nav does not name.
func (h *Handler) treeLevel(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.find(r.PathValue("repo"))
	rel := r.PathValue("path")
	query := r.URL.Query()
	pending := ok && h.source.FirstPassPending(r.Context(), repo.Name)
	if pending && rel == "" && query.Has("root") {
		_, t := h.language(w, r)
		h.render(w, r, http.StatusOK, "tree-note", t["indexing_title"])
		return
	}
	if !ok || !cleanPath(rel) || pending {
		http.NotFound(w, r)
		return
	}
	files, err := h.source.BrowseFiles(r.Context(), repo.Name)
	if err != nil {
		h.warn(r.Context(), "web source unavailable", repo.Name, "")
		http.Error(w, "source unavailable", http.StatusServiceUnavailable)
		return
	}
	documents := documentsOf(repo, files)
	_, t := h.language(w, r)
	b := &treeBuilder{h: h, t: t, repo: repo, documents: documents}
	var nodes []*node
	switch {
	case rel == "" && query.Has("root"):
		if len(documents) == 0 {
			h.render(w, r, http.StatusOK, "tree-note", t["empty_title"])
			return
		}
		b.menu = h.menuOf(r.Context(), repo, documents)
		nodes = b.root()
	case query.Has("nav"), query.Has("other"):
		// The page which asks was made with a menu which may have changed
		// since: it then loads itself again.
		b.menu = h.menuOf(r.Context(), repo, documents)
		if b.menu == nil || query.Has("nav") && query.Get("nav") != b.menu.id || query.Has("other") && len(b.menu.rest) == 0 {
			http.Error(w, "menu changed", http.StatusConflict)
			return
		}
		if query.Has("other") {
			if _, _, isFolder := lookup(b.menu.rest, rel); !isFolder {
				http.NotFound(w, r)
				return
			}
			nodes = b.others(rel)
			break
		}
		place := query.Get("at")
		at := places(place)
		section, found := b.menu.section(at)
		if !found {
			// A section whose pages have gone since the page was made.
			if b.menu.hasSection(at) {
				http.Error(w, "menu changed", http.StatusConflict)
				return
			}
			http.NotFound(w, r)
			return
		}
		nodes = b.entries(section.children, place+".")
	default:
		if _, _, isFolder := lookup(documents, rel); !isFolder {
			http.NotFound(w, r)
			return
		}
		nodes = b.build(rel)
	}
	b.fillTitles(r.Context())
	h.render(w, r, http.StatusOK, "nodes", nodes)
}

// places reads the place of a section of the nav, such as "2.0.1". A malformed
// one gives no place, which names no section.
func places(value string) []int {
	parts := strings.SplitN(value, ".", maxNavDepth+1)
	out := make([]int, 0, len(parts))
	for _, part := range parts {
		index, err := strconv.Atoi(part)
		if err != nil {
			return nil
		}
		out = append(out, index)
	}
	return out
}
