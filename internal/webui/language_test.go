package webui

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestChooseInterfaceLanguage(t *testing.T) {
	b := visit(t, Options{Open: true})
	next := "/ui/r/handbook/guides/assembly.md?view=all"
	for _, lang := range interfaceLanguages {
		w := b.do("POST", languagePath, url.Values{"language": {lang}, "return": {next}})
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != next {
			t.Fatalf("%s: %d %q", lang, w.Code, w.Header().Get("Location"))
		}
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Name != languageCookie || !cookies[0].HttpOnly || cookies[0].Path != "/ui/" || cookies[0].MaxAge <= 0 || cookies[0].Value != lang || cookies[0].SameSite != http.SameSiteLaxMode {
			t.Fatalf("%s: preference cookie not set correctly", lang)
		}
		r := b.get(next, "Cookie", cookies[0].Name+"="+cookies[0].Value, "Accept-Language", "ja")
		if got := r.Header().Get("Content-Language"); got != lang {
			t.Errorf("%s: Content-Language %q", lang, got)
		}
		contains(t, r.Body.String(), `<html lang="`+lang+`">`, "Check the bracket.", `href="/ui/static/favicon.svg"`)
	}
	w := b.do("POST", languagePath, url.Values{"language": {"ja"}})
	if w.Code != http.StatusBadRequest || len(w.Result().Cookies()) != 0 {
		t.Error("unsupported language accepted")
	}
	w = b.do("POST", languagePath, url.Values{"language": {"fr"}, "return": {"https://outside.example.org/ui/"}})
	if w.Header().Get("Location") != "/ui/" {
		t.Error("external return accepted")
	}
	w = b.do("POST", languagePath, url.Values{"language": {"de"}}, "Sec-Fetch-Site", "cross-site")
	if w.Code != http.StatusForbidden || len(w.Result().Cookies()) != 0 {
		t.Error("cross-site preference write accepted")
	}
	w = b.get(next, "Cookie", languageCookie+"=ja", "Accept-Language", "es")
	if w.Header().Get("Content-Language") != "es" {
		t.Error("invalid preference prevented browser language detection")
	}
	w = b.get("/ui/static/favicon.svg")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/svg+xml" || !strings.Contains(w.Body.String(), "<svg") {
		t.Error("favicon not served")
	}
}

func TestInterfaceLanguagesInBrowser(t *testing.T) {
	chrome := os.Getenv("CHROME_PATH")
	if chrome == "" {
		t.Skip("CHROME_PATH is not set")
	}
	handler := newHandler(t, Options{Open: true, Source: clients(), Searcher: &fakeSearcher{}})
	login := newHandler(t, Options{})
	mux := http.NewServeMux()
	mux.HandleFunc("/ui/", func(w http.ResponseWriter, r *http.Request) {
		// The harness frames pages from the same test origin.
		res := httptest.NewRecorder()
		if r.URL.Path == loginPath {
			login.ServeHTTP(res, r)
		} else {
			handler.ServeHTTP(res, r)
		}
		for k, v := range res.Header() {
			if k != "X-Frame-Options" && k != "Content-Security-Policy" {
				w.Header()[k] = v
			}
		}
		w.WriteHeader(res.Code)
		_, _ = io.Copy(w, res.Body)
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<!doctype html>\n", languageHarness)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, chrome, "--headless", "--disable-gpu", "--no-sandbox", "--no-first-run",
		"--user-data-dir="+t.TempDir(), "--virtual-time-budget=30000", "--dump-dom", server.URL+"/").Output()
	if err != nil {
		t.Fatalf("browser: %v", err)
	}
	var expected []string
	for _, width := range []int{1280, 390} {
		for _, lang := range interfaceLanguages {
			expected = append(expected, fmt.Sprintf("language-%s-%d", lang, width))
		}
	}
	expected = append(expected, "language-reload", "language-catalogue", "language-login")
	for _, fault := range harnessFaults(string(out), expected) {
		t.Error(fault)
	}
}

const languageHarness = `<pre></pre><script>
const frame = document.createElement('iframe');
frame.height = 800;
frame.style.border = 0;
document.body.append(frame);
const page = '/ui/r/beta-kb/kubernetes/index.md?example=1';
const check = (name, ok) => { document.querySelector('pre').textContent += 'check ' + name + ' ' + Boolean(ok) + '\n'; };
const load = (act) => new Promise(done => {
  frame.addEventListener('load', () => done(frame.contentDocument), {once: true});
  act();
});
const labels = {
  en:'Search documents', ru:'Поиск по документам', es:'Buscar documentos',
  fr:'Rechercher des documents', de:'Dokumente suchen',
};
const fits = (doc, selector, width) => {
  const box = doc.querySelector(selector).getBoundingClientRect();
  return box.width > 0 && box.left >= 0 && box.right <= width;
};
(async () => {
  try {
    for (const width of [1280, 390]) {
      frame.width = width;
      let doc = await load(() => { frame.src = page; });
      for (const lang of Object.keys(labels)) {
        if (width < 700) doc.querySelector('.top .burger').click();
        const location = width < 700 ? '.drawer-preferences' : '.top';
        doc.querySelector(location + ' .language summary').click();
        const options = doc.querySelector(location + ' .language form');
        const option = options.querySelector('[value=' + lang + ']');
        let visible = fits(doc, location + ' .language form', width) && options.querySelectorAll('button').length === 5;
        if (width < 700) {
          const details = options.closest('details');
          const summary = details.querySelector('summary');
          option.focus();
          option.dispatchEvent(new frame.contentWindow.KeyboardEvent('keydown', {
            key: 'Escape', bubbles: true, cancelable: true
          }));
          visible &&= !details.open && doc.activeElement === summary && doc.body.classList.contains('drawer');
          summary.click();
        }
        doc = await load(() => option.click());
        check('language-' + lang + '-' + width, visible && doc.documentElement.lang === lang &&
          doc.querySelector('.top input[type=search]').placeholder === labels[lang] &&
          doc.location.pathname + doc.location.search === page &&
          doc.querySelector('.top .language [aria-current]').value === lang &&
          doc.querySelector('article').textContent.includes('Beta cluster') &&
          doc.documentElement.scrollWidth <= width);
      }
    }
    let doc = await load(() => frame.contentWindow.location.reload());
    check('language-reload', doc.documentElement.lang === 'de');
    doc = await load(() => { frame.src = '/ui/'; });
    check('language-catalogue', fits(doc, '.top .language', 390) && doc.documentElement.lang === 'de');
    doc = await load(() => { frame.src = '/ui/login'; });
    const icon = new URL(doc.querySelector('link[rel=icon]').href).pathname === '/ui/static/favicon.svg';
    doc.querySelector('main .language summary').click();
    const menu = fits(doc, 'main .language form', 390);
    doc = await load(() => doc.querySelector('main .language [value=fr]').click());
    check('language-login', icon && menu && doc.location.pathname === '/ui/login' &&
      doc.documentElement.lang === 'fr');
    document.querySelector('pre').textContent += 'finished\n';
  } catch (e) {
    document.querySelector('pre').textContent += 'stopped by ' + e + '\n';
  }
})();
</script>`
