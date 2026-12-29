'use strict';
// Loads the children of a folder when it is first opened, drives the menu
// button, the search dropdown and the theme switch, and opens the block which
// hides a linked section. Every page, link and search works without this script,
// except unopened folders.
const tree = document.querySelector('nav.tree');
const burger = document.querySelector('button.burger');

function signIn() {
  const here = location.pathname + location.search;
  // The browser carries the fragment through the sign-in redirects.
  location.assign('/ui/login?next=' + encodeURIComponent(here) + location.hash);
}

// The provider of a sign-in does not return the fragment, so the server keeps
// the section of the requested page.
const oidc = document.getElementById('oidc');
if (oidc && location.hash.length > 1) oidc.href += '&section=' + encodeURIComponent(location.hash.slice(1));

async function load(folder) {
  const box = folder.querySelector(':scope > div');
  if (!folder.open || box.querySelector('ul') || folder.dataset.loading) return;
  folder.dataset.loading = 'true';
  box.textContent = tree.dataset.loading;
  try {
    const response = await fetch(folder.dataset.fragment, { credentials: 'same-origin', cache: 'no-store' });
    if (response.status === 401) return signIn();
    // The menu of the repository changed since the page was made.
    if (response.status === 409) return location.reload();
    if (!response.ok) throw new Error('unavailable');
    // The server escapes the fragment. The content policy runs no inline script.
    box.innerHTML = await response.text();
  } catch {
    box.textContent = tree.dataset.error;
  } finally {
    delete folder.dataset.loading;
  }
}

// The list of repositories or workspaces closes when the reader turns elsewhere.
function closeSwitchers(except) {
  for (const box of document.querySelectorAll('details.repos[open], details.spaces[open], details.language[open]')) {
    if (!box.contains(except)) box.open = false;
  }
}
document.addEventListener('click', (event) => closeSwitchers(event.target));
document.addEventListener('keydown', (event) => {
  if (event.key !== 'Escape') return;
  const picker = event.target.closest?.('details.language[open]');
  closeSwitchers(null);
  if (picker) {
    event.preventDefault();
    picker.querySelector('summary').focus();
  }
});

// A list of workspaces is narrowed by the words of its search line, each of
// which has to be in the name, the ID or a source. Enter opens the first left.
for (const finder of document.querySelectorAll('input.finder')) {
  const box = finder.closest('.findable');
  const rows = [...box.querySelectorAll('li[data-find]')]
    .map((row) => ({ row, text: (row.textContent + ' ' + row.dataset.find).toLowerCase() }));
  const narrow = () => {
    const words = finder.value.toLowerCase().split(/\s+/).filter(Boolean);
    for (const { row, text } of rows) row.hidden = !words.every((word) => text.includes(word));
    box.querySelector('.find-none').hidden = rows.some(({ row }) => !row.hidden);
  };
  finder.hidden = false;
  finder.addEventListener('input', narrow);
  finder.addEventListener('keydown', (event) => {
    if (event.key === 'Enter' && !event.isComposing) box.querySelector('li[data-find]:not([hidden]) a')?.click();
  });
  // The browser can bring back the text of the line with the page.
  addEventListener('pageshow', narrow);
  if (box instanceof HTMLDetailsElement) {
    box.addEventListener('toggle', () => {
      if (!box.open) {
        finder.value = '';
        narrow();
      } else if (matchMedia('(hover: hover)').matches) {
        // On a touch screen this would raise the keyboard over the list.
        finder.focus();
      }
    });
  }
}

function menu(open) {
  document.body.classList.toggle('drawer', open);
  burger.setAttribute('aria-expanded', String(open));
}

if (tree) {
  // toggle does not bubble.
  tree.addEventListener('toggle', (event) => {
    // The switcher of repositories is a details element too, without a fragment.
    if (event.target instanceof HTMLDetailsElement && event.target.dataset.fragment) load(event.target);
  }, true);
}
if (burger) {
  burger.addEventListener('click', () => menu(!document.body.classList.contains('drawer')));
  document.addEventListener('keydown', (event) => { if (event.key === 'Escape' && !event.defaultPrevented) menu(false); });
  document.querySelector('main').addEventListener('click', () => menu(false));
}

// The dropdown of the search line. A new query drops the request of the former
// one, which also ends its search on the server.
const searchForm = document.getElementById('search-form');
const panel = searchForm?.querySelector('.search-panel');
const DEBOUNCE_MS = 300;
if (panel) {
  const field = searchForm.querySelector('input[type=search]');
  const box = panel.querySelector('.search-results');
  let timer;
  let pending;

  const drop = () => {
    clearTimeout(timer);
    pending?.abort();
    pending = undefined;
  };
  const say = (text) => {
    const line = document.createElement('p');
    line.className = 'search-message';
    line.textContent = text;
    box.replaceChildren(line);
  };
  const run = async () => {
    const request = new AbortController();
    pending = request;
    say(panel.dataset.loading);
    try {
      const response = await fetch('/ui/search/results?' + new URLSearchParams(new FormData(searchForm)),
        { credentials: 'same-origin', cache: 'no-store', signal: request.signal });
      if (response.status === 401) return signIn();
      if (response.status === 503 && response.headers.has('Retry-After')) return say(panel.dataset.busy);
      if (!response.ok) return say(panel.dataset.error);
      const html = await response.text();
      // The server escapes the fragment. The content policy runs no inline script.
      if (!request.signal.aborted) box.innerHTML = html;
    } catch {
      if (!request.signal.aborted) say(panel.dataset.error);
    }
  };
  const changed = (delay) => {
    drop();
    if (field.value.trim().length < 2) box.replaceChildren();
    else timer = setTimeout(run, delay);
  };
  const open = () => {
    if (!panel.hidden) return;
    menu(false);
    closeSwitchers(null);
    panel.hidden = false;
    if (!box.firstChild) changed(0);
  };
  const close = () => {
    panel.hidden = true;
    if (pending) box.replaceChildren();
    drop();
  };

  field.addEventListener('focus', open);
  field.addEventListener('click', open);
  field.addEventListener('input', () => {
    open();
    changed(DEBOUNCE_MS);
  });
  // The filters are part of the form by their form attribute or by their place.
  panel.addEventListener('change', () => changed(0));
  // Enter leaves for the page of results, which searches on its own.
  searchForm.addEventListener('submit', drop);
  const outside = (event) => { if (!searchForm.contains(event.target)) close(); };
  document.addEventListener('click', outside);
  document.addEventListener('focusin', outside);
  document.addEventListener('keydown', (event) => {
    if (event.key !== 'Escape' || panel.hidden) return;
    event.preventDefault();
    close();
  });
  // A page restored from the history shows no dropdown.
  addEventListener('pageshow', close);
} else {
  // On the page of results a changed filter searches again.
  document.querySelector('.search-page')?.addEventListener('change', () => searchForm.requestSubmit());
}

// Ctrl+K or ⌘K goes to the search line.
const searchField = searchForm?.querySelector('input[type=search]');
if (searchField) {
  const apple = /Mac|iPhone|iPad/.test(navigator.platform);
  const hint = searchForm.querySelector('kbd');
  hint.textContent = apple ? '⌘ K' : 'Ctrl K';
  hint.hidden = false;
  searchField.setAttribute('aria-keyshortcuts', apple ? 'Meta+K' : 'Control+K');
  document.addEventListener('keydown', (event) => {
    if (event.defaultPrevented || event.isComposing || event.code !== 'KeyK' || event.altKey || event.shiftKey ||
        (apple ? !event.metaKey || event.ctrlKey : !event.ctrlKey || event.metaKey)) return;
    event.preventDefault();
    searchField.focus();
    searchField.select();
  });
}

for (const button of document.querySelectorAll('button.theme')) {
  button.hidden = false;
  button.addEventListener('click', () => vedasilaView.toggleTheme());
}

// The profile offers two texts to copy. They are looked up within its sections,
// which no document can make: a heading of a document may have the same id.
function copies(code, button) {
  if (!code || !button) return;
  button.hidden = false;
  button.addEventListener('click', async () => {
    try {
      await navigator.clipboard.writeText(code.textContent);
      button.textContent = button.dataset.done;
    } catch {
      // Browsers offer the clipboard over HTTPS and on loopback only. Elsewhere
      // the text is selected for the reader to copy.
      getSelection().selectAllChildren(code);
      button.textContent = button.dataset.selected;
    }
  });
}

// The address of the MCP endpoint, as this browser reaches the server.
const mcpURL = document.querySelector('section.mcp-url #mcp-url');
if (mcpURL) {
  mcpURL.textContent = location.origin + '/mcp';
  copies(mcpURL, document.querySelector('section.mcp-url #copy-url'));
}

// A new personal key is shown once. The script stores it nowhere and takes it
// off a page which the browser may keep for its history.
const newKey = document.querySelector('section.new-key');
if (newKey) {
  copies(newKey.querySelector('#new-key'), newKey.querySelector('#copy-key'));
  addEventListener('pagehide', () => newKey.remove());
}

// A section inside a collapsed block is opened before it is scrolled to.
function reveal() {
  let target;
  try {
    target = document.getElementById(decodeURIComponent(location.hash.slice(1)));
  } catch {
    return;
  }
  let hidden = false;
  for (let box = target?.closest('article details'); box; box = box.parentElement.closest('article details')) {
    hidden ||= !box.open;
    box.open = true;
  }
  if (hidden) target.scrollIntoView();
}
addEventListener('hashchange', reveal);
reveal();
