package indexer

import (
	"crypto/sha256"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/vibak-mutant/vedasila/internal/store"
)

// introWordLimit is the number of leading document words copied into the
// deterministic context prefix. Anthropic-style contextual retrieval uses a
// short document synopsis; 40 words is enough for "what this file is about"
// without drowning the chunk itself.
const introWordLimit = 40

// DocContext is the per-document (and per-section) metadata prepended to a
// chunk before embedding and FTS. It is never returned to API/MCP callers.
type DocContext struct {
	Title       string
	HeadingPath string
	Intro       string
}

type contentSection struct {
	text        string
	headingPath string
}

// EnrichChunk prepends 1–2 sentences of document context to chunk text.
// The original chunk is not modified; the return value is what gets embedded
// and indexed for FTS.
func EnrichChunk(chunkText string, ctx DocContext) string {
	prefix := BuildContextPrefix(ctx)
	if prefix == "" {
		return chunkText
	}
	return prefix + "\n\n" + chunkText
}

// BuildContextPrefix returns the deterministic context sentences, or "" when
// there is nothing useful to say. Same inputs always produce the same output
// so the embedding cache key is stable across reindexes.
func BuildContextPrefix(ctx DocContext) string {
	title := strings.TrimSpace(ctx.Title)
	heading := strings.TrimSpace(ctx.HeadingPath)
	intro := strings.TrimSpace(ctx.Intro)

	var b strings.Builder
	switch {
	case title != "" && heading != "":
		b.WriteString("This chunk is from the document \"")
		b.WriteString(title)
		b.WriteString("\", section \"")
		b.WriteString(heading)
		b.WriteString("\".")
	case title != "":
		b.WriteString("This chunk is from the document \"")
		b.WriteString(title)
		b.WriteString("\".")
	case heading != "":
		b.WriteString("This chunk is from section \"")
		b.WriteString(heading)
		b.WriteString("\".")
	}
	if intro != "" {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString("The document is about: ")
		b.WriteString(intro)
		if !strings.HasSuffix(intro, ".") {
			b.WriteByte('.')
		}
	}
	return b.String()
}

// EnrichHeading prepends the document title to an isolated heading_path so
// heading embeddings are not title-only. Deterministic: same path and
// heading_path always produce the same string.
func EnrichHeading(filePath, headingPath string) string {
	headingPath = strings.TrimSpace(headingPath)
	title := headingDocumentTitle(headingPath, filePath)
	if title == "" {
		return headingPath
	}
	if headingPath == "" {
		return "This heading is from the document \"" + title + "\"."
	}
	return "This heading is from the document \"" + title + "\". " + headingPath
}

// ContentHashOf is sha256 of the exact bytes that will be sent to the embedder.
func ContentHashOf(embedText string) store.ContentHash {
	return sha256.Sum256([]byte(embedText))
}

func headingDocumentTitle(headingPath, filePath string) string {
	if headingPath != "" {
		first := headingPath
		if i := strings.Index(headingPath, " / "); i >= 0 {
			first = headingPath[:i]
		}
		first = strings.TrimSpace(first)
		if strings.HasPrefix(first, "# ") && !strings.HasPrefix(first, "##") {
			t := strings.TrimSpace(strings.TrimPrefix(first, "# "))
			if t != "" {
				return t
			}
		}
	}
	return titleFromPath(filePath)
}

func titleFromPath(path string) string {
	base := filepath.Base(path)
	if base == "." || base == string(filepath.Separator) || base == "" {
		return ""
	}
	if ext := filepath.Ext(base); ext != "" {
		base = strings.TrimSuffix(base, ext)
	}
	return base
}

// extractFileContext returns document title (first H1, else filename) and the
// first ~40 words of body after YAML front matter and heading lines.
func extractFileContext(path, content string) DocContext {
	title := markdownH1(content)
	if title == "" {
		title = titleFromPath(path)
	}
	return DocContext{
		Title: title,
		Intro: firstWords(bodyForIntro(content), introWordLimit),
	}
}

func markdownH1(content string) string {
	body := stripFrontMatter(content)
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "# ") && !strings.HasPrefix(trimmed, "##") {
			t := strings.TrimSpace(strings.TrimPrefix(trimmed, "# "))
			t = strings.TrimRight(t, "#")
			t = strings.TrimSpace(t)
			if t != "" {
				return t
			}
		}
	}
	return ""
}

func stripFrontMatter(content string) string {
	content = strings.TrimPrefix(content, "\xef\xbb\xbf")
	lines := strings.Split(content, "\n")
	if len(lines) == 0 {
		return content
	}
	if strings.TrimRight(lines[0], " \t") != "---" {
		return content
	}
	for j := 1; j < len(lines); j++ {
		if strings.TrimRight(lines[j], " \t") == "---" {
			return strings.Join(lines[j+1:], "\n")
		}
	}
	return ""
}

func bodyForIntro(content string) string {
	body := stripFrontMatter(content)
	var b strings.Builder
	inFence := false
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if trimmed == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(trimmed)
		if wordCount(b.String()) >= introWordLimit {
			break
		}
	}
	return b.String()
}

func firstWords(s string, n int) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	if len(fields) > n {
		fields = fields[:n]
	}
	return strings.Join(fields, " ")
}

func wordCount(s string) int {
	n := 0
	inWord := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			inWord = false
			continue
		}
		if !inWord {
			n++
			inWord = true
		}
	}
	return n
}

func makeChunk(text, filename, path, hash string, ctx DocContext, enrich bool) chunk {
	embed := text
	if enrich {
		embed = EnrichChunk(text, ctx)
	}
	return chunk{
		text:        text,
		embedText:   embed,
		filename:    filename,
		path:        path,
		hash:        hash,
		contentHash: ContentHashOf(embed),
	}
}

func asSections(ss []string) []contentSection {
	out := make([]contentSection, 0, len(ss))
	for _, s := range ss {
		out = append(out, contentSection{text: s})
	}
	return out
}

// splitMarkdownSections splits on ## / ### the same way splitByHeadings does,
// but also records the ATX heading stack so each section knows its heading_path.
func splitMarkdownSections(text string) []contentSection {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	var sections []contentSection
	var current strings.Builder
	var stack []string

	path := func() string {
		return strings.Join(stack, " / ")
	}
	flush := func() {
		if current.Len() == 0 {
			return
		}
		sections = append(sections, contentSection{text: current.String(), headingPath: path()})
		current.Reset()
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		isSplit := strings.HasPrefix(trimmed, "## ") || strings.HasPrefix(trimmed, "### ")
		if isSplit && current.Len() > 0 {
			flush()
		}
		if level, title := parseATXHeading(trimmed); level > 0 {
			label := strings.Repeat("#", level) + " " + title
			for len(stack) > 0 {
				topLevel := 0
				for _, ch := range stack[len(stack)-1] {
					if ch == '#' {
						topLevel++
						continue
					}
					break
				}
				if topLevel >= level {
					stack = stack[:len(stack)-1]
					continue
				}
				break
			}
			stack = append(stack, label)
		}
		current.WriteString(line)
		current.WriteString("\n")
	}
	flush()
	return sections
}

func parseATXHeading(trimmed string) (int, string) {
	if !strings.HasPrefix(trimmed, "#") {
		return 0, ""
	}
	level := 0
	for _, ch := range trimmed {
		if ch == '#' {
			level++
			continue
		}
		break
	}
	if level < 1 || level > 6 || level >= len(trimmed) {
		return 0, ""
	}
	next := trimmed[level]
	if next != ' ' && next != '\t' {
		return 0, ""
	}
	rest := strings.TrimSpace(trimmed[level+1:])
	rest = strings.TrimRight(rest, "#")
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return 0, ""
	}
	return level, rest
}
