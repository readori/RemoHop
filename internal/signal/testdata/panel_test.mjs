// panel_test.mjs drives the signal panel's page in headless Chrome through
// the DevTools protocol (no dependencies: Node 22's WebSocket).
// internal/signal's TestPanelInBrowser runs it against a busy panel
// (REMOHOP_PANEL_BUSY, opened through "Cloudflare" with an Access token)
// and a fresh one (REMOHOP_PANEL_FRESH), and it checks the layout of every
// page in both themes and languages at three widths. REMOHOP_SHOTS=/dir
// keeps screenshots. The token is never printed.
import {spawn} from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

const busy = process.env.REMOHOP_PANEL_BUSY, fresh = process.env.REMOHOP_PANEL_FRESH;
const token = process.env.REMOHOP_PANEL_TOKEN || '', email = process.env.REMOHOP_PANEL_EMAIL || '';
const shots = process.env.REMOHOP_SHOTS || '';
const sleep = ms => new Promise(r => setTimeout(r, ms));
let failures = 0, passes = 0;
const redact = s => token ? String(s).split(token).join('<token>') : String(s);
// check prints failures, and one line per passing check only the first
// time it passes, as most run for every page, theme, language and width.
const seen = new Set();
function check(cond, what, detail) {
  if (cond) { passes++; if (!seen.has(what)) { seen.add(what); console.log('ok   ' + what); } return; }
  failures++;
  console.log('FAIL ' + what + (detail !== undefined ? ': ' + redact(JSON.stringify(detail)).slice(0, 1200) : ''));
}

async function launch() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rh-panel-chrome-'));
  const args = ['--headless=new', '--disable-gpu', '--remote-debugging-port=0', '--user-data-dir=' + dir, '--no-first-run',
    '--no-default-browser-check', '--disable-extensions', '--disable-background-networking', '--disable-sync', '--lang=en-US',
    '--hide-scrollbars', 'about:blank'];
  if (process.getuid && process.getuid() === 0 || process.env.CI) args.unshift('--no-sandbox');
  const proc = spawn(process.env.CHROME || 'google-chrome', args, {stdio: ['ignore', 'ignore', 'pipe'], detached: true});
  proc.stderr.resume();
  const portFile = path.join(dir, 'DevToolsActivePort');
  for (let i = 0; i < 1200 && !fs.existsSync(portFile); i++) await sleep(50);
  const [port, wsPath] = fs.readFileSync(portFile, 'utf8').trim().split('\n');
  const ws = new WebSocket('ws://127.0.0.1:' + port + wsPath);
  await new Promise((res, rej) => { ws.onopen = res; ws.onerror = rej; });
  let id = 0;
  const pending = new Map(), listeners = [];
  ws.onmessage = ev => {
    const m = JSON.parse(ev.data);
    if (m.id && pending.has(m.id)) { const p = pending.get(m.id); pending.delete(m.id); m.error ? p.rej(new Error(m.error.message)) : p.res(m.result); }
    else if (m.method) for (const l of listeners) l(m);
  };
  const call = (method, params, sessionId) => new Promise((res, rej) => {
    const i = ++id; pending.set(i, {res, rej}); ws.send(JSON.stringify({id: i, method, params: params || {}, sessionId}));
  });
  const close = () => { try { ws.close(); } catch (e) { /* */ } try { process.kill(-proc.pid, 'SIGKILL'); } catch (e) { /* */ } fs.rmSync(dir, {recursive: true, force: true}); };
  return {call, listeners, close};
}

async function newPage(b, headers) {
  const {targetId} = await b.call('Target.createTarget', {url: 'about:blank'});
  const {sessionId} = await b.call('Target.attachToTarget', {targetId, flatten: true});
  const s = (m, p) => b.call(m, p, sessionId);
  const errors = [];
  b.listeners.push(m => { if (m.sessionId === sessionId && m.method === 'Runtime.exceptionThrown') errors.push(m.params.exceptionDetails); });
  await s('Page.enable'); await s('Runtime.enable'); await s('Network.enable');
  if (headers) await s('Network.setExtraHTTPHeaders', {headers});
  const page = {
    s, errors,
    size: (w, h) => s('Emulation.setDeviceMetricsOverride', {width: w, height: h, deviceScaleFactor: 1, mobile: false}),
    async goto(u) { await s('Page.navigate', {url: u}); await sleep(300); },
    async eval(expr) {
      const r = await s('Runtime.evaluate', {expression: expr, awaitPromise: true, returnByValue: true});
      if (r.exceptionDetails) throw new Error(expr.slice(0, 80) + ': ' + JSON.stringify(r.exceptionDetails.exception && r.exceptionDetails.exception.description));
      return r.result.value;
    },
    async waitFor(expr, ms = 15000) {
      const end = Date.now() + ms;
      while (Date.now() < end) { try { if (await page.eval(expr)) return true; } catch (e) { /* not ready */ } await sleep(100); }
      return false;
    },
    async shot(name) {
      if (!shots) return;
      const {data} = await s('Page.captureScreenshot', {format: 'png', captureBeyondViewport: true,
        clip: await page.eval(`({x: 0, y: 0, width: innerWidth, height: document.documentElement.scrollHeight, scale: 1})`)});
      fs.mkdirSync(shots, {recursive: true});
      fs.writeFileSync(path.join(shots, name + '.png'), Buffer.from(data, 'base64'));
    },
  };
  return page;
}

// layout returns what is wrong with the page as drawn: sideways scrolling,
// elements outside their card (or chip, tab, segmented control), siblings
// in a row that overlap, charts of a row that are not level, and grids
// whose last row is half empty.
const layout = level => `(() => {
  const out = [];
  const vis = e => { const r = e.getBoundingClientRect(); return r.width > 0 && r.height > 0 && getComputedStyle(e).visibility !== 'hidden'; };
  const name = e => (e.id ? '#' + e.id : '') + '.' + String(e.className && e.className.baseVal !== undefined ? e.className.baseVal : e.className).trim().replace(/\\s+/g, '.') +
    '<' + e.tagName.toLowerCase() + '> "' + (e.textContent || '').trim().slice(0, 30) + '"';
  if (document.documentElement.scrollWidth > innerWidth) out.push('scrolls sideways: ' + document.documentElement.scrollWidth + ' > ' + innerWidth);
  for (const c of document.querySelectorAll('.card, .srv-card, .me, .hero-facts, .kvgrid > div, .reason-group, .seg, .chip, .count, .tab, .help, .budget, .stat-row')) {
    if (!vis(c) || getComputedStyle(c).position === 'absolute') continue;
    const cr = c.getBoundingClientRect();
    for (const e of c.querySelectorAll('*')) {
      if (!vis(e) || (e.closest('svg') && e.tagName !== 'svg' && e.tagName !== 'text') || getComputedStyle(e).position === 'absolute') continue;
      const r = e.getBoundingClientRect();
      if (r.left < cr.left - 1 || r.right > cr.right + 1 || r.top < cr.top - 1 || r.bottom > cr.bottom + 1) { out.push('outside its box: ' + name(e) + ' in ' + name(c)); break; }
    }
  }
  for (const row of document.querySelectorAll('.card-h, .kpi-h, .kpi-row, .gauge-h, .stat-row, .budget, .ph, .ph-tools, .hero-s, .tr, .log, .reason, .donut li, .brand, .srv-card, .me, .legend')) {
    if (!vis(row)) continue;
    const kids = [...row.children].filter(vis);
    for (let i = 0; i < kids.length; i++) for (let j = i + 1; j < kids.length; j++) {
      const a = kids[i].getBoundingClientRect(), b = kids[j].getBoundingClientRect();
      if (Math.min(a.right, b.right) - Math.max(a.left, b.left) > 1 && Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top) > 1) out.push('overlap: ' + name(kids[i]) + ' / ' + name(kids[j]));
    }
  }
  // Text cut off with no ellipsis to say so.
  for (const e of document.querySelectorAll('.page *, .side *')) {
    if (!vis(e) || e.closest('svg')) continue;
    const cs = getComputedStyle(e);
    if (cs.overflowX !== 'visible' && cs.textOverflow !== 'ellipsis' && e.clientWidth > 0 && e.scrollWidth > e.clientWidth + 1 && !e.matches('.nav')) out.push('cut off: ' + name(e));
  }
  // Cards side by side: their charts' base lines and their big numbers line up.
  const rows = new Map();
  for (const c of document.querySelectorAll('.grid > .card')) {
    if (!vis(c)) continue;
    const top = Math.round(c.getBoundingClientRect().top);
    rows.set(top, (rows.get(top) || []).concat(c));
  }
  if (${level}) for (const cards of rows.values()) {
    const ys = sel => cards.map(c => c.querySelector(sel)).filter(Boolean).map(e => Math.round(e.getBoundingClientRect().top));
    for (const sel of ['.chart line.base', '.kpi-v']) { const y = ys(sel); if (y.length > 1 && Math.max(...y) - Math.min(...y) > 1) out.push('not level: ' + sel + ' ' + y.join(',')); }
  }
  // A grid's last row is full, or its one card spans the row.
  for (const g of document.querySelectorAll('.grid')) {
    const kids = [...g.children].filter(vis);
    if (kids.length < 2) continue;
    const gr = g.getBoundingClientRect(), last = Math.max(...kids.map(k => Math.round(k.getBoundingClientRect().top)));
    const inLast = kids.filter(k => Math.round(k.getBoundingClientRect().top) === last);
    const right = Math.max(...inLast.map(k => k.getBoundingClientRect().right));
    if (right < gr.right - 2) out.push('half-empty last row: ' + name(g));
  }
  return out;
})()`;

// finePrint finds explanations set as small lines: the old lead, card
// subtitles and caveat boxes, and any help box open before its ⓘ is.
const finePrint = `(() => {
  const out = [];
  for (const e of document.querySelectorAll('.lead, .cs, .privacy')) if (e.getClientRects().length) out.push(e.className + ': ' + e.textContent.trim().slice(0, 40));
  for (const b of document.querySelectorAll('.help')) {
    const i = document.querySelector('[data-help="' + b.id + '"]');
    if (!i) out.push('a help box without its ⓘ: ' + b.id);
    else if (!b.hidden !== (i.getAttribute('aria-expanded') === 'true')) out.push('ⓘ and its box disagree: ' + b.id);
  }
  return out;
})()`;

const PAGES = ['overview', 'trends', 'trends-7d', 'relay', 'limits', 'health'];
const SIZES = [[1280, 820], [900, 640], [390, 844]];

const b = await launch();
try {
  const cf = token ? {'Cf-Ray': 'test', 'Cf-Access-Jwt-Assertion': token} : null;
  for (const [which, url, headers] of [['busy', busy, cf], ['fresh', fresh, null]]) {
    const p = await newPage(b, headers);
    for (const [w, h] of SIZES) {
      await p.size(w, h);
      for (const theme of ['light', 'dark']) for (const lang of ['en', 'zh']) {
        await p.goto(url + '#overview');
        await p.eval(`localStorage.setItem('remohop-panel-theme', '${theme}'); localStorage.setItem('remohop-panel-lang', '${lang}'); localStorage.setItem('remohop-panel-range', '24h')`);
        await p.eval(`setTimeout(() => location.reload(), 0)`);
        await sleep(500);
        for (const pg of PAGES) {
          const [hash, range] = pg.split('-');
          await p.eval(`location.hash = '${hash}'`);
          if (hash === 'trends') await p.eval(`document.querySelector('#range [data-v="${range || '24h'}"]').click()`);
          await p.waitFor(`!document.getElementById('v-${hash}').hidden && document.getElementById('live').classList.contains('ok')` +
            (hash === 'trends' ? ` && document.querySelectorAll('#trend-grid .chart svg').length === 6` : ''));
          await sleep(250);
          const at = `${which} ${pg} ${theme} ${lang} ${w}`;
          check((await p.eval(layout(true))).length === 0, 'layout holds', [at, await p.eval(layout(true))]);
          check((await p.eval(finePrint)).length === 0, 'no fine print', [at, await p.eval(finePrint)]);
          await p.shot(`${which}-${pg}-${theme}-${lang}-${w}`);
          // Every ⓘ on the page opens its box, and the layout still holds.
          await p.eval(`document.querySelectorAll('.info').forEach(i => { if (i.getClientRects().length && i.getAttribute('aria-expanded') !== 'true') i.click(); })`);
          check(await p.eval(`[...document.querySelectorAll('.info')].filter(i => i.getClientRects().length).every(i => i.getAttribute('aria-expanded') === 'true' && !document.getElementById(i.dataset.help).hidden && document.getElementById(i.dataset.help).textContent.trim())`),
            'each ⓘ opens its explanation', at);
          check((await p.eval(layout(false))).length === 0, 'layout holds with the explanations open', [at, await p.eval(layout(false))]);
          if (theme === 'light' && lang === 'en') await p.shot(`${which}-${pg}-help-${w}`);
          await p.eval(`document.querySelectorAll('.info[aria-expanded="true"]').forEach(i => i.click())`);
        }
      }
    }
    if (which === 'busy') {
      // Signed in through Cloudflare Access: the email, in full on hover.
      await p.size(1280, 820);
      await p.goto(url + '#overview');
      await p.waitFor(`document.getElementById('me-t').textContent.includes('@')`);
      check(await p.eval(`document.getElementById('me-t').textContent === ${JSON.stringify(email)} && document.getElementById('me-t').title === ${JSON.stringify(email)}`), 'the header shows who is signed in');
      check(await p.eval(`document.getElementById('hero-s').textContent.includes(${JSON.stringify(email)})`), 'and so does the overview');
      // A trend card's ⓘ stays open when the cards are drawn again.
      await p.eval(`location.hash = 'trends'`);
      await p.waitFor(`document.querySelectorAll('#trend-grid .chart svg').length === 6`);
      await p.eval(`document.querySelector('[data-help="h-tr-hosts"]').click()`);
      await p.eval(`document.getElementById('refresh').click()`);
      await sleep(800);
      check(await p.eval(`!document.getElementById('h-tr-hosts').hidden && document.querySelector('[data-help="h-tr-hosts"]').getAttribute('aria-expanded') === 'true'`), 'an open ⓘ survives a refresh');
      // The keyboard focus ring of a sidebar item is drawn whole.
      await p.eval(`document.activeElement && document.activeElement.blur()`);
      await p.s('Input.dispatchKeyEvent', {type: 'keyDown', key: 'Tab', code: 'Tab', windowsVirtualKeyCode: 9});
      await p.s('Input.dispatchKeyEvent', {type: 'keyUp', key: 'Tab', code: 'Tab', windowsVirtualKeyCode: 9});
      const ring = await p.eval(`(() => { const e = document.activeElement, cs = getComputedStyle(e), r = e.getBoundingClientRect(), n = document.getElementById('nav').getBoundingClientRect();
        const o = parseFloat(cs.outlineOffset) + parseFloat(cs.outlineWidth);
        return {tab: e.classList.contains('tab'), inside: r.left - o >= n.left && r.right + o <= n.right, style: cs.outlineStyle}; })()`);
      check(ring.tab && ring.inside && ring.style !== 'none', 'the focus ring of a sidebar item is not clipped', ring);
      // The rail and the phone keep the Health count, as a dot.
      for (const w of [900, 390]) {
        await p.size(w, 700);
        await sleep(200);
        check(await p.eval(`(c => !c.hidden && c.getClientRects().length > 0)(document.getElementById('nav-health'))`), 'the Health count shows as a dot at ' + w + ' px');
      }
    }
    check(p.errors.length === 0, 'no script errors', p.errors.map(e => e.text + ' ' + (e.exception && e.exception.description)));
  }
} catch (e) {
  failures++; console.log('FAIL exception: ' + redact(e.stack || e));
} finally {
  b.close();
}
console.log(failures ? failures + ' failure(s)' : 'all passed (' + passes + ' checks)');
process.exit(failures ? 1 : 0);
