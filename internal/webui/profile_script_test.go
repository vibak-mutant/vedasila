package webui

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

// headings has the ids which the profile uses, and a section in a closed block.
const headings = "# Page\n\n## New Key\n\n## Copy Key\n\n## MCP URL\n\n## Copy URL\n\n??? note \"More\"\n\n    ### Hidden part\n\n    Text.\n"

// A document can have headings with the ids of the profile, but not its
// sections. TestProfileInBrowser checks that the script tells them apart.
func TestDocumentCannotMakeProfileSections(t *testing.T) {
	source := handbook()
	source.files["handbook"]["docs/keys.md"] = headings
	page := visit(t, Options{Source: source}).signIn().get("/ui/r/handbook/keys.md").Body.String()
	contains(t, page, `id="new-key"`, `id="copy-key"`, `id="mcp-url"`, `id="copy-url"`)
	lacks(t, page, `class="new-key"`, `class="mcp-url"`)
}

func TestProfileOffersTheServerAddress(t *testing.T) {
	s, _, _ := newKeySite(t)
	_, page := s.reader().signIn().get(profilePath)
	// The script completes the address. Without it the path is still right.
	shows(t, page, `<section class="mcp-url">`, `<code id="mcp-url">/mcp</code>`, `id="copy-url" hidden`)
}

// The checks which profileHarness makes for each width and for the document.
var (
	profileWidths = []int{320, 375, 700, 1280}
	profileChecks = []string{
		"address", "labels", "layout-before",
		"key-copied", "url-copied",
		"key-refused", "url-refused",
		"key-absent", "url-absent",
		"layout-after",
	}
	documentChecks = []string{"headings-kept", "nothing-copied", "opened-at-load", "opened-by-link"}
)

// profileHarness clicks through the framed pages and writes one line for each
// check. The lines hold no text of the pages, since one of them shows a key.
const profileHarness = `<pre></pre><script>
const report = document.querySelector('pre');
const check = (where, name, ok) => { report.textContent += ['check', where, name, ok === true].join(' ') + '\n'; };
const pause = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const until = async (done) => {
  for (let i = 0; i < 50 && !done(); i++) await pause(20);
  return done();
};
// The markup as the server sent it, which no script has touched.
const served = async (path) => new DOMParser().parseFromString(await (await fetch(path)).text(), 'text/html');

// Replaces the clipboard of one frame: 'works', 'refused' or 'absent'.
function clipboard(view, mode) {
  const copied = [];
  const writeText = async (text) => {
    if (mode === 'refused') throw new view.DOMException('refused', 'NotAllowedError');
    copied.push(text);
  };
  Object.defineProperty(view.navigator, 'clipboard', { configurable: true, value: mode === 'absent' ? undefined : { writeText } });
  return copied;
}

// Every part is visible and within the page, which does not scroll sideways.
function fits(doc) {
  const width = doc.documentElement.clientWidth;
  const parts = [...doc.querySelectorAll('.key-state, .keys summary, #new-key, #copy-key, #mcp-url, #copy-url')];
  // Two states, one revocation, two texts and their buttons.
  return parts.length === 7 && doc.documentElement.scrollWidth <= width && parts.every((part) => {
    const box = part.getBoundingClientRect();
    return box.width > 0 && box.height > 0 && box.left >= 0 && box.right <= width;
  });
}

// Clicks what lies at the middle of the button, so that a covered one fails. The
// button must have the label of the server then: another text has another size.
async function press(doc, button, label) {
  button.scrollIntoView({ block: 'center' });
  const box = button.getBoundingClientRect();
  const hit = doc.elementFromPoint(box.left + box.width / 2, box.top + box.height / 2);
  if (hit !== button || button.textContent !== label) return false;
  hit.click();
  await pause(50);
  return true;
}

async function profile(frame, page) {
  const view = frame.contentWindow, doc = frame.contentDocument, where = frame.width;
  const key = page.getElementById('new-key').textContent, url = location.origin + '/mcp';
  const label = (name) => page.getElementById('copy-' + name).textContent;
  check(where, 'address', doc.getElementById('mcp-url').textContent === url);
  // A result shows only if it differs from the label before the click.
  check(where, 'labels', ['key', 'url'].every((name) => {
    const button = doc.getElementById('copy-' + name), { done, selected } = button.dataset;
    return button.textContent === label(name) && new Set(['', label(name), done, selected]).size === 4;
  }));
  check(where, 'layout-before', fits(doc));
  for (const [mode, suffix] of [['works', 'copied'], ['refused', 'refused'], ['absent', 'absent']]) {
    for (const [name, text] of [['key', key], ['url', url]]) {
      const button = doc.getElementById('copy-' + name);
      const selection = view.getSelection();
      selection.removeAllRanges();
      // Takes back the result of the click before, which could be the same.
      button.textContent = label(name);
      const copied = clipboard(view, mode);
      const pressed = await press(doc, button, label(name));
      const selected = selection.toString();
      const right = mode === 'works'
        ? copied.length === 1 && copied[0] === text && selected === '' && button.textContent === button.dataset.done
        : copied.length === 0 && selected === text && button.textContent === button.dataset.selected;
      check(where, name + '-' + suffix, pressed && text.length > 0 && right);
    }
  }
  // The buttons now have their longest texts.
  check(where, 'layout-after', fits(doc));
}

async function ordinary(frame) {
  const view = frame.contentWindow, doc = frame.contentDocument;
  const block = doc.querySelector('details.admonition'), target = doc.getElementById('hidden-part');
  const shown = () => {
    const box = target.getBoundingClientRect();
    return block.open && box.height > 0 && box.top >= -1 && box.bottom <= view.innerHeight + 1;
  };
  check('document', 'opened-at-load', await until(shown));

  const plain = await served('/document');
  const copied = clipboard(view, 'works');
  const ids = ['new-key', 'copy-key', 'mcp-url', 'copy-url'];
  for (const id of ids) doc.getElementById(id).click();
  await pause(50);
  check('document', 'headings-kept', ids.every((id) => {
    const heading = doc.getElementById(id);
    return heading.textContent !== '' && heading.outerHTML === plain.getElementById(id).outerHTML;
  }));
  check('document', 'nothing-copied', copied.length === 0 && view.getSelection().toString() === '');

  view.location.hash = '#new-key';
  await pause(50);
  block.open = false;
  view.location.hash = '#hidden-part';
  check('document', 'opened-by-link', await until(shown));
}

onload = async () => {
  try {
    const page = await served('/profile');
    for (const frame of document.querySelectorAll('iframe.profile')) await profile(frame, page);
    await ordinary(document.getElementById('document'));
    report.textContent += 'finished\n';
  } catch (error) {
    // The message could quote a page.
    report.textContent += 'stopped by ' + error.name + '\n';
  }
};
</script>`

// Only a browser can tell whether the profile fits a phone and the script works:
// set CHROME_PATH to Chrome or Chromium to run this test.
func TestProfileInBrowser(t *testing.T) {
	chrome := os.Getenv("CHROME_PATH")
	if chrome == "" {
		t.Skip("CHROME_PATH is not set")
	}
	s, _, _ := newKeySite(t)
	b := s.reader().signIn()
	form := b.form()
	form.Set("name", strings.Repeat("W", 60))
	res, issued := b.create(form)
	id := shownKey.FindStringSubmatch(issued)
	if id == nil {
		t.Fatalf("no key: %s", answered(res, issued))
	}
	b.post("/ui/profile/keys/"+id[2]+"/revoke", b.form())
	res, issued = b.create(b.form())
	if !shownKey.MatchString(issued) {
		t.Fatalf("no second key: %s", answered(res, issued))
	}
	source := handbook()
	source.files["handbook"]["docs/keys.md"] = headings
	document := visit(t, Options{Source: source}).signIn().get("/ui/r/handbook/keys.md").Body.String()

	mux := http.NewServeMux()
	// Only the markup is passed on: the policy of the real page forbids frames.
	for path, page := range map[string]string{"/profile": issued, "/document": document} {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(page))
		})
	}
	mux.Handle("GET /ui/static/", s.handler.Load())
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<!doctype html>\n")
		for _, width := range profileWidths {
			fmt.Fprintf(w, `<iframe class="profile" src="/profile" width="%d" height="900" style="border:0"></iframe>`, width)
		}
		fmt.Fprint(w, `<iframe id="document" src="/document#hidden-part" width="800" height="600"></iframe>`, profileHarness)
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

	results := map[string]string{}
	for _, row := range regexp.MustCompile(`(?m)check (\w+) ([\w-]+) (true|false)$`).FindAllStringSubmatch(string(out), -1) {
		results[row[1]+" "+row[2]] = row[3]
	}
	expect := func(where string, names []string) {
		for _, name := range names {
			switch results[where+" "+name] {
			case "true":
			case "false":
				t.Errorf("%s: %s failed", where, name)
			default:
				t.Errorf("%s: %s did not run", where, name)
			}
		}
	}
	for _, width := range profileWidths {
		expect(fmt.Sprint(width), profileChecks)
	}
	expect("document", documentChecks)
	if stopped := regexp.MustCompile(`(?m)stopped by \w+$`).FindString(string(out)); stopped != "" {
		t.Errorf("the harness %s", stopped)
	}
}
