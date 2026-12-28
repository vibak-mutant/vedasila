'use strict';
// Marks the current section, offers the sections and the next document, hides
// the panels for reading without losing the place of the reader and keeps the
// favourites and the recent pages of this session. The page is complete without
// this script.
(() => {
  const view = window.vedasilaView;

  // Favourites and recent pages name documents, so they belong to one session:
  // the key holds its opaque name, and those of other sessions are removed.
  // Each workspace of a session has lists of its own. A page outside of all
  // workspaces, whose name is empty, has none.
  const PREFIX = 'vedasila-reader:';
  const { reader, workspace } = document.body.dataset;
  const session = reader ? PREFIX + reader : '';
  const key = !session || workspace === '' ? '' : session + (workspace ? ':' + workspace : '');
  function forget(except) {
    const kept = (name) => except && (name === except || name.startsWith(except + ':'));
    try {
      for (const name of Object.keys(localStorage)) {
        if (name.startsWith(PREFIX) && !kept(name)) localStorage.removeItem(name);
      }
    } catch {
      // Storage can be forbidden.
    }
  }
  // The sign-in page names no session: a mere look at it removes nothing.
  if (session) forget(session);
  for (const form of document.querySelectorAll('form.logout')) form.addEventListener('submit', () => forget(''));
  if (document.body.classList.contains('login') || !view) return;

  const article = document.querySelector('article');
  const prose = article.querySelector('.prose');
  const headline = article.querySelector('.headline');
  const outline = [...document.querySelectorAll('aside.toc a')];
  const picker = article.querySelector('.chapters');
  const select = picker.querySelector('select');
  const end = article.querySelector('.end');
  const nav = document.querySelector('nav.tree');
  const header = document.querySelector('header.top');

  // The next document is the next link of the tree. A folder which has not been
  // loaded hides what follows, so nothing is offered then.
  function following() {
    const items = [...nav.querySelectorAll('li > a:not(.external), details[data-fragment]')];
    const at = items.findIndex((item) => item.matches('a[aria-current=page]'));
    if (at < 0) return null;
    for (const item of items.slice(at + 1)) {
      // The next source of a workspace is another collection.
      if (item.matches('details.source')) return null;
      if (item.matches('a')) return item;
      if (!item.querySelector(':scope > div > ul')) return null;
    }
    return null;
  }
  function steps() {
    const next = end.querySelector('.next');
    const link = following();
    next.hidden = !link;
    if (link) {
      next.href = link.href;
      next.textContent = link.firstChild.textContent + ' →';
    }
    end.hidden = false;
  }
  // A folder which has been loaded can bring the next document.
  new MutationObserver(steps).observe(nav.querySelector(':scope > ul') || nav, { childList: true, subtree: true });

  // The section which a link of the page names.
  function find(hash) {
    try {
      return hash.length > 1 ? document.getElementById(decodeURIComponent(hash.slice(1))) : null;
    } catch {
      return null;
    }
  }

  // The list of sections, for a window without the table of contents.
  function fillPicker() {
    const entries = outline.map((link) => [link.getAttribute('href'), link.textContent, Number(link.parentElement.className.slice(-1)) - 2]);
    if (entries.length) entries.unshift(['', select.dataset.start, 0]);
    select.replaceChildren(...entries.map(([value, title, depth]) => new Option('\u2003'.repeat(Math.max(0, depth)) + title, value)));
    picker.hidden = entries.length < 2;
  }
  select.addEventListener('change', () => {
    const chosen = select.value;
    if (chosen) {
      location.hash = chosen;
      // The address may name the section already.
      find(chosen)?.scrollIntoView();
    } else {
      scrollTo(0, 0);
    }
  });

  // The current section in the table of contents.
  const sections = outline.map((link) => find(link.getAttribute('href')));
  let queued = false;
  function mark() {
    queued = false;
    if (!outline.length) return;
    const line = header.offsetHeight + 40;
    let at = -1;
    for (const [i, section] of sections.entries()) {
      if (section && section.getBoundingClientRect().top <= line) at = i;
    }
    if (scrollY > 0 && scrollY + innerHeight >= document.documentElement.scrollHeight - 2) at = outline.length - 1;
    for (const [i, link] of outline.entries()) {
      if (i === at) link.setAttribute('aria-current', 'true');
      else link.removeAttribute('aria-current');
    }
    select.value = at < 0 ? '' : outline[at].getAttribute('href');
  }
  function later() {
    if (!queued) requestAnimationFrame(mark);
    queued = true;
  }
  addEventListener('scroll', later, { passive: true });
  addEventListener('resize', later);

  // The place of the reader is the first visible block and where it stands. It
  // is measured before a change of the layout and restored after it.
  function place() {
    if (scrollY <= 0) return null;
    const line = header.offsetHeight;
    for (const block of [headline, ...prose.children]) {
      const box = block.getBoundingClientRect();
      if (box.height && box.bottom > line + 1) {
        // Inside a tall block the share of it which has been read counts: its
        // height changes with the width.
        return box.top < line ? { block, share: (line - box.top) / box.height } : { block, offset: box.top - line };
      }
    }
    return { block: end, offset: 0 };
  }
  function restore(from) {
    if (!from) {
      scrollTo(0, 0);
      return;
    }
    const box = from.block.getBoundingClientRect();
    const offset = 'share' in from ? -from.share * box.height : from.offset;
    scrollTo(0, scrollY + box.top - header.offsetHeight - offset);
  }

  const focus = header.querySelector('button.focus');
  const press = () => focus.setAttribute('aria-pressed', String(document.documentElement.hasAttribute('data-focus')));
  focus.hidden = false;
  focus.addEventListener('click', () => {
    menu(false);
    const from = place();
    view.toggleFocus();
    press();
    restore(from);
    later();
  });

  end.querySelector('.library').addEventListener('click', (event) => {
    // The article closes the menu on a click.
    event.stopPropagation();
    menu(true);
    const current = nav.querySelector('a[aria-current=page]') || nav.querySelector(':scope > ul a');
    current?.scrollIntoView({ block: 'center' });
    current?.focus({ preventScroll: true });
  });

  // Favourites and recent pages.
  const MAX_FAVOURITES = 100;
  const MAX_RECENT = 20;
  const pages = (list, most) => (Array.isArray(list) ? list : [])
    .filter((page) => typeof page?.url === 'string' && page.url.startsWith('/ui/r/') && typeof page.title === 'string').slice(0, most);
  let memory = { favourites: [], recent: [] };
  function shelf() {
    try {
      const stored = JSON.parse(localStorage.getItem(key));
      if (stored) memory = { favourites: pages(stored.favourites, MAX_FAVOURITES), recent: pages(stored.recent, MAX_RECENT) };
    } catch {
      // What this page knows is used.
    }
    return memory;
  }
  function keep(next) {
    memory = next;
    try {
      localStorage.setItem(key, JSON.stringify(next));
    } catch {
      // It then lasts until the page is left.
    }
    draw();
  }
  const { address, title } = document.body.dataset;
  const star = article.querySelector('.star');
  const dialog = document.querySelector('dialog.shelf');
  const opener = nav.querySelector('.shelf-open');
  function draw() {
    const { favourites, recent } = memory;
    star?.setAttribute('aria-pressed', String(favourites.some((page) => page.url === address)));
    opener.querySelector('.count').textContent = String(favourites.length);
    for (const [name, list] of Object.entries({ favourites, recent })) {
      const box = dialog.querySelector('ul.' + name);
      const rows = list.map((page) => {
        const row = document.createElement('li');
        const link = document.createElement('a');
        link.href = page.url;
        link.textContent = page.title;
        row.append(link);
        if (name === 'favourites') {
          const remove = document.createElement('button');
          remove.type = 'button';
          remove.textContent = '✕';
          remove.title = box.dataset.remove;
          remove.setAttribute('aria-label', box.dataset.remove + ': ' + page.title);
          remove.addEventListener('click', () => {
            const now = shelf();
            keep({ ...now, favourites: now.favourites.filter((other) => other.url !== page.url) });
          });
          row.append(remove);
        }
        return row;
      });
      if (!rows.length) {
        const row = document.createElement('li');
        row.className = 'empty';
        row.textContent = box.dataset.empty;
        rows.push(row);
      }
      box.replaceChildren(...rows);
    }
  }
  if (key) {
    const now = shelf();
    if (address) {
      const here = { url: address, title };
      const rename = (page) => (page.url === address ? here : page);
      keep({ favourites: now.favourites.map(rename), recent: [here, ...now.recent.filter((page) => page.url !== address)].slice(0, MAX_RECENT) });
    } else {
      draw();
    }
    opener.hidden = false;
    opener.addEventListener('click', () => {
      shelf();
      draw();
      menu(false);
      dialog.showModal();
    });
    dialog.querySelector('.close').addEventListener('click', () => dialog.close());
    dialog.addEventListener('click', (event) => { if (event.target === dialog) dialog.close(); });
    dialog.querySelector('.clear').addEventListener('click', () => keep({ ...shelf(), recent: [] }));
    if (star) {
      star.hidden = false;
      star.addEventListener('click', () => {
        const { favourites, recent } = shelf();
        const others = favourites.filter((page) => page.url !== address);
        keep({ recent, favourites: others.length < favourites.length ? others : [{ url: address, title }, ...favourites].slice(0, MAX_FAVOURITES) });
      });
    }
    addEventListener('storage', (event) => {
      // null: everything was removed.
      if (event.key !== key && event.key !== null) return;
      if (event.newValue === null) memory = { favourites: [], recent: [] };
      shelf();
      draw();
    });
  }

  press();
  fillPicker();
  steps();
  mark();
})();
