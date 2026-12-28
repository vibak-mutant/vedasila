'use strict';
// Draws the diagrams of a page. The source stays in place until its drawing is
// there, and shows again with a note when it cannot be drawn.
(() => {
  const figures = document.querySelectorAll('figure.diagram');
  if (!window.mermaid) return;
  const message = document.querySelector('main').dataset.diagramError;
  const system = matchMedia('(prefers-color-scheme: dark)');
  const prefix = 'mermaid-' + Math.random().toString(36).slice(2) + '-';
  let generation = 0;
  let queue = Promise.resolve();

  async function draw(current) {
    const theme = document.documentElement.dataset.theme || (system.matches ? 'dark' : 'light');
    mermaid.initialize({
      startOnLoad: false,
      // Labels are sanitized and a diagram runs no code.
      securityLevel: 'strict',
      suppressErrorRendering: true,
      theme: theme === 'dark' ? 'dark' : 'default',
      // What a diagram may not set for itself: these reach the style of the page.
      secure: ['secure', 'securityLevel', 'startOnLoad', 'maxTextSize', 'suppressErrorRendering',
        'maxEdges', 'themeCSS', 'fontFamily', 'altFontFamily', 'dompurifyConfig'],
    });
    for (const [number, figure] of figures.entries()) {
      // A change of the theme starts again.
      if (current !== generation) return;
      const source = figure.querySelector(':scope > .diagram-source');
      let output = figure.querySelector(':scope > .diagram-output');
      let note = figure.querySelector(':scope > .notice');
      if (!output) {
        output = document.createElement('div');
        output.className = 'diagram-output';
        figure.prepend(output);
      }
      try {
        const { svg } = await mermaid.render(prefix + current + '-' + number, source.textContent);
        output.innerHTML = svg;
        // A wide diagram scrolls on a narrow screen and does not shrink to
        // text too small to read.
        const drawing = output.querySelector('svg');
        const width = drawing?.viewBox.baseVal?.width;
        if (width) drawing.style.minWidth = Math.min(width, Math.max(320, width * 0.6)) + 'px';
        source.hidden = true;
        note?.remove();
      } catch {
        output.replaceChildren();
        source.hidden = false;
        if (!note) {
          note = document.createElement('p');
          note.className = 'notice';
          note.textContent = message;
          figure.prepend(note);
        }
      }
    }
  }

  // One drawing at a time: the library keeps its settings globally.
  function redraw() {
    const current = ++generation;
    queue = queue.then(() => draw(current)).catch(() => {});
  }

  document.addEventListener('themechange', redraw);
  redraw();
})();
