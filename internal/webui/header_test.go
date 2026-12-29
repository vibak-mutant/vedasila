package webui

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/vibak-mutant/vedasila/internal/indexer"
)

// The search line keeps a usable width whatever the names beside it. Only a
// browser can tell: set CHROME_PATH to Chrome or Chromium to run this test.
func TestHeaderLeavesRoomForSearch(t *testing.T) {
	chrome := os.Getenv("CHROME_PATH")
	if chrome == "" {
		t.Skip("CHROME_PATH is not set")
	}
	const name = "alexander.konstantinov@development.example.org"
	names := map[string][]string{
		"one":  {"knowledge-base"},
		"many": {"platform-engineering-knowledge-base-archive", "knowledge-base"},
	}
	mux := http.NewServeMux()
	for variant, repos := range names {
		source := &fakeSource{files: map[string]map[string]string{}}
		for _, repo := range repos {
			source.repos = append(source.repos, indexer.RepoConfig{Name: repo})
			source.files[repo] = map[string]string{"index.md": "# Page\n"}
		}
		b := visit(t, Options{Source: source, Searcher: &fakeSearcher{}})
		w := httptest.NewRecorder()
		if err := b.handler.sessions.start(w, httptest.NewRequest(http.MethodGet, "/ui/", nil), session{Method: methodAPIKey, User: name}, false); err != nil {
			t.Fatal(err)
		}
		b.cookie = w.Result().Cookies()[0]
		// Only the markup is passed on: the policy of the real page forbids frames.
		page := b.get("/ui/r/"+repos[0]+"/index.md", "Accept-Language", "ru").Body.String()
		contains(t, page, `title="`+name+`"`, `type="search"`)
		mux.HandleFunc("GET /"+variant, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(page))
		})
		if variant == "one" {
			mux.Handle("GET /ui/static/", b.handler)
		}
	}
	// The link to the profile takes its place too.
	s, _, _ := newKeySite(t)
	s.options.Searcher = &fakeSearcher{}
	s.restart(nil)
	_, account := s.reader().signIn().get(oidcPage)
	contains(t, account, `<a class="account"`, `type="search"`)
	mux.HandleFunc("GET /account", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(account))
	})
	s.options.Source = clients()
	s.restart(nil)
	_, french := s.reader().signIn().open(s.server.URL+"/ui/r/beta-kb/index.md", "Accept-Language", "fr")
	contains(t, french, `<html lang="fr">`, `class="client"`, `class="account"`)
	mux.HandleFunc("GET /french", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(french))
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		for _, variant := range []string{"one", "many", "account", "french"} {
			for _, width := range []int{320, 390, 699, 700, 768, 999, 1000, 1099, 1100, 1440} {
				fmt.Fprintf(w, `<iframe src="/%s" title="%s" width="%d" height="600" style="border:0"></iframe>`, variant, variant, width)
			}
		}
		fmt.Fprint(w, `<pre></pre><script>
onload = () => {
  for (const frame of document.querySelectorAll('iframe')) {
    const doc = frame.contentDocument, header = doc.querySelector('header.top');
    const width = (selector) => Math.round(header.querySelector(selector).getBoundingClientRect().width);
    document.querySelector('pre').textContent += ['measured', frame.title, frame.width, width('input[type=search]'), width('.user'), header.scrollWidth].join(' ') + '\n';
  }
};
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
	rows := regexp.MustCompile(`measured (\w+) (\d+) (\d+) (\d+) (\d+)`).FindAllStringSubmatch(string(out), -1)
	if len(rows) != 40 {
		t.Fatalf("%d measurements in:\n%s", len(rows), out)
	}
	for _, row := range rows {
		var n [4]int
		for i := range n {
			n[i], _ = strconv.Atoi(row[i+2])
		}
		width, search, user, content := n[0], n[1], n[2], n[3]
		t.Logf("%s, %d px: search %d, name %d", row[1], width, search, user)
		if search < 235 || content > width || (user > 0) != (width >= 1000) {
			t.Errorf("%s, %d px: search %d, name %d, content %d", row[1], width, search, user, content)
		}
	}
}
