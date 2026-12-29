// Package webui serves the read-only web interface below /ui/. Pages are
// rendered on the server from the files of the configured sources. It offers no
// way to change them, and its session cookie is scoped to the interface. Where
// personal keys are switched on, readers manage their own (profile.go).
//
// Readers sign in with the API key (login.go) or through an OpenID provider
// (oidc.go). A further method adds its routes in routes, a button to the login
// template and a binding in session.go.
package webui

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/metrics"
)

//go:embed templates/layout.html
var templateFiles embed.FS

//go:embed static/favicon.svg static/ui.css static/ui.js static/theme.js static/reader.js static/diagrams.js static/mermaid.min.js.gz
var staticFiles embed.FS

// The pages load nothing from other origins and run no inline script. Inline
// styles are refused too, except on a page with a diagram, see below, and in the
// answer for an SVG file, which brings its own and stays sandboxed.
const contentPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; " +
	"connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// A page with a diagram also allows inline styles: the diagram library writes a
// style element and style attributes into the drawing and offers no other way.
// No script runs inline or from a string, and nothing is loaded from elsewhere.
var diagramContentPolicy = strings.Replace(contentPolicy, "style-src 'self';", "style-src 'self' 'unsafe-inline';", 1)

const requestTimeout = time.Minute

// Source is what the interface reads. *indexer.Indexer implements it and
// applies the path, extension and exclusion rules of each source.
type Source interface {
	Repos() []indexer.RepoConfig
	BrowseFiles(ctx context.Context, repo string) ([]indexer.File, error)
	// FileHeads returns what it could read also when it fails.
	FileHeads(ctx context.Context, repo string, files []indexer.File, limit int) (map[string][]byte, error)
	ReadDocument(ctx context.Context, repo, name, revision string) (indexer.Document, error)
	FirstPassPending(ctx context.Context, repo string) bool
	// AssetSize and ReadAsset read the files which documents show, under the
	// same path and exclusion rules.
	AssetSize(ctx context.Context, repo, name string) (id string, size int64, err error)
	ReadAsset(ctx context.Context, repo, id string, size int64) ([]byte, error)
	// MkDocsFile finds the mkdocs.yml whose nav orders the menu. ReadAsset
	// reads it.
	MkDocsFile(ctx context.Context, repo string) (indexer.MkDocsFile, error)
}

// Options configure the interface.
type Options struct {
	Source Source
	// Searcher answers the search line. Without it there is none.
	Searcher Searcher
	// APIKey signs readers in. Without it the key form is not offered.
	APIKey string
	// OIDC signs readers in through an OpenID provider. Nil does not offer it.
	OIDC *OIDCOptions
	// Keys lets readers who signed in through OIDC manage their personal keys.
	// Nil does not offer it.
	Keys KeyManager
	// Workspaces lets accounts which may edit add workspaces. It requires Keys.
	// Nil does not offer it.
	Workspaces WorkspaceManager
	// GlobalWrites tells that every client with access may edit documents, which
	// the form for a workspace says.
	GlobalWrites bool
	// Open skips the sign-in, for an installation whose MCP endpoint is open too.
	Open bool
	// SessionKey encrypts the session cookie. Empty generates one per process.
	SessionKey string
	SessionTTL time.Duration
	// TrustedProxies may name the client of a sign-in in X-Forwarded-For.
	TrustedProxies []netip.Prefix

	now func() time.Time // tests
}

// Handler serves every path below /ui/.
type Handler struct {
	source   Source
	searcher Searcher
	searches *semaphore.Weighted // the searches running at once
	apiKey   string
	open     bool
	oidc     *oidcClient // nil when not offered
	sessions *sessions
	limiter  *loginLimiter
	keys     KeyManager    // nil when not offered
	issues   *loginLimiter // attempts to make a key, by account
	proxies  []netip.Prefix

	manager      WorkspaceManager // nil when not offered
	additions    *loginLimiter    // attempts to add a workspace, by account
	globalWrites bool
	markdown     markdownRenderer
	parses       *parses
	// passages cuts a file as indexing does. A field, for tests.
	passages func(path, content string) []string
	pictures *semaphore.Weighted // the bytes of the pictures being answered
	// labelMark stands in a kept page for the name of the section links, which
	// depends on the language of the reader. No document can guess it.
	labelMark    string
	templates    *template.Template
	dictionaries map[string]dictionary
	titles       titleCache
	mux          *http.ServeMux
	crossOrigin  *http.CrossOriginProtection
}

// New builds the handler.
func New(o Options) (*Handler, error) {
	if o.Source == nil {
		return nil, errors.New("web interface requires a source")
	}
	if o.now == nil {
		o.now = time.Now
	}
	var provider *oidcClient
	oidcRules := ""
	if o.OIDC != nil {
		var err error
		if provider, err = newOIDCClient(*o.OIDC, o.now); err != nil {
			return nil, err
		}
		oidcRules = o.OIDC.rules()
	}
	if o.Keys != nil {
		if provider == nil {
			return nil, errors.New("personal keys require the web sign-in through OIDC")
		}
		provider.owners = true
	}
	if o.Workspaces != nil && o.Keys == nil {
		o.Workspaces = nil // only an account which may have keys can add one
	}
	sessions, err := newSessions(o.SessionKey, o.APIKey, oidcRules, o.SessionTTL, o.now)
	if err != nil {
		return nil, err
	}
	dictionaries, err := loadDictionaries()
	if err != nil {
		return nil, err
	}
	templates, err := template.New("").Option("missingkey=error").ParseFS(templateFiles, "templates/layout.html")
	if err != nil {
		return nil, err
	}
	h := &Handler{
		source: o.Source, apiKey: o.APIKey, open: o.Open, oidc: provider, sessions: sessions,
		keys: o.Keys, issues: newLoginLimiter(o.now),
		manager: o.Workspaces, additions: newLoginLimiter(o.now), globalWrites: o.GlobalWrites,
		searcher: o.Searcher, searches: semaphore.NewWeighted(maxParallelSearches),
		limiter: newLoginLimiter(o.now), proxies: o.TrustedProxies, markdown: newMarkdown(), templates: templates,
		parses: newParses(), passages: indexer.SourcePassages, labelMark: rand.Text(), pictures: semaphore.NewWeighted(pictureMemory),
		dictionaries: dictionaries, mux: http.NewServeMux(), crossOrigin: http.NewCrossOriginProtection(),
	}
	if err := h.routes(); err != nil {
		return nil, err
	}
	return h, nil
}

func (h *Handler) routes() error {
	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		return err
	}
	for name, contentType := range map[string]string{
		"ui.css": "text/css", "ui.js": "text/javascript", "theme.js": "text/javascript", "diagrams.js": "text/javascript",
		"reader.js": "text/javascript",
	} {
		body, err := fs.ReadFile(static, name)
		if err != nil {
			return err
		}
		h.handle("GET /ui/static/"+name, "static", asset(body, contentType+"; charset=utf-8"))
	}
	icon, err := fs.ReadFile(static, "favicon.svg")
	if err != nil {
		return err
	}
	h.handle("GET /ui/static/favicon.svg", "static", asset(icon, "image/svg+xml"))
	diagrams, err := fs.ReadFile(static, "mermaid.min.js.gz")
	if err != nil {
		return err
	}
	h.handle("GET /ui/static/mermaid.min.js", "static", compressedAsset(diagrams, "text/javascript; charset=utf-8"))
	h.handle("POST "+languagePath, "other", h.setLanguage)
	h.handle("GET /ui/login", "login", h.loginForm)
	h.handle("POST /ui/login", "login", h.login)
	if h.oidc != nil {
		h.handle("GET "+oidcPath, "login", h.oidcStart)
		h.handle("GET "+OIDCCallbackPath, "login", h.oidcCallback)
	}
	h.handle("POST /ui/logout", "logout", h.logout)
	h.handle("GET /ui/{$}", "page", h.protected(h.start))
	h.handle("GET /ui/w/{workspace}", "page", h.protected(h.openWorkspace))
	h.handle("GET /ui/w/{workspace}/{$}", "page", h.protected(h.openWorkspace))
	h.handle("GET /ui/r/{repo}", "page", h.protected(h.repository))
	h.handle("GET /ui/r/{repo}/{path...}", "page", h.protected(h.page))
	h.handle("GET /ui/tree/{repo}/{path...}", "tree", h.fragment(h.treeLevel))
	h.handle("GET /ui/img/{repo}/{path...}", "picture", h.protected(h.picture))
	if h.searcher != nil {
		h.handle("GET /ui/search", "search", h.protected(h.searchPage))
		h.handle("GET /ui/search/results", "results", h.fragment(h.searchFragment))
		h.handle("GET /ui/found/{repo}/{path...}", "found", h.protected(h.found))
	}
	if h.keys != nil {
		h.handle("GET "+profilePath, "profile", h.protected(h.profile))
		h.handle("POST "+profilePath+"/keys", "profile", h.owned(h.forwardKeyForm))
		h.handle("POST "+keyFlowPath, "profile", h.owned(h.issueKey))
		h.handle("POST "+profilePath+"/keys/{id}/revoke", "profile", h.owned(h.revokeKey))
	}
	if h.keys != nil && h.manager != nil {
		h.handle("GET "+newWorkspacePath, "workspace", h.protected(h.newWorkspace))
		h.handle("POST "+workspaceFlowPath, "workspace", h.createWorkspace)
		h.handle("GET "+statusPrefix+"{source}", "workspace", h.protected(h.status))
	}
	h.handle("GET /ui/", "other", h.protected(h.missing))
	return nil
}

// handle counts the requests of one route.
func (h *Handler) handle(pattern, route string, next http.HandlerFunc) {
	h.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		if recorder, ok := w.(*statusRecorder); ok {
			recorder.route = route
		}
		next(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	route  string
	status int
}

// Unwrap lets a response controller reach the connection.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s *statusRecorder) WriteHeader(status int) {
	if s.status == 0 {
		s.status = status
	}
	s.ResponseWriter.WriteHeader(status)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// ServeHTTP sets the headers of every answer. Nothing below /ui/ but the static
// assets may be stored by a browser or a proxy.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Content-Security-Policy", contentPolicy)
	header.Set("X-Content-Type-Options", "nosniff")
	// Not no-referrer: that would also blank the Origin of the sign-in form.
	header.Set("Referrer-Policy", "same-origin")
	header.Set("Cross-Origin-Resource-Policy", "same-origin")
	header.Set("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()
	recorder := &statusRecorder{ResponseWriter: w, route: "other"}
	h.mux.ServeHTTP(recorder, r.WithContext(ctx))
	if recorder.status == 0 {
		recorder.status = http.StatusOK
	}
	metrics.UIRequests.WithLabelValues(recorder.route, strconv.Itoa(recorder.status)).Inc()
}

// asset serves a public file which holds no document and no setting.
func asset(body []byte, contentType string) http.HandlerFunc {
	sum := sha256.Sum256(body)
	tag := `"` + hex.EncodeToString(sum[:16]) + `"`
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", tag)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	}
}

// compressedAsset serves a public file which is kept compressed, unpacking it
// for a client which does not accept that.
func compressedAsset(body []byte, contentType string) http.HandlerFunc {
	sum := sha256.Sum256(body)
	name := hex.EncodeToString(sum[:16])
	return func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("Content-Type", contentType)
		header.Set("Cache-Control", "no-cache")
		header.Set("Vary", "Accept-Encoding")
		if acceptsGzip(r.Header.Get("Accept-Encoding")) {
			header.Set("Content-Encoding", "gzip")
			header.Set("ETag", `"`+name+`-gzip"`)
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
			return
		}
		header.Set("ETag", `"`+name+`"`)
		if r.Header.Get("If-None-Match") == `"`+name+`"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		unpacked, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			http.Error(w, "asset unavailable", http.StatusInternalServerError)
			return
		}
		_, _ = io.Copy(w, unpacked)
	}
}

func acceptsGzip(acceptEncoding string) bool {
	for _, item := range strings.Split(acceptEncoding, ",") {
		coding, params, _ := strings.Cut(item, ";")
		if strings.EqualFold(strings.TrimSpace(coding), "gzip") {
			weight := strings.ReplaceAll(params, " ", "")
			return weight != "q=0" && weight != "q=0.0"
		}
	}
	return false
}

// warn logs a failure by repository and path. Errors and document text stay
// out: they can quote remote addresses, credentials or content.
func (h *Handler) warn(ctx context.Context, message, repo, path string) {
	slog.WarnContext(ctx, message, "repo", repo, "path", path)
}
