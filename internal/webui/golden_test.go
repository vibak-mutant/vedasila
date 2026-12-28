package webui

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden HTML files")

// Each document of testdata/golden has the HTML it becomes beside it. After a
// deliberate change, rewrite them with -update and review the difference.
func TestGoldenPages(t *testing.T) {
	documents, err := filepath.Glob("testdata/golden/*.md")
	if err != nil || len(documents) != 6 {
		t.Fatalf("documents: %v, %v", documents, err)
	}
	for _, name := range documents {
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := renderPage(t, string(source))
		golden := strings.TrimSuffix(name, ".md") + ".html"
		if *update {
			if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(golden)
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Errorf("%s differs:\n%s", golden, got)
		}
	}
}
