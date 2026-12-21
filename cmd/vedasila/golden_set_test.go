package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type goldenQuery struct {
	Q    string   `json:"q"`
	Gold []string `json:"gold"`
	Type string   `json:"type"`
}

func readGoldenSet(t *testing.T, file string) []goldenQuery {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var queries []goldenQuery
	if err := json.Unmarshal(raw, &queries); err != nil {
		t.Fatal(err)
	}
	if len(queries) == 0 {
		t.Fatal("empty golden set")
	}
	return queries
}

func TestGoldenSetShape(t *testing.T) {
	queries := readGoldenSet(t, "testdata/search_golden.json")
	seen := map[string]bool{}
	types := map[string]bool{}
	for _, q := range queries {
		if strings.TrimSpace(q.Q) == "" || q.Type == "" || seen[q.Q] {
			t.Fatalf("empty or duplicate query: %+v", q)
		}
		seen[q.Q], types[q.Type] = true, true
		control := q.Type == "junk" || q.Type == "missing"
		if control != (len(q.Gold) == 0) {
			t.Fatalf("unexpected expected paths: %+v", q)
		}
		for _, path := range q.Gold {
			if !filepath.IsLocal(path) {
				t.Fatalf("invalid gold path %q", path)
			}
			if _, err := os.Stat(filepath.Join("../../examples/demo-repo/docs", path+".md")); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, typ := range []string{"concept", "title", "junk", "missing"} {
		if !types[typ] {
			t.Errorf("missing query group %q", typ)
		}
	}
}
