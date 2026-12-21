package markdown

import (
	"reflect"
	"strings"
	"testing"
)

const docWithChildren = `# Root

## Logs

Old intro.

| a | b |
|---|---|
| 1 | 2 |

### Loki

Loki text.

#### Labels

Labels text.

### Retention

Retention text.

## Next

Next text.
`

func TestMissingSubsections_ReportsDroppedChildren(t *testing.T) {
	missing, err := MissingSubsections(docWithChildren, "# Root / ## Logs", "## Logs\n\nNew intro only.\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"# Root / ## Logs / ### Loki",
		"# Root / ## Logs / ### Loki / #### Labels",
		"# Root / ## Logs / ### Retention",
	}
	if !reflect.DeepEqual(missing, want) {
		t.Errorf("missing = %q, want %q", missing, want)
	}
}

func TestMissingSubsections_AllKept(t *testing.T) {
	content := "## Logs\n\nNew.\n\n### Loki\n\nx\n\n#### Labels\n\ny\n\n### Retention\n\nz\n"
	missing, err := MissingSubsections(docWithChildren, "# Root / ## Logs", content)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 0 {
		t.Errorf("missing = %q, want none", missing)
	}
}

func TestMissingSubsections_LevelChangeIsNotLoss(t *testing.T) {
	content := "## Logs\n\nNew.\n\n### Loki\n\n### Labels\n\n### Retention\n"
	missing, err := MissingSubsections(docWithChildren, "# Root / ## Logs", content)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 0 {
		t.Errorf("missing = %q, want none", missing)
	}
}

func TestMissingSubsections_HeadingInCodeFenceDoesNotCount(t *testing.T) {
	content := "## Logs\n\n```\n### Loki\n#### Labels\n### Retention\n```\n"
	missing, err := MissingSubsections(docWithChildren, "# Root / ## Logs", content)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 3 {
		t.Errorf("missing = %q, want all 3 children (fenced headings are not headings)", missing)
	}
}

func TestMissingSubsections_DuplicateTitlesMatchedByCount(t *testing.T) {
	doc := "# R\n\n## S\n\n### Notes\n\na\n\n### Notes\n\nb\n"
	missing, err := MissingSubsections(doc, "# R / ## S", "## S\n\n### Notes\n\nonly one\n")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"# R / ## S / ### Notes [2]"}; !reflect.DeepEqual(missing, want) {
		t.Errorf("missing = %q, want %q", missing, want)
	}
}

func TestMissingSubsections_NoChildren(t *testing.T) {
	missing, err := MissingSubsections(docWithChildren, "# Root / ## Next", "## Next\n\nnew\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 0 {
		t.Errorf("missing = %q, want none", missing)
	}
}

func TestMissingSubsections_HeadingNotFound(t *testing.T) {
	if _, err := MissingSubsections(docWithChildren, "# Root / ## Nope", "x"); err == nil {
		t.Fatal("expected error for unknown heading")
	}
}

func TestReplaceSectionBody_KeepsSubsections(t *testing.T) {
	result, err := ReplaceSectionBody(docWithChildren, "# Root / ## Logs", "New intro.\n\n| a | b |\n|---|---|\n| 3 | 4 |\n")
	if err != nil {
		t.Fatal(err)
	}
	want := `# Root

## Logs

New intro.

| a | b |
|---|---|
| 3 | 4 |

### Loki

Loki text.

#### Labels

Labels text.

### Retention

Retention text.

## Next

Next text.
`
	if result != want {
		t.Errorf("result mismatch\n--- got ---\n%s\n--- want ---\n%s", result, want)
	}
}

func TestReplaceSectionBody_StripsRepeatedOwnHeading(t *testing.T) {
	result, err := ReplaceSectionBody(docWithChildren, "# Root / ## Logs", "## Logs\n\nNew intro.\n")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(result, "## Logs") != 1 {
		t.Errorf("heading must appear once, got:\n%s", result)
	}
	if !strings.Contains(result, "## Logs\n\nNew intro.\n\n### Loki") {
		t.Errorf("unexpected layout:\n%s", result)
	}
}

func TestReplaceSectionBody_RejectsHeadings(t *testing.T) {
	for _, body := range []string{
		"text\n\n### Loki\n\nnew loki\n",
		"---\n\n### Sneaky\n",
		"## Other\n\ntext\n",
	} {
		_, err := ReplaceSectionBody(docWithChildren, "# Root / ## Logs", body)
		if err == nil || !strings.Contains(err.Error(), "must not contain headings") {
			t.Errorf("body %q: err = %v, want headings rejection", body, err)
		}
	}
}

func TestReplaceSectionBody_FencedHashIsBody(t *testing.T) {
	result, err := ReplaceSectionBody(docWithChildren, "# Root / ## Logs", "```bash\n# comment\n```\n")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result, "## Logs\n\n```bash\n# comment\n```\n\n### Loki") {
		t.Errorf("unexpected layout:\n%s", result)
	}
}

func TestReplaceSectionBody_SectionWithoutChildren(t *testing.T) {
	result, err := ReplaceSectionBody(docWithChildren, "# Root / ## Next", "Replaced next.")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(result, "## Next\n\nReplaced next.\n") {
		t.Errorf("unexpected tail:\n%q", result)
	}
	if strings.Contains(result, "Next text.") {
		t.Error("old body must be gone")
	}
}

func TestReplaceSectionBody_EmptyBodyBeforeChild(t *testing.T) {
	doc := "# R\n\n## S\n### C\n\nc\n"
	result, err := ReplaceSectionBody(doc, "# R / ## S", "Body.")
	if err != nil {
		t.Fatal(err)
	}
	if want := "# R\n\n## S\n\nBody.\n\n### C\n\nc\n"; result != want {
		t.Errorf("got %q, want %q", result, want)
	}
}

func TestReplaceSectionBody_CRLFInput(t *testing.T) {
	doc := strings.ReplaceAll(docWithChildren, "\n", "\r\n")
	result, err := ReplaceSectionBody(doc, "# Root / ## Logs", "New.\r\n")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ReplaceAll(result, "\r\n", ""), "\n") {
		t.Errorf("result must keep CRLF on every line, got %q", result)
	}
	if !strings.Contains(result, "## Logs\r\n\r\nNew.\r\n\r\n### Loki") {
		t.Errorf("unexpected layout:\n%q", result)
	}
	if !strings.HasSuffix(result, "Next text.\r\n") {
		t.Errorf("trailing CRLF lost: %q", result)
	}
}
