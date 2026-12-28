package webui

import (
	"embed"
	"fmt"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed i18n/*.yaml
var dictionaryFiles embed.FS

// defaultLanguage answers browsers which prefer none of the dictionaries.
const defaultLanguage = "en"

var interfaceLanguages = []string{defaultLanguage, "ru"}

type dictionary map[string]string

func loadDictionaries() (map[string]dictionary, error) {
	out := make(map[string]dictionary, len(interfaceLanguages))
	for _, lang := range interfaceLanguages {
		data, err := dictionaryFiles.ReadFile("i18n/" + lang + ".yaml")
		if err != nil {
			return nil, err
		}
		var values dictionary
		if err := yaml.Unmarshal(data, &values); err != nil {
			return nil, fmt.Errorf("interface dictionary %s: %w", lang, err)
		}
		out[lang] = values
	}
	return out, nil
}

// language picks the supported language the browser weighs highest.
func language(acceptLanguage string) string {
	best, weight := defaultLanguage, 0.0
	for _, item := range strings.Split(acceptLanguage, ",") {
		tag, params, _ := strings.Cut(item, ";")
		primary, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(tag)), "-")
		q := 1.0
		if value, ok := strings.CutPrefix(strings.TrimSpace(params), "q="); ok {
			parsed, err := strconv.ParseFloat(value, 64)
			if err != nil {
				continue
			}
			q = parsed
		}
		if q <= weight {
			continue
		}
		for _, lang := range interfaceLanguages {
			if primary == lang {
				best, weight = lang, q
			}
		}
	}
	return best
}
