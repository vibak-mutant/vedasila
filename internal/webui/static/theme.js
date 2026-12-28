'use strict';
// Applies the theme which the reader chose, and reading without panels, before
// the page is painted. Without this script the page is in the theme of the
// system. Only settings of the interface are kept here, for every reader of
// this browser: nothing about documents. What earlier versions kept for other
// interfaces is not read.
(() => {
  const root = document.documentElement;
  const system = matchMedia('(prefers-color-scheme: dark)');
  const chosen = {}; // holds the choices where storage is forbidden
  const read = (name) => {
    if (name in chosen) return chosen[name];
    try {
      return localStorage.getItem('vedasila-' + name);
    } catch {
      return null;
    }
  };
  const write = (name, value) => {
    chosen[name] = value;
    try {
      if (value === null) localStorage.removeItem('vedasila-' + name);
      else localStorage.setItem('vedasila-' + name, value);
    } catch {
      // The choice then lasts until the page is left.
    }
  };
  // The name of the setting is that of earlier versions, which first kept it
  // as "theme": a choice made there stays.
  const THEME = 'theme-console';
  const former = read('theme');
  if (former !== null) {
    if (read(THEME) === null) write(THEME, former);
    write('theme', null);
  }

  const theme = () => root.dataset.theme || (system.matches ? 'dark' : 'light');
  function apply() {
    const kept = read(THEME);
    if (kept === 'light' || kept === 'dark') root.dataset.theme = kept;
    else delete root.dataset.theme;
    root.toggleAttribute('data-focus', read('focus') === 'on');
  }
  const tell = () => document.dispatchEvent(new Event('themechange'));

  window.vedasilaView = {
    theme,
    toggleTheme() {
      const next = theme() === 'dark' ? 'light' : 'dark';
      // A choice which matches the system follows it again.
      write(THEME, next === (system.matches ? 'dark' : 'light') ? null : next);
      apply();
      tell();
    },
    toggleFocus() {
      write('focus', root.hasAttribute('data-focus') ? null : 'on');
      apply();
    },
  };
  system.addEventListener('change', () => { if (!root.dataset.theme) tell(); });
  // The style sheet shows the list of sections which needs a script.
  root.toggleAttribute('data-scripted', true);
  apply();
})();
