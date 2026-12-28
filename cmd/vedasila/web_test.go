package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/auth"
	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/store"
)

const webKey = "synthetic-web-test-key-0123456789"

// The web interface over a real clone and the real MCP routes.
func TestWebInterface(t *testing.T) {
	tmp := t.TempDir()
	work := filepath.Join(tmp, "work")
	t.Setenv("HOME", tmp)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CACHE_DIR", filepath.Join(tmp, "clones"))
	t.Setenv("GIT_FIXTURE", work)
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	if err := os.WriteFile(filepath.Join(tmp, "ssh"), []byte("#!/bin/sh\nexec git-upload-pack \"$GIT_FIXTURE\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tmp+string(os.PathListSeparator)+os.Getenv("PATH"))
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = work
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func() {
		t.Helper()
		git("add", "-A")
		git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.org", "commit", "-qm", "change")
	}
	if err := os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	git("init", "-q", "--initial-branch=main")
	write("docs/index.md", "# Manual\n\n[hidden](private/hidden.md) [link](link.md)\n")
	write("docs/guides/gauge.md", "# Gauge\n\nSeven divisions.\n")
	write("docs/private/hidden.md", "# Hidden\n\nexcluded-marker\n")
	write("outside.md", "# Outside\n\noutside-marker\n")
	if err := os.Symlink("../outside.md", filepath.Join(work, "docs/link.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("private", filepath.Join(work, "docs/linked")); err != nil {
		t.Fatal(err)
	}
	commit()
	// A submodule is an entry which names a commit.
	git("update-index", "--add", "--cacheinfo", "160000,"+git("rev-parse", "HEAD")+",docs/module.md")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.org", "commit", "-qm", "submodule")

	embedding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input []string `json:"inputs"`
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			http.Error(w, "invalid input", http.StatusBadRequest)
			return
		}
		vectors := make([][]float32, len(request.Input))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		_ = json.NewEncoder(w).Encode(vectors)
	}))
	defer embedding.Close()
	repo := indexer.RepoConfig{Name: "manual", SourceType: "git", URL: "ssh://git@fixture.example/repo", Branch: "main",
		Path: "docs", Extensions: []string{".md"}, Exclude: []string{"docs/private"}}
	idx := indexer.New(embedder.New(embedder.Options{Backend: embedder.BackendTEI, BaseURL: embedding.URL}), store.NewMemoryStore(), []indexer.RepoConfig{repo})

	mux := http.NewServeMux()
	authenticator, err := auth.New(t.Context(), auth.Config{LegacyAPIKey: webKey})
	if err != nil {
		t.Fatal(err)
	}
	mcpCalls := 0
	registerMCPRoutes(mux, authenticator, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { mcpCalls++ }))
	if err := registerWeb(mux, config.Config{Web: true, APIKey: webKey}, authenticator, idx, nil, nil); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mux)
	defer server.Close()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	answer := func(res *http.Response, err error) (int, string, string) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, string(body), res.Request.URL.Path
	}
	get := func(path string) (int, string, string) { t.Helper(); return answer(client.Get(server.URL + path)) }

	code, body, at := get("/ui/")
	if code != 200 || at != "/ui/login" || !strings.Contains(body, `type="password"`) || strings.Contains(body, "Manual") {
		t.Fatalf("without a session: %d %s", code, at)
	}
	code, body, at = answer(client.PostForm(server.URL+"/ui/login?next=%2Fui%2Fr%2Fmanual%2Findex.md", url.Values{"key": {webKey}}))
	if code != 200 || at != "/ui/r/manual/index.md" || !strings.Contains(body, "Indexing is in progress") {
		t.Fatalf("before the first indexing: %d %s %s", code, at, body)
	}

	if res := idx.IndexRepo(t.Context(), repo, false); res.Err != nil {
		t.Fatalf("index: %+v", res)
	}
	code, body, at = get("/ui/")
	if code != 200 || at != "/ui/r/manual/index.md" || !strings.Contains(body, `<h1 id="manual">Manual`) {
		t.Fatalf("start page: %d %s %s", code, at, body)
	}
	for _, name := range []string{"Hidden", "Outside", "private", "linked", "module", `<a href="/ui/r/manual/link.md">link</a></li>`} {
		if strings.Contains(body[strings.Index(body, "<nav"):strings.Index(body, "</nav>")], name) {
			t.Errorf("the tree shows %q", name)
		}
	}
	for _, path := range []string{"private/hidden.md", "private/", "link.md", "linked", "linked/hidden.md", "module.md", "%2e%2e/outside.md", "..%2foutside.md", "guides%2f..%2f..%2foutside.md"} {
		code, body, at := get("/ui/r/manual/" + path)
		if code != 404 || strings.Contains(body, "-marker") {
			t.Errorf("%s: %d %s", path, code, at)
		}
	}
	if code, body, _ := get("/ui/tree/manual/guides"); code != 200 || !strings.Contains(body, ">Gauge</a>") {
		t.Errorf("folder: %d %s", code, body)
	}
	for _, dir := range []string{"private", "linked", "module.md"} {
		if code, _, _ := get("/ui/tree/manual/" + dir); code != 404 {
			t.Errorf("folder %s: %d", dir, code)
		}
	}

	// A new commit shows after the next poll, with the new title.
	write("docs/guides/gauge.md", "# Cobalt gauge\n\nNine divisions.\n")
	commit()
	if res := idx.IndexRepo(t.Context(), repo, false); res.Err != nil {
		t.Fatalf("reindex: %+v", res)
	}
	code, body, _ = get("/ui/r/manual/guides/gauge.md")
	if code != 200 || !strings.Contains(body, "Nine divisions.") || !strings.Contains(body, `aria-current="page">Cobalt gauge</a>`) {
		t.Errorf("after a commit: %d %s", code, body)
	}

	// The session is for the interface only, even where a client sends it on.
	session := jar.Cookies(mustURL(t, server.URL+"/ui/"))
	if len(session) != 1 || len(jar.Cookies(mustURL(t, server.URL+"/mcp"))) != 0 {
		t.Fatalf("cookie scope: %v", session)
	}
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		r, err := http.NewRequest(method, server.URL+"/mcp", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		r.AddCookie(session[0])
		if code, _, _ := answer(http.DefaultClient.Do(r)); code != 401 {
			t.Errorf("%s /mcp with the cookie: %d", method, code)
		}
	}
	if mcpCalls != 0 {
		t.Errorf("%d MCP requests passed", mcpCalls)
	}
	head := git("rev-parse", "HEAD")
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		r, err := http.NewRequest(method, server.URL+"/ui/r/manual/index.md", strings.NewReader("content=changed"))
		if err != nil {
			t.Fatal(err)
		}
		r.AddCookie(session[0])
		if code, _, _ := answer(http.DefaultClient.Do(r)); code != 404 && code != 405 {
			t.Errorf("%s of a page: %d", method, code)
		}
	}
	if git("rev-parse", "HEAD") != head {
		t.Error("the branch moved")
	}

	code, _, at = answer(client.Post(server.URL+"/ui/logout", "application/x-www-form-urlencoded", nil))
	if code != 200 || at != "/ui/login" || len(jar.Cookies(mustURL(t, server.URL+"/ui/"))) != 0 {
		t.Errorf("sign-out: %d %s", code, at)
	}
	if _, _, at := get("/ui/r/manual/index.md"); at != "/ui/login" {
		t.Errorf("after sign-out: %s", at)
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// The interface asks for a sign-in exactly when /mcp does.
func TestWebInterfaceFollowsMCPAccess(t *testing.T) {
	idx := indexer.New(nil, store.NewMemoryStore(), nil)
	for _, tc := range []struct {
		cfg  config.Config
		open bool
	}{
		{config.Config{AuthDisabled: true}, true},
		{config.Config{AuthDisabled: true, APIKey: webKey}, false},
		{config.Config{AuthDisabled: true, OAuthEnabled: true}, false},
		{config.Config{APIKey: webKey}, false},
		{config.Config{OAuthEnabled: true}, false},
	} {
		mux := http.NewServeMux()
		if err := registerWeb(mux, tc.cfg, nil, idx, nil, nil); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui/", nil))
		if open := w.Code == http.StatusOK; open != tc.open {
			t.Errorf("%+v: %d", tc.cfg, w.Code)
		}
	}
}

// webReader drives the interface as a peer with a given address.
func webReader(t *testing.T, mux *http.ServeMux) func(key, peer string, forwarded ...string) int {
	return func(key, peer string, forwarded ...string) int {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/ui/login", strings.NewReader(url.Values{"key": {key}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Host, r.RemoteAddr = "127.0.0.1:8000", peer
		for _, value := range forwarded {
			r.Header.Add("X-Forwarded-For", value)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code
	}
}

func loadWebConfig(t *testing.T, proxies string) (config.Config, error) {
	t.Helper()
	for key, value := range map[string]string{
		"MCP_API_KEY": webKey, "OLLAMA_URL": "http://embedder.example.org", "OLLAMA_MODEL": "model",
		"REPOS_CONFIG": "[]", "VEDASILA_WEB": "true", "VEDASILA_WEB_TRUSTED_PROXIES": proxies,
	} {
		t.Setenv(key, value)
	}
	return config.Load()
}

// The limit of failed sign-ins follows the reader through a trusted proxy and
// nobody else's word.
func TestWebSignInLimitBehindProxy(t *testing.T) {
	const burst = 10
	for _, tc := range []struct {
		name, proxies string
		// Two requests: the one which guesses and the one which then signs in.
		guessPeer, guessFor, peer, forwarded string
		want                                 int
	}{
		{"two readers behind one proxy", "192.0.2.0/24", "192.0.2.10:1", "198.51.100.1", "192.0.2.10:2", "198.51.100.2", 303},
		{"the same reader behind the proxy", "192.0.2.0/24", "192.0.2.10:1", "198.51.100.1", "192.0.2.11:2", "198.51.100.1", 429},
		{"rightmost untrusted address", "192.0.2.0/24, 203.0.113.0/24", "192.0.2.10:1", "198.51.100.1, 203.0.113.5", "192.0.2.10:2", "198.51.100.2, 198.51.100.1", 429},
		{"a forged entry on the left", "192.0.2.0/24", "192.0.2.10:1", "198.51.100.1", "192.0.2.10:2", "198.51.100.9, 198.51.100.1", 429},
		{"IPv6 proxy and reader", "2001:db8:1::/64", "[2001:db8:1::1]:1", "2001:db8:2::1", "[2001:db8:1::1]:2", "2001:db8:3::1", 303},
		{"header from an untrusted peer", "192.0.2.0/24", "198.51.100.1:1", "198.51.100.7", "198.51.100.1:2", "198.51.100.8", 429},
		{"no proxy configured", "", "192.0.2.10:1", "198.51.100.1", "192.0.2.10:2", "198.51.100.2", 429},
	} {
		cfg, err := loadWebConfig(t, tc.proxies)
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		if err := registerWeb(mux, cfg, nil, indexer.New(nil, store.NewMemoryStore(), nil), nil, nil); err != nil {
			t.Fatal(err)
		}
		signIn := webReader(t, mux)
		for range burst {
			if code := signIn("guess", tc.guessPeer, tc.guessFor); code != 401 {
				t.Fatalf("%s: guess %d", tc.name, code)
			}
		}
		if code := signIn(webKey, tc.peer, tc.forwarded); code != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, code, tc.want)
		}
	}
	for _, bad := range []string{"proxy.example.org", "192.0.2.1", "192.0.2.0/33", "192.0.2.0/24,,x"} {
		if _, err := loadWebConfig(t, bad); err == nil || !strings.Contains(err.Error(), "VEDASILA_WEB_TRUSTED_PROXIES") {
			t.Errorf("accepted %q: %v", bad, err)
		}
	}
}

// staleListing lists a file which is gone by the time it is read.
type staleListing struct{ *indexer.Indexer }

func (s staleListing) BrowseFiles(ctx context.Context, repo string) ([]indexer.File, error) {
	files, err := s.Indexer.BrowseFiles(ctx, repo)
	if len(files) > 0 {
		files = append(files, indexer.File{Path: "gone.md", ID: strings.Repeat("0", 40)})
	}
	return files, err
}

// What the interface says about real repositories which give it nothing.
func TestWebInterfaceRepositoryStates(t *testing.T) {
	tmp := t.TempDir()
	work, bare := filepath.Join(tmp, "work"), filepath.Join(tmp, "bare")
	t.Setenv("HOME", tmp)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CACHE_DIR", filepath.Join(tmp, "clones"))
	t.Setenv("GIT_FIXTURE", bare)
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	if err := os.WriteFile(filepath.Join(tmp, "ssh"), []byte("#!/bin/sh\nexec git-upload-pack \"$GIT_FIXTURE\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tmp+string(os.PathListSeparator)+os.Getenv("PATH"))
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", args[0], err, out)
		}
	}
	git("init", "-q", "--bare", "--initial-branch=main", bare)
	git("init", "-q", "--initial-branch=main", work)

	repo := indexer.RepoConfig{Name: "manual", SourceType: "git", URL: "ssh://git@fixture.example/repo", Branch: "main"}
	missing := repo
	missing.Name, missing.Path, missing.URL = "lost", "docs", "ssh://git@fixture.example/lost"
	idx := indexer.New(nil, store.NewMemoryStore(), []indexer.RepoConfig{repo, missing})
	mux := http.NewServeMux()
	if err := registerWeb(mux, config.Config{Web: true, AuthDisabled: true}, nil, staleListing{idx}, nil, nil); err != nil {
		t.Fatal(err)
	}
	page := func(path string) (int, string) {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code, w.Body.String()
	}
	// The first pass of both sources fails: there is no branch.
	for _, r := range []indexer.RepoConfig{repo, missing} {
		if res := idx.IndexRepo(t.Context(), r, false); res.Err == nil {
			t.Fatalf("poll of an empty repository: %+v", res)
		}
	}
	for _, path := range []string{"/ui/r/manual/", "/ui/r/lost/"} {
		if code, body := page(path); code != 200 || !strings.Contains(body, "The repository is empty") {
			t.Errorf("empty repository %s: %d %s", path, code, body)
		}
	}

	if err := os.WriteFile(filepath.Join(work, "index.md"), []byte("# Manual\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("-C", work, "add", "-A")
	git("-C", work, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.org", "commit", "-qm", "first")
	git("-C", work, "push", "-q", bare, "main")
	// A failed clone is remembered for a short while, or until a poll makes
	// one. A replica which starts now has no such memory.
	t.Setenv("GIT_CACHE_DIR", filepath.Join(tmp, "replica"))
	code, body := page("/ui/r/lost/index.md")
	if code != 503 || !strings.Contains(body, "The repository is unavailable") {
		t.Errorf("path absent from the branch: %d %s", code, body)
	}
	if code, body := page("/ui/r/manual/index.md"); code != 200 || !strings.Contains(body, `<h1 id="manual">`) {
		t.Fatalf("page: %d %s", code, body)
	}
	code, body = page("/ui/r/manual/gone.md")
	if code != 404 || !strings.Contains(body, "Page not found") || strings.Contains(body, "gone.md") {
		t.Errorf("file which went after the listing: %d %s", code, body)
	}
}
