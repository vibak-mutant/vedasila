//go:build integration

package main

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/mark3labs/mcp-go/mcp"
)

// Start a new database with a random published loopback port. An existing
// DATABASE_URL is deliberately ignored: the application runs migrations.
func acceptanceDB(t *testing.T) string {
	t.Helper()
	password := rand.Text()
	cmd := exec.Command("docker", "run", "--rm", "-d", "-p", "127.0.0.1::5432", "-e", "POSTGRES_PASSWORD", "pgvector/pgvector:pg17")
	cmd.Env = append(os.Environ(), "POSTGRES_PASSWORD="+password)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("start pgvector/pgvector:pg17: %v", err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() {
		if err := exec.Command("docker", "rm", "-fv", id).Run(); err != nil {
			t.Errorf("remove test database: %v", err)
		}
	})
	port, err := exec.Command("docker", "port", id, "5432/tcp").Output()
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(35 * time.Second)
	for time.Now().Before(deadline) {
		if exec.Command("docker", "exec", id, "pg_isready", "-h", "127.0.0.1", "-U", "postgres").Run() == nil {
			return "postgres://postgres:" + password + "@" + strings.TrimSpace(string(port)) + "/postgres?sslmode=disable"
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("test database startup timed out")
	return ""
}

type demoSource struct {
	mu         sync.RWMutex
	files      map[string]string
	treeSeen   chan<- struct{}
	treeResume <-chan struct{}
}

// GitLab's tree API returns the SHA-1 of the Git blob, including its header.
func demoBlob(body string) string {
	return fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(body), body))))
}

func (d *demoSource) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const root = "/api/v4/projects/example/handbook/repository/"
	d.mu.RLock()
	defer d.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == root+"commits":
		json.NewEncoder(w).Encode([]map[string]string{{"id": strings.Repeat("1", 40)}})
	case r.Method == http.MethodGet && r.URL.Path == root+"tree":
		if d.treeResume != nil {
			select {
			case d.treeSeen <- struct{}{}:
			default:
			}
			select {
			case <-d.treeResume:
			case <-r.Context().Done():
				return
			}
		}
		var tree []map[string]string
		for path, body := range d.files {
			tree = append(tree, map[string]string{"id": demoBlob(body), "name": filepath.Base(path), "path": path, "type": "blob"})
		}
		sort.Slice(tree, func(i, j int) bool { return tree[i]["path"] < tree[j]["path"] })
		json.NewEncoder(w).Encode(tree)
	case strings.HasPrefix(r.URL.Path, root+"files/"):
		path := strings.TrimPrefix(r.URL.Path, root+"files/")
		path = strings.TrimSuffix(path, "/raw")
		body, ok := d.files[path]
		if !ok || (r.Method != http.MethodHead && (r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/raw"))) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Gitlab-Last-Commit-Id", strings.Repeat("1", 40))
		w.Header().Set("Content-Type", "text/plain")
		if r.Method == http.MethodGet {
			fmt.Fprint(w, body)
		}
	default:
		http.NotFound(w, r)
	}
}

// A deterministic vocabulary allows the test to exercise vector search on a
// machine without model weights. Model quality is measured separately.
func demoEmbedding(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/" {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/api/embed" {
		http.NotFound(w, r)
		return
	}
	var request struct {
		Input []string `json:"input"`
	}
	if json.NewDecoder(r.Body).Decode(&request) != nil {
		http.Error(w, "invalid input", 400)
		return
	}
	var embeddings [][]float64
	for _, input := range request.Input {
		v := []float64{0, 0, 0, 0.01}
		for i, words := range [][]string{{"assembly", "bracket", "alignment", "inspection"}, {"calibration", "gauge", "cobalt"}, {"packing", "sleeve", "amber"}} {
			for _, word := range words {
				if strings.Contains(strings.ToLower(input), word) {
					v[i]++
				}
			}
		}
		embeddings = append(embeddings, v)
	}
	json.NewEncoder(w).Encode(map[string]any{"embeddings": embeddings})
}

func acceptancePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
}

func TestPublicSearchReadSection(t *testing.T) {
	tmp := t.TempDir()
	binary := filepath.Join(tmp, "vedasila")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	source := &demoSource{files: make(map[string]string)}
	docs, err := os.ReadDir("../../examples/demo-repo/docs")
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range docs {
		if filepath.Ext(doc.Name()) != ".md" {
			continue
		}
		body, err := os.ReadFile(filepath.Join("../../examples/demo-repo/docs", doc.Name()))
		if err != nil {
			t.Fatal(err)
		}
		source.files["docs/"+doc.Name()] = string(body)
	}
	git := httptest.NewServer(source)
	defer git.Close()
	embedding := httptest.NewServer(http.HandlerFunc(demoEmbedding))
	defer embedding.Close()
	db := acceptanceDB(t)
	apiKey := rand.Text()
	launch := func(name string) (string, string) {
		t.Helper()
		port := acceptancePort(t)
		internal := acceptancePort(t)
		for internal == port {
			internal = acceptancePort(t)
		}
		process := exec.Command(binary)
		process.Env = []string{"MCP_HOST=127.0.0.1", "MCP_PORT=" + port, "MCP_INTERNAL_PORT=" + internal, "MCP_API_KEY=" + apiKey, "DATABASE_URL=" + db, "GITLAB_URL=" + git.URL, "GITLAB_TOKEN=fixture", "OLLAMA_URL=" + embedding.URL, "OLLAMA_MODEL=demo", "EMBEDDING_DIM=4", "RERANK_ENABLED=false",
			"MCP_PUBLIC_SEARCH_REPOS=handbook,atlas",
			`REPOS_CONFIG=[{"name":"handbook","project":"example/handbook","branch":"main","extensions":[".md"],"interval":"300s"},` +
				`{"name":"atlas","source_type":"atlas_api","api_url":"` + git.URL + `","interval":"300s"}]`}
		log, err := os.Create(filepath.Join(tmp, name+".log"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = log.Close() })
		process.Stdout, process.Stderr = log, log
		if err := process.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = process.Process.Kill(); _ = process.Wait() })
		return "http://127.0.0.1:" + port, log.Name()
	}
	httpClient := newSmokeHTTPClient()
	defer httpClient.CloseIdleConnections()
	waitReady := func(origin, log string) {
		t.Helper()
		wait, stop := context.WithTimeout(t.Context(), 35*time.Second)
		defer stop()
		for {
			if _, _, err := smokeGet(wait, httpClient, origin+"/readyz"); err == nil {
				return
			}
			select {
			case <-wait.Done():
				b, _ := os.ReadFile(log)
				t.Fatalf("server readiness timed out: %s", strings.ReplaceAll(string(b), db, "[database]"))
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	origin, log := launch("outgoing")
	waitReady(origin, log)

	// The replacement sees the existing shared PostgreSQL index. Hold its
	// source request open while checking both replicas through the real HTTP API.
	treeSeen := make(chan struct{}, 1)
	treeResume := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(treeResume) }) }
	defer release()
	source.mu.Lock()
	source.treeSeen, source.treeResume = treeSeen, treeResume
	source.mu.Unlock()
	replacement, replacementLog := launch("incoming")
	probe, stopProbe := context.WithTimeout(t.Context(), 15*time.Second)
	defer stopProbe()
	select {
	case <-treeSeen:
	case <-probe.Done():
		t.Fatal("replacement did not start source verification")
	}
	const browserQuery = "/api/search?q=calibration"
	checkBrowser := func(origin string) {
		t.Helper()
		body, _, err := smokeGet(t.Context(), httpClient, origin+browserQuery)
		if err != nil || !strings.Contains(string(body), `"path":"calibration"`) {
			t.Fatalf("browser search did not serve the handbook fixture: %v, %s", err, body)
		}
	}
	checkBrowser(origin)
	if _, _, err := smokeGet(probe, httpClient, replacement+browserQuery); err == nil || err.Error() != "HTTP 503" {
		t.Fatalf("replacement admitted browser search during verification: %v", err)
	}
	for {
		req, err := http.NewRequestWithContext(probe, http.MethodGet, replacement+"/readyz", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("replacement returned HTTP %d during verification: %v, %s", resp.StatusCode, err, b)
		}
		if strings.Contains(string(b), "public sources pending verification") {
			break
		}
		select {
		case <-probe.Done():
			t.Fatal("replacement did not report pending source verification")
		case <-time.After(50 * time.Millisecond):
		}
	}
	release()
	waitReady(replacement, replacementLog)
	checkBrowser(replacement)
	if _, _, err := smokeGet(t.Context(), httpClient, replacement+browserQuery+"&repo=atlas"); err == nil || err.Error() != "HTTP 503" {
		t.Fatalf("request for unavailable Atlas returned %v", err)
	}
	t.Log("outgoing replica served browser search while the replacement verified the source against the shared index")

	conn, err := pgx.Connect(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var extension string
	var files int
	err = conn.QueryRow(t.Context(), `SELECT (SELECT extversion FROM pg_extension WHERE extname='vector'),
		count(DISTINCT path) FROM chunks WHERE repo='handbook' AND vector_dims(embedding)=4`).Scan(&extension, &files)
	if err != nil || extension == "" || files != len(source.files) {
		t.Fatalf("pgvector=%q indexed files=%d: %v", extension, files, err)
	}
	t.Logf("pgvector %s; %d source files indexed with 4-dimensional fixture embeddings", extension, files)
	c, err := connectSmokeMCP(t.Context(), origin+"/mcp", apiKey, httpClient)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		res, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: name, Arguments: args}})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return res
	}
	var pinned map[string]any
	const target = "docs/calibration.md"
	source.mu.RLock()
	expected := source.files[target]
	source.mu.RUnlock()
	modes := []string{modeFast, modeAccurate}
	calls := 0
	for _, q := range readGoldenSet(t, "testdata/search_golden.json") {
		if len(q.Gold) == 0 {
			continue
		}
		for _, mode := range modes {
			r := call("search_documents", map[string]any{"repo": "handbook", "query": q.Q, "mode": mode, "k": 1})
			wire, err := json.Marshal(r.StructuredContent)
			if err != nil {
				t.Fatal(err)
			}
			var result struct {
				RetrievalMode string `json:"retrieval_mode"`
				Results       []struct {
					Read map[string]any `json:"read_section"`
				} `json:"results"`
			}
			if err = json.Unmarshal(wire, &result); err != nil || r.IsError || result.RetrievalMode == "fts_only" || len(result.Results) != 1 {
				t.Fatalf("%s/%s returned no pinned result: %+v", mode, q.Q, r)
			}
			ref := result.Results[0].Read
			path, ok := ref["filename"].(string)
			if !ok || path != "docs/"+q.Gold[0]+".md" || ref["repo"] != "handbook" || ref["root"] != true {
				t.Fatalf("%s/%s incorrect reference: %+v", mode, q.Q, ref)
			}
			source.mu.RLock()
			body := source.files[path]
			source.mu.RUnlock()
			revision := demoBlob(body)
			if ref["expected_revision"] != revision {
				t.Fatalf("%s/%s revision mismatch: %+v", mode, q.Q, ref)
			}
			if path == target {
				pinned = ref
			}
			calls++
		}
	}
	if pinned == nil {
		t.Fatal("missing calibration reference")
	}
	r := call("read_section", pinned)
	if r.IsError || len(r.Content) != 1 {
		t.Fatalf("read_section failed: %+v", r)
	}
	got, ok := r.Content[0].(mcp.TextContent)
	if !ok || !strings.HasSuffix(strings.TrimSpace(got.Text), strings.TrimSpace(expected)) {
		t.Fatalf("read_section returned the wrong passage: %+v", r.Content)
	}
	source.mu.Lock()
	source.files[target] = strings.Replace(expected, "seven divisions", "nine divisions", 1)
	source.mu.Unlock()
	stale := call("read_section", pinned)
	if !stale.IsError || len(stale.Content) != 1 || !strings.Contains(stale.Content[0].(mcp.TextContent).Text, "source revision changed") {
		t.Fatalf("stale read_section: %+v", stale)
	}
	t.Logf("%d real MCP searches matched their expected top result and Git blob revision; read_section returned the source text and rejected the changed revision", calls)
}
