package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/store"
)

func TestSmokeProfilesRejectInvalidConfiguration(t *testing.T) {
	const valid = `"api":"https://example.invalid","canaries":[{"repo":"docs","query":"query"}]`
	for _, tc := range []struct{ name, data, want string }{
		{"missing profile", "{}", "unknown smoke profile"},
		{"trailing document", `{"demo":{` + valid + `}} {}`, "invalid smoke profiles JSON"},
		{"secret field", `{"demo":{` + valid + `,"api_key":"private-fixture"}}`, "unknown field"},
		{"credential in URL", `{"demo":{` + strings.Replace(valid, "https://", "https://user:private-fixture@", 1) + `}}`, "API origin"},
		{"invalid canary", `{"demo":{` + strings.Replace(valid, `"query":"query"`, `"query":""`, 1) + `}}`, "invalid search canary"},
		{"missing query", `{"demo":{` + valid + `,"site":"https://site.example"}}`, "publication requires"},
		{"missing issuer", `{"demo":{` + valid + `,"public":"https://public.example"}}`, "OAuth probe requires"},
		{"missing metrics URL", `{"demo":{` + valid + `,"freshness_repo":"catalog"}}`, "freshness requires"},
		{"empty TOC", `{"demo":{` + valid + `,"toc":{"repo":"catalog","path":"guide.md"}}}`, "invalid TOC probe"},
		{"invalid offset", `{"demo":{` + valid + `,"schedule_offset_minutes":30}}`, "schedule offset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := filepath.Join(t.TempDir(), "profiles.json")
			if err := os.WriteFile(f, []byte(tc.data), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := loadSmokeProfile(f, "demo")
			assertSmokeError(t, err, tc.want)
			if strings.Contains(err.Error(), "private-fixture") {
				t.Fatal("profile error exposed a credential")
			}
		})
	}
}

func TestSmokeEnvironmentKeyUsesLoopback(t *testing.T) {
	p := extendedSmokeProfile(t)
	p.API = "https://remote.example"
	p.Metrics = "https://metrics.example/custom"
	local := p.loopback(8123)
	if local.API != "http://127.0.0.1:8123" || local.Metrics != "http://127.0.0.1:8123/metrics" || p.API != "https://remote.example" {
		t.Fatal("loopback profile did not isolate the environment key")
	}
}

func TestSmokeCLIProfileSelection(t *testing.T) {
	t.Setenv("MCP_SMOKE_PROFILES_FILE", "../../examples/smoke-profiles.json")
	t.Setenv("MCP_API_KEY", "")
	if code := runSmokeCommand([]string{"--profile", "demo"}); code != 1 {
		t.Fatalf("valid profile with missing credential: %d", code)
	}
	if code := runSmokeCommand([]string{"--profile", "missing"}); code != 2 {
		t.Fatalf("unknown profile: %d", code)
	}
	if code := runSmokeCommand([]string{"--profile", "demo", "--profiles-file", filepath.Join(t.TempDir(), "absent")}); code != 2 {
		t.Fatalf("missing profiles file: %d", code)
	}
}

func TestSmokePublicDemo(t *testing.T) {
	p, err := loadSmokeProfile("../../examples/smoke-profiles.json", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if !p.RetryEmbeddingTimeout {
		t.Error("demo must tolerate temporary CPU embedding timeouts")
	}
	if len(p.Canaries) != 1 || p.TOC == nil || p.TOC.Repo != p.Canaries[0].Repo || p.TOC.Path != p.Canaries[0].Path || !p.AllowRerankFallback || p.Metrics != "" || p.Document != nil {
		t.Fatal("demo requires one Git source and two headings")
	}
	canary := p.Canaries[0]
	doc, err := os.ReadFile(filepath.Join("../../examples/demo-repo", canary.Path))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(string(doc)), strings.ToLower(canary.Query)) {
		t.Fatal("demo query missing from document")
	}
	_, gl := newFake(t, string(doc))
	repo := indexer.RepoConfig{Name: canary.Repo, Project: "sample/handbook", Branch: "main"}
	res := testTOC(t, gl, store.NewMemoryStore(), repo, p.TOC.Path)
	if res.IsError {
		t.Fatalf("get_toc: %v", res.Content)
	}
	assertSmokeError(t, checkSmokeTOC(res.Content[0].(mcp.TextContent).Text, p.TOC.Headings), "")
	hits := []fusionResult{{Repo: canary.Repo, Path: canary.Path, Text: "# Assembly guide", Source: "heading", Revision: strings.Repeat("a", 40)}}
	idx := indexer.New(nil, nil, gl, []indexer.RepoConfig{repo})
	res = formatSearchResults(t.Context(), idx, corpusFilter(idx, "", store.ScopeOperational), hits, false)
	assertSmokeError(t, checkSmokeResult(res.Content[0].(mcp.TextContent).Text, res.StructuredContent, canary), "")
}
