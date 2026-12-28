package markdown

import (
	"errors"
	"strings"
)

// ExcerptHeading returns the path of the innermost section which contains the
// whole passage, or an empty path for a passage outside every section.
func ExcerptHeading(content, excerpt string) (string, error) {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	excerpt = strings.TrimSpace(strings.ReplaceAll(excerpt, "\r\n", "\n"))
	start := strings.Index(content, excerpt)
	if excerpt == "" || start < 0 || strings.LastIndex(content, excerpt) != start {
		return "", errors.New("excerpt is absent or ambiguous in source; use get_toc")
	}
	first := strings.Count(content[:start], "\n")
	last := first + strings.Count(excerpt, "\n")
	path := ""
	for _, h := range ParseHeadings(content) {
		if h.LineStart <= first && last < h.LineEnd {
			path = h.Path
		}
	}
	return path, nil
}
