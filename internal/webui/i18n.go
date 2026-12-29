package webui

import (
	"embed"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed i18n/*.yaml
var dictionaryFiles embed.FS

// defaultLanguage answers browsers which prefer none of the dictionaries.
const defaultLanguage = "en"

var interfaceLanguages = []string{defaultLanguage, "ru", "es", "fr", "de"}

const languagePath = "/ui/language"
const languageCookie = "vedasila_language"

func (h *Handler) setLanguage(w http.ResponseWriter, r *http.Request) {
	if err := h.crossOrigin.Check(r); err != nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid language form", http.StatusBadRequest)
		return
	}
	lang := r.PostForm.Get("language")
	if _, ok := h.dictionaries[lang]; !ok {
		http.Error(w, "unsupported language", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: languageCookie, Value: lang, Path: "/ui/", MaxAge: 365 * 24 * 60 * 60,
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: usesHTTPS(r) || !loopbackHost(r.Host),
	})
	http.Redirect(w, r, languageReturn(r.PostForm.Get("return")), http.StatusSeeOther)
}

func languageReturn(raw string) string {
	u, err := url.Parse(raw)
	if err == nil && u.EscapedPath() == loginPath && (raw == loginPath || strings.HasPrefix(raw, loginPath+"?")) {
		before, q := u.Query(), url.Values{}
		if next := before.Get("next"); next != "" {
			q.Set("next", safeNext(next))
		}
		if section := sectionOf(before.Get("section")); section != "" {
			q.Set("section", section)
		}
		if len(q) > 0 {
			return loginPath + "?" + q.Encode()
		}
		return loginPath
	}
	return safeNext(raw)
}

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
