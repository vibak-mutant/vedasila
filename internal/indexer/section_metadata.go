package indexer

import (
	"sort"
	"strings"

	"github.com/vibak-mutant/vedasila/internal/markdown"
	"github.com/vibak-mutant/vedasila/internal/sectionmeta"
)

type metadataSpan struct {
	start int
	meta  sectionmeta.Meta
}

func metadataSpans(path, source string, headings []markdown.Heading) []metadataSpan {
	// The canonical parser numbers normalised lines. Retain offsets in the
	// original bytes so CRLF and non-ASCII text are safe for citation matching.
	starts := []int{0}
	for i := 0; i < len(source); i++ {
		switch source[i] {
		case '\r':
			if i+1 < len(source) && source[i+1] == '\n' {
				i++
			}
		case '\n':
		default:
			continue
		}
		starts = append(starts, i+1)
	}
	spans := []metadataSpan{{0, sectionmeta.Describe(path, "")}}
	type scopedDeclaration struct {
		end int
		raw string
	}
	var parents []scopedDeclaration
	for _, h := range headings {
		for len(parents) > 0 && parents[len(parents)-1].end <= h.LineStart {
			parents = parents[:len(parents)-1]
		}
		declaration := ""
		for i := h.LineStart + 1; i < h.LineEnd && i < len(starts); i++ {
			end := len(source)
			if i+1 < len(starts) {
				end = starts[i+1]
			}
			line := strings.TrimRight(source[starts[i]:end], " \t\r\n")
			if line != "" {
				if strings.HasPrefix(line, "<!-- kb-section ") {
					declaration = line
				}
				break
			}
		}
		m := sectionmeta.Describe(path, h.Title)
		if declaration != "" {
			parents = append(parents, scopedDeclaration{h.LineEnd, declaration})
		}
		for _, d := range parents {
			m = sectionmeta.ApplyDeclaration(m, d.raw)
		}
		spans = append(spans, metadataSpan{starts[h.LineStart], m})
	}
	return spans
}

func passageMeta(spans []metadataSpan, start, end int) *sectionmeta.Meta {
	i := sort.Search(len(spans), func(i int) bool { return spans[i].start > start })
	// A passage spanning two heading bodies cannot claim either scope.
	if i == 0 || i < len(spans) && spans[i].start < end {
		return &sectionmeta.Meta{}
	}
	return &spans[i-1].meta
}
