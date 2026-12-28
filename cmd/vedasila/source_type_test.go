package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestRunMain is not a test: it lets another test run the server in a child
// process to observe how it exits.
func TestRunMain(t *testing.T) {
	if os.Getenv("VEDASILA_TEST_MAIN") == "1" {
		main()
	}
}

func TestRemovedGitLabSourceRefusesStart(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	server := exec.CommandContext(ctx, binary, "-test.run=^TestRunMain$")
	// An upgraded installation keeps its former settings. Nothing but the
	// source type may stop the start.
	server.Env = []string{"VEDASILA_TEST_MAIN=1", "MCP_HOST=127.0.0.1", "MCP_PORT=0", "MCP_INTERNAL_PORT=0", "MCP_API_KEY=fixture",
		"OLLAMA_URL=http://127.0.0.1:1", "OLLAMA_MODEL=fixture", "GITLAB_URL=http://127.0.0.1:1", "GITLAB_TOKEN=fixture",
		`REPOS_CONFIG=[{"name":"handbook","source_type":"gitlab","project":"team/handbook","branch":"main"}]`}
	out, err := server.CombinedOutput()
	var exit *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("want exit code 1 within 5s, got %v (%v):\n%s", err, ctx.Err(), out)
	}
	for _, want := range []string{"handbook", "source_type gitlab was removed", "source_type git with url"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
}
