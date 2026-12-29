// Pages that fit the window: nothing scrolls. In a window at least as large
// as the pages are laid out for (style.css, "one screen"), a list longer
// than its room is shown a page at a time, and an ⓘ's explanation floats
// over the page instead of pushing the rest down. In a smaller one (a narrow
// browser window) the pages scroll as before.
'use strict';
const fit = (() => {
  const mq = window.matchMedia('(min-width: 1100px) and (min-height: 700px)');
  const on = () => mq.matches;
  let word = k => k; // the app's t(), given to start()

  // bar makes the row "‹ 1 / 3 ›"; go(-1) and go(1) turn the page.
  function bar(go) {
    const el = document.createElement('div'); el.className = 'pager'; el.hidden = true;
    const n = document.createElement('span'); n.className = 'num'; n.setAttribute('aria-live', 'polite');
    const mk = (key, d) => {
      const b = document.createElement('button'); b.type = 'button'; b.className = 'icon-btn'; b.dataset.ta = key;
      b.innerHTML = '<svg class="i"><use href="#i-chev"/></svg>';
      if (d < 0) b.classList.add('back');
      b.addEventListener('click', () => go(d));
      return b;
    };
    const back = mk('pg.prev', -1), next = mk('pg.next', 1);
    el.append(back, n, next);
    // set shows page i of count; ends says whether the buttons stop there.
    const set = (i, count, atStart = i === 0, atEnd = i === count - 1) => {
      n.textContent = (i + 1) + ' / ' + count;
      back.disabled = atStart; next.disabled = atEnd;
      for (const b of [back, next]) { const w = word(b.dataset.ta); b.title = w; b.setAttribute('aria-label', w); }
    };
    return {el, set};
  }

  // pager shows box's children a page at a time when they need more room
  // than box gets. It follows the list being drawn again and the window
  // changing size, and stays on its page.
  const pagers = [];
  function pager(box) {
    let page = 0, starts = [0];
    const b = bar(d => { page += d; lay(); });
    box.classList.add('paged'); box.after(b.el);
    function lay() {
      b.el.hidden = true; box.classList.remove('tall');
      const rows = [...box.children];
      for (const r of rows) r.classList.remove('pg-off');
      if (!on() || !box.offsetParent) return;
      if (box.scrollHeight <= box.clientHeight + 1) { page = 0; return; }
      b.el.hidden = false; // takes its room before the rows are counted
      const room = box.clientHeight, shown = rows.filter(r => r.offsetParent);
      starts = [0];
      shown.forEach((r, i) => {
        const from = starts[starts.length - 1];
        if (i > from && r.offsetTop + r.offsetHeight - shown[from].offsetTop > room + 1) starts.push(i);
      });
      page = Math.max(0, Math.min(page, starts.length - 1));
      const lo = starts[page], hi = page + 1 < starts.length ? starts[page + 1] : shown.length;
      shown.forEach((r, i) => { if (i < lo || i >= hi) r.classList.add('pg-off'); });
      b.el.hidden = starts.length < 2;
      b.set(page, starts.length);
      // One row larger than the whole room: it can still be read.
      box.classList.toggle('tall', box.scrollHeight > box.clientHeight + 1);
    }
    new MutationObserver(lay).observe(box, {childList: true});
    pagers.push(lay);
    lay();
  }
  // again lays every list out anew: a page was shown, or the room changed.
  let due = 0;
  function again() {
    cancelAnimationFrame(due);
    due = requestAnimationFrame(() => { tighten(); for (const f of pagers) f(); });
  }

  // Home has nothing to turn pages of: when it needs more room than there
  // is, it is drawn closer together (style.css .tight).
  function tighten() {
    const p = document.querySelector('#v-computer > .page');
    p.classList.remove('tight');
    if (on() && p.offsetParent && p.scrollHeight > p.clientHeight + 1) p.classList.add('tight');
  }

  // ---- explanations ----
  let open = null; // {help, button}
  function closeHelp() {
    if (!open) return;
    open.help.hidden = true; open.help.classList.remove('pop'); open.help.style.cssText = '';
    open.button.setAttribute('aria-expanded', 'false');
    open = null;
  }
  // help floats an explanation that was just opened below its ⓘ (above it
  // where there is no room). Dialogs keep theirs in place.
  function help(h, button) {
    if (open && open.help === h) { open = null; h.classList.remove('pop'); h.style.cssText = ''; return; }
    closeHelp();
    if (h.hidden || !on() || h.closest('dialog, #v-wizard')) return;
    open = {help: h, button};
    h.classList.add('pop');
    const r = button.getBoundingClientRect(), w = h.offsetWidth, ht = h.offsetHeight, pad = 12;
    const left = Math.max(pad, Math.min(r.left + r.width / 2 - w / 2, innerWidth - w - pad));
    const below = r.bottom + 8, top = below + ht + pad <= innerHeight ? below : Math.max(pad, r.top - 8 - ht);
    h.style.left = left + 'px'; h.style.top = top + 'px';
  }
  document.addEventListener('pointerdown', ev => {
    if (open && !open.help.contains(ev.target) && !open.button.contains(ev.target)) closeHelp();
  }, true);
  document.addEventListener('keydown', ev => {
    if (ev.key === 'Escape' && open) { const b = open.button; ev.preventDefault(); closeHelp(); b.focus(); }
  });

  function start(t, boxes) {
    word = t;
    for (const b of boxes) pager(b);
    const main = document.getElementById('main');
    new ResizeObserver(() => { closeHelp(); again(); }).observe(main);
    new ResizeObserver(again).observe(main.querySelector('.grid.home'));
    mq.addEventListener('change', again);
    // What shares a page with a list may appear or go (a chat, a note).
    // The pagers' own bars do not count, or each layout would ask for another.
    new MutationObserver(ms => { if (ms.some(m => !m.target.classList.contains('pager'))) again(); })
      .observe(main, {subtree: true, attributes: true, attributeFilter: ['hidden']});
  }
  return {on, bar, start, again, help, closeHelp};
})();
