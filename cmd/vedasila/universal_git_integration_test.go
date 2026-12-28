//go:build integration

package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"maps"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/mark3labs/mcp-go/mcp"
)

// The fixture owns both the working tree and the bare remote. Only its smart
// HTTPS endpoint is given to the application.
type httpsGitFixture struct {
	work, bare, url, ca string
	// heldURL serves the same repository once hold, if set, has returned.
	heldURL string
	hold    atomic.Pointer[func(context.Context)]
}

func gitFixtureCommand(t *testing.T, work string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = work
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + work, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %s: %v: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func newHTTPSGitFixture(t *testing.T) *httpsGitFixture {
	t.Helper()
	dir := t.TempDir()
	g := &httpsGitFixture{work: filepath.Join(dir, "work"), bare: filepath.Join(dir, "handbook.git"), ca: filepath.Join(dir, "ca.pem")}
	gitFixtureCommand(t, dir, "init", "--bare", "-b", "main", g.bare)
	gitFixtureCommand(t, dir, "init", "-b", "main", g.work)
	backend := filepath.Join(gitFixtureCommand(t, dir, "--exec-path"), "git-http-backend")
	git := &cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + dir, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}}
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rest, held := strings.CutPrefix(r.URL.Path, "/held"); held {
			if hold := g.hold.Load(); hold != nil {
				(*hold)(r.Context())
			}
			r.URL.Path, r.URL.RawPath = rest, ""
		}
		git.ServeHTTP(w, r)
	}))
	t.Cleanup(gateway.Close)
	g.url, g.heldURL = gateway.URL+"/handbook.git", gateway.URL+"/held/handbook.git"
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gateway.Certificate().Raw})
	if err := os.WriteFile(g.ca, data, 0600); err != nil {
		t.Fatal(err)
	}
	return g
}

func (g *httpsGitFixture) put(t *testing.T, path, body string) {
	t.Helper()
	file := filepath.Join(g.work, path)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func (g *httpsGitFixture) commit(t *testing.T, branch string) {
	t.Helper()
	gitFixtureCommand(t, g.work, "add", "-A")
	gitFixtureCommand(t, g.work, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "Update example")
	gitFixtureCommand(t, g.work, "push", "--quiet", g.bare, "HEAD:refs/heads/"+branch)
}

func TestUniversalGitSearchReadSection(t *testing.T) {
	tmp := t.TempDir()
	git := newHTTPSGitFixture(t)
	const path = "docs/guide.md"
	const first = "# Calibration\n\nThe cobalt gauge uses seven divisions.\n"
	const updated = "# Calibration\n\nThe cobalt gauge uses nine divisions.\n"
	const alternate = "# Calibration\n\nThe archive cobalt gauge uses eleven divisions.\n"
	git.put(t, path, first)
	git.put(t, "docs/packing.md", "# Packing\n\nUse an amber sleeve for the prism.\n")
	git.put(t, "outside.md", "# Outside\n\nThis document is outside the indexed directory.\n")
	git.commit(t, "main")
	gitFixtureCommand(t, git.work, "switch", "-qc", "archive")
	git.put(t, path, alternate)
	git.commit(t, "archive")
	gitFixtureCommand(t, git.work, "switch", "-q", "main")

	binary := filepath.Join(tmp, "vedasila")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	db := acceptanceDB(t)
	embedding := httptest.NewServer(http.HandlerFunc(demoEmbedding))
	defer embedding.Close()
	var repos []map[string]any
	for _, r := range []struct{ name, branch string }{{"handbook", "main"}, {"archive", "archive"}} {
		repos = append(repos, map[string]any{"name": r.name, "source_type": "git", "url": git.url, "branch": r.branch, "path": "docs", "extensions": []string{".md"}, "interval": "10s"})
	}
	raw, err := json.Marshal(repos)
	if err != nil {
		t.Fatal(err)
	}
	key := rand.Text()
	port, internal := acceptancePort(t), acceptancePort(t)
	for internal == port {
		internal = acceptancePort(t)
	}
	origin := "http://127.0.0.1:" + port
	cmd := exec.Command(binary)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + tmp, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_SSL_CAINFO=" + git.ca, "GIT_CACHE_DIR=" + filepath.Join(tmp, "cache"), "REPOS_CONFIG=" + string(raw),
		"MCP_HOST=127.0.0.1", "MCP_PORT=" + port, "MCP_INTERNAL_PORT=" + internal, "MCP_API_KEY=" + key, "DATABASE_URL=" + db, "OLLAMA_URL=" + embedding.URL, "OLLAMA_MODEL=fixture", "EMBEDDING_DIM=4", "RERANK_ENABLED=false"}
	log, err := os.Create(filepath.Join(tmp, "service.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			output, _ := os.ReadFile(log.Name())
			redacted := strings.NewReplacer(db, "[database]", key, "[key]").Replace(string(output))
			if len(redacted) > 5000 {
				redacted = redacted[len(redacted)-5000:]
			}
			t.Log(redacted)
		}
	}()
	httpClient := newSmokeHTTPClient()
	defer httpClient.CloseIdleConnections()
	wait, stop := context.WithTimeout(t.Context(), 35*time.Second)
	defer stop()
	for {
		if _, _, err := smokeGet(wait, httpClient, origin+"/readyz"); err == nil {
			break
		}
		select {
		case <-wait.Done():
			t.Fatal("application did not become ready")
		case <-time.After(150 * time.Millisecond):
		}
	}
	conn, err := pgx.Connect(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	// Wait for the public poll cycle rather than adding a maintenance or write
	// capability to the reader. Protect against checking completion of an old poll.
	waitRevision := func(repo, revision, previous string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
		defer cancel()
		for {
			var files, matching int
			var fingerprint string
			if err := conn.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE split_part(hash,'@',1)=$3),
COALESCE((SELECT fingerprint FROM source_poll_state WHERE repo=$1),'')
FROM chunks WHERE repo=$1 AND path=$2`, repo, path, revision).Scan(&files, &matching, &fingerprint); err != nil {
				t.Fatal(err)
			}
			if fingerprint != "" && fingerprint != previous && ((revision == "" && files == 0) || (revision != "" && matching > 0 && matching == files)) {
				return fingerprint
			}
			select {
			case <-ctx.Done():
				t.Fatalf("poll did not converge for %s/%s at %s", repo, path, revision)
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	originalPoll := waitRevision("handbook", demoBlob(first), "")
	waitRevision("archive", demoBlob(alternate), "")
	var scopes, ext string
	err = conn.QueryRow(t.Context(), `SELECT string_agg(DISTINCT repo||'/'||path, ',' ORDER BY repo||'/'||path), (SELECT extversion FROM pg_extension WHERE extname='vector') FROM chunks WHERE vector_dims(embedding)=4`).Scan(&scopes, &ext)
	if err != nil || ext == "" || scopes != "archive/docs/guide.md,archive/docs/packing.md,handbook/docs/guide.md,handbook/docs/packing.md" {
		t.Fatalf("indexed paths %q, pgvector %q: %v", scopes, ext, err)
	}
	c, err := connectSmokeMCP(t.Context(), origin+"/mcp", key, httpClient)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		r, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: name, Arguments: args}})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return r
	}
	tools, err := c.ListTools(t.Context(), mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		switch tool.Name {
		case "index_documents", "clear_index", "create_document", "update_document", "delete_document", "patch_section", "insert_section", "delete_section":
			t.Fatalf("reader exposes %s", tool.Name)
		}
	}
	writeResult, err := c.CallTool(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "create_document", Arguments: map[string]any{"repo": "handbook", "path": "attempt.md", "content": "fixture", "commit_message": "fixture"}}})
	if err == nil && !writeResult.IsError {
		t.Fatal("reader accepted a write")
	}
	search := func(repo string) map[string]any {
		t.Helper()
		r := call("search_documents", map[string]any{"repo": repo, "mode": "fast", "k": 1, "query": "cobalt gauge"})
		wire, err := json.Marshal(r.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Results []struct {
				Read map[string]any `json:"read_section"`
			} `json:"results"`
		}
		if err := json.Unmarshal(wire, &payload); err != nil || r.IsError || len(payload.Results) != 1 {
			t.Fatalf("search %s: %+v", repo, r)
		}
		return payload.Results[0].Read
	}
	readPinned := func(ref map[string]any, body string) {
		t.Helper()
		r := call("read_section", ref)
		if r.IsError || len(r.Content) != 1 {
			t.Fatalf("read %s: %+v", ref["repo"], r)
		}
		got, ok := r.Content[0].(mcp.TextContent)
		if !ok || !strings.HasSuffix(strings.TrimSpace(got.Text), strings.TrimSpace(body)) {
			t.Fatalf("wrong source text for %s", ref["repo"])
		}

	}
	pinned := func(repo, body string) map[string]any {
		t.Helper()
		ref := search(repo)
		if ref["repo"] != repo || ref["filename"] != path || ref["root"] != true || ref["expected_revision"] != demoBlob(body) {
			t.Fatalf("wrong MCP reference: %+v", ref)
		}
		readPinned(ref, body)
		return ref
	}
	readStale := func(ref map[string]any) {
		t.Helper()
		r := call("read_section", ref)
		if !r.IsError || len(r.Content) != 1 {
			t.Fatalf("stale reference accepted for %s: %+v", ref["repo"], r)
		}
		text := r.Content[0].(mcp.TextContent).Text
		if !strings.Contains(text, "stale reference") || strings.Contains(text, "divisions") {
			t.Fatalf("stale reference answered with %q", text)
		}
	}
	old := pinned("handbook", first)
	pinned("archive", alternate)
	for k, v := range map[string]string{"repo": "archive", "filename": "docs/packing.md"} {
		ref := maps.Clone(old)
		ref[k] = v
		if !call("read_section", ref).IsError {
			t.Errorf("revision accepted for another %s", k)
		}
	}

	git.put(t, path, updated)
	git.commit(t, "main")
	updatedPoll := waitRevision("handbook", demoBlob(updated), originalPoll)
	current := pinned("handbook", updated)
	readStale(old)
	gitFixtureCommand(t, git.work, "rm", path)
	git.commit(t, "main")
	waitRevision("handbook", "", updatedPoll)
	readStale(old)
	readStale(current)
	if !call("get_document", map[string]any{"repo": "handbook", "filename": "guide.md"}).IsError {
		t.Fatal("deleted file still readable")
	}
	if ref := search("handbook"); ref["filename"] == path {
		t.Fatal("deleted file still searchable")
	}
	pinned("archive", alternate)
	t.Logf("pgvector %s; two HTTPS Git branches, stale reference refusal for changed and deleted paths, reader write refusal", ext)
}
