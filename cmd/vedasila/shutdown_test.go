package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/vibak-mutant/vedasila/internal/config"
)

const serveEnv = "VEDASILA_TEST_SERVE"

// TestMain lets a test run the server as a child process of the test binary,
// so that it can be stopped by a signal.
func TestMain(m *testing.M) {
	if os.Getenv(serveEnv) != "" {
		os.Args = os.Args[:1]
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// The stop of a reader takes this long at most. A write can take longer.
const readerDrain = 20 * time.Second

type serverProcess struct {
	cmd    *exec.Cmd
	origin string
	key    string
	log    *bytes.Buffer // complete once exited is closed
	exited chan struct{}
	err    error
}

// startServer runs the server on the source of the fixture and waits until it
// is ready.
func startServer(t *testing.T, f *pushFixture, env ...string) *serverProcess {
	t.Helper()
	embedding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input []string `json:"inputs"`
		}
		if r.Method != http.MethodPost {
			return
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
	t.Cleanup(embedding.Close)
	repos, err := json.Marshal([]map[string]any{{"name": "docs", "source_type": "git", "url": fixtureURL,
		"branch": "main", "path": "docs", "extensions": []string{".md"}}})
	if err != nil {
		t.Fatal(err)
	}
	freePort := func() string {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		_, port, err := net.SplitHostPort(listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		return port
	}
	port := freePort()
	s := &serverProcess{origin: "127.0.0.1:" + port, key: "shutdown-test-key", log: new(bytes.Buffer), exited: make(chan struct{})}
	s.cmd = exec.Command(os.Args[0])
	s.cmd.Env = []string{serveEnv + "=1", "PATH=" + os.Getenv("PATH"), "HOME=" + f.root, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_SSH_VARIANT=ssh", "PUSH_FIXTURE=" + f.root,
		"GIT_CACHE_DIR=" + filepath.Join(t.TempDir(), "clones"), "REPOS_CONFIG=" + string(repos),
		"MCP_HOST=127.0.0.1", "MCP_PORT=" + port, "MCP_INTERNAL_PORT=" + freePort(), "MCP_API_KEY=" + s.key,
		"EMBEDDER_BACKEND=tei", "OLLAMA_URL=" + embedding.URL, "OLLAMA_MODEL=fixture", "EMBEDDING_DIM=2",
		"RERANK_ENABLED=false"}
	s.cmd.Env = append(s.cmd.Env, env...)
	s.cmd.Stdout, s.cmd.Stderr = s.log, s.log
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		s.err = s.cmd.Wait()
		close(s.exited)
	}()
	t.Cleanup(func() {
		_ = s.cmd.Process.Kill()
		<-s.exited
		if t.Failed() {
			t.Log(s.log.String())
		}
	})
	probe := &http.Client{Timeout: time.Second}
	defer probe.CloseIdleConnections()
	eventually(t, "server readiness", func() bool {
		response, err := probe.Get("http://" + s.origin + "/readyz")
		if err != nil {
			return false
		}
		response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
	return s
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
	}
}

// terminate sends SIGTERM and returns when it was sent.
func (s *serverProcess) terminate(t *testing.T) time.Time {
	t.Helper()
	sent := time.Now()
	if err := s.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	return sent
}

// requireExit waits for a clean exit and returns the log.
func (s *serverProcess) requireExit(t *testing.T, within time.Duration) string {
	t.Helper()
	select {
	case <-s.exited:
	case <-time.After(within):
		t.Fatalf("server still runs %s later", within)
	}
	if s.err != nil {
		t.Fatalf("server exit: %v", s.err)
	}
	return s.log.String()
}

// A write that is being pushed when the server is told to stop outlasts the
// stop of a reader. Its caller still gets the answer and the log its line.
func TestShutdownAnswersStartedWrite(t *testing.T) {
	f := newPushFixture(t, nil)
	f.beforePush(fmt.Sprintf(`
touch "$PUSH_FIXTURE/pushing"
sleep %d
`, int((readerDrain+3*time.Second)/time.Second)))
	s := startServer(t, f, "MCP_ENABLE_WRITES=true")

	httpClient := newSmokeHTTPClient()
	defer httpClient.CloseIdleConnections()
	client, err := connectSmokeMCP(t.Context(), "http://"+s.origin+"/mcp", s.key, httpClient)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	type answer struct {
		result *mcp.CallToolResult
		err    error
	}
	answered := make(chan answer, 1)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	go func() {
		result, err := client.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "create_document",
			Arguments: map[string]any{"repo": "docs", "path": "late.md", "content": "# Late\n", "commit_message": "Add late"}}})
		answered <- answer{result, err}
	}()
	eventually(t, "the push", func() bool {
		_, err := os.Stat(filepath.Join(f.root, "pushing"))
		return err == nil
	})
	sent := s.terminate(t)

	got := <-answered
	if got.err != nil {
		t.Fatalf("no answer to the started write %s after SIGTERM: %v", time.Since(sent).Round(time.Second), got.err)
	}
	if waited := time.Since(sent); waited <= readerDrain {
		t.Fatalf("the write ended %s after SIGTERM, too early to prove anything", waited)
	}
	text := got.result.Content[0].(mcp.TextContent).Text
	out := requireWritten(t, got.result.IsError, text, "created")
	f.requireFile("docs/late.md", "# Late\n")
	log := s.requireExit(t, 20*time.Second)
	var logged bool
	for line := range strings.SplitSeq(log, "\n") {
		logged = logged || strings.Contains(line, "Git write committed") && strings.Contains(line, out["commit"])
	}
	if !logged {
		t.Fatalf("the write of %s is not in the log", out["commit"])
	}
}

// Either way to write is enough for the longer stop. The durations are spelled
// out here, so that a change of the constants is noticed.
func TestDrainTimeoutFollowsWriteAccess(t *testing.T) {
	editors := []string{"synthetic-editor"}
	for name, tc := range map[string]struct {
		cfg  config.Config
		want time.Duration
	}{
		"no writes":             {config.Config{}, 20 * time.Second},
		"empty list of editors": {config.Config{PersonalKeyEditors: []string{}}, 20 * time.Second},
		"personal editors only": {config.Config{PersonalKeyEditors: editors}, 75 * time.Second},
		"shared writes only":    {config.Config{EnableWrites: true}, 75 * time.Second},
		"both":                  {config.Config{EnableWrites: true, PersonalKeyEditors: editors}, 75 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			if got := drainTimeout(tc.cfg); got != tc.want {
				t.Errorf("drain timeout %s, want %s", got, tc.want)
			}
		})
	}
}

// Without editing a request that does not end holds the stop no longer than
// before.
func TestShutdownWithoutWritesKeepsItsDeadline(t *testing.T) {
	s := startServer(t, newPushFixture(t, nil))
	conn, err := net.Dial("tcp", s.origin)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// The body never arrives. 100 Continue tells that the server waits for it.
	if _, err := fmt.Fprintf(conn, "POST /mcp HTTP/1.1\r\nHost: %s\r\nX-Api-Key: %s\r\nContent-Type: application/json\r\n"+
		"Content-Length: 100\r\nExpect: 100-continue\r\n\r\n", s.origin, s.key); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	status, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || !strings.HasPrefix(status, "HTTP/1.1 100 ") {
		t.Fatalf("request not accepted: %q %v", status, err)
	}
	sent := s.terminate(t)
	s.requireExit(t, readerDrain+10*time.Second)
	if waited := time.Since(sent); waited < readerDrain-time.Second {
		t.Fatalf("stopped after %s, before the deadline of %s", waited, readerDrain)
	}
}
