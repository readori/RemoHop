// Drives the Desktop tab's printing panel (print.js) in headless Chromium
// (Playwright), against the stand-in page of runDesktopScript with a fake
// print API: the toolbar button counts the documents waiting on the host
// and is hidden without any; a document printed now opens the panel, ones
// there before do not; Open goes to the document in a new tab, Save
// downloads it, Remove takes it off the host; titles are text; another
// host starts over; where the gateway opens documents itself (the desktop
// app), Open asks it instead of opening a tab. Prints "RESULT <json>".
'use strict';
const {chromium} = require('playwright');
const sleep = ms => new Promise(r => setTimeout(r, ms));

function fakeDecoder() {
  window.VideoDecoder = class {
    constructor(init) { this.init = init; this.state = 'unconfigured'; this.decodeQueueSize = 0; }
    static async isConfigSupported(config) { return {supported: true, config}; }
    configure() { this.state = 'configured'; }
    decode() {}
    close() { this.state = 'closed'; }
    reset() {} flush() { return Promise.resolve(); }
  };
}

// The fake gateway: per host session, its documents and a version.
function fakePrint() {
  const job = (id, title) => ({id, title, size: 12345, at: Date.now()});
  const g = window.__print = {hosts: {P: {v: 1, jobs: [job('a', 'Old report')]}, Q: {v: 1, jobs: []}, R: {v: 1, jobs: [job('r', 'Here')], here: true}}, calls: [], opened: [], clicks: [], inflight: 0};
  g.add = (c, id, title) => { const h = g.hosts[c]; h.jobs.push(job(id, title)); h.v++; };
  const install = () => {
    window.SD.fmtSize = n => n + ' B';
    window.SD.url = (p, q) => new URL('/api/' + p + '?' + new URLSearchParams(q), location.href);
    window.SD.json = async (method, path, body, params, opts) => {
      if (method !== 'GET' || path !== 'print') throw Object.assign(new Error('unexpected ' + path), {code: 'unexpected'});
      const signal = opts && opts.signal;
      g.inflight++;
      try {
        for (let i = 0; i < 1000 && String(g.hosts[params.c].v) === params.v; i++) {
          if (signal && signal.aborted) { const e = new Error('aborted'); e.name = 'AbortError'; throw e; }
          await new Promise(r => setTimeout(r, 25));
        }
        const h = g.hosts[params.c];
        return {state: 'open', printer: true, jobs: h.jobs.slice(), v: h.v, here: !!h.here};
      } finally { g.inflight--; }
    };
    window.SD.api = async (method, path, body) => {
      g.calls.push({method, path, body});
      if (path === 'print/open') {
        if (g.openFails) throw Object.assign(new Error('no viewer'), {code: 'open_failed'});
        return {ok: true};
      }
      const h = g.hosts[body.c];
      h.jobs = h.jobs.filter(j => j.id !== body.id); h.v++;
      return {ok: true};
    };
    window.open = () => {
      const w = {closed: false, opener: 'page', close() { this.closed = true; }, location: {}};
      Object.defineProperty(w.location, 'href', {set: u => { g.opened.push({url: u, opener: w.opener}); }});
      return w;
    };
    // Downloads: the link clicked, not followed.
    document.addEventListener('click', e => {
      const a = e.target.closest && e.target.closest('a[download]');
      if (a) { e.preventDefault(); g.clicks.push(a.getAttribute('href')); }
    }, true);
  };
  if (window.SD) install(); else document.addEventListener('DOMContentLoaded', install);
}

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox']});
  const ctx = await browser.newContext({viewport: {width: 1200, height: 800}});
  const page = await ctx.newPage();
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  await page.addInitScript(fakeDecoder);
  await page.addInitScript(fakePrint);
  const out = {};
  const look = () => page.evaluate(() => {
    const b = document.getElementById('d-print'), box = document.getElementById('d-pr');
    const rows = [...document.querySelectorAll('#d-prlist li')];
    return {button: !b.hidden, text: b.textContent, expanded: b.getAttribute('aria-expanded') === 'true', open: !box.hidden,
      rows: rows.map(li => li.querySelector('.hfname').textContent),
      buttons: rows.length ? [...rows[0].querySelectorAll('button')].map(x => x.textContent) : [],
      markup: !!document.querySelector('#d-prlist img, #d-prlist b'),
      err: document.getElementById('d-prerr').textContent};
  });
  const until = async (cond, what) => {
    for (let i = 0; i < 100; i++) { const l = await look(); if (cond(l)) return l; await sleep(30); }
    throw new Error('timed out waiting for ' + what + ': ' + JSON.stringify(await look()));
  };
  try {
    await page.goto(process.env.PAGE_URL);
    await page.addScriptTag({url: '/print.js'});
    await page.evaluate(() => window.SD.tabs.desktop.show('P'));
    // A document that was waiting already: counted, the panel stays shut.
    out.waiting = await until(l => l.button, 'the Printed button');
    await page.evaluate(() => window.__print.add('P', 'b', '<img src=x onerror="window.__xss=1"><b>Invoice</b>'));
    out.fresh = await until(l => l.rows.length === 2, 'the new document');
    if (process.env.REMOHOP_SHOTS) await page.screenshot({path: require('path').join(process.env.REMOHOP_SHOTS, 'console-print.png')});

    await page.click('#d-prlist li:nth-child(2) button:nth-child(1)'); // Open
    await page.click('#d-prlist li:nth-child(2) button:nth-child(2)'); // Save
    await sleep(200);
    out.opened = await page.evaluate(() => window.__print.opened);
    out.saved = await page.evaluate(() => window.__print.clicks);
    await page.click('#d-prlist li:nth-child(1) button:nth-child(3)'); // Remove
    out.removed = await until(l => l.rows.length === 1, 'the removal');
    out.calls = await page.evaluate(() => window.__print.calls);
    await page.click('#d-prlist li:nth-child(1) button:nth-child(3)');
    out.empty = await until(l => !l.button, 'no documents');

    // Another host: nothing carries over, and its first answer opens
    // nothing.
    await page.evaluate(() => { window.SD.tabs.desktop.hide(); window.SD.tabs.desktop.show('Q'); });
    await sleep(200);
    out.other = await look();
    await page.evaluate(() => window.SD.tabs.desktop.hide());
    await sleep(100);
    out.inflightHidden = await page.evaluate(() => window.__print.inflight);

    // A gateway that opens documents with this computer's viewer (the
    // desktop app): Open asks it, no tab; a failure is shown.
    await page.evaluate(() => { window.__print.calls = []; window.__print.opened = []; window.SD.tabs.desktop.show('R'); });
    await until(l => l.button, 'the Printed button (here)');
    await page.click('#d-print');
    await page.click('#d-prlist li:nth-child(1) button:nth-child(1)');
    await sleep(150);
    await page.evaluate(() => { window.__print.openFails = true; });
    await page.click('#d-prlist li:nth-child(1) button:nth-child(1)');
    out.hereErr = (await until(l => l.err, 'the error')).err;
    out.hereCalls = await page.evaluate(() => window.__print.calls);
    out.hereOpened = await page.evaluate(() => window.__print.opened);
    await page.evaluate(() => window.SD.tabs.desktop.hide());
    out.xss = await page.evaluate(() => !!window.__xss);
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  out.errors = errors;
  console.log('RESULT ' + JSON.stringify(out));
  await browser.close();
})();
