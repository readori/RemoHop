// page_test.mjs drives the desktop app's page in headless Chrome through the
// DevTools protocol (no dependencies: Node 22's WebSocket). internal/desktop's
// TestPageInBrowser runs it against a real App with a rendezvous server and
// a simulated helper (REMOHOP_CONTROL_URL). REMOHOP_SHOTS=/dir keeps
// screenshots. The page's address carries a token: it is never printed.
import {spawn} from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

const url = process.env.REMOHOP_APP_URL, ctl = process.env.REMOHOP_CONTROL_URL, signal = process.env.REMOHOP_SIGNAL_ADDR;
const shots = process.env.REMOHOP_SHOTS || '';
const sleep = ms => new Promise(r => setTimeout(r, ms));
let failures = 0;
const redact = s => String(s).replace(/(127\.0\.0\.1:\d+\/)[A-Za-z0-9_-]{16,}\//g, '$1<token>/');
function check(cond, what, detail) {
  if (cond) console.log('ok   ' + what);
  else { failures++; console.log('FAIL ' + what + (detail !== undefined ? ': ' + redact(JSON.stringify(detail)) : '')); }
}

async function launch() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'rh-desk-chrome-'));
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

async function newPage(b, w, h) {
  const {targetId} = await b.call('Target.createTarget', {url: 'about:blank'});
  const {sessionId} = await b.call('Target.attachToTarget', {targetId, flatten: true});
  const s = (m, p) => b.call(m, p, sessionId);
  const errors = [];
  b.listeners.push(m => { if (m.sessionId === sessionId && m.method === 'Runtime.exceptionThrown') errors.push(m.params.exceptionDetails); });
  await s('Page.enable'); await s('Runtime.enable');
  // The page's event stream is kept where the test can reach it, with the
  // last state it carried, so that a crafted state can be shown.
  await s('Page.addScriptToEvaluateOnNewDocument', {source: `(() => { const E = window.EventSource;
    window.EventSource = function (u) { const e = new E(u); window.__es = e; e.addEventListener('message', m => { window.__last = m.data; }); return e; };
    window.EventSource.prototype = E.prototype; })()`});
  const page = {
    s, errors,
    size: (w, h) => s('Emulation.setDeviceMetricsOverride', {width: w, height: h, deviceScaleFactor: 1, mobile: false}),
    async goto(u) { await s('Page.navigate', {url: u}); await sleep(800); },
    // FRAME stands for the embedded console's frame. Its execution context
    // goes away whenever the frame loads again (the console reconnects,
    // the theme changes), so it is looked up again when that happens.
    FRAME: Symbol('frame'),
    frameId: 0,
    async eval(expr, contextId) {
      if (contextId === page.FRAME) {
        for (let i = 0; ; i++) {
          if (!page.frameId) page.frameId = await page.frameContext();
          if (!page.frameId) { if (i >= 20) throw new Error('the console frame is not there'); await sleep(100); continue; }
          try { return await page.eval(expr, page.frameId); } catch (e) {
            if (i >= 20 || !/Cannot find context|Execution context was destroyed/.test(String(e))) throw e;
            page.frameId = 0; await sleep(100);
          }
        }
      }
      const r = await s('Runtime.evaluate', {expression: expr, awaitPromise: true, returnByValue: true, contextId});
      if (r.exceptionDetails) throw new Error(expr.slice(0, 80) + ': ' + JSON.stringify(r.exceptionDetails.exception && r.exceptionDetails.exception.description));
      return r.result.value;
    },
    async waitFor(expr, ms = 15000, contextId) {
      const end = Date.now() + ms;
      while (Date.now() < end) { try { if (await page.eval(expr, contextId)) return true; } catch (e) { /* frame not ready */ } await sleep(100); }
      return false;
    },
    async shot(name) {
      if (!shots) return;
      await sleep(400);
      const {data} = await s('Page.captureScreenshot', {format: 'png'});
      fs.mkdirSync(shots, {recursive: true});
      fs.writeFileSync(path.join(shots, name + '.png'), Buffer.from(data, 'base64'));
    },
    // click clicks the element with the mouse, as a person does (press and
    // release where it is on the screen), not with element.click().
    async click(sel) {
      const [x, y] = await page.eval(`(e => { e.scrollIntoView({block: 'center'}); const r = e.getBoundingClientRect(); return [r.left + r.width / 2, r.top + r.height / 2]; })(document.querySelector(${JSON.stringify(sel)}))`);
      await s('Input.dispatchMouseEvent', {type: 'mouseMoved', x, y});
      await s('Input.dispatchMouseEvent', {type: 'mousePressed', x, y, button: 'left', clickCount: 1});
      await s('Input.dispatchMouseEvent', {type: 'mouseReleased', x, y, button: 'left', clickCount: 1});
    },
    // frameContext returns an execution context in the first child frame.
    async frameContext() {
      const {frameTree} = await s('Page.getFrameTree');
      const kids = frameTree.childFrames || [];
      if (!kids.length) return 0;
      const {executionContextId} = await s('Page.createIsolatedWorld', {frameId: kids[kids.length - 1].frame.id, worldName: 't' + Date.now()});
      return executionContextId;
    },
  };
  await page.size(w, h);
  return page;
}

const control = async (p) => (await fetch(ctl + p)).text();
// stays is an expression that must hold, sampled in the page every 10 ms,
// for ms milliseconds.
const stays = (expr, ms) => `new Promise(res => { const end = Date.now() + ${ms}; const t = setInterval(() => {
  if (!(${expr})) { clearInterval(t); res(false); } else if (Date.now() > end) { clearInterval(t); res(true); } }, 10); })`;
// An answered request is gone from the dialog and the queue at once: the
// host still lists it until its login takes the answer, and the page must
// not ask about it again (nor let the next answer land on it).
const answeredStaysGone = `!document.getElementById('dlg-req').open && !document.querySelector('#queue .qcard')`;
// fits lists what does not fit the page shown: a page that scrolls
// sideways, and buttons, chips, names and fields that leave the card, row
// or box they are in.
const fits = `(() => {
  const out = [], v = document.querySelector('#main > .view:not([hidden])');
  if (v.scrollWidth > v.clientWidth + 1) out.push(v.id + ' scrolls sideways');
  for (const el of v.querySelectorAll('.btn, .chip, .t, .ct, .st, .field, .search, .seg, .kpi-v, .cred .v, .empty-t, p')) {
    const a = el.getBoundingClientRect(); if (!a.width) continue;
    const c = el.parentElement.closest('.ffbox, .cred, .item, .peer, .sess, .list-row, .card, .group'); if (!c) continue;
    const b = c.getBoundingClientRect();
    if (a.left < b.left - 1 || a.right > b.right + 1) out.push((el.id || el.className) + ' leaves ' + (c.id || c.className));
  }
  return out; })()`;
// columns lists the table heads whose columns do not line up with their
// rows' cells.
const columns = `[...document.querySelectorAll('#main .thead')].filter(h => !h.hidden && h.nextElementSibling.querySelector('.peer')).filter(h => {
  const row = h.nextElementSibling.querySelector('.peer');
  return [...h.children].slice(1, 3).some((c, i) => Math.abs(c.getBoundingClientRect().left - row.children[i + 1].getBoundingClientRect().left) > 1); }).map(h => h.id)`;

const b = await launch();
try {
  const p = await newPage(b, 900, 600);
  await p.goto(url);
  check(await p.waitFor(`!document.getElementById('v-wizard').hidden`), 'first run shows the wizard');
  check(await p.eval(`document.getElementById('bar').hidden`), 'no tabs during the wizard');
  await p.shot('wizard-1');
  await p.eval(`document.querySelector('#wiz-lang [data-lang=zh]').click()`);
  await p.shot('wizard-1-zh');
  // A state sent before Done (here: ffmpeg went missing) keeps the
  // language picked in the wizard.
  await control('/ffmpeg/missing');
  await sleep(1200);
  check(await p.eval(`document.documentElement.lang === 'zh-CN' && document.getElementById('wiz-next').textContent === '下一步'`), 'a state sent during the wizard keeps the language picked there');
  await control('/ffmpeg/have');
  await p.eval(`document.querySelector('#wiz-lang [data-lang=""]').click()`);
  await p.eval(`document.getElementById('wiz-next').click()`);
  await p.eval(`document.querySelector('input[name=wsrv][value=custom]').checked = true; document.getElementById('wiz-addr').value = 'not a server'`);
  // The choices carry no fine print; ⓘ explains them.
  check(await p.eval(`!document.querySelector('#wiz-2 .opt .small')`), 'no fine print under the server choices');
  await p.eval(`document.querySelector('#wiz-2 [data-help="h-server"]').click()`);
  check(await p.eval(`!document.getElementById('h-server').hidden && document.getElementById('h-server').textContent.includes('official server is run by RemoHop')`), 'ⓘ explains the server choices');
  await p.shot('wizard-2');
  await p.eval(`document.getElementById('wiz-done').click()`);
  check(await p.waitFor(`document.getElementById('wiz-err').textContent.includes('not a server address')`), 'a bad server address is refused');
  // With "Let others connect" ticked, one click on Done opens Home at once,
  // with the mouse as a person clicks: the host's first start takes three
  // seconds here (browser_test.go) and nothing waits for it.
  await p.eval(`document.getElementById('wiz-addr').value = ${JSON.stringify(signal)}`);
  await p.click('#wiz-incoming');
  check(await p.eval(`document.getElementById('wiz-incoming').checked`), 'the box is ticked with a click');
  await p.click('#wiz-done');
  check(await p.waitFor(`document.getElementById('v-wizard').hidden && !document.getElementById('bar').hidden && !document.getElementById('v-computer').hidden`, 2000), 'one click on Done opens Home at once');
  check(await p.waitFor(`/^\\d{3} \\d{3} \\d{3}$/.test(document.getElementById('in-id').textContent)`), 'and incoming connections come on');
  // Off again, for what follows.
  await p.eval(`document.getElementById('incoming').click()`);
  check(await p.waitFor(`document.getElementById('creds').hidden`), 'switched off on Home');
  // A new user's Home says what to do next where there is nothing yet: the
  // Quick connect card (no saved computers) and Unattended access (off).
  {
    const e = await p.eval(`(e => JSON.stringify({shown: !e.hidden && e.offsetParent !== null, text: e.innerText.replace(/\\s+/g, ' ').trim(), list: document.getElementById('recent').offsetParent !== null}))(document.getElementById('recent-empty'))`);
    check(e === JSON.stringify({shown: true, text: 'No computers yet Type the ID that RemoHop shows on the other computer, then Connect. It is listed here afterwards.', list: false}), 'Quick connect says how to connect the first computer', e);
    const un = `document.getElementById('un-state').textContent + ' | ' + document.getElementById('un-sub').textContent`;
    await control('/unattended/fake?on=off');
    check(await p.waitFor(un + ` === 'Off | Turn it on to reach this computer when nobody is at it.'`), 'Unattended access, off, says what turning it on does', await p.eval(un));
    await control('/unattended/fake?on=0');
  }
  await p.eval(`document.getElementById('tab-connect').click()`);
  check(await p.waitFor(`!document.getElementById('v-connect').hidden`), 'the Connect tab');
  check(await p.eval(`!document.getElementById('peers-empty').hidden`), 'no saved computers yet');
  await p.shot('connect-empty');

  // On this network: what answered discovery, this computer left out.
  check(await p.waitFor(`document.querySelectorAll('#lan .peer').length === 2 && document.getElementById('lan-empty').hidden`), 'On this network lists the computers found, not this one');
  check(await p.eval(`(s => s.includes('192.0.2.10:21118') && s.includes('Saved as studio') && s.includes('Paired'))(document.querySelector('#lan .peer .s').textContent)`), 'with their address and how they are saved');
  check(await p.eval(`document.querySelector('#lan .peer .pc-col').textContent === '418 203 775' && document.getElementById('lan-count').textContent === '2'`), 'their ID, and the count');
  check(await p.eval(`(c => c && c.title.includes('500 600 700'))(document.querySelector('#lan .chip.bad'))`), 'a computer claiming a saved ID with another key is flagged');
  check(await p.eval(`!window.__y && !document.querySelector('#lan img')`), 'a hostile name is shown as text');
  await p.shot('connect-lan');
  // Nothing answers: ⓘ says a firewall may be why.
  await control('/lan/none?on=1');
  check(await p.waitFor(`!document.getElementById('lan-empty').hidden && !document.getElementById('lan-why').hidden`, 8000), 'nothing answered: an ⓘ beside it');
  await p.eval(`document.getElementById('lan-why').click()`);
  check(await p.eval(`!document.getElementById('h-lan-none').hidden && document.getElementById('h-lan-none').textContent.includes('firewall')`), 'it says a firewall may keep computers from answering');
  await p.shot('connect-lan-none');
  await control('/lan/none?on=0');
  check(await p.waitFor(`document.querySelectorAll('#lan .peer').length === 2 && document.getElementById('lan-why').hidden && document.getElementById('h-lan-none').hidden`, 8000), 'computers found again: no ⓘ');
  await p.eval(`document.querySelector('#lan .peer .btn').click()`);
  check(await p.waitFor(`document.querySelector('#tabs .tab.host[data-view="host:192.0.2.10:21118"] .name').textContent === 'studio'`), 'Connect opens its address in a tab');
  // The computer's frame in full screen: the page takes the keyboard lock
  // for it (the frame cannot), so that one Esc reaches the remote computer,
  // and lets it go when full screen ends. Full screen itself is stood in
  // for: the page sees the frame as the full screen element.
  { const calls = await p.eval(`(() => {
      const calls = [], fsDesc = Object.getOwnPropertyDescriptor(Document.prototype, 'fullscreenElement');
      const kbDesc = Object.getOwnPropertyDescriptor(Navigator.prototype, 'keyboard');
      let fs = null;
      Object.defineProperty(Document.prototype, 'fullscreenElement', {configurable: true, get: () => fs});
      Object.defineProperty(Navigator.prototype, 'keyboard', {configurable: true,
        get: () => ({lock: () => { calls.push('lock'); return Promise.resolve(); }, unlock: () => { calls.push('unlock'); }})});
      const change = el => { fs = el; document.dispatchEvent(new Event('fullscreenchange')); };
      change(document.querySelector('#hostviews iframe')); change(null);
      // Something else in full screen is not a computer's picture.
      change(document.body); change(null);
      Object.defineProperty(Document.prototype, 'fullscreenElement', fsDesc);
      if (kbDesc) Object.defineProperty(Navigator.prototype, 'keyboard', kbDesc); else delete Navigator.prototype.keyboard;
      return calls;
    })()`);
    check(calls.join(' ') === 'lock unlock unlock unlock', 'a computer in full screen gets the keyboard lock, and gives it back', calls); }
  await p.eval(`document.querySelector('#tabs .tab.host .x[aria-label="Disconnect and close"]').click()`);
  check(await p.waitFor(`document.querySelectorAll('#tabs .tab.host').length === 0`), 'and the tab closes');
  await p.eval(`document.getElementById('tab-computer').click()`);
  { const before = await control('/lanlooks'); await sleep(4500); const after = await control('/lanlooks');
    check(before === after, 'the network is not looked at while Connect is not shown', [before, after]); }
  await p.goto(url);
  check(await p.waitFor(`!document.getElementById('v-computer').hidden`), 'a new start opens on Home (this computer)');
  await p.eval(`document.getElementById('tab-connect').click()`);

  // This computer: off until switched on.
  await p.eval(`document.getElementById('tab-computer').click()`);
  check(await p.waitFor(`!document.getElementById('v-computer').hidden && document.getElementById('creds').hidden`), 'incoming connections are off at first');
  await p.eval(`document.getElementById('incoming').click()`);
  check(await p.waitFor(`/^\\d{3} \\d{3} \\d{3}$/.test(document.getElementById('in-id').textContent)`), 'switched on: the ID shows');
  const pw = await p.eval(`document.getElementById('in-pw').textContent`);
  check(pw.length >= 8, 'and the temporary password');
  check(await p.eval(`document.getElementById('ff').hidden`), 'no ffmpeg notice while there is ffmpeg');
  await p.shot('computer');

  // Without ffmpeg: a notice, and the one-click install with its progress.
  await control('/ffmpeg/missing');
  check(await p.waitFor(`!document.getElementById('ff').hidden`), 'no ffmpeg: the notice shows');
  check(await p.eval(`document.getElementById('ff-install-t').textContent`) === 'Install screen sharing component (ffmpeg, about 195 MB)', 'the install button');
  // Where it comes from is behind ⓘ, not fine print under the button.
  check(await p.eval(`document.getElementById('h-ff').hidden && document.getElementById('ff-note').hidden`), 'no fine print under the install button');
  await p.eval(`document.getElementById('ff-info').click()`);
  check(await p.eval(`!document.getElementById('h-ff').hidden && document.getElementById('ff-src').textContent.includes('ffmpeg 9.0.2 from BtbN/FFmpeg-Builds')`), 'ⓘ says where it comes from');
  await p.shot('computer-no-ffmpeg');
  await p.eval(`document.getElementById('ff-install').click()`);
  check(await p.waitFor(`document.getElementById('ff-status').textContent === 'Downloading… 50%' && document.getElementById('ff-install').disabled`), 'the download shows its progress');
  await p.shot('computer-ffmpeg-installing');
  await p.size(480, 720);
  { const bad = await p.eval(fits); check(bad.length === 0, 'the install button stays in its box in a small window', bad); }
  await p.shot('computer-ffmpeg-installing-small');
  await p.size(900, 600);
  await control('/ffmpeg/finish');
  check(await p.waitFor(`document.getElementById('ff').hidden`), 'installed: the notice goes');

  // A device that gives no name (older phone apps) is named by the start
  // of its key, not "Unnamed device" for every one of them.
  await p.eval(`(s => { s.incoming.requests = [{n: 9001, identity: '2548:400c:9b2e:771c:0aa4', from: '192.0.2.50', left: 30, first_seen: true}];
    window.__es.onmessage({data: JSON.stringify(s)}); })(JSON.parse(window.__last))`);
  check(await p.waitFor(`document.getElementById('dlg-req').open && document.getElementById('req-title').textContent === 'Unnamed device 2548:400c wants to connect'`), 'a nameless device is named by its key', await p.eval(`document.getElementById('req-title').textContent`));
  check(await p.eval(`document.querySelector('#queue .qcard .qt').textContent.includes('2548:400c') && document.getElementById('req-kv').textContent.includes('192.0.2.50')`), 'in the queue too, and with its address');
  await p.eval(`window.__es.onmessage({data: window.__last})`);
  check(await p.waitFor(`!document.getElementById('dlg-req').open && !document.querySelector('#queue .qcard')`), 'and gone with it');

  // A helper asks: new device, scam warning, view only by default. Deny.
  control('/dial?name=Alex-Laptop');
  check(await p.waitFor(`document.getElementById('dlg-req').open`), 'a connection request opens the dialog');
  // The device key is shown whole, in groups, never cut inside one.
  check(await p.eval(`[...document.querySelectorAll('#req-kv dd')].some(d => /^[0-9a-f]{4}(:[0-9a-f]{4}){4}$/.test(d.textContent))`), 'the full key fingerprint is shown');
  check(await p.eval(`document.getElementById('req-title').textContent.includes('Alex-Laptop')`), 'it names the device');
  check(await p.eval(`!document.getElementById('req-warn').hidden && document.getElementById('req-chips').textContent.includes('New device')`), 'a new device: scam warning');
  check(await p.eval(`!document.getElementById('req-control').checked && !document.getElementById('req-files').checked`), 'view only by default');
  check(await p.eval(`document.activeElement && document.activeElement.id === 'req-deny'`), 'Deny has the focus');
  await p.shot('request');
  await p.eval(`document.getElementById('req-deny').click()`);
  check(await p.eval(stays(answeredStaysGone, 1500)), 'a denied request does not come back');
  check((await control('/result')).includes('denied'), 'Deny refuses the helper', await control('/result'));

  // Again: allowed with control, not files.
  control('/dial?name=Alex-Laptop');
  check(await p.waitFor(`document.getElementById('dlg-req').open`), 'second request');
  check(await p.waitFor(`document.querySelectorAll('#queue .qcard').length === 1 && document.getElementById('nav-queue').textContent === '1'`), 'the request waits in the approval queue');
  check(await p.eval(`document.getElementById('req-warn').hidden && document.getElementById('req-chips').textContent.includes('Connected before')`), 'asked before: no longer new');
  await p.eval(`document.getElementById('req-control').click(); document.getElementById('req-allow').click()`);
  check(await p.eval(stays(answeredStaysGone, 1000)), 'an allowed request does not come back');
  check(await p.waitFor(`document.querySelectorAll('#sessions .sess').length === 1`), 'the helper is connected');
  { const r = await control('/result'); check(r.includes('connected'), 'helper sees the login succeed', r); }
  const chips = () => p.eval(`[...document.querySelectorAll('#sessions .chip')].map(c => c.textContent + '=' + c.getAttribute('aria-pressed')).join(',')`);
  check((await chips()) === 'View=true,Control=true,Files=false', 'session access shows', await chips());
  check(await p.eval(`!document.getElementById('badge').hidden`), 'the sidebar shows a badge');
  check(await p.eval(`document.getElementById('k-live').textContent === '1' && document.getElementById('live-count').textContent === '1'`), 'Home and Sessions count the session');
  check((await control('/features')).includes('input') && !(await control('/features')).includes('file'), 'the host enforces control without files', await control('/features'));
  await p.shot('session');
  await p.eval(`[...document.querySelectorAll('#sessions .chip')].find(c => c.textContent === 'Files').click()`);
  check(await p.waitFor(`[...document.querySelectorAll('#sessions .chip')].find(c => c.textContent === 'Files').getAttribute('aria-pressed') === 'true'`), 'files granted on the live session');
  check((await control('/features')).includes('file'), 'the host allows files now');

  // Chat: the helper writes; Sessions shows it as text, marks it read, and
  // the reply reaches the helper.
  await p.eval(`document.getElementById('tab-sessions').click()`);
  check((await control('/chat/open?text=' + encodeURIComponent('Hello <b>there</b>\nsecond line'))) === 'ok', 'the helper opens chat');
  check(await p.waitFor(`!document.getElementById('chat-card').hidden && document.querySelectorAll('#chat-list li').length === 1`), 'Sessions shows the chat');
  check(await p.eval(`document.querySelector('#chat-list .ctext').textContent === 'Hello <b>there</b>\\nsecond line' && !document.querySelector('#chat-list b')`), 'the message shows as text');
  check(await p.eval(`document.getElementById('chat-with').textContent === 'Alex-Laptop'`), 'it names who wrote');
  check(await p.waitFor(`document.getElementById('nav-chat').hidden`), 'shown in Sessions, the message counts as read');
  check(await p.eval(`!!window.__last && window.__last.includes('"chat"') && !window.__last.includes('second line')`), 'the pushed state carries no message text');
  await p.eval(`window.__opt = document.querySelector('#chat-who option')`);
  await sleep(2200); // two state pushes (the session's seconds)
  check(await p.eval(`window.__opt === document.querySelector('#chat-who option')`), 'the conversation picker is not rebuilt by each state');
  await p.eval(`(() => { const i = document.getElementById('chat-in'); i.value = 'Hi Alex'; i.dispatchEvent(new KeyboardEvent('keydown', {key: 'Enter', bubbles: true})); })()`);
  { const r = await control('/chat/recv'); check(r === 'Hi Alex', 'the reply reaches the helper', r); }
  check(await p.waitFor(`document.querySelectorAll('#chat-list li.cmine').length === 1 && document.getElementById('chat-in').value === ''`), 'the reply shows, the box is cleared');
  await p.shot('chat');
  await p.eval(`document.querySelector('#sessions .btn.danger').click()`);
  check(await p.waitFor(`document.getElementById('sessions-box').hidden`), 'Disconnect ends the session');

  // Address book: this computer saved as Office-PC, opened in a tab.
  await control('/savepeer');
  await p.eval(`document.getElementById('tab-connect').click()`);
  check(await p.waitFor(`document.querySelectorAll('#peers .peer').length === 1`), 'the saved computer is listed');
  check(await p.waitFor(`document.querySelector('#peers .peer .s').textContent.includes('Online')`), 'with its presence');
  check(await p.eval(`document.querySelectorAll('#recent .rec').length === 1 && document.getElementById('k-saved').textContent === '1'`), 'Home lists it too');
  await p.eval(`document.getElementById('tab-sessions').click()`);
  check(await p.waitFor(`!document.getElementById('v-sessions').hidden && !document.getElementById('queue-empty').hidden && !document.getElementById('sessions-empty').hidden`), 'Sessions: nothing waiting, nobody connected');
  await p.shot('sessions');
  await p.eval(`document.getElementById('tab-connect').click()`);
  await p.shot('connect');
  check((await p.eval(columns)).length === 0, 'the address book\'s columns line up with their heads', await p.eval(columns));
  // A host saved under a group (RemoHop Teams: a team's device) is listed
  // under the group's heading, after the others, with its note.
  await control('/grouppeer');
  await p.eval(`document.getElementById('peers-refresh').click()`);
  check(await p.waitFor(`document.querySelectorAll('#peers .peer').length === 2`), 'the grouped computer is listed');
  {
    const rows = await p.eval(`[...document.getElementById('peers').children].map(e => e.classList.contains('peer-group') ? '# ' + e.textContent : e.querySelector('.t').textContent).join(' | ')`);
    check(rows === '# Other computers | Office-PC | # Acme | build-server', 'under its group\'s heading, after the others', rows);
  }
  check(await p.eval(`document.querySelectorAll('#peers .peer .s')[1].textContent.includes('Alice · desktop, shell; an admin approves')`), 'with its note');
  check(await p.eval(`(() => { const q = document.getElementById('peer-q'); q.value = 'acme'; q.dispatchEvent(new Event('input')); const n = document.querySelectorAll('#peers .peer').length; q.value = ''; q.dispatchEvent(new Event('input')); return n === 1; })()`), 'searching finds it by its group');
  check((await p.eval(columns)).length === 0, 'the columns still line up under groups', await p.eval(columns));
  await p.shot('connect-groups');
  await p.eval(`document.querySelector('#peers .peer .btn').click()`);
  check(await p.waitFor(`document.querySelectorAll('#tabs .tab.host').length === 1 && !document.querySelector('#hostviews .view').hidden`), 'Connect opens a tab');
  check(await p.eval(`document.querySelectorAll('#out-list .list-row').length === 1`), 'Sessions lists the open computer');
  for (let i = 0; i < 50 && !p.frameId; i++) { p.frameId = await p.frameContext(); if (!p.frameId) await sleep(200); }
  const fc = p.FRAME;
  const ok = await p.waitFor(`document.documentElement.classList.contains('embed') && !document.getElementById('connect').hidden`, 20000, fc);
  check(ok, 'the console is embedded and asks for the password', ok ? undefined : await p.eval(`location.href.slice(0,30) + ' ' + document.title + ' ' + (document.body ? document.body.innerText.slice(0, 300) : '')`, fc).catch(e => String(e)));
  // The tab is for a computer the user has named already: the form says
  // which, asks for its password only, and gives the ID field back on demand.
  {
    const look = `JSON.stringify({h: document.getElementById('connect-h').textContent, id: document.getElementById('target').offsetParent !== null,
      pw: document.querySelector('label[for=hostpass]').textContent, other: document.getElementById('othertarget').offsetParent !== null,
      focus: document.activeElement ? document.activeElement.id : ''})`;
    const given = await p.eval(look, fc);
    check(given === JSON.stringify({h: 'Connect to Office-PC', id: false, pw: 'Password', other: true, focus: 'hostpass'}), 'the tab\'s form names the computer and asks only for its password', given);
    await p.eval(`document.getElementById('othertarget').click()`, fc);
    const other = await p.eval(look, fc);
    check(other === JSON.stringify({h: 'Connect to a computer', id: true, pw: 'Password', other: false, focus: 'target'}), '"Connect to another computer" gives the ID field back', other);
  }
  await p.eval(`document.getElementById('hostpass').value = ${JSON.stringify(pw)}; document.getElementById('pair').checked = false; document.getElementById('connectform').requestSubmit()`, fc);
  check(await p.waitFor(`document.getElementById('dlg-req').open`), 'the console\'s own login asks too');
  await p.eval(`document.getElementById('req-allow').click()`);
  check(await p.waitFor(`document.querySelector('#tabs .tab.host .dot').classList.contains('on')`, 20000), 'the tab shows the session connected');
  check(await p.waitFor(`document.querySelector('#tabs .tab.host .name').textContent === 'Office-PC'`), 'the tab takes the saved name');
  // The computer's tab follows the theme chosen in the app's Settings.
  await p.eval(`document.querySelector('#set-theme [data-theme=dark]').click()`);
  check(await p.waitFor(`document.documentElement.dataset.theme === 'dark'`, 10000, fc), 'the computer tab follows the dark theme');
  await p.shot('console-dark');
  await p.eval(`document.querySelector('#set-theme [data-theme=""]').click()`);
  check(await p.waitFor(`!document.documentElement.dataset.theme`, 10000, fc), 'and back to the system theme');
  await sleep(1500);
  await p.shot('console');
  // With a desktop to show (the test runs under Xvfb), the view-only
  // session asks for control from the viewer and the owner allows it.
  if (await p.waitFor(`!document.getElementById('d-askctl').hidden`, 15000, fc)) {
    check(await p.eval(`document.getElementById('d-viewonly').checked`, fc), 'the console session only watches');
    await p.shot('console-viewonly');
    await p.eval(`document.getElementById('d-askctl').click()`, fc);
    check(await p.waitFor(`document.getElementById('dlg-req').open && document.getElementById('req-title').textContent.includes('asks for more')`), 'Request control asks the owner');
    check(await p.eval(`document.getElementById('req-kv').textContent.includes('control the mouse and keyboard')`), 'and says what for');
    check(await p.eval(`getComputedStyle(document.getElementById('req-chips')).display === 'none' && ![...document.querySelectorAll('#req-kv dt')].some(d => /[:：]$/.test(d.textContent))`), 'with no empty row and its labels like the others');
    await p.shot('request-access');
    await p.eval(`document.getElementById('req-deny').click()`);
    check(await p.eval(stays(answeredStaysGone, 1000)), 'a denied request for control does not come back');
    check(await p.waitFor(`!document.getElementById('d-askctl').disabled && document.getElementById('d-viewonly').checked`, 10000, fc), 'denied: the viewer still only watches');
    await sleep(10500); // the host's cool-down after a refusal
    await p.eval(`document.getElementById('d-askctl').click()`, fc);
    check(await p.waitFor(`document.getElementById('dlg-req').open && document.getElementById('req-title').textContent.includes('asks for more')`), 'asked again after a refusal: the owner is asked again');
    check(await p.eval(`document.querySelectorAll('#queue .qcard').length === 1`), 'and it waits in the queue');
    // Nobody answers: it times out, and asking again asks again.
    check(await p.waitFor(`!document.getElementById('dlg-req').open && !document.querySelector('#queue .qcard')`, 30000), 'an unanswered request times out');
    check(await p.waitFor(`!document.getElementById('d-askctl').disabled`, 10000, fc), 'the viewer can ask again');
    await p.eval(`document.getElementById('d-askctl').click()`, fc);
    check(await p.waitFor(`document.getElementById('dlg-req').open && document.getElementById('req-title').textContent.includes('asks for more')`), 'asked again after a timeout: the owner is asked again');
    await p.eval(`document.getElementById('req-allow').click()`);
    check(await p.waitFor(`document.getElementById('d-askctl').hidden && !document.getElementById('d-viewonly').checked`, 20000, fc), 'allowed: the viewer takes control');
    await p.shot('console-control');
  } else console.log('skip request-control (no desktop to show here)');
  await p.eval(`document.querySelector('#tabs .tab.host .x[aria-label="Disconnect and close"]').click()`);
  check(await p.waitFor(`document.querySelectorAll('#tabs .tab.host').length === 0 && !document.getElementById('v-connect').hidden`), 'closing the tab');

  // The open computers are put in order by dragging, or with Alt+Up and
  // Alt+Down. Their frames stay where they are: a moved frame loads again,
  // which would end its connection.
  {
    await p.size(1100, 700);
    for (const n of [1, 2, 3]) {
      await p.eval(`document.getElementById('target').value = '192.0.2.${n}:9'; document.getElementById('connect-form').requestSubmit()`);
      await p.waitFor(`document.querySelectorAll('#tabs .tab.host').length === ${n}`);
      await p.waitFor(`document.querySelectorAll('#hostviews iframe')[${n - 1}].dataset.seen || (document.querySelectorAll('#hostviews iframe')[${n - 1}].addEventListener('load', ev => { ev.target.dataset.loads = 1 + Number(ev.target.dataset.loads || 0); }), document.querySelectorAll('#hostviews iframe')[${n - 1}].dataset.seen = '1')`);
    }
    await sleep(1500);
    await p.eval(`for (const f of document.querySelectorAll('#hostviews iframe')) f.dataset.loads = 0`);
    const order = sel => p.eval(`[...document.querySelectorAll('${sel}')].map(e => (e.textContent.match(/192\\.0\\.2\\.(\\d)/) || [])[1]).join('')`);
    const at = n => p.eval(`(e => { const r = e.getBoundingClientRect(); return [r.left + 60, r.top + r.height / 2]; })(document.querySelectorAll('#tabs .tab.host')[${n}])`);
    const mouse = (type, x, y) => p.s('Input.dispatchMouseEvent', {type, x, y, button: 'left', buttons: type === 'mouseReleased' ? 0 : 1, clickCount: 1});
    const current = () => p.eval(`document.querySelector('.side [aria-current="page"]').dataset.view`);
    const drag = async (from, to, letGo) => {
      const [x, y] = await at(from), [, y2] = await at(to);
      await mouse('mousePressed', x, y);
      for (let k = 1; k <= 6; k++) await mouse('mouseMoved', x, y + (y2 - y) * k / 6);
      await sleep(300);
      if (letGo) { await mouse('mouseReleased', x, y2); await sleep(400); }
      return [x, y2];
    };
    const was = await current();
    const [hx, hy] = await drag(0, 2, false);
    const way = await p.eval(`[...document.querySelectorAll('#tabs .tab.host')].map(e => Math.round(new DOMMatrix(getComputedStyle(e).transform).m42))`);
    check(way[0] > 60 && way[1] < -30 && way[2] < -30, 'the others make way for a computer that is dragged', way);
    await p.shot('tabs-dragging');
    await mouse('mouseReleased', hx, hy); await sleep(400);
    check(await order('#tabs .tab.host .name') === '231', 'dropped, it takes its new place', await order('#tabs .tab.host .name'));
    check(await order('#out-list .list-row .t') === '231', 'the Sessions page has the same order', await order('#out-list .list-row .t'));
    check(await current() === was, 'the click that ends a drag opens nothing', await current());
    await drag(2, 0, false);
    await p.s('Input.dispatchKeyEvent', {type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27});
    const [ex, ey] = await at(0); await mouse('mouseReleased', ex, ey); await sleep(400);
    check(await order('#tabs .tab.host .name') === '231' && await current() === was, 'Esc puts it back', await order('#tabs .tab.host .name'));
    await p.eval(`document.querySelectorAll('#tabs .tab.host')[2].focus()`);
    await p.s('Input.dispatchKeyEvent', {type: 'keyDown', key: 'ArrowUp', code: 'ArrowUp', windowsVirtualKeyCode: 38, modifiers: 1});
    check(await order('#tabs .tab.host .name') === '213' && await p.eval(`document.activeElement === document.querySelectorAll('#tabs .tab.host')[1] && document.getElementById('said').textContent.includes('2 of 3')`), 'Alt+Up moves it, keeps the focus and says where it is', await order('#tabs .tab.host .name'));
    check(await p.eval(`[...document.querySelectorAll('#hostviews iframe')].every(f => f.dataset.loads === '0')`), 'no computer\'s frame was loaded again');
    await p.click('#tabs .tab.host .name');
    check(await current() === 'host:192.0.2.2:9', 'a click still opens it', await current());
    for (let n = 3; n > 0; n--) await p.eval(`document.querySelector('#tabs .tab.host .x.close').click()`);
    check(await p.waitFor(`document.querySelectorAll('#tabs .tab.host').length === 0`), 'they close');
    await p.size(900, 600);
  }
  // Motion: what moves ends in the same place and the same text as without it.
  {
    // A number of the test's own: the app draws Home's again when its state
    // changes, also in the half second that one rolls.
    const N = `window.remohopMotion.number(document.getElementById('t-num'), `;
    await p.eval(`document.getElementById('tab-computer').click(); (e => { e.id = 't-num'; e.className = 'kpi-v'; document.getElementById('k-saved').after(e); })(document.createElement('div'))`);
    const was = 3;
    const r = await p.eval(`(() => { const e = document.getElementById('t-num'); ${N}9); ${N}10); const mid = [e.textContent, e.getAnimations({subtree: true}).length]; return mid; })()`);
    check(r[0] === '10' && r[1] > 0, 'a number that changes rolls, and reads right meanwhile', r);
    check(await p.waitFor(`document.getElementById('t-num').childElementCount === 0 && document.getElementById('t-num').textContent === '10'`, 3000), 'and is plain text afterwards');
    await p.eval(`${N}${was})`); await sleep(700);
    await p.s('Emulation.setEmulatedMedia', {features: [{name: 'prefers-reduced-motion', value: 'reduce'}]});
    const still = await p.eval(`(async () => { document.getElementById('tab-settings').click(); ${N}7); document.getElementById('side-toggle').click(); document.getElementById('side-toggle').click();
      document.getElementById('dlg-pw').showModal(); await new Promise(requestAnimationFrame); const n = document.getAnimations().length; document.getElementById('dlg-pw').close(); return n + document.getAnimations().length; })()`);
    check(still === 0, 'with "reduce motion" on, nothing moves', still);
    await p.eval(`document.getElementById('t-num').remove(); document.getElementById('tab-connect').click()`);
    await p.s('Emulation.setEmulatedMedia', {features: []});
  }
  await p.eval(`document.getElementById('tab-computer').click()`);
  check(await p.waitFor(`document.getElementById('sessions-box').hidden`, 10000), 'closing the tab ends the session');

  // The password: the user's own instead of a temporary one, and back.
  await p.eval(`document.getElementById('pw-set').click()`);
  check(await p.waitFor(`document.getElementById('dlg-pw').open && document.querySelector('input[name=pwmode][value=temporary]').checked`), 'the password dialog opens on "temporary"');
  await p.eval(`document.getElementById('pw-1').focus(); document.getElementById('pw-1').value = 'password'; document.getElementById('pw-2').value = 'password'; document.getElementById('pw-ok').click()`);
  check(await p.waitFor(`document.getElementById('pw-err').textContent !== ''`), 'a weak own password is refused in the dialog');
  await p.shot('password-dialog');
  await p.eval(`document.getElementById('pw-1').value = 'Garden-42-Ok'; document.getElementById('pw-2').value = 'Garden-42-Ok'; document.getElementById('pw-ok').click()`);
  check(await p.waitFor(`!document.getElementById('dlg-pw').open && document.getElementById('in-pw-l').textContent === 'My own password' && document.getElementById('in-pw').textContent.startsWith('••') && document.getElementById('regen').hidden`), 'the own password is in force, shown as dots');
  await p.eval(`document.getElementById('pw-reveal').click()`);
  check(await p.waitFor(`document.getElementById('in-pw').textContent === 'Garden-42-Ok'`), '"Show password" shows it');
  await p.shot('computer-own-password');
  await p.eval(`document.getElementById('pw-set').click()`);
  await p.eval(`document.querySelector('input[name=pwmode][value=temporary]').checked = true; document.getElementById('pw-ok').click()`);
  check(await p.waitFor(`document.getElementById('in-pw-l').textContent === 'Temporary password' && !document.getElementById('regen').hidden`), 'back to a temporary password');

  // The guide: from the sidebar, in English; its contents, the search, and
  // an ⓘ that opens the section it is about.
  await p.eval(`document.getElementById('tab-guide').click()`);
  check(await p.waitFor(`!document.getElementById('v-guide').hidden && document.querySelectorAll('#guide-body .gsec').length >= 8`), 'the guide opens from the sidebar');
  check(await p.eval(`document.getElementById('h-guide').textContent === 'User guide' && document.getElementById('g-start').textContent === 'Getting started'`), 'the guide in English');
  check(await p.eval(`document.querySelectorAll('#guide-toc-list button').length === document.querySelectorAll('#guide-body .gsec').length`), 'with its contents');
  check(await p.eval(`(t => t.includes('More info') && t.includes('Run anyway') && t.includes('Screen Recording') && t.includes('WebKitGTK'))(document.getElementById('guide-body').textContent)`), 'getting started on each system');
  check(await p.eval(`!document.querySelector('#guide-body script, #guide-body img, #guide-body a[href]')`), 'the guide is text only');
  await p.shot('guide');
  await p.eval(`(q => { q.value = 'ffmpeg'; q.dispatchEvent(new Event('input')); })(document.getElementById('guide-q'))`);
  check(await p.eval(`(v => v.length >= 2 && v.length < document.querySelectorAll('#guide-body .gsec').length)([...document.querySelectorAll('#guide-body .gsec')].filter(s => !s.hidden))`), 'the search keeps the sections that match');
  check(await p.eval(`![...document.querySelectorAll('#guide-body .gpart')].some(x => !x.hidden && !x.textContent.toLowerCase().includes('ffmpeg') && !x.closest('.gsec').querySelector('h2').textContent.toLowerCase().includes('ffmpeg'))`), 'and only the parts that match');
  await p.shot('guide-search');
  await p.eval(`(q => { q.value = 'zzzz-nothing'; q.dispatchEvent(new Event('input')); })(document.getElementById('guide-q'))`);
  check(await p.eval(`!document.getElementById('guide-nomatch').hidden`), 'a search without a match says so');
  await p.eval(`document.getElementById('tab-computer').click()`);
  await p.eval(`document.querySelector('[data-help="h-un"]').click()`);
  check(await p.eval(`!document.getElementById('h-un').hidden && document.querySelector('[data-help="h-un"]').getAttribute('aria-expanded') === 'true'`), 'ⓘ opens its explanation in place');
  await p.eval(`document.querySelector('#h-un [data-guide]').click()`);
  check(await p.waitFor(`!document.getElementById('v-guide').hidden && document.activeElement && document.activeElement.id === 'g-unattended' && document.getElementById('g-unattended').classList.contains('hit')`), '"More in the guide" opens the right section');
  check(await p.eval(`document.getElementById('guide-q').value === '' && !document.getElementById('g-unattended').closest('.gpart').hidden`), 'with the search cleared');
  check(await p.waitFor(`(r => r.top >= 0 && r.top < 200)(document.getElementById('g-unattended').getBoundingClientRect())`, 5000), 'scrolled to it');
  await p.shot('guide-from-help');
  // From a dialog: the dialog closes, the guide opens there.
  await p.eval(`document.getElementById('tab-computer').click()`);
  await p.eval(`document.getElementById('pw-set').click()`);
  await p.eval(`document.querySelector('[data-help="h-pw"]').click()`);
  check(await p.eval(`document.getElementById('h-pw').textContent.includes('at least 8 characters')`), 'the password dialog explains itself behind ⓘ');
  await p.eval(`document.querySelector('#h-pw [data-guide]').click()`);
  check(await p.waitFor(`!document.getElementById('dlg-pw').open && document.activeElement && document.activeElement.id === 'g-incoming-allow'`), 'its guide link closes the dialog and opens the section');
  // Links in the guide lead to the app's pages.
  await p.eval(`document.querySelector('#g-trouble-noserver').closest('.gpart').querySelector('[data-app="settings"]').click()`);
  check(await p.waitFor(`!document.getElementById('v-settings').hidden`), 'a link in the guide opens Settings');
  await p.eval(`document.getElementById('set-guide').click()`);
  check(await p.waitFor(`!document.getElementById('v-guide').hidden && document.activeElement && document.activeElement.id === 'g-start'`), 'Settings › User guide opens the guide');
  // No fine print on the app's pages: no small explanatory lines.
  check(await p.eval(`![...document.querySelectorAll('#main .view:not(#v-guide) .lead, #main .empty .muted.small, .gfoot, .opt .muted.small, .item .lbl .note')].filter(e => e.id !== 'upd-status' && e.dataset.t !== 'c.lead' && e.textContent.trim()).length`), 'no fine print under headings, items or empty states');

  // Settings, theme, language, small window.
  await p.eval(`document.getElementById('tab-settings').click()`);
  check(await p.waitFor(`!document.getElementById('v-settings').hidden && document.querySelector('input[name=srv][value=custom]').checked`), 'Settings show the server choice');
  await p.shot('settings');
  // A section another package adds (desktop.RegisterSection): in the
  // index and the body; its action asks for its fields, shows a failure in
  // the dialog, runs, and the section shows its new state and message.
  {
    const sec = '#sg-x-test-team .group';
    const btn = label => `[...document.querySelectorAll('${sec} button')].find(b => b.textContent === '${label}')`;
    const dlgBtn = v => `[...document.querySelectorAll('dialog[open] button')].find(b => b.value === '${v}')`;
    check(await p.waitFor(`!!document.querySelector('#set-index [data-ext=test-team]') && !!document.querySelector('${sec}')`), 'an added section shows in Settings and its index');
    await p.eval(`${btn('Join a team')}.click()`);
    check(await p.waitFor(`!!document.querySelector('dialog[open] input[name=code]') && document.querySelector('dialog[open] input[name=list]').checked && document.querySelector('dialog[open] .help').textContent === "Under the team's name."`), 'its action asks for the fields, with their defaults and help');
    await p.eval(`${dlgBtn('ok')}.click()`);
    check(await p.waitFor(`(document.querySelector('dialog[open] .err') || {}).textContent.includes('give the invitation')`), 'a failure shows in the dialog');
    await p.eval(`document.querySelector('dialog[open] input[name=code]').value = 'ACME-1'; document.querySelector('dialog[open] input[name=list]').checked = false; ${dlgBtn('ok')}.click()`);
    check(await p.waitFor(`!document.querySelector('dialog[open]') && (document.querySelector('${sec} .val') || {}).textContent === 'ACME-1 list=false'`), 'the action runs with the values, and the section shows its new state');
    check(await p.eval(`document.querySelector('${sec} .sec-msg').textContent === 'Joined.'`), 'with its message');
    // A line with a value to copy has a Copy button, which copies all of it.
    await p.eval(`window.__copied = null; navigator.clipboard.writeText = v => { window.__copied = v; return Promise.resolve(); }; ${btn('Copy')}.click()`);
    check(await p.waitFor(`window.__copied === 'ed25519 AAAA-the-whole-key' && document.getElementById('snack').textContent === 'Copied'`), 'a line copies its whole value');
    await p.eval(`document.querySelector('#sg-x-test-team').scrollIntoView()`);
    await p.shot('settings-section');
    await p.eval(`${btn('Leave')}.click()`);
    check(await p.waitFor(`!!document.querySelector('dialog[open]')`), 'a dangerous action asks first');
    // Its answer is a red button beside Cancel, as other dialogs' are, and
    // Cancel has the focus.
    const look = await p.eval(`(() => { const ok = ${dlgBtn('ok')}, c = ${dlgBtn('')};
      return {acts: !!ok.closest('.acts') && ok.parentElement === c.parentElement && !!c.nextElementSibling && c.nextElementSibling === ok,
        danger: ok.classList.contains('danger') && !ok.classList.contains('block') && getComputedStyle(ok).backgroundColor !== getComputedStyle(c).backgroundColor,
        cancel: c.classList.contains('text'), focus: document.activeElement === c}; })()`);
    check(look.acts && look.danger && look.cancel && look.focus, 'its confirm button is a danger button beside Cancel', look);
    await p.shot('settings-section-confirm');
    await p.eval(`window.__theme = document.documentElement.dataset.theme; document.documentElement.dataset.theme = 'dark'`);
    await p.shot('settings-section-confirm-dark');
    await p.eval(`window.__theme ? document.documentElement.dataset.theme = window.__theme : delete document.documentElement.dataset.theme`);
    await p.eval(`${dlgBtn('ok')}.click()`);
    check(await p.waitFor(`!!(${btn('Join a team')})`), 'and runs when confirmed');
  }
  // Export saves the report at once; with unattended access on, a dialog
  // first offers the service's log too. (The page's call is caught here:
  // no file is written.)
  await p.eval(`window.__diag = []; window.__fetch = window.fetch; window.fetch = (u, o) => String(u).endsWith('api/diagnostics/export')
    ? (window.__diag.push(JSON.parse(o.body)), Promise.resolve(new Response('{"path":"x"}', {status: 200}))) : window.__fetch(u, o)`);
  await p.eval(`document.getElementById('diag-export').click()`);
  check(await p.waitFor(`window.__diag.length === 1 && window.__diag[0].service === false && !document.getElementById('dlg-diag').open`), 'Export saves the report at once');
  await control('/unattended/fake?on=1');
  await p.waitFor(`!document.getElementById('un-creds').hidden`);
  await p.eval(`document.getElementById('diag-export').click()`);
  check(await p.waitFor(`document.getElementById('dlg-diag').open && document.getElementById('diag-svc').checked && document.getElementById('dlg-diag').textContent.includes("Include the unattended-access service's log")`), 'with unattended access on, Export offers the service\'s log');
  await p.shot('diag-dialog');
  await p.eval(`document.getElementById('dlg-diag').querySelector('[value=cancel]').click()`);
  check(await p.eval(stays(`window.__diag.length === 1`, 500)), 'Cancel exports nothing');
  await p.eval(`document.getElementById('diag-export').click()`);
  await p.s('Input.dispatchKeyEvent', {type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27});
  await p.s('Input.dispatchKeyEvent', {type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27});
  check(await p.waitFor(`!document.getElementById('dlg-diag').open`) && await p.eval(stays(`window.__diag.length === 1`, 500)), 'nor does Esc');
  await p.eval(`document.getElementById('diag-export').click()`);
  await p.eval(`document.getElementById('diag-ok').click()`);
  check(await p.waitFor(`window.__diag.length === 2 && window.__diag[1].service === true`), 'Export with the service\'s log asks for it');
  await p.eval(`document.getElementById('diag-export').click()`);
  await p.eval(`document.getElementById('diag-svc').click(); document.getElementById('diag-ok').click()`);
  check(await p.waitFor(`window.__diag.length === 3 && window.__diag[2].service === false`), 'and without it, does not');
  // A Windows service still running an older copy says so on its card,
  // with a button that stays (the banner can be dismissed).
  check(await p.eval(`document.getElementById('un-upd').hidden`), 'no update button while the service is current');
  await control('/unattended/fake?on=1&outdated=v1.0.5');
  check(await p.waitFor(`!document.getElementById('un-upd').hidden && document.getElementById('un-sub').textContent.includes('v1.0.5')`), 'an outdated service shows its version and an update button on its card');
  await p.eval(`window.__svcupd = 0; window.fetch = (u, o) => String(u).endsWith('api/update/service')
    ? (window.__svcupd++, Promise.resolve(new Response('{}', {status: 200}))) : window.__fetch(u, o)`);
  await p.eval(`document.getElementById('un-upd').click()`);
  check(await p.waitFor(`window.__svcupd === 1`), 'the button updates the service');
  // Windows: a service the policy does not let send Ctrl+Alt+Del offers to
  // allow it; one it does, does not.
  check(await p.eval(`document.getElementById('un-cad').hidden`), 'no Ctrl+Alt+Del button off Windows');
  await control('/unattended/fake?on=1&cad=0');
  check(await p.waitFor(`!document.getElementById('un-cad').hidden`), 'Ctrl+Alt+Del not allowed: the card offers to allow it');
  await control('/unattended/fake?on=1&cad=1');
  check(await p.waitFor(`document.getElementById('un-cad').hidden`), 'allowed: no button');
  // A background service on another settings folder is not this app's: the
  // card says whose it is, and its switch and buttons are not offered.
  await control('/unattended/fake?on=other&dir=/srv/elsewhere');
  check(await p.waitFor(`document.getElementById('un-sub').textContent.includes('/srv/elsewhere')`), 'a service on other settings: the card says so');
  check(await p.eval(`document.getElementById('un-switch').disabled && !document.getElementById('un-switch').checked && document.getElementById('un-manage').hidden && document.getElementById('un-creds').hidden`), 'and offers nothing that would change it');
  await p.eval(`window.fetch = window.__fetch`);
  await control('/unattended/fake?on=0');
  await p.eval(`document.getElementById('srv-row').click()`);
  check(await p.waitFor(`!document.getElementById('srv-panel').hidden && document.getElementById('srv-val').textContent !== ''`), 'the server row opens its choices');
  await p.shot('settings-server');
  // A checked choice in a settings list is shown by its radio alone: the
  // wizard's card ring must not reach it.
  check(await p.eval(`getComputedStyle(document.querySelector('#srv-panel .opt:has(input:checked)')).boxShadow === 'none'`), 'the chosen server has no card ring in Settings');
  // Install updates automatically: off where this copy cannot replace
  // itself, with the reason behind its ⓘ and no fine print.
  check(await p.eval(`document.getElementById('upd').hidden`), 'no update bar while up to date');
  await p.eval(`document.getElementById('sg-upd').scrollIntoView()`);
  check(await p.eval(`document.getElementById('upd-ai').disabled && !document.getElementById('upd-ai').checked`), 'a copy that cannot replace itself: the switch is off and disabled');
  check(await p.eval(`!document.querySelector('#upd-ai-row .note, #upd-ai-row .small') && document.getElementById('h-upd-ai').hidden`), 'no fine print under the switch');
  await p.eval(`document.querySelector('[data-help="h-upd-ai"]').click()`);
  check(await p.waitFor(`!document.getElementById('h-upd-ai').hidden && document.getElementById('upd-ai-why').textContent.includes('cannot replace itself')`), 'its ⓘ says why');
  await control('/update/scoop');
  check(await p.waitFor(`document.getElementById('upd-ai-why').textContent.includes('scoop update remohop')`), 'a Scoop copy: its ⓘ gives the command');
  await p.shot('settings-updates-blocked');
  await control('/update/newer');
  check(await p.waitFor(`!document.getElementById('upd').hidden && !document.getElementById('upd-ai').disabled`), 'a newer release: the bar, and the switch can be turned on');
  check(await p.eval(`document.getElementById('upd-ai-why').textContent.includes('quit RemoHop')`), 'its ⓘ says when it installs');
  check(await p.eval(`!document.getElementById('upd-install').hidden && !document.getElementById('upd-always').hidden && document.getElementById('upd-always').textContent === 'Always install automatically'`), 'the bar offers Upgrade now and Always install automatically');
  await p.shot('update-bar');
  await p.eval(`document.getElementById('upd-always').click()`);
  check(await p.waitFor(`document.getElementById('upd-ai').checked && document.getElementById('upd-always').hidden`), 'Always install automatically turns the switch on');
  check(await p.waitFor(`document.getElementById('upd-status').textContent.includes('did not work')`), 'a failed automatic download shows in Settings');
  check(await p.eval(`!document.getElementById('upd-how').textContent.includes('did not work')`), 'and not in the bar');
  await p.shot('settings-updates-auto');
  await p.eval(`document.getElementById('upd-ai').click()`);
  check(await p.waitFor(`!document.getElementById('upd-ai').checked && !document.getElementById('upd-always').hidden`), 'the switch turns off');
  await control('/update/updated');
  check(await p.waitFor(`!document.getElementById('snack').hidden && document.getElementById('snack').textContent === 'Updated to v1.0.2'`), 'the new version says it was updated');
  let told = false;
  for (let i = 0; i < 50 && !told; i++) { told = await control('/update/told') === 'true'; if (!told) await sleep(100); }
  check(told, 'and the app knows it was told');
  // Inside the unattended ID and password dialog, the copy and show
  // buttons stay in their cards: the dialog's footer style is for its own
  // footer only.
  check(await p.eval(`(() => {
    const d = document.getElementById('dlg-uncreds'); document.getElementById('un-creds').hidden = false; d.showModal();
    const ok = [...d.querySelectorAll('.cred')].every(c => { const a = c.querySelector('.acts').getBoundingClientRect(), r = c.getBoundingClientRect();
      return a.left >= r.left && a.right <= r.right && a.bottom <= r.bottom && getComputedStyle(c.querySelector('.acts')).borderTopStyle === 'none'; });
    d.close(); return ok; })()`), 'the ID and password buttons stay inside their cards');
  await p.eval(`document.getElementById('srv-row').click()`);
  await p.eval(`document.querySelector('#set-theme [data-theme=dark]').click()`);
  check(await p.waitFor(`document.documentElement.dataset.theme === 'dark'`), 'dark theme');
  await p.shot('settings-dark');
  await p.eval(`document.getElementById('tab-computer').click()`);
  await p.shot('computer-dark');
  await p.eval(`document.querySelector('#set-lang [data-lang=zh]').click()`);
  check(await p.waitFor(`document.getElementById('tab-computer').textContent.includes('首页')`), 'Chinese');
  await p.shot('computer-dark-zh');
  await p.eval(`document.querySelector('#set-theme [data-theme=""]').click()`);
  await p.waitFor(`!document.documentElement.dataset.theme`);
  await p.shot('computer-zh');
  await p.eval(`document.getElementById('tab-settings').click()`);
  check(await p.waitFor(`document.getElementById('upd-ai-l').textContent === '自动安装更新' && document.getElementById('upd-always').textContent === '以后自动安装' && !document.getElementById('upd-always').hidden`), 'Install updates automatically in Chinese');
  check(await p.eval(`document.getElementById('upd-ai-why').textContent.includes('退出 RemoHop')`), 'its ⓘ in Chinese');
  await p.shot('settings-zh');
  await p.eval(`document.getElementById('sg-upd').scrollIntoView()`);
  await p.shot('settings-updates-zh');
  await control('/update/none');
  await p.waitFor(`document.getElementById('upd').hidden`);
  await p.eval(`document.getElementById('v-settings').scrollTop = 1e6`);
  await p.shot('settings-zh-end');
  await p.eval(`document.getElementById('v-settings').scrollTop = 0`);
  await p.eval(`document.getElementById('tab-computer').click()`);
  control('/dial?name=Laptop-2');
  check(await p.waitFor(`document.getElementById('dlg-req').open && document.getElementById('req-title').textContent.includes('请求连接')`), 'request in Chinese');
  await p.shot('request-zh');
  await p.eval(`document.getElementById('req-deny').click()`);
  await p.eval(`document.getElementById('tab-connect').click()`);
  check(await p.waitFor(`document.querySelector('#lan .chip.bad').textContent === '密钥已变'`), 'On this network in Chinese');
  await p.shot('connect-zh');
  await p.waitFor(`!document.getElementById('dlg-req').open`); // a modal dialog would keep the focus
  await p.eval(`document.getElementById('tab-guide').click()`);
  check(await p.waitFor(`document.getElementById('h-guide').textContent === '使用说明' && document.getElementById('g-start').textContent === '开始使用'`), 'the guide in Chinese');
  check(await p.eval(`document.getElementById('tab-guide').textContent.includes('使用说明') && document.getElementById('guide-body').textContent.includes('仍要运行')`), 'the Chinese guide, from the same ids');
  await p.shot('guide-zh');
  await p.eval(`document.getElementById('tab-connect').click()`);
  await p.eval(`document.querySelector('[data-help="h-lan"]').click()`);
  await p.eval(`document.querySelector('#h-lan [data-guide]').click()`);
  check(await p.waitFor(`document.activeElement && document.activeElement.id === 'g-lan' && document.activeElement.textContent === '本网络中的电脑'`), 'an ⓘ opens the Chinese section');
  await p.eval(`document.querySelector('#set-theme [data-theme=dark]').click()`);
  await p.waitFor(`document.documentElement.dataset.theme === 'dark'`);
  await p.shot('guide-zh-dark');
  await p.eval(`document.querySelector('#set-theme [data-theme=""]').click()`);
  await p.waitFor(`!document.documentElement.dataset.theme`);
  // At the size the pages are laid out for (which the app's window keeps
  // them at), nothing scrolls: Settings and the guide show a part at a time.
  await p.size(1280, 800);
  const scrolls = `(v => [v, ...v.querySelectorAll('*')].filter(e => e.offsetParent && e.clientHeight && !e.matches('.vh, .gsec, input, select, .chatlist') &&
    getComputedStyle(e).overflowY !== 'visible' && e.scrollHeight > e.clientHeight + 1).map(e => e.id || e.className))(document.querySelector('#main > .view:not([hidden])'))`;
  for (const v of ['computer', 'connect', 'sessions', 'settings', 'guide']) {
    await p.eval(`document.getElementById('tab-${v}').click()`);
    await sleep(400);
    const n = v === 'settings' ? await p.eval(`document.querySelectorAll('#set-index [data-sec]').length`) : 1;
    for (let i = 0; i < n; i++) {
      if (v === 'settings') await p.eval(`document.querySelectorAll('#set-index [data-sec]')[${i}].click()`);
      // The guide's later pages are columns beside the first, outside the card.
      const bad = [...await p.eval(scrolls), ...(v === 'guide' ? [] : await p.eval(fits))];
      check(bad.length === 0, v + (n > 1 ? ' ' + i : '') + ' fits one screen', bad);
      if (v === 'settings') check(await p.eval(`[...document.querySelectorAll('.set-p')].filter(x => x.offsetParent).length`) === 1, 'Settings show one group at a time');
    }
    await p.shot(v + '-one-screen');
  }
  await p.eval(`document.querySelector('#set-lang [data-lang=""]').click()`);
  await p.waitFor(`!document.documentElement.dataset.theme && document.getElementById('tab-computer').textContent.includes('Home')`);
  await p.size(480, 720);
  await p.shot('computer-small');
  // A narrow window: nothing leaves its card and no page scrolls sideways.
  for (const v of ['computer', 'connect', 'sessions', 'settings', 'guide']) {
    await p.eval(`document.getElementById('tab-${v}').click()`);
    await sleep(300);
    const bad = await p.eval(fits);
    check(bad.length === 0, v + ' fits a small window', bad);
    if (v === 'connect') check(await p.waitFor(`(c => c && c.getBoundingClientRect().width > 0)(document.querySelector('#lan .chip.bad'))`, 6000), 'a changed key still shows in a small window');
  }
  await p.eval(`document.getElementById('tab-computer').click()`);
  check(await p.eval(`(k => k[0].getBoundingClientRect().top < k[1].getBoundingClientRect().top)([...document.querySelectorAll('.home .kpi')])`), 'Home\'s counts stack in a small window');
  await p.eval(`document.getElementById('tab-settings').click()`);
  await p.shot('settings-small');
  await p.eval(`document.getElementById('tab-computer').click()`);
  control('/dial?name=Phone');
  check(await p.waitFor(`document.getElementById('dlg-req').open`), 'request in a small window');
  await p.shot('request-small');
  await p.eval(`document.getElementById('req-deny').click()`);
  await p.eval(`document.getElementById('tab-connect').click()`);
  await p.shot('connect-small');
  // Hostile names stay text.
  control('/dial?name=' + encodeURIComponent('<img src=x onerror=window.__x=1>'));
  check(await p.waitFor(`document.getElementById('dlg-req').open`), 'hostile request');
  check(await p.eval(`!window.__x && !document.querySelector('#dlg-req img')`), 'a hostile device name is shown as text');
  await p.eval(`document.getElementById('req-deny').click()`);
  // Unattended access on (another host serves this computer, as the
  // service does) and incoming connections on: Home keeps the panel with
  // this computer's ID and the app's temporary password, and says who keeps
  // the ID online. A service from an earlier version, which cannot take the
  // app's password, shows its line and no password.
  await p.eval(`document.getElementById('tab-computer').click()`);
  const shown = () => p.eval(`({creds: !document.getElementById('creds').hidden, id: document.getElementById('in-id').textContent,
    pw: document.getElementById('in-pw').textContent, label: document.getElementById('in-pw-l').textContent, regen: !document.getElementById('regen').hidden,
    status: document.getElementById('in-status-t').textContent, foot: document.getElementById('me-s').textContent, on: document.getElementById('incoming').checked})`);
  const svcID = await control('/front/on');
  check(/^\d[\d ]{8,}$/.test(svcID), 'a service serves this computer, with the app beside it', svcID);
  await p.waitFor(`!document.getElementById('creds').hidden && document.getElementById('in-id').textContent === ${JSON.stringify(svcID)} && document.getElementById('in-pw').textContent.length >= 8`);
  let fr = await shown();
  check(fr.creds && fr.on && fr.id === svcID && fr.foot === svcID, 'beside the service, Home still shows this computer\'s ID', fr);
  check(fr.label === 'Temporary password' && /^[A-Za-z0-9 -]{8,}$/.test(fr.pw) && fr.regen, 'and a temporary password with its New button', fr);
  check(fr.status === 'Ready: a connection with this password asks you. The RemoHop service keeps this ID online.', 'the status says who is asked and who keeps the ID', fr.status);
  { const bad = await p.eval(fits); check(bad.length === 0, 'the panel beside the service fits a small window', bad); }
  await p.shot('computer-front-small');
  await p.size(1100, 800);
  await p.shot('computer-front');
  await p.eval(`document.getElementById('regen').click()`);
  check(await p.waitFor(`(t => t.length >= 8 && t !== ${JSON.stringify(fr.pw)})(document.getElementById('in-pw').textContent)`), 'New makes another temporary password beside the service');
  await p.eval(`document.getElementById('incoming').click()`);
  check(await p.waitFor(`document.getElementById('creds').hidden && !document.getElementById('incoming').checked`), 'switched off beside the service: no ID panel');
  await p.eval(`document.getElementById('incoming').click()`);
  check(await p.waitFor(`!document.getElementById('creds').hidden && document.getElementById('in-id').textContent === ${JSON.stringify(svcID)} && document.getElementById('in-pw').textContent.length >= 8`), 'and on again: the panel is back');
  const ownID = await control('/front/off');
  check(await p.waitFor(`!document.getElementById('creds').hidden && document.getElementById('in-id').textContent === ${JSON.stringify(ownID)} && document.getElementById('in-status-t').textContent.startsWith('Ready')`, 15000), 'the service gone: the app serves this computer itself', await shown());
  const oldID = await control('/front/on?old=1');
  // (With its ID: the page may have drawn the line before that host had registered.)
  await p.waitFor(`document.getElementById('in-status-t').textContent === ${JSON.stringify('Served by the RemoHop service (ID ' + oldID + ')')}`);
  fr = await shown();
  check(!fr.creds && fr.status === 'Served by the RemoHop service (ID ' + oldID + ')' && fr.foot === oldID, 'a service that cannot take the app\'s password: its line, and no password', fr);
  // It is older than the app (Windows, until the service is updated too):
  // Home says why there is no password and offers the update.
  check(await p.eval(`document.getElementById('in-svcnote').hidden`), 'no note about the service while it is current');
  await control('/unattended/fake?on=1&outdated=v1.0.19');
  check(await p.waitFor(`!document.getElementById('in-svcnote').hidden && document.getElementById('in-svcnote').textContent.includes('no temporary password is shown here')`), 'an older service: Home says why it shows no temporary password');
  await p.shot('computer-served');
  await p.eval(`window.__svcupd = 0; window.fetch = (u, o) => String(u).endsWith('api/update/service')
    ? (window.__svcupd++, Promise.resolve(new Response('{}', {status: 200}))) : window.__fetch(u, o)`);
  await p.eval(`document.getElementById('in-svcupd').click()`);
  check(await p.waitFor(`window.__svcupd === 1`), 'and its button updates the service');
  await p.eval(`window.fetch = window.__fetch`);
  await control('/unattended/fake?on=0');
  await control('/front/off');
  check(await p.waitFor(`!document.getElementById('creds').hidden && document.getElementById('in-status-t').textContent.startsWith('Ready')`, 15000), 'and the app serves again after it', await shown());
  check(p.errors.length === 0, 'no script errors', p.errors.map(e => e.text + ' ' + (e.exception && e.exception.description)));

  // The "being controlled" banner (overlay.html): dragged, it goes to the
  // screen corner nearest the pointer; its fold button makes it a tab on the
  // screen's edge,
  // which a click (not a drag) unfolds. The app keeps both.
  const o = await newPage(b, 412, 64);
  await o.goto(new URL('overlay.html?corner=br&autofold=0', url).href);
  const placed = () => o.eval(`fetch('api/hello', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: '{}'}).then(r => r.json()).then(j => j.state.banner)`);
  const mouse = (type, x, y) => o.s('Input.dispatchMouseEvent', {type, x, y, button: 'left', buttons: type === 'mouseReleased' ? 0 : 1, clickCount: 1});
  check(await o.eval(`getComputedStyle(document.getElementById('ov-fold')).display !== 'none' && !document.body.classList.contains('mini')`), 'the banner shows its fold button');
  await o.shot('banner');
  await mouse('mouseMoved', 150, 40); await mouse('mousePressed', 150, 40);
  for (const [x, y] of [[130, 30], [60, 15], [5, 4]]) { await mouse('mouseMoved', x, y); await sleep(30); }
  check(await o.eval(`document.body.classList.contains('dragging')`), 'the banner shows that it is being dragged');
  await mouse('mouseReleased', 5, 4);
  await sleep(300);
  let bp = await placed();
  check(bp && bp.corner === 'tl' && !bp.mini, 'dragged to the top left, the banner goes to that corner', bp);
  await o.click('#ov-fold');
  await sleep(300);
  bp = await placed();
  await o.size(24, 64); await o.shot('banner-mini');
  // Folded: a tab on the screen's edge with the « mark (pointing into the
  // screen: mirrored on the left edge) and the red dot, nothing else.
  check(await o.eval(`(() => { const v = q => getComputedStyle(document.querySelector(q)).display !== 'none'; const m = getComputedStyle(document.querySelector('.ov-tab svg')).transform; return v('.ov-tab') && v('.ov-tab .ov-dot') && !v('.ov-tx') && !v('#ov-stop') && !v('.ov-ic') && document.body.classList.contains('left') && m.startsWith('matrix(-1'); })()`), 'folded, the banner is a tab with its mark and the dot', null);
  await o.size(412, 64);
  check(bp && bp.corner === 'tl' && bp.mini && await o.eval(`document.body.classList.contains('mini')`), 'the fold button makes the banner a tab on the edge', bp);
  check(await o.eval(`getComputedStyle(document.querySelector('.ov-tab')).display`) !== 'none', 'the tab shows while folded', null);
  await o.click('#ov');
  await sleep(300);
  bp = await placed();
  check(bp && bp.corner === 'tl' && !bp.mini && !await o.eval(`document.body.classList.contains('mini')`), 'a click on the tab unfolds the banner', bp);
  // Left alone, it folds itself after a while (1.5 s here), but not while
  // the pointer is over it; once the pointer leaves, it folds again.
  await o.s('Input.dispatchMouseEvent', {type: 'mouseMoved', x: 600, y: 300});
  await o.goto(new URL('overlay.html?corner=tl&autofold=1500', url).href);
  await sleep(100);
  check(!await o.eval(`document.body.classList.contains('mini')`), 'the banner opens unfolded', null);
  await sleep(1800);
  bp = await placed();
  check(bp && bp.mini && await o.eval(`document.body.classList.contains('mini')`), 'left alone, the banner folds itself into the tab', bp);
  await mouse('mouseMoved', 20, 20);
  await o.click('#ov');
  await sleep(1800);
  bp = await placed();
  check(bp && !bp.mini && !await o.eval(`document.body.classList.contains('mini')`), 'it stays open while the pointer is over it', bp);
  await o.s('Input.dispatchMouseEvent', {type: 'mouseMoved', x: 600, y: 300});
  await o.eval(`document.getElementById('ov').dispatchEvent(new PointerEvent('pointerleave'))`);
  await sleep(1800);
  bp = await placed();
  check(bp && bp.mini, 'once the pointer leaves, it folds again', bp);
  await o.goto(new URL('overlay.html?corner=tl&autofold=0', url).href);
  await o.click('#ov');
  await sleep(300);
  // A device that connected a moment ago is not told yet: it neither
  // unfolds the banner nor counts on it. If it stays, it does both.
  await o.s('Page.addScriptToEvaluateOnNewDocument', {source: 'window.EventSource = function () { window.fakeEvents = this; };'});
  await o.goto(new URL('overlay.html?corner=tl&autofold=0', url).href);
  check(await o.waitFor(`!!window.fakeEvents`), 'the banner listens for events');
  const tell = list => o.eval(`fakeEvents.onmessage({data: JSON.stringify({incoming: {sessions: [], service_sessions: ${JSON.stringify(list)}}})})`);
  const onBanner = () => o.eval(`({mini: document.body.classList.contains('mini'), who: document.getElementById('ov-n').textContent})`);
  const ann = {id: 'svc:a:1', label: 'Ann'}, bob = {id: 'svc:b:2', label: 'Bob'};
  await tell([ann]);
  await o.click('#ov-fold');
  await tell([ann, {...bob, brief: true}]);
  let bt = await onBanner();
  check(bt.mini && bt.who === 'Ann', 'a device that just connected leaves the folded banner alone', bt);
  await tell([ann, bob]);
  bt = await onBanner();
  check(!bt.mini && bt.who !== 'Ann', 'once it has stayed, the banner unfolds and counts it', bt);
  await sleep(300);
  check(o.errors.length === 0, 'no script errors in the banner', o.errors.map(e => e.text + ' ' + (e.exception && e.exception.description)));
} catch (e) {
  failures++; console.log('FAIL exception: ' + redact(e.stack || e));
} finally {
  b.close();
}
console.log(failures ? failures + ' failure(s)' : 'all passed');
process.exit(failures ? 1 : 0);
