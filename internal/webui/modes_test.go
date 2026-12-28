package webui

import (
	"io/fs"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const githubURL = "https://github.com/vibak-mutant/vedasila"

// The page is complete without a script and offers no choice of an interface.
func TestPageServesOneInterface(t *testing.T) {
	b := visit(t, Options{Searcher: &fakeSearcher{}}).signIn()
	w := b.get("/ui/r/handbook/guides/assembly.md")
	body := w.Body.String()
	contains(t, body,
		`data-address="/ui/r/handbook/guides/assembly.md" data-title="Assembly guide"`,
		`<script src="/ui/static/theme.js"></script>`, `<script src="/ui/static/reader.js" defer></script>`)
	if n := strings.Count(body, `id="assembly-guide"`); n != 1 {
		t.Errorf("%d titles", n)
	}
	// Early choice: the theme script stands before the style sheet and does not wait.
	if strings.Index(body, "theme.js") > strings.Index(body, "ui.css") {
		t.Error("the style sheet comes first")
	}
	// What needs a script is hidden until one shows it.
	for _, part := range []string{`<button type="button" class="star" hidden`, `<button type="button" class="focus" hidden`,
		`<button type="button" class="theme" hidden`, `<label class="chapters" hidden>`, `<div class="end" hidden>`, `class="shelf-open" hidden>`} {
		contains(t, body, part)
	}
	// The project is linked from the header and from the menu of a narrow screen.
	// Apart from these two links the page names no other origin.
	contains(t, body,
		`<a class="github" href="`+githubURL+`" rel="noopener noreferrer" title="GitHub" aria-label="GitHub"><svg`,
		`<div class="drawer-only"><a class="github" href="`+githubURL+`" rel="noopener noreferrer"><svg`)
	if n := strings.Count(body, githubURL); n != 2 {
		t.Errorf("%d links to the project", n)
	}
	lacks(t, strings.ReplaceAll(body, githubURL, ""), "data-mode", `class="modes"`, `class="size"`, `class="hero"`, "Edition", "data-scripted", "<style", "style=", "<script>", "https://", "http://")
	if policy := w.Header().Get("Content-Security-Policy"); policy != contentPolicy || strings.Contains(policy, "unsafe") {
		t.Errorf("policy %q", policy)
	}
	// Pages which are no document have no address to keep.
	lacks(t, b.get("/ui/r/handbook/guides/").Body.String(), "data-address", `class="star"`)
	lacks(t, b.get("/ui/r/handbook/nope.md").Body.String(), "data-address")
	lacks(t, b.get("/ui/login").Body.String(), "data-reader")
}

func TestStaticFilesOfTheInterface(t *testing.T) {
	b := visit(t, Options{})
	for _, name := range []string{"reader.js", "theme.js"} {
		w := b.get("/ui/static/" + name)
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/javascript") || w.Body.Len() == 0 {
			t.Errorf("%s: %d %v", name, w.Code, w.Header())
		}
	}
	// Nothing comes from elsewhere, and no code is made from text.
	foreign := regexp.MustCompile(`(?i)https?://|url\(\s*['"]?//|@import|\beval\(|new Function|setAttribute\('style'|document\.write`)
	for _, name := range []string{"ui.css", "ui.js", "theme.js", "reader.js"} {
		content, err := staticFiles.ReadFile("static/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if found := foreign.FindString(string(content)); found != "" {
			t.Errorf("%s holds %q", name, found)
		}
	}
	css, err := fs.ReadFile(staticFiles, "static/ui.css")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(css), "{") != strings.Count(string(css), "}") {
		t.Error("the braces of the style sheet do not match")
	}
}

// Everything which the scripts look for in the page is there, and every string
// of the page is in the dictionaries.
func TestScriptsAndTemplateAgree(t *testing.T) {
	template, err := fs.ReadFile(templateFiles, "templates/layout.html")
	if err != nil {
		t.Fatal(err)
	}
	dictionaries, err := loadDictionaries()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`\.T\.(\w+)`).FindAllStringSubmatch(string(template), -1) {
		for lang, words := range dictionaries {
			if words[m[1]] == "" {
				t.Errorf("%s lacks %s", lang, m[1])
			}
		}
	}
	class := regexp.MustCompile(`class="([^"{]*)`)
	var classes []string
	for _, m := range class.FindAllStringSubmatch(string(template), -1) {
		classes = append(classes, strings.Fields(m[1])...)
	}
	selector := regexp.MustCompile(`(?:querySelector(?:All)?|\bpart)\('([^']+)'\)`)
	for _, name := range []string{"reader.js"} {
		script, err := fs.ReadFile(staticFiles, "static/"+name)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range selector.FindAllStringSubmatch(string(script), -1) {
			for _, c := range regexp.MustCompile(`\.([a-z][\w-]*)`).FindAllStringSubmatch(m[1], -1) {
				if !slices.Contains(classes, c[1]) {
					t.Errorf("%s looks for %q: no such class in the page", name, m[1])
				}
			}
		}
	}
}

func TestLeadingTitle(t *testing.T) {
	for body, title := range map[string]string{
		"<h1 id=\"a\">A</h1>\n<p>x</p>\n":                                       "<h1 id=\"a\">A</h1>\n",
		"<div class=\"alias\" id=\"o\"></div>\n<h1 id=\"a\">A</h1>\n<p>x</p>\n": "<div class=\"alias\" id=\"o\"></div>\n<h1 id=\"a\">A</h1>\n",
		"<div class=\"alias\" id=\"o\"></div>\n<p>x</p>\n":                      "",
		"<p>x</p>\n<h1 id=\"a\">A</h1>\n":                                       "",
		"<h1 id=\"a\">A":                                                        "",
		"<div class=\"alias\" id=\"o\"></div>":                                  "",
		"":                                                                      "",
	} {
		got, rest := leadingTitle([]byte(body))
		if string(got) != title || string(got)+string(rest) != body {
			t.Errorf("%q: %q and %q", body, got, rest)
		}
	}
}
