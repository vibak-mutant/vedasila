package webui

import (
	"net/http"
	"strings"
	"testing"
)

// A refused search names a source of another client. The page stays in its
// workspace and shows no document of the other one.
func TestRefusedSearchKeepsTheTreeOfItsWorkspace(t *testing.T) {
	b := visit(t, Options{Source: clients(), Searcher: &fakeSearcher{}}).signIn()
	for query, own := range map[string]string{
		"workspace=beta&repo=gamma-kb": `href="/ui/r/beta-kb/index.md"`,
		"workspace=beta&repo=omega-kb": `href="/ui/r/beta-kb/index.md"`,
		// Several sources: the labelled roots.
		"workspace=delta&repo=gamma-kb": `data-fragment="/ui/tree/delta-ops/?root"`,
	} {
		w := b.get("/ui/search?q=x&" + query)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", query, w.Code)
		}
		body := w.Body.String()
		contains(t, body, own)
		// The switcher lists every client, so look for its documents.
		for _, foreign := range []string{"/ui/r/gamma-kb/", "/ui/tree/gamma-kb/", "Gamma menu", "Gamma home"} {
			if strings.Contains(body, foreign) {
				t.Errorf("%s: the page shows %q", query, foreign)
			}
		}
	}
	// A source of the workspace still opens its own tree.
	contains(t, b.get("/ui/search?workspace=delta&repo=delta-ops").Body.String(), `href="/ui/r/delta-ops/index.md"`)
}
