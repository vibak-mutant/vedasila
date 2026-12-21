package indexer

import (
	"strings"
	"testing"
)

func TestMetadataScopeOffsets(t *testing.T) {
	src := strings.Join([]string{"# System", "## Archive", "<!-- kb-section kind=historical environment=prod -->", "### Commands", "Old procedure", "## Test", "    <!-- kb-section kind=instruction environment=prod -->", "```md", "## Production", "```", "New procedure"}, "\r\n")
	h, err := extractHeadings(src)
	if err != nil {
		t.Fatal(err)
	}
	spans := metadataSpans("docs/procedure.md", src, h)
	marker := func(s string) int { return strings.Index(src, s) }
	old := passageMeta(spans, marker("Old"), marker("Old")+2)
	newer := passageMeta(spans, marker("New"), len(src))
	if old.Kind != "historical" || old.Environment != "prod" || newer.Environment != "test" || newer.Kind != "" {
		t.Fatalf("old=%+v newer=%+v", old, newer)
	}
	mixed := passageMeta(spans, marker("Old"), len(src))
	if mixed.Kind != "" || mixed.Environment != "" {
		t.Fatal(mixed)
	}
}
