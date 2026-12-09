// print.js: remote printing, from the Desktop tab (internal/web/print.go).
// What is printed on the host's RemoHop printer waits there; the page
// long-polls the gateway for the list while a desktop view is open, and a
// toolbar button counts the documents. Each can be opened (the browser's
// PDF viewer prints it on this computer; in the desktop app, this
// computer's own PDF viewer), saved, or removed from the host.
// Titles only ever go in with textContent.
'use strict';
(function () {
  const $ = id => document.getElementById(id);
  const SD = window.SD;
  const btn = $('d-print'), box = $('d-pr'), list = $('d-prlist');
  // conn: the host session shown; jobs: its documents; v: the version of
  // the list last had; primed: the first answer for conn has come (what it
  // brings was there before, and does not open the panel).
  let conn = null, jobs = [], v = 0, state = '', printer = false, primed = false;
  // here: the gateway opens documents with this computer's PDF viewer (the
  // desktop app, whose web view may show no PDF and open no tab).
  let here = false;
  const pr = window.remohopPrint = {state: () => ({state, printer, jobs: jobs.length, open: !box.hidden})};

  function fmtTime(ms) {
    try { return new Date(ms).toLocaleString([], {month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit'}); } catch (e) { return ''; }
  }
  function render() {
    btn.hidden = !jobs.length;
    list.textContent = '';
    if (!jobs.length) { openBox(false); return; }
    SD.say(btn, 'd.pr.btn', {n: jobs.length});
    for (const j of jobs) {
      const li = document.createElement('li');
      const name = document.createElement('span'); name.className = 'hfname';
      name.textContent = j.title;
      const meta = document.createElement('span'); meta.className = 'hint';
      meta.textContent = SD.fmtSize(j.size) + ' · ' + fmtTime(j.at);
      const acts = document.createElement('span'); acts.className = 'practs';
      const open = document.createElement('button'); open.type = 'button'; open.className = 'primary';
      SD.say(open, 'd.pr.open'); SD.sayAttr(open, 'aria-label', 'd.pr.open.aria', {name: j.title});
      open.addEventListener('click', () => fetchDoc(j, false));
      const save = document.createElement('button'); save.type = 'button';
      SD.say(save, 'd.pr.save'); SD.sayAttr(save, 'aria-label', 'd.pr.save.aria', {name: j.title});
      save.addEventListener('click', () => fetchDoc(j, true));
      const del = document.createElement('button'); del.type = 'button';
      SD.say(del, 'd.pr.remove'); SD.sayAttr(del, 'aria-label', 'd.pr.remove.aria', {name: j.title});
      del.addEventListener('click', () => remove(j));
      acts.append(open, save, del);
      li.append(name, meta, acts);
      list.appendChild(li);
    }
  }
  function take(pg) {
    const before = new Set(jobs.map(j => j.id));
    jobs = (pg.jobs || []).slice(0, 100);
    state = pg.state || ''; printer = !!pg.printer; v = pg.v || 0; here = !!pg.here;
    const fresh = primed && jobs.some(j => !before.has(j.id));
    primed = primed || state === 'open';
    render();
    // A document printed now: the user is waiting for it.
    if (fresh) { openBox(true); }
  }

  // The poll loop: at most one, for conn; as chat.js.
  let loop = null;
  function startPoll() {
    if (loop && loop.conn === conn) return;
    stopPoll();
    const lp = loop = {conn, ctrl: new AbortController()};
    poll(lp);
  }
  function stopPoll() {
    if (loop) { loop.ctrl.abort(); loop = null; }
  }
  async function poll(lp) {
    const signal = lp.ctrl.signal;
    let fails = 0;
    while (!signal.aborted) {
      try {
        const pg = await SD.json('GET', 'print', undefined, {c: lp.conn, v: String(v)}, {signal});
        if (signal.aborted) return;
        take(pg);
        fails = 0;
      } catch (e) {
        if (signal.aborted) return;
        if (e && e.code === 'not_found') { // an older gateway
          return;
        }
        fails++;
        await sleep(Math.min(30000, 1000 * 2 ** Math.min(fails, 5)), signal);
      }
    }
  }
  const sleep = (ms, signal) => new Promise(r => {
    const tm = setTimeout(r, ms);
    signal.addEventListener('abort', () => { clearTimeout(tm); r(); }, {once: true});
  });

  function err(k, vars) { SD.say($('d-prerr'), k, vars); }
  // fetchDoc opens a document in a new tab, where the browser's viewer
  // prints it, or downloads it; each with its own single-use ticket.
  async function fetchDoc(j, save) {
    const c = conn;
    err(null);
    if (here && !save) {
      try { await SD.api('POST', 'print/open', {c, id: j.id}); }
      catch (e) { if (c === conn) err('d.pr.failed', {msg: SD.errVar(e)}); }
      return;
    }
    // A tab opened now, before any wait, so that it is not blocked as a
    // pop-up; it goes to the document once the ticket is there.
    const w = save ? null : window.open('', '_blank');
    try {
      const t = await SD.ticket('dl');
      if (c !== conn) { if (w) w.close(); return; }
      const params = {t, c, id: j.id};
      if (save) params.save = '1';
      const url = SD.url('print/doc', params).toString();
      if (w) {
        w.opener = null;
        w.location.href = url;
      } else if (save) {
        const a = document.createElement('a');
        a.href = url; a.download = '';
        document.body.appendChild(a); a.click(); a.remove();
      } else {
        // The browser refused the tab: this one goes to the document.
        err('d.pr.blocked');
      }
    } catch (e) {
      if (w) w.close();
      err('d.pr.failed', {msg: SD.errVar(e)});
    }
  }
  async function remove(j) {
    const c = conn;
    err(null);
    try {
      await SD.api('POST', 'print/done', {c, id: j.id});
      if (c !== conn) return;
      jobs = jobs.filter(x => x.id !== j.id);
      render();
    } catch (e) {
      if (c === conn) err('d.pr.failed', {msg: SD.errVar(e)});
    }
  }

  function openBox(on) {
    box.hidden = !on;
    btn.setAttribute('aria-expanded', String(on));
    if (!on) err(null);
  }
  btn.addEventListener('click', () => openBox(box.hidden));
  $('d-prclose').addEventListener('click', () => { openBox(false); $('d-canvas').focus(); });

  // desktop.js calls these as its view opens for a host session, and as
  // it closes.
  pr.show = c => {
    if (c !== conn) {
      stopPoll();
      conn = c; jobs = []; v = 0; state = ''; printer = false; primed = false; here = false;
      render();
    }
    startPoll();
  };
  pr.hide = () => { stopPoll(); openBox(false); };
  SD.print = pr;
})();
