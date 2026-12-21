package markdown

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

const bom = "\xef\xbb\xbf"

// writeOp runs one write function against doc with the given content.
type writeOp struct {
	name string
	run  func(doc, path, content string) (string, error)
}

// writeOps covers every write function; content is ignored by delete.
var writeOps = []writeOp{
	{"replace", ReplaceSection},
	{"replace_body", ReplaceSectionBody},
	{"append", AppendToSection},
	{"prepend", PrependToSection},
	{"delete", func(d, p, _ string) (string, error) { return DeleteSection(d, p) }},
	{"insert_before", func(d, p, c string) (string, error) { return InsertAtSection(d, p, "before", c) }},
	{"insert_after", func(d, p, c string) (string, error) { return InsertAtSection(d, p, "after", c) }},
}

func TestWrite_LastSectionKeepsTrailingNewline(t *testing.T) {
	doc := "# A\n\ntext\n\n## Last\n\nlast body\n"
	for _, op := range writeOps {
		t.Run(op.name, func(t *testing.T) {
			out, err := op.run(doc, "# A / ## Last", "Inserted.\n")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(out, "\n") || strings.HasSuffix(out, "\n\n") {
				t.Errorf("want exactly one trailing newline, got %q", out)
			}
		})
	}
}

func TestWrite_LastSectionExactResults(t *testing.T) {
	doc := "# A\n\ntext\n\n## Last\n\nlast body\n"
	cases := []struct {
		name string
		run  func() (string, error)
		want string
	}{
		{"replace", func() (string, error) { return ReplaceSection(doc, "# A / ## Last", "## Last\n\nnew\n") },
			"# A\n\ntext\n\n## Last\n\nnew\n"},
		{"delete", func() (string, error) { return DeleteSection(doc, "# A / ## Last") },
			"# A\n\ntext\n"},
		{"insert_after", func() (string, error) { return InsertAtSection(doc, "# A / ## Last", "after", "## Tail") },
			"# A\n\ntext\n\n## Last\n\nlast body\n\n## Tail\n"},
		{"delete_only_section", func() (string, error) { return DeleteSection("# A\n\nbody\n", "# A") },
			""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := c.run()
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestWrite_NoTrailingNewlineStaysWithout(t *testing.T) {
	doc := "# A\n\ntext\n\n## Last\n\nlast body"
	for _, op := range writeOps {
		t.Run(op.name, func(t *testing.T) {
			out, err := op.run(doc, "# A / ## Last", "Inserted.\n")
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(out, "\n") {
				t.Errorf("document without final newline must stay without, got %q", out)
			}
		})
	}
}

func TestWrite_CRLFDocumentStaysCRLF(t *testing.T) {
	doc := strings.ReplaceAll(docWithChildren, "\n", "\r\n")
	for _, path := range []string{"# Root / ## Logs", "# Root / ## Next"} {
		for _, content := range []string{"Inserted LF.\n\nSecond.\n", "Inserted CRLF.\r\n\r\nSecond.\r\n"} {
			for _, op := range writeOps {
				t.Run(op.name+" "+path, func(t *testing.T) {
					out, err := op.run(doc, path, content)
					if err != nil {
						t.Fatal(err)
					}
					if n, crlf := strings.Count(out, "\n"), strings.Count(out, "\r\n"); n != crlf {
						t.Errorf("%d of %d line breaks are not CRLF: %q", n-crlf, n, out)
					}
					if strings.Contains(strings.ReplaceAll(out, "\r\n", ""), "\r") {
						t.Errorf("stray CR in %q", out)
					}
					if !strings.HasSuffix(out, "\r\n") {
						t.Errorf("trailing CRLF lost: %q", out)
					}
					if !strings.HasPrefix(out, "# Root\r\n\r\n") {
						t.Errorf("untouched lines changed: %q", out)
					}
				})
			}
		}
	}
}

func TestWrite_BOMPreserved(t *testing.T) {
	doc := bom + strings.ReplaceAll(docWithChildren, "\n", "\r\n")
	for _, op := range writeOps {
		t.Run(op.name, func(t *testing.T) {
			out, err := op.run(doc, "# Root / ## Logs", "Inserted.\n")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(out, bom+"# Root\r\n") {
				t.Errorf("BOM or first line lost: %q", out)
			}
			if strings.Count(out, bom) != 1 {
				t.Errorf("want exactly one BOM, got %d", strings.Count(out, bom))
			}
		})
	}
}

func TestWrite_LFDocumentStaysLF(t *testing.T) {
	for _, op := range writeOps {
		t.Run(op.name, func(t *testing.T) {
			out, err := op.run(docWithChildren, "# Root / ## Logs", "Inserted.\r\n\r\nSecond.\r\n")
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out, "\r") || strings.HasPrefix(out, bom) {
				t.Errorf("LF document must stay LF without BOM: %q", out)
			}
		})
	}
}

func TestWrite_MostlyLFDocumentStaysLF(t *testing.T) {
	doc := "# A\r\n\ntext\n\n## B\n\nbody\n"
	out, err := AppendToSection(doc, "# A / ## B", "more")
	if err != nil {
		t.Fatal(err)
	}
	if want := "# A\n\ntext\n\n## B\n\nbody\n\nmore\n"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}

func TestParseHeadingLine_ClosingSequence(t *testing.T) {
	cases := []struct {
		input string
		want  string // "" = not a heading
	}{
		{"## C#", "C#"},
		{"### F#", "F#"},
		{"## C# ##", "C#"},
		{"## C#\t#", "C#"},
		{"## Issue #", "Issue"},
		{"## A ###", "A"},
		{"## A ###   ", "A"},
		{"## Title###", "Title###"},
		{"# #hashtag", "#hashtag"},
		{"## #", ""},
		{"## ###", ""},
	}
	for _, c := range cases {
		t.Run(c.input, func(t *testing.T) {
			_, got := parseHeadingLine(strings.TrimSpace(c.input))
			if got != c.want {
				t.Errorf("title = %q, want %q", got, c.want)
			}
			if c.want != "" {
				hs := ParseHeadings(c.input + "\n")
				if len(hs) != 1 || hs[0].Path != strings.Repeat("#", hs[0].Level)+" "+c.want {
					t.Errorf("ParseHeadings = %+v", hs)
				}
			}
		})
	}
}

func TestParseHeadings_FenceClosing(t *testing.T) {
	cases := []struct {
		name string
		text string
		want []string
	}{
		{"longer opening fence ignores shorter run with info string",
			"# T\n\n````markdown\n```go\n## Phantom\n```\n````\n\n## Real\n",
			[]string{"T", "Real"}},
		{"closing fence must not carry info string",
			"```\n## In\n``` trailing\n## Still in\n```\n## Out\n",
			[]string{"Out"}},
		{"closing fence may be longer than opening",
			"```\n## In\n`````\n## Out\n",
			[]string{"Out"}},
		{"tilde fence needs same length",
			"~~~~\n~~~\n## In\n~~~~\n## Out\n",
			[]string{"Out"}},
		{"backticks in info string make inline code, not a fence",
			"```x```\n## Visible\n",
			[]string{"Visible"}},
		{"fence inside html comment is not a fence",
			"<!--\n```\n-->\n## Visible\n",
			[]string{"Visible"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			for _, h := range ParseHeadings(c.text) {
				got = append(got, h.Title)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("titles = %q, want %q", got, c.want)
			}
		})
	}
}

func TestWrite_RejectsUnbalancedContent(t *testing.T) {
	cases := []struct {
		name    string
		content string
		detail  string
	}{
		{"unclosed backtick fence", "```bash\nls\n", "\"```\" opened on line 1"},
		{"unclosed tilde fence", "text\n\n~~~\ncode\n", "\"~~~\" opened on line 3"},
		{"four-backtick fence closed by three", "````\nx\n```\n", "\"````\" opened on line 1"},
		{"unclosed html comment", "text\n<!-- note\n", "\"<!--\" opened on line 2"},
	}
	for _, c := range cases {
		for _, op := range writeOps {
			if op.name == "delete" {
				continue
			}
			t.Run(c.name+" "+op.name, func(t *testing.T) {
				_, err := op.run(docWithChildren, "# Root / ## Logs", c.content)
				if !errors.Is(err, ErrUnbalancedContent) {
					t.Fatalf("err = %v, want ErrUnbalancedContent", err)
				}
				if !strings.Contains(err.Error(), c.detail) {
					t.Errorf("err = %q, want detail %q", err, c.detail)
				}
			})
		}
	}
}

func TestWrite_AcceptsBalancedContent(t *testing.T) {
	for _, content := range []string{
		"```bash\nls\n```\n",
		"````md\n```go\n````\n",
		"text <!-- inline --> more\n",
		"<!--\nmulti\n-->\n",
	} {
		for _, op := range writeOps {
			t.Run(op.name, func(t *testing.T) {
				out, err := op.run(docWithChildren, "# Root / ## Logs", content)
				if err != nil {
					t.Fatalf("content %q: %v", content, err)
				}
				if op.name != "delete" && len(ParseHeadings(out)) < len(ParseHeadings(docWithChildren))-4 {
					t.Errorf("content %q hid headings:\n%s", content, out)
				}
			})
		}
	}
}

func TestMissingSubsections_ChildNamedLikeSection(t *testing.T) {
	doc := "# R\n\n## Setup\n\nintro\n\n### Setup\n\nchild\n"
	t.Run("own heading does not keep the child", func(t *testing.T) {
		missing, err := MissingSubsections(doc, "# R / ## Setup", "## Setup\n\nonly intro\n")
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"# R / ## Setup / ### Setup"}; !reflect.DeepEqual(missing, want) {
			t.Errorf("missing = %q, want %q", missing, want)
		}
	})
	t.Run("child repeated in content is kept", func(t *testing.T) {
		missing, err := MissingSubsections(doc, "# R / ## Setup", "## Setup\n\nintro\n\n### Setup\n\nkept\n")
		if err != nil {
			t.Fatal(err)
		}
		if len(missing) != 0 {
			t.Errorf("missing = %q, want none", missing)
		}
	})
	t.Run("content without own heading still matches child", func(t *testing.T) {
		missing, err := MissingSubsections(doc, "# R / ## Setup", "### Setup\n\nkept\n")
		if err != nil {
			t.Fatal(err)
		}
		if len(missing) != 0 {
			t.Errorf("missing = %q, want none", missing)
		}
	})
}

func TestMissingSubsections_LeadingThematicBreakIsNotFrontMatter(t *testing.T) {
	content := "---\n\n### Loki\n\n#### Labels\n\n### Retention\n"
	missing, err := MissingSubsections(docWithChildren, "# Root / ## Logs", content)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 0 {
		t.Errorf("missing = %q, want none (headings after --- are real)", missing)
	}
}
