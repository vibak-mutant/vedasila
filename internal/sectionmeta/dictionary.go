package sectionmeta

import (
	"embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed dictionaries/*.yaml
var sources embed.FS

type dictionary struct {
	Prod, Test, Current, Proposal, Historical, Experiment []string
}

var terms = defaults()
var languageCode = regexp.MustCompile("^[a-z]{2,3}$")

func defaults() dictionary {
	d, err := loadTerms("en,ru,de,fr,es", "")
	if err != nil {
		panic(err)
	}
	return d
}

// Configure must run once before starting any indexing or search workers.
func Configure(languages, dir string) error {
	if languages == "" {
		languages = "en,ru,de,fr,es"
	}
	d, err := loadTerms(languages, dir)
	if err == nil {
		terms = d
	}
	return err
}

func loadTerms(languages, dir string) (dictionary, error) {
	var all dictionary
	for _, lang := range strings.Split(languages, ",") {
		lang = strings.TrimSpace(lang)
		if !languageCode.MatchString(lang) {
			return dictionary{}, fmt.Errorf("invalid language code %q", lang)
		}
		name := lang + ".yaml"
		var b []byte
		var err error
		if dir != "" {
			b, err = os.ReadFile(filepath.Join(dir, name))
		}
		if dir == "" || os.IsNotExist(err) {
			b, err = sources.ReadFile("dictionaries/" + name)
		}
		if err != nil {
			return dictionary{}, err
		}
		var v dictionary
		decoder := yaml.NewDecoder(strings.NewReader(string(b)))
		decoder.KnownFields(true)
		if err := decoder.Decode(&v); err != nil {
			return dictionary{}, fmt.Errorf("%s: %w", name, err)
		}
		if decoder.Decode(new(dictionary)) != io.EOF {
			return dictionary{}, fmt.Errorf("%s: expected one YAML document", name)
		}
		fields := [][]string{v.Prod, v.Test, v.Current, v.Proposal, v.Historical, v.Experiment}
		for i, list := range fields {
			if len(list) == 0 {
				return dictionary{}, fmt.Errorf("%s: all six categories are required", name)
			}
			matcher := words
			if i == 2 {
				matcher = queryWords
			}
			for _, term := range list {
				token := term
				if i >= 3 {
					token = strings.TrimSuffix(token, "*")
				}
				if token == "" || matcher.FindString(token) != token || strings.ToLower(term) != term {
					return dictionary{}, fmt.Errorf("%s: invalid term in category %d", name, i)
				}
			}
		}
		all.Prod = append(all.Prod, v.Prod...)
		all.Test = append(all.Test, v.Test...)
		all.Current = append(all.Current, v.Current...)
		all.Proposal = append(all.Proposal, v.Proposal...)
		all.Historical = append(all.Historical, v.Historical...)
		all.Experiment = append(all.Experiment, v.Experiment...)
	}
	for _, w := range all.Prod {
		if slices.Contains(all.Test, w) {
			return dictionary{}, fmt.Errorf("conflicting environment term %q", w)
		}
	}
	return all, nil
}

func containsTerm(title []string, terms []string) bool {
	for _, term := range terms {
		prefix, partial := strings.CutSuffix(term, "*")
		if prefix == "" {
			continue
		}
		for _, word := range title {
			if word == prefix || (partial && strings.HasPrefix(word, prefix)) {
				return true
			}
		}
	}
	return false
}
