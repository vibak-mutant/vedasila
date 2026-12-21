// Package sectionmeta describes the scope of a passage independently of its Git revision.
package sectionmeta

import (
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

type Meta struct {
	SectionDate string `json:"section_date,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Environment string `json:"environment,omitempty"`
	ObservedOn  string `json:"observed_on,omitempty"`
	ValidFrom   string `json:"valid_from,omitempty"`
	ValidUntil  string `json:"valid_until,omitempty"`
}

type Intent struct {
	Environment, AsOf string
	Current           bool
}

var dateToken = regexp.MustCompile(`\b(\d{4}-\d\d-\d\d|\d\d\.\d\d\.\d{4})\b`)
var queryWords = regexp.MustCompile(`[\pL\pN]+(?:['’][\pL\pN]+)*`)
var words = regexp.MustCompile(`[\pL\pN]+`)

func iso(s string) string {
	for _, layout := range []string{time.DateOnly, "02.01.2006"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format(time.DateOnly)
		}
	}
	return ""
}

func env(s string) string {
	var prod, test bool
	for _, w := range words.FindAllString(strings.ToLower(s), -1) {
		switch {
		case slices.Contains(terms.Prod, w):
			prod = true
		case slices.Contains(terms.Test, w):
			test = true
		}
	}
	switch {
	case prod && test:
		return "mixed"
	case prod:
		return "prod"
	case test:
		return "test"
	}
	return ""
}

func Question(query string) Intent {
	q := strings.ToLower(query)
	v := Intent{Environment: env(q)}
	if v.Environment == "mixed" {
		v.Environment = ""
	}
	// A question comparing two dates does not select just one of them.
	if dates := dateToken.FindAllString(q, 2); len(dates) == 1 {
		v.AsOf = iso(dates[0])
	}
	tokens := words.FindAllString(q, -1)
	if strings.ContainsAny(q, "'’") {
		tokens = append(tokens, queryWords.FindAllString(q, -1)...)
	}
	for _, w := range tokens {
		if slices.Contains(terms.Current, w) {
			v.Current = true
		}
	}
	return v
}
func (v Intent) Active() bool { return v.Current || v.AsOf != "" || v.Environment != "" }

// Signal is a bounded displacement in an existing relevance ranking. An
// observation records a day of evidence. It never establishes an interval.
func (v Intent) Signal(m Meta, today string) int {
	score := 0
	if v.Environment != "" {
		switch m.Environment {
		case v.Environment:
			score += 4
		case "test", "prod":
			score -= 8
		}
	}
	when := v.AsOf
	if when == "" && v.Current {
		when = today
	}
	if when != "" {
		switch {
		case m.ValidFrom != "" && when < m.ValidFrom || m.ValidUntil != "" && when >= m.ValidUntil:
			score -= 12
		case m.ValidFrom != "" || m.ValidUntil != "":
			score += 6
		}
	}
	if v.AsOf != "" {
		dated := m.ObservedOn
		if dated == "" {
			dated = m.SectionDate
		}
		switch {
		case dated == v.AsOf:
			score += 8
		case dated > v.AsOf:
			score -= 8
		}
	} else if v.Current {
		switch m.Kind {
		case "historical", "experiment", "proposal":
			score -= 6
		case "instruction", "reference":
			score += 2
		}
	}
	return score
}

// Describe uses section titles and directory conventions; a source-controlled
// annotation immediately below an actual Markdown heading can override them.
func Describe(filename, title string) Meta {
	p := "/" + strings.ToLower(filename) + "/"
	h := strings.ToLower(title)
	titleWords := words.FindAllString(h, -1)
	m := Meta{Environment: env(h)}
	if m.Environment == "" {
		m.Environment = env(path.Dir(filename))
	}
	switch {
	case containsTerm(titleWords, terms.Proposal) || strings.Contains(p, "/proposals/"):
		m.Kind = "proposal"
	case containsTerm(titleWords, terms.Historical) || strings.Contains(p, "/archive/"):
		m.Kind = "historical"
	case containsTerm(titleWords, terms.Experiment) || strings.Contains(p, "/research/") || strings.Contains(p, "/benchmarks."):
		m.Kind = "experiment"
	case strings.Contains(p, "/runbooks/"):
		m.Kind = "instruction"
	case strings.Contains(p, "/services/"):
		m.Kind = "reference"
	}
	if ds := dateToken.FindAllString(h, 2); len(ds) == 1 {
		m.SectionDate = iso(ds[0])
	}
	if m.SectionDate == "" && m.Kind == "experiment" {
		if ds := dateToken.FindAllString(path.Base(filename), 2); len(ds) == 1 {
			m.SectionDate = iso(ds[0])
		}
	}
	return m
}

// ApplyDeclaration overlays validated author fields on the scope inherited from a parent.
func ApplyDeclaration(m Meta, declaration string) Meta {
	if declaration == "" {
		return m
	}
	// Reject the whole declaration on malformed fields or inconsistent dates.
	raw, ok := strings.CutPrefix(strings.TrimSpace(declaration), "<!-- kb-section ")
	if !ok {
		return m
	}
	raw, ok = strings.CutSuffix(raw, " -->")
	if !ok {
		return m
	}
	override := m
	seen := map[string]bool{}
	for _, field := range strings.Fields(raw) {
		k, val, ok := strings.Cut(field, "=")
		if !ok || seen[k] {
			return m
		}
		seen[k] = true
		switch k {
		case "kind":
			switch val {
			case "instruction", "reference", "historical", "experiment", "proposal":
				override.Kind = val
			default:
				return m
			}
		case "environment":
			switch val {
			case "prod", "test", "mixed":
				override.Environment = val
			default:
				return m
			}
		case "valid_from", "valid_until", "observed_on":
			if iso(val) == "" || iso(val) != val {
				return m
			}
			switch k {
			case "valid_from":
				override.ValidFrom = val
			case "valid_until":
				override.ValidUntil = val
			case "observed_on":
				override.ObservedOn = val
			}
		default:
			return m
		}
	}
	if override.ValidFrom != "" && override.ValidUntil != "" && override.ValidFrom >= override.ValidUntil {
		return m
	}
	return override
}
