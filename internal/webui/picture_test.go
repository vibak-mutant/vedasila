package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/indexer"
)

const (
	pngBody  = "\x89PNG\r\n\x1a\nsynthetic"
	jpegBody = "\xff\xd8\xff\xe0synthetic"
	gifBody  = "GIF89asynthetic"
	webpBody = "RIFF\x10\x00\x00\x00WEBPsynthetic"
	svgBody  = "\ufeff<?xml version=\"1.0\"?>\n<!-- drawing -->\n<!DOCTYPE svg>\n" +
		`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"><script>alert(1)</script></svg>`
)

func gallery() *fakeSource {
	return &fakeSource{
		repos: []indexer.RepoConfig{{Name: "gallery", Path: "docs"}},
		files: map[string]map[string]string{"gallery": {
			"docs/page.md":       "![P](img/a.png) ![G](img/gone.png) [broken](gone.md)\n",
			"docs/img/a.png":     pngBody,
			"docs/img/b.JPG":     jpegBody,
			"docs/img/c.gif":     gifBody,
			"docs/img/d.webp":    webpBody,
			"docs/img/e.svg":     svgBody,
			"docs/img/f.png":     svgBody,
			"docs/img/g.svg":     "<html><body><script>alert(1)</script></body></html>",
			"docs/img/h.png":     "password: synthetic",
			"docs/img/i.svg":     "not <svg/>",
			"docs/img/j.txt":     pngBody,
			"docs/img/large.png": pngBody + strings.Repeat("a", maxPictureBytes),
			"docs/img/limit.png": pngBody + strings.Repeat("a", maxPictureBytes-len(pngBody)),
			"outside/secret.png": pngBody,
		}},
	}
}

func TestPicturesAreServedByContent(t *testing.T) {
	b := visit(t, Options{Source: gallery()}).signIn()
	for name, want := range map[string]struct{ contentType, body string }{
		"img/a.png": {"image/png", pngBody}, "img/b.JPG": {"image/jpeg", jpegBody},
		"img/c.gif": {"image/gif", gifBody}, "img/d.webp": {"image/webp", webpBody},
		// The content decides, not the name.
		"img/e.svg": {"image/svg+xml", svgBody}, "img/f.png": {"image/svg+xml", svgBody},
	} {
		w := b.get("/ui/img/gallery/" + name)
		if w.Code != http.StatusOK || w.Body.String() != want.body || w.Header().Get("Content-Type") != want.contentType {
			t.Errorf("%s: %d %q, %d bytes", name, w.Code, w.Header().Get("Content-Type"), w.Body.Len())
		}
		policy := w.Header().Get("Content-Security-Policy")
		for _, part := range []string{"default-src 'none'", "sandbox", "frame-ancestors 'none'"} {
			if !strings.Contains(policy, part) {
				t.Errorf("%s: policy %q", name, policy)
			}
		}
		// Neither scripts nor the origin of the reader are granted to it.
		if strings.Contains(policy, "script") || strings.Contains(policy, "allow-") || strings.Contains(policy, "'self'") {
			t.Errorf("%s: policy %q", name, policy)
		}
		if w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Cache-Control") != "no-store" ||
			w.Header().Get("Cross-Origin-Resource-Policy") != "same-origin" {
			t.Errorf("%s: headers %v", name, w.Header())
		}
	}
	if w := b.get("/ui/img/gallery/img/limit.png"); w.Code != http.StatusOK || w.Body.Len() != maxPictureBytes {
		t.Errorf("largest picture: %d, %d bytes", w.Code, w.Body.Len())
	}
	for _, target := range []string{
		"img/g.svg", "img/h.png", "img/i.svg", "img/j.txt", "page.md", "img/large.png", "img/gone.png",
		"img/", "img", "", "outside/secret.png",
	} {
		if w := b.get("/ui/img/gallery/" + target); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "synthetic") {
			t.Errorf("%q: %d %q", target, w.Code, w.Body.String())
		}
	}
	for _, target := range []string{
		"/ui/img/gallery/%2e%2e/outside/secret.png", "/ui/img/gallery/img%2f..%2f..%2foutside%2fsecret.png",
		"/ui/img/gallery/..%2foutside%2fsecret.png", "/ui/img/other/img/a.png",
	} {
		if w := b.get(target); w.Code == http.StatusOK || strings.Contains(w.Body.String(), "synthetic") {
			t.Errorf("%q: %d %q", target, w.Code, w.Body.String())
		}
	}
	if weight := pictureMemory; !b.handler.pictures.TryAcquire(int64(weight)) {
		t.Error("answered pictures still hold memory")
	}
}

// An SVG file is known by the name of its first element alone: what follows
// that name does not decide.
func TestSVGIsKnownByItsFirstElement(t *testing.T) {
	const ns = ` xmlns="http://www.w3.org/2000/svg"`
	drawings := map[string]string{
		// An editor can keep its own copy of the drawing in the root tag.
		"long.svg": "<svg" + ns + ` content="` + strings.Repeat("a", 2*maxSVGProlog) + `"><rect/></svg>`,
		// Old exports name their namespaces by entities of their own DTD.
		"entities.svg": `<?xml version="1.0" encoding="iso-8859-1"?>` + "\n" +
			`<!DOCTYPE svg PUBLIC "-//W3C//DTD SVG 1.1//EN" "http://www.w3.org/Graphics/SVG/1.1/DTD/svg11.dtd" [` + "\n" +
			`<!ENTITY ns_extend "http://ns.example.com/Extensibility/1.0/">` + "\n" +
			"]>\n<svg" + ns + ` xmlns:x="&ns_extend;"><script>alert(1)</script></svg>`,
		"prefixed.svg": `<?xml version="1.0"?><!-- > <html> --><s:svg xmlns:s="http://www.w3.org/2000/svg"/>`,
		"newline.svg":  "<svg\n" + ns + "></svg>",
	}
	others := map[string]string{
		"page.svg":    "<!doctype html><html><body><svg/></body></html>",
		"longer.svg":  `<svgx` + ns + `/>`,
		"prefix.svg":  `<svg:html xmlns:svg="http://www.w3.org/1999/xhtml"/>`,
		"text.svg":    "password: <svg/>",
		"comment.svg": "<!-- <svg> -->",
		"dtd.svg":     `<!DOCTYPE svg [<!ENTITY a "<svg>">]>`,
		"space.svg":   "< svg" + ns + "/>",
		"end.svg":     "</svg>",
		"late.svg":    "<!--" + strings.Repeat("a", maxSVGProlog) + "--><svg" + ns + "/>",
		"cut.svg":     "<svg",
	}
	files := map[string]string{}
	for _, set := range []map[string]string{drawings, others} {
		for name, body := range set {
			files["docs/"+name] = body
		}
	}
	source := &fakeSource{
		repos: []indexer.RepoConfig{{Name: "gallery", Path: "docs"}},
		files: map[string]map[string]string{"gallery": files},
	}
	b := visit(t, Options{Source: source}).signIn()
	for name, body := range drawings {
		w := b.get("/ui/img/gallery/" + name)
		if w.Code != http.StatusOK || w.Body.String() != body || w.Header().Get("Content-Type") != "image/svg+xml" {
			t.Errorf("%s: %d %q", name, w.Code, w.Header().Get("Content-Type"))
		}
		if w.Header().Get("Content-Security-Policy") != svgPolicy || !strings.HasSuffix(svgPolicy, "; sandbox") ||
			w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: headers %v", name, w.Header())
		}
	}
	for name := range others {
		if w := b.get("/ui/img/gallery/" + name); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d %q", name, w.Code, w.Header().Get("Content-Type"))
		}
	}
}

// A picture of the source keeps its title, as an external one does.
func TestPictureTitles(t *testing.T) {
	for source, want := range map[string]string{
		`![Bracket](img/bracket.png "Front")`:         `<img src="/ui/img/r/guides/img/bracket.png" alt="Bracket" title="Front" loading="lazy">`,
		"![B](img/b.png)":                             `<img src="/ui/img/r/guides/img/b.png" alt="B" loading="lazy">`,
		"![B][ref]\n\n[ref]: img/b.png 'Side'":        `<img src="/ui/img/r/guides/img/b.png" alt="B" title="Side" loading="lazy">`,
		`![B](img/b.png "a \"<b>\" &amp; c")`:         `<img src="/ui/img/r/guides/img/b.png" alt="B" title="a &quot;&lt;b&gt;&quot; &amp; c" loading="lazy">`,
		`![B](https://example.org/b.png "a &amp; b")`: `<a href="https://example.org/b.png" rel="noopener noreferrer" title="a &amp; b">B</a>`,
		`[L](gauge.md "\"x\"")`:                       `<a href="/ui/r/r/guides/gauge.md" title="&quot;x&quot;">L</a>`,
	} {
		want = "<p>" + want + "</p>\n"
		if got, _ := renderPage(t, source+"\n"); got != want {
			t.Errorf("%q:\n got %q\nwant %q", source, got, want)
		}
	}
}

// A picture is given to a signed-in reader only.
func TestPicturesNeedASession(t *testing.T) {
	b := visit(t, Options{Source: gallery()})
	w := b.get("/ui/img/gallery/img/a.png")
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/ui/login?next=") ||
		strings.Contains(w.Body.String(), "synthetic") {
		t.Errorf("without a session: %d %q", w.Code, w.Body.String())
	}
	b.cookie = &http.Cookie{Name: cookieName, Value: "forged"}
	if w := b.get("/ui/img/gallery/img/a.png"); w.Code != http.StatusSeeOther {
		t.Errorf("forged session: %d", w.Code)
	}
}

// A missing picture and a broken link leave the page whole.
func TestMissingPicturesDoNotBreakThePage(t *testing.T) {
	b := visit(t, Options{Source: gallery()}).signIn()
	code, body, _ := b.page("/ui/r/gallery/page.md")
	if code != http.StatusOK {
		t.Fatal(code)
	}
	contains(t, body, `<img src="/ui/img/gallery/img/a.png" alt="P"`, `<img src="/ui/img/gallery/img/gone.png" alt="G"`,
		`<a href="/ui/r/gallery/gone.md">broken</a>`)
}

// The library of diagrams is loaded, and inline styles are allowed, on a page
// with a diagram only.
func TestDiagramPagesAlone(t *testing.T) {
	b := visit(t, Options{Source: repository(map[string]string{
		"plain.md":   "# Plain\n\n```sh\nmermaid\n```\n",
		"diagram.md": "# Diagram\n\n!!! note\n    ```mermaid\n    flowchart LR\n        A-->B\n    ```\n",
	})}).signIn()
	for target, diagram := range map[string]bool{"/ui/r/r/plain.md": false, "/ui/r/r/diagram.md": true} {
		// The second visit takes the kept result.
		for range 2 {
			w := b.get(target)
			body, policy := w.Body.String(), w.Header().Get("Content-Security-Policy")
			if strings.Contains(body, "/ui/static/mermaid.min.js") != diagram ||
				strings.Contains(body, "/ui/static/diagrams.js") != diagram ||
				strings.Contains(body, "data-diagram-error=") != diagram ||
				strings.Contains(policy, "'unsafe-inline'") != diagram {
				t.Errorf("%s: %q\n%s", target, policy, body)
			}
			if !strings.Contains(policy, "script-src 'self';") || strings.Contains(policy, "unsafe-eval") ||
				strings.Contains(policy, "http") || strings.Count(policy, "'unsafe-inline'") > 1 {
				t.Errorf("%s: policy %q", target, policy)
			}
			if regexpInlineScript.MatchString(body) {
				t.Errorf("%s: inline script in %s", target, body)
			}
		}
	}
}

// vendoredDiagrams is the digest of dist/mermaid.min.js of the release named in
// licenses/README.md.
const vendoredDiagrams = "581ed7d74bd9048d0e3a91363927d72ef22942d7722546b27f7cc29e35390eb8"

func TestDiagramLibraryIsTheVendoredRelease(t *testing.T) {
	b := visit(t, Options{}) // the library is public, as the style sheet is
	for _, encoding := range []string{"", "gzip, br"} {
		w := b.get("/ui/static/mermaid.min.js", "Accept-Encoding", encoding)
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/javascript; charset=utf-8" ||
			w.Header().Get("Vary") != "Accept-Encoding" {
			t.Fatalf("%q: %d %v", encoding, w.Code, w.Header())
		}
		body := w.Body.Bytes()
		if encoding != "" {
			if w.Header().Get("Content-Encoding") != "gzip" {
				t.Fatalf("%q: not compressed", encoding)
			}
			unpacked, err := gzip.NewReader(bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			if body, err = io.ReadAll(unpacked); err != nil {
				t.Fatal(err)
			}
		}
		if sum := sha256.Sum256(body); hex.EncodeToString(sum[:]) != vendoredDiagrams {
			t.Errorf("%q: digest %x", encoding, sum)
		}
		tag := w.Header().Get("ETag")
		again := b.get("/ui/static/mermaid.min.js", "Accept-Encoding", encoding, "If-None-Match", tag)
		if tag == "" || again.Code != http.StatusNotModified || again.Body.Len() != 0 {
			t.Errorf("%q: revalidation %q %d", encoding, tag, again.Code)
		}
	}
}

// A script element with a source only, never one with its code.
var regexpInlineScript = regexp.MustCompile(`<script(?: defer)?>|<script[^>]*>[^<]|\son[a-z]+="`)
