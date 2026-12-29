// Motion for the desktop app's page: what CSS alone cannot do. It has no
// dependencies and draws with the Web Animations API, on transform and
// opacity wherever it can, so the page is laid out once and an open remote
// desktop is not resized while something moves. The curves and times are
// the tokens at the top of style.css (docs/design/desktop-ui.md, Motion).
//
// Three rules. The page is right without it: every function leaves the
// final text and order in place at once and only moves pixels towards it.
// It moves once, when something changes: the state arrives again and again,
// and the screen may be on its way to another computer, where every moving
// pixel costs bandwidth. And with "reduce motion" on nothing moves.
(function () {
  'use strict';
  const root = document.documentElement;
  const reduced = () => !!(window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches);
  const token = n => getComputedStyle(root).getPropertyValue(n).trim();
  // play animates el, or does nothing where that is unwanted or unknown.
  function play(el, frames, ms, ease, more) {
    if (reduced() || !el.animate) return null;
    const o = Object.assign({duration: ms, easing: token(ease) || 'ease-out'}, more);
    try { return el.animate(frames, o); } catch (e) { return null; }
  }

  // ---- the mark behind the selected item ----
  // In the sidebar and in segmented controls the selected item's background
  // is its ::before (style.css). When the selection moves, the new item's
  // mark starts where the old one is and springs into place. A change on
  // the way starts from where the mark is by then.
  const marks = new WeakMap(); // group -> {el, from, anim}
  const PANE = '.nav, .side-foot, .seg'; // each clips or scrolls on its own: a mark does not cross them
  const MARK = '.side .tab[aria-current="page"], .seg button[aria-pressed="true"]';
  function slide(group) {
    const el = group.querySelector(MARK), was = marks.get(group);
    if (was && was.el === el) return;
    const now = {el, from: null, anim: null};
    marks.set(group, now);
    if (!el || !was || !was.el || !was.el.isConnected) return;
    const a = was.el.getBoundingClientRect(), b = el.getBoundingClientRect();
    if (!a.width || !b.width) return;
    if (was.el.closest(PANE) !== el.closest(PANE)) { play(el, [{opacity: 0}, {opacity: 1}], 200, '--ease-out', {pseudoElement: '::before'}); return; }
    let x = a.left - b.left, y = a.top - b.top, w = a.width, h = a.height;
    if (was.anim && was.anim.playState === 'running') {
      const p = was.anim.effect.getComputedTiming().progress;
      if (p !== null) { x += was.from.x * (1 - p); y += was.from.y * (1 - p); w += (was.from.w - w) * (1 - p); h += (was.from.h - h) * (1 - p); }
    }
    now.from = {x, y, w, h};
    now.anim = play(el, [{transform: `translate(${x}px, ${y}px)`, width: w + 'px', height: h + 'px'},
      {transform: 'none', width: b.width + 'px', height: b.height + 'px'}], 380, '--spring-soft', {pseudoElement: '::before'});
  }
  new MutationObserver(list => {
    const groups = new Set();
    for (const m of list) { const g = m.target.closest('.side, .seg'); if (g) groups.add(g); }
    groups.forEach(slide);
  }).observe(document.body, {subtree: true, attributes: true, attributeFilter: ['aria-current', 'aria-pressed']});

  // ---- numbers ----
  // number shows n in el. Digits that changed roll: up when the number
  // grows, down when it falls; the others stay where they are. The text is
  // n from the first moment (the old digit is only a ::before).
  function number(el, n) {
    const s = String(n), was = el.dataset.n;
    if (was === s) return;
    el.dataset.n = s;
    el.textContent = s;
    if (was === undefined || reduced() || !el.offsetParent || !/^\d+$/.test(was + s)) return;
    const up = Number(s) > Number(was), old = was.padStart(s.length, ' ').slice(-s.length);
    el.textContent = '';
    let last = null;
    [...s].forEach((c, i) => {
      const d = document.createElement('span'), r = document.createElement('span');
      d.className = 'roll'; r.className = 'roll-d ' + (up ? 'up' : 'down'); r.textContent = c;
      d.append(r); el.append(d);
      if (old[i] === c) return;
      r.dataset.old = old[i].trim();
      last = play(r, [{transform: `translateY(${up ? 100 : -100}%)`}, {transform: 'none'}], 520, '--ease-out') || last;
    });
    const plain = () => { if (el.dataset.n === s) el.textContent = s; };
    if (last) last.onfinish = plain; else plain();
  }

  // ---- lists that are drawn again with every state ----
  // Rows carry data-key. track(box) remembers where they are; the function
  // it returns, called when the rows are drawn again, brings new rows in
  // and lets the others move over. A row drawn again half way goes on from
  // there instead of starting over.
  const lists = new WeakMap(); // box -> key -> {frames, ms, t0}
  function track(box) {
    const first = !lists.has(box), moving = lists.get(box) || new Map();
    lists.set(box, moving);
    // A list shown a page at a time (fit.js): where its rows are says
    // nothing about where they will be drawn.
    if (box.querySelector(':scope > .pg-off')) { moving.clear(); return () => {}; }
    const at = new Map();
    for (const el of box.children) if (el.dataset.key) at.set(el.dataset.key, el.offsetTop);
    return () => {
      const now = performance.now(), keys = new Set();
      for (const el of box.children) {
        const k = el.dataset.key; if (!k) continue;
        keys.add(k);
        let m = moving.get(k);
        if (m && now - m.t0 >= m.ms) { moving.delete(k); m = null; }
        if (first || !el.offsetParent) continue;
        const dy = at.has(k) ? at.get(k) - el.offsetTop : null;
        if (dy === null) m = {frames: [{opacity: 0, transform: 'translateY(8px)'}, {opacity: 1, transform: 'none'}], ms: 280, ease: '--ease-out', t0: now};
        else if (Math.abs(dy) > 1) m = {frames: [{transform: `translateY(${dy}px)`}, {transform: 'none'}], ms: 320, ease: '--ease-move', t0: now};
        if (!m) continue;
        moving.set(k, m);
        const a = play(el, m.frames, m.ms, m.ease);
        if (a) a.currentTime = now - m.t0;
      }
      for (const k of moving.keys()) if (!keys.has(k)) moving.delete(k);
    };
  }

  // ---- a list the user puts in order ----
  // sortable lets the items of box be dragged up and down with the mouse or
  // a pen, and moved with Alt+Up and Alt+Down. The others make way while
  // the item is held; let go, it settles into the gap; Esc puts it back.
  // changed(items, moved) is called with the new order; moved is the item
  // moved with the keyboard, to be said to a screen reader. A finger scrolls
  // the list as before.
  function sortable(box, sel, changed) {
    const items = () => [...box.children].filter(e => e.matches(sel));
    let drag = null, eatClick = false;
    function settle(to) {
      const d = drag; drag = null;
      document.body.classList.remove('sorting');
      d.el.classList.remove('held');
      const els = d.els, before = new Map(els.map(e => [e, e.getBoundingClientRect().top]));
      for (const e of els) { e.style.transform = ''; e.style.transition = 'none'; }
      if (to !== d.from) {
        const rest = els.filter(e => e !== d.el); rest.splice(to, 0, d.el);
        // Only the held item moves in the document: the others keep the focus.
        box.insertBefore(d.el, rest[to + 1] || null);
        changed(rest);
      }
      for (const e of els) {
        const dy = before.get(e) - e.getBoundingClientRect().top;
        e.style.transition = '';
        if (Math.abs(dy) > .5) play(e, [{transform: `translateY(${dy}px)`}, {transform: 'none'}], 260, '--spring-soft');
      }
    }
    box.addEventListener('pointerdown', ev => {
      eatClick = false;
      if (drag || ev.button !== 0 || ev.pointerType === 'touch' || ev.target.closest('.x')) return;
      const el = ev.target.closest(sel), els = items();
      if (!el || els.length < 2) return;
      drag = {el, els, id: ev.pointerId, y: ev.clientY, from: els.indexOf(el), to: els.indexOf(el), on: false};
    });
    box.addEventListener('pointermove', ev => {
      const d = drag; if (!d || ev.pointerId !== d.id) return;
      let dy = ev.clientY - d.y;
      if (!d.on) {
        if (Math.abs(dy) < 5) return;
        // The list may have changed since the button went down.
        if (items().some((e, i) => e !== d.els[i]) || items().length !== d.els.length) { drag = null; return; }
        d.on = true; d.top = d.els.map(e => e.offsetTop); d.h = d.top[1] - d.top[0];
        try { box.setPointerCapture(d.id); } catch (e) { /* the pointer is gone */ }
        document.body.classList.add('sorting'); d.el.classList.add('held');
      }
      dy = Math.max(d.top[0] - d.top[d.from], Math.min(d.top[d.top.length - 1] - d.top[d.from], dy));
      d.el.style.transform = `translateY(${dy}px)`;
      d.to = Math.max(0, Math.min(d.els.length - 1, d.from + Math.round(dy / d.h)));
      d.els.forEach((e, i) => {
        if (e === d.el) return;
        const by = i > d.from && i <= d.to ? -d.h : i < d.from && i >= d.to ? d.h : 0;
        e.style.transform = by ? `translateY(${by}px)` : '';
      });
    });
    const end = (ev, keep) => {
      if (!drag || ev.pointerId !== drag.id) return;
      if (!drag.on) { drag = null; return; }
      eatClick = true; settle(keep ? drag.to : drag.from);
    };
    box.addEventListener('pointerup', ev => end(ev, true));
    box.addEventListener('pointercancel', ev => end(ev, false));
    box.addEventListener('lostpointercapture', ev => end(ev, false));
    // The click that ends a drag does not open the item.
    box.addEventListener('click', ev => { if (eatClick) { eatClick = false; ev.stopPropagation(); ev.preventDefault(); } }, true);
    document.addEventListener('keydown', ev => {
      if (ev.key === 'Escape' && drag && drag.on) { ev.preventDefault(); ev.stopPropagation(); eatClick = true; settle(drag.from); }
    }, true);
    box.addEventListener('keydown', ev => {
      if (drag || !ev.altKey || ev.ctrlKey || ev.metaKey || (ev.key !== 'ArrowUp' && ev.key !== 'ArrowDown')) return;
      const el = ev.target.closest(sel), els = items(), i = els.indexOf(el), to = i + (ev.key === 'ArrowUp' ? -1 : 1);
      if (i < 0) return;
      ev.preventDefault();
      if (to < 0 || to >= els.length) return;
      // The neighbour moves, so the item keeps the focus.
      const tops = new Map(els.map(e => [e, e.offsetTop]));
      if (to < i) el.after(els[to]); else el.before(els[to]);
      changed(items(), el);
      for (const e of [el, els[to]]) play(e, [{transform: `translateY(${tops.get(e) - e.offsetTop}px)`}, {transform: 'none'}], 260, '--spring-soft');
      el.scrollIntoView({block: 'nearest'});
    });
    // dropped is called before an item is taken out of the list.
    return {dropped() { if (drag) { if (drag.on) settle(drag.from); drag = null; } }};
  }

  // ---- small ones ----
  // done turns a button's copy icon into a tick for a moment.
  const ticks = new WeakMap();
  function done(btn) {
    const u = btn && btn.querySelector('svg.i:not(.uac) use'); if (!u) return;
    if (!ticks.has(u)) ticks.set(u, {href: u.getAttribute('href')});
    const s = ticks.get(u);
    u.setAttribute('href', '#i-check'); btn.classList.add('did');
    play(u.parentNode, [{transform: 'scale(.4)', opacity: 0}, {transform: 'none', opacity: 1}], 320, '--spring');
    clearTimeout(s.tm);
    s.tm = setTimeout(() => { u.setAttribute('href', s.href); btn.classList.remove('did'); play(u.parentNode, [{opacity: 0}, {opacity: 1}], 160, '--ease-out'); }, 1400);
  }
  // enter brings el in from dx pixels to the side.
  function enter(el, dx) { play(el, [{opacity: 0, transform: `translateX(${dx}px)`}, {opacity: 1, transform: 'none'}], 320, '--ease-out'); }
  // widen: change() alters the sidebar's width at once; the column beside it
  // glides from where it was. The column is laid out a single time.
  function widen(side, col, change) {
    const x = col.getBoundingClientRect().left;
    change();
    const dx = x - col.getBoundingClientRect().left;
    if (Math.abs(dx) < 1) return;
    play(col, [{transform: `translateX(${dx}px)`}, {transform: 'none'}], 320, '--ease-move');
    play(side, [{opacity: .2}, {opacity: 1}], 260, '--ease-out');
  }
  // words brings a heading in word by word (Chinese has no spaces: by the
  // words the browser finds). The text itself does not change.
  function words(el) {
    const text = el.textContent;
    if (reduced() || !el.animate || !text) return;
    const parts = window.Intl && Intl.Segmenter ? [...new Intl.Segmenter(root.lang, {granularity: 'word'}).segment(text)].map(p => p.segment) : text.split(/(\s+)/);
    el.textContent = '';
    let last = null, i = 0;
    for (const p of parts) {
      if (!p.trim()) { el.append(p); continue; }
      const s = document.createElement('span'); s.className = 'word'; s.textContent = p; el.append(s);
      last = play(s, [{opacity: 0, transform: 'translateY(.2em)'}, {opacity: 1, transform: 'none'}], 480, '--ease-out', {delay: 60 * i++, fill: 'backwards'}) || last;
    }
    const plain = () => { if (el.querySelector('.word')) el.textContent = el.textContent; };
    if (last) last.onfinish = plain; else plain();
  }

  window.remohopMotion = {number, track, sortable, done, enter, widen, words};
})();
