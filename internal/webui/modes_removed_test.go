package webui

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The approved palette, and text in its colours which stays readable on every
// surface made from it: at least 4.5 to 1, level AA of WCAG.
func TestStaticFilesHaveOnePalette(t *testing.T) {
	content, err := staticFiles.ReadFile("static/ui.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(content)
	contains(t, css,
		"--bg:light-dark(#f7f8f7,#191c23);", "--side:light-dark(#ebeceb,#262930);", "--fg:light-dark(#23272f,#f1f1f3);",
		"--muted:light-dark(#60616a,#b8b9c0);", "--accent:light-dark(#376957,#8bcbb2);")
	if n := strings.Count(css, "--bg:"); n != 1 {
		t.Errorf("%d palettes", n)
	}
	type colour [3]float64
	colours := map[string][2]colour{}
	for _, m := range regexp.MustCompile(`--([\w-]+):light-dark\((#\w+),(#\w+)\)`).FindAllStringSubmatch(css, -1) {
		var pair [2]colour
		for i, hex := range m[2:] {
			if len(hex) == 4 {
				hex = "#" + strings.Repeat(hex[1:2], 2) + strings.Repeat(hex[2:3], 2) + strings.Repeat(hex[3:], 2)
			}
			var r, g, b int
			if _, err := fmt.Sscanf(hex, "#%02x%02x%02x", &r, &g, &b); err != nil {
				t.Fatalf("%s: %v", hex, err)
			}
			pair[i] = colour{float64(r), float64(g), float64(b)}
		}
		colours[m[1]] = pair
	}
	mixes := regexp.MustCompile(`--([\w-]+):color-mix\(in srgb,var\(--([\w-]+)\) (\d+)%,var\(--([\w-]+)\)\)`).FindAllStringSubmatch(css, -1)
	for _, m := range mixes {
		var share float64
		if _, err := fmt.Sscan(m[3], &share); err != nil {
			t.Fatal(err)
		}
		var pair [2]colour
		for i := range pair {
			for j := range pair[i] {
				pair[i][j] = (colours[m[2]][i][j]*share + colours[m[4]][i][j]*(100-share)) / 100
			}
		}
		colours[m[1]] = pair
	}
	luminance := func(c colour) float64 {
		sum := 0.0
		for i, weight := range []float64{.2126, .7152, .0722} {
			v := c[i] / 255
			if v <= .04045 {
				v /= 12.92
			} else {
				v = math.Pow((v+.055)/1.055, 2.4)
			}
			sum += weight * v
		}
		return sum
	}
	for text, surfaces := range map[string][]string{
		"fg": {"bg", "side", "wash", "active", "warn", "hl-inserted", "hl-deleted"}, "muted": {"bg", "side", "wash"},
		"accent": {"bg", "side", "wash", "active"}, "on-accent": {"accent"},
		"hl-keyword": {"side"}, "hl-string": {"side"}, "hl-comment": {"side"}, "hl-number": {"side"},
		"hl-name": {"side"}, "hl-tag": {"side"}, "hl-variable": {"side"},
	} {
		for _, surface := range surfaces {
			for i, theme := range []string{"light", "dark"} {
				if colours[text] == ([2]colour{}) || colours[surface] == ([2]colour{}) {
					t.Fatalf("no colour %s or %s", text, surface)
				}
				a, b := luminance(colours[text][i]), luminance(colours[surface][i])
				if ratio := (max(a, b) + .05) / (min(a, b) + .05); ratio < 4.5 {
					t.Errorf("%s: %s on %s has a contrast of %.2f", theme, text, surface, ratio)
				}
			}
		}
	}
}

// The former interfaces and the map of documents are gone with their routes,
// files, styles and words.
func TestPageServesNoFormerInterface(t *testing.T) {
	b := visit(t, Options{Searcher: &fakeSearcher{}}).signIn()
	for _, target := range []string{"/ui/graph/handbook", "/ui/similar/handbook/guides/assembly.md",
		"/ui/architecture/handbook/guides/assembly.md", "/ui/static/map.js", "/ui/static/mountains.svg"} {
		if code := b.get(target).Code; code != http.StatusNotFound {
			t.Errorf("%s: %d", target, code)
		}
	}
	for _, target := range []string{"/ui/r/handbook/guides/assembly.md", "/ui/r/handbook/guides/", "/ui/search?q=bracket"} {
		for _, lang := range interfaceLanguages {
			lacks(t, b.get(target, "Accept-Language", lang).Body.String(),
				"atlas", "map.js", "data-graph", "data-pane", `class="map`, "data-mode", `class="modes"`, "Издание", "Edition")
		}
	}
	for _, name := range []string{"ui.css", "ui.js", "theme.js", "reader.js"} {
		content, err := staticFiles.ReadFile("static/" + name)
		if err != nil {
			t.Fatal(err)
		}
		lacks(t, string(content), "atlas", ".map-", ".panes", "station", "edition", "data-mode", "dataset.mode", "setMode",
			"off-chapter", "mountains", "--serif", "--size")
	}
	dictionaries, err := loadDictionaries()
	if err != nil {
		t.Fatal(err)
	}
	for lang, words := range dictionaries {
		for key := range words {
			if key == "map" || key == "mode" || key == "library" || key == "previous_chapter" || strings.HasPrefix(key, "mode_") ||
				strings.HasPrefix(key, "text_size") || strings.HasPrefix(key, "map_") || strings.HasPrefix(key, "layer_") {
				t.Errorf("%s still has %s", lang, key)
			}
		}
	}
}

// A browser can still hold the choice of a former interface with its theme and
// text size: they change nothing. The theme of the console is kept, also from
// the time when it had no name of its own, and is there before the page is
// painted. Set CHROME_PATH to Chrome or Chromium to run this test.
func TestFormerPreferencesInBrowser(t *testing.T) {
	chrome := os.Getenv("CHROME_PATH")
	if chrome == "" {
		t.Skip("CHROME_PATH is not set")
	}
	b := visit(t, Options{}).signIn()
	page := b.get("/ui/r/handbook/guides/assembly.md").Body.String()
	// Records the theme between the theme script and the style sheet.
	page = strings.Replace(page, `<link rel="stylesheet"`, `<script>early = document.documentElement.dataset.theme || 'system'</script><link rel="stylesheet"`, 1)
	mux := http.NewServeMux()
	mux.Handle("GET /ui/static/", b.handler)
	// Only the markup is passed on: the policy of the real page forbids frames.
	mux.HandleFunc("GET /document", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, page)
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<pre></pre><script>
const open = (stored) => new Promise((done) => {
  if (stored) {
    localStorage.clear();
    for (const [name, value] of Object.entries(stored)) localStorage.setItem('vedasila-' + name, value);
  }
  const frame = document.createElement('iframe');
  frame.src = '/document';
  frame.width = 1200;
  frame.onload = () => done(frame.contentWindow);
  document.body.append(frame);
});
const look = (win) => {
  const doc = win.document, style = (selector) => win.getComputedStyle(doc.querySelector(selector));
  return [win.early, style('body').backgroundColor, style('nav.tree').display, style('.prose').fontSize].join(' ');
};
(async () => {
  const out = [];
  for (const mode of ['edition', 'atlas']) {
    for (const theme of ['light', 'dark']) {
      const other = theme === 'light' ? 'dark' : 'light';
      out.push(look(await open({ mode, ['theme-' + mode]: other, ['size-' + mode]: '21', 'theme-console': theme })));
    }
  }
  const plain = look(await open({}));
  out.push('ignored ' + (look(await open({ mode: 'edition', 'theme-edition': 'dark' })) === plain &&
    look(await open({ mode: 'edition', 'theme-edition': 'light' })) === plain));
  out.push('unnamed ' + look(await open({ theme: 'dark' })));
  const win = await open({});
  const before = win.vedasilaView.theme();
  win.vedasilaView.toggleTheme();
  const kept = win.vedasilaView.theme(), again = await open();
  out.push('remembered ' + (kept !== before && again.early === kept));
  again.vedasilaView.toggleTheme();
  out.push('system ' + ((await open()).early === 'system'));
  document.querySelector('pre').textContent = out.join('\n');
})();
</script>`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, chrome, "--headless", "--disable-gpu", "--no-sandbox", "--no-first-run",
		"--user-data-dir="+t.TempDir(), "--virtual-time-budget=10000", "--dump-dom", server.URL+"/").Output()
	if err != nil {
		t.Fatalf("browser: %v", err)
	}
	const light, dark = "light rgb(247, 248, 247) block 15px\n", "dark rgb(25, 28, 35) block 15px\n"
	contains(t, string(out), "<pre>"+light+dark+light+dark+"ignored true\nunnamed "+dark+"remembered true\nsystem true</pre>")
}
