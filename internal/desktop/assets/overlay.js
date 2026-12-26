// The "this computer is being controlled" banner: a small window that stays
// on top while anyone is connected, with who it is and a way to end it.
//
// It starts in the bottom-right corner of the screen, over the host's tray
// area, which a controller may need: dragging it (anywhere but its buttons)
// and letting go moves it to the screen corner nearest the pointer, and the
// fold button turns it into a narrow tab on the screen's edge there, marked
// « (» on the left edge), which a click unfolds. The
// app keeps both for the next session (App.SetBanner). The window itself
// does not follow the pointer: the page sees it outside the window only
// while the button is down (pointer capture), which is enough to pick a
// corner.
//
// It folds itself into that tab a few seconds after it opens or is
// unfolded, once the pointer is not over it, so it does not stay in the
// way; a device that was not connected before unfolds it again, to say who,
// unless it is gone within a moment.
(function () {
  'use strict';
  const base = location.pathname.replace(/[^/]*$/, '');
  const W = {
    en: {one: 'is connected to this computer', many: 'are connected to this computer', devices: '{c} devices', stop: 'Disconnect',
      fold: 'Fold to the edge of the screen now (it folds by itself after a few seconds; drag the banner to move it to another corner)', unfold: 'RemoHop: {n} connected. Click to show, drag to move'},
    zh: {one: '正连接到这台电脑', many: '正连接到这台电脑', devices: '{c} 台设备', stop: '断开',
      fold: '立即收到屏幕边缘（几秒后也会自动收起；拖动横幅可移到其他角落）', unfold: 'RemoHop：{n} 已连接。点击展开，拖动可移到其他角落'}
  };
  let csrf = '', w = W.en, who = '', own = false, svc = false;
  // Where the app put it (shell_native.go setBanner).
  const q = new URLSearchParams(location.search);
  let mini = q.get('mini') === '1', corner = q.get('corner') || 'br';
  const ov = document.getElementById('ov'), fold = document.getElementById('ov-fold');
  // How long it stays open before it folds itself (ms; 0: never). The app
  // does not set it; the page test does.
  const autoMs = q.has('autofold') ? Number(q.get('autofold')) || 0 : 8000;
  let autoT = 0, over = false;
  const seen = new Set();
  function autoFold() {
    clearTimeout(autoT);
    autoT = 0;
    if (autoMs > 0 && !mini && !over && !drag) {
      autoT = setTimeout(() => {
        autoT = 0;
        if (!mini && !over && !drag) place(corner, true);
      }, autoMs);
    }
  }
  function labels() {
    fold.title = w.fold;
    fold.setAttribute('aria-label', w.fold);
    ov.title = mini ? w.unfold.replace('{n}', who) : '';
    document.body.classList.toggle('mini', mini);
    // On the left edge the tab's mark points the other way.
    document.body.classList.toggle('left', corner.endsWith('l'));
  }
  // Who on the first line, what on the second, like a session in the app.
  function render(s) {
    const lang = s.lang || ((navigator.language || '').toLowerCase().startsWith('zh') ? 'zh' : 'en');
    w = W[lang];
    document.documentElement.lang = lang === 'zh' ? 'zh-CN' : 'en';
    if (s.theme) document.documentElement.dataset.theme = s.theme; else delete document.documentElement.dataset.theme;
    // The app's own connections, and those of the unattended-access
    // service when it serves this computer (it has no window of its own).
    own = s.incoming.sessions.length > 0;
    svc = (s.incoming.service_sessions || []).length + (s.incoming.service_more || 0) > 0;
    const all = s.incoming.sessions.concat(s.incoming.service_sessions || []), n = document.getElementById('ov-n');
    for (let i = 0; i < (s.incoming.service_more || 0); i++) all.push({id: 'svc-more-' + i, label: '…'});
    // One that connected a moment ago is not told yet (app.go briefSession):
    // a program's single commands would unfold the banner again and again.
    const told = all.filter(x => !x.brief), ss = told.length ? told : all;
    who = ss.length === 1 ? ss[0].label : w.devices.replace('{c}', ss.length);
    n.textContent = who;
    n.title = ss.length === 1 ? ss[0].label : ss.map(x => x.label).join('\n');
    document.getElementById('ov-s').textContent = ss.length === 1 ? w.one : w.many;
    document.getElementById('ov-stop').textContent = w.stop;
    // A device that was not connected before: show who it is.
    let fresh = false;
    for (const x of ss) {
      if (!seen.has(x.id)) { seen.add(x.id); fresh = true; }
    }
    if (fresh && mini) place(corner, false);
    else labels();
  }
  function post(path, body) {
    return fetch(base + path, {method: 'POST', headers: {'Content-Type': 'application/json', 'X-RemoHop-CSRF': csrf}, body: JSON.stringify(body)});
  }
  function place(c, m) {
    corner = c; mini = m;
    labels();
    post('api/banner', {mode: c, on: m});
    autoFold();
  }
  // Disconnect ends them all; the service's take an administrator step on
  // Windows (its state is the administrators' only).
  document.getElementById('ov-stop').addEventListener('click', () => {
    if (own || !svc) post('api/disconnect', {id: 0});
    if (svc) post('api/unattended/disconnect', {id: 0});
  });
  fold.addEventListener('click', () => place(corner, true));
  // The screen corner nearest a point (screen coordinates, CSS pixels).
  function cornerAt(x, y) {
    const s = screen, l = s.availLeft || 0, t = s.availTop || 0;
    return (y < t + s.availHeight / 2 ? 't' : 'b') + (x < l + s.availWidth / 2 ? 'l' : 'r');
  }
  // Drag: a move of a few pixels with the button down; less is a click
  // (which unfolds the icon).
  let drag = null;
  ov.addEventListener('pointerdown', e => {
    if (e.button !== 0 || e.target.closest('button')) return;
    drag = {x: e.screenX, y: e.screenY, moved: false};
    ov.setPointerCapture(e.pointerId);
  });
  ov.addEventListener('pointermove', e => {
    if (!drag) return;
    if (!drag.moved && Math.hypot(e.screenX - drag.x, e.screenY - drag.y) > 6) {
      drag.moved = true;
      document.body.classList.add('dragging');
    }
  });
  function end(e, cancel) {
    if (!drag) return;
    const d = drag;
    drag = null;
    document.body.classList.remove('dragging');
    if (cancel) return;
    if (d.moved) place(cornerAt(e.screenX, e.screenY), mini);
    else if (mini) place(corner, false);
  }
  ov.addEventListener('pointerup', e => end(e, false));
  ov.addEventListener('pointercancel', e => end(e, true));
  // Not while the pointer is over it: the person may be about to press
  // Disconnect.
  ov.addEventListener('pointerenter', () => { over = true; autoFold(); });
  ov.addEventListener('pointerleave', () => { over = false; autoFold(); });
  labels();
  autoFold();
  fetch(base + 'api/hello', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: '{}'})
    .then(r => r.json()).then(j => {
      csrf = j.csrf; render(j.state);
      const es = new EventSource(base + 'api/events');
      es.onmessage = ev => { try { render(JSON.parse(ev.data)); } catch (e) { /* ignore */ } };
    });
})();
