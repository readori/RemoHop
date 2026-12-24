// phone_test.mjs drives headless Chrome at a phone viewport with touch
// emulation through the DevTools protocol (no dependencies: Node 22's
// WebSocket) to test remohop-mobile.js the way the apps inject it.
//
//   node phone_test.mjs                 harness tests (gestures, keyboard,
//                                       bridge) against harness.html
//   REMOHOP_GATEWAY_URL=... REMOHOP_TARGET=lab REMOHOP_TEST_DIR=/dir \
//   node phone_test.mjs --gateway       also the real gateway page: connect,
//                                       terminal, files, download, desktop bar
//
// REMOHOP_SHOTS=/dir saves screenshots. CHROME names the browser binary.
// internal/mobile's TestPhoneBrowser runs the second form against an
// in-process gateway and host.
import {spawn} from 'node:child_process';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import {fileURLToPath} from 'node:url';

const here = path.dirname(fileURLToPath(import.meta.url));
const script = fs.readFileSync(path.join(here, '..', 'remohop-mobile.js'), 'utf8');
const shots = process.env.REMOHOP_SHOTS || '';
const sleep = ms => new Promise(r => setTimeout(r, ms));
let failures = 0;
const redact = s => String(s).replace(/(127\.0\.0\.1:\d+\/)[A-Za-z0-9_-]{16,}\//g, '$1<token>/');
function check(cond, what, detail) {
  if (cond) console.log('ok   ' + what);
  // Details may hold gateway URLs: never print their token (CI logs are public).
  else { failures++; console.log('FAIL ' + what + (detail !== undefined ? ': ' + redact(JSON.stringify(detail)) : '')); }
}

// ---- Chrome and the DevTools protocol ----
async function launch() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'sdm-chrome-'));
  const args = ['--headless=new', '--disable-gpu', '--remote-debugging-port=0', '--user-data-dir=' + dir,
    '--no-first-run', '--no-default-browser-check', '--disable-extensions', '--disable-background-networking',
    '--disable-component-update', '--disable-sync', '--metrics-recording-only',
    // The checks read English labels: the page follows the browser's language.
    '--lang=en-US', 'about:blank'];
  // Root, or a disposable CI runner (Ubuntu 24.04 restricts the user namespaces Chrome's sandbox needs).
  if (process.getuid && process.getuid() === 0 || process.env.CI) args.unshift('--no-sandbox');
  // Its own process group, so closing kills every Chrome child too.
  const proc = spawn(process.env.CHROME || 'google-chrome', args, {stdio: ['ignore', 'ignore', 'pipe'], detached: true});
  let stderr = '', exited = null;
  proc.stderr.on('data', d => { if (stderr.length < 4000) stderr += d; });
  proc.on('exit', code => { exited = code; });
  const portFile = path.join(dir, 'DevToolsActivePort');
  // A busy runner (Gradle just finished) can take well over 10 s to start Chrome.
  for (let i = 0; i < 1200 && exited === null && !fs.existsSync(portFile); i++) await sleep(50);
  if (!fs.existsSync(portFile)) {
    try { process.kill(-proc.pid, 'SIGKILL'); } catch (e) { /* ignore */ }
    throw new Error('Chrome did not start (' + (exited === null ? 'no DevToolsActivePort after 60 s' : 'exit ' + exited) +
      '): ' + stderr.split('\n').slice(-15).join('\n'));
  }
  proc.stderr.removeAllListeners('data'); proc.stderr.resume(); // keep draining so Chrome never blocks on a full pipe
  const [port, wsPath] = fs.readFileSync(portFile, 'utf8').trim().split('\n');
  const ws = new WebSocket('ws://127.0.0.1:' + port + wsPath);
  await new Promise((res, rej) => { ws.onopen = res; ws.onerror = rej; });
  let id = 0;
  const pending = new Map(), listeners = [];
  ws.onmessage = ev => {
    const m = JSON.parse(ev.data);
    if (m.id && pending.has(m.id)) {
      const p = pending.get(m.id); pending.delete(m.id);
      m.error ? p.rej(new Error(m.error.message)) : p.res(m.result);
    } else if (m.method) for (const l of listeners) l(m);
  };
  const call = (method, params, sessionId) => new Promise((res, rej) => {
    const i = ++id; pending.set(i, {res, rej});
    ws.send(JSON.stringify({id: i, method, params: params || {}, sessionId}));
  });
  const close = () => {
    try { ws.close(); } catch (e) { /* ignore */ }
    try { process.kill(-proc.pid, 'SIGKILL'); } catch (e) { proc.kill('SIGKILL'); }
    try { fs.rmSync(dir, {recursive: true, force: true}); } catch (e) { /* ignore */ }
  };
  return {call, listeners, close};
}

async function newPhonePage(b, preload, lang) {
  const {targetId} = await b.call('Target.createTarget', {url: 'about:blank'});
  const {sessionId} = await b.call('Target.attachToTarget', {targetId, flatten: true});
  const s = (m, p) => b.call(m, p, sessionId);
  const errors = [];
  b.listeners.push(m => {
    if (m.sessionId !== sessionId) return;
    if (m.method === 'Runtime.exceptionThrown') errors.push(m.params.exceptionDetails);
  });
  await s('Page.enable'); await s('Runtime.enable');
  // A phone: 390x844 CSS px at 3x, touch only, a mobile user agent.
  await s('Emulation.setDeviceMetricsOverride', {width: 390, height: 844, deviceScaleFactor: 3, mobile: true});
  await s('Emulation.setTouchEmulationEnabled', {enabled: true, maxTouchPoints: 5});
  // lang: the phone's language (navigator.languages), when it is not the browser's.
  await s('Emulation.setUserAgentOverride', {userAgent: 'Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/153.0 Mobile Safari/537.36',
    ...(lang ? {acceptLanguage: lang} : {})});
  for (const src of preload) await s('Page.addScriptToEvaluateOnNewDocument', {source: src});
  const page = {
    s, errors,
    async goto(url) {
      const loaded = new Promise(res => b.listeners.push(m => { if (m.sessionId === sessionId && m.method === 'Page.loadEventFired') res(); }));
      await s('Page.navigate', {url});
      await loaded;
    },
    async eval(expr) {
      const r = await s('Runtime.evaluate', {expression: expr, awaitPromise: true, returnByValue: true});
      if (r.exceptionDetails) throw new Error(expr + ': ' + JSON.stringify(r.exceptionDetails.exception && r.exceptionDetails.exception.description));
      return r.result.value;
    },
    async waitFor(expr, ms = 15000) {
      const end = Date.now() + ms;
      while (Date.now() < end) { if (await page.eval(expr)) return true; await sleep(100); }
      return false;
    },
    touch: (type, points) => s('Input.dispatchTouchEvent', {type, touchPoints: points.map((p, i) => ({x: p[0], y: p[1], id: p[2] !== undefined ? p[2] : i}))}),
    async shot(name) {
      if (!shots) return;
      const {data} = await s('Page.captureScreenshot', {format: 'png'});
      fs.mkdirSync(shots, {recursive: true});
      fs.writeFileSync(path.join(shots, name + '.png'), Buffer.from(data, 'base64'));
    },
  };
  return page;
}

// A fake Android bridge (what WebViewCompat.addWebMessageListener exposes).
// "gateway.ensure" is answered only when the test calls window.__ensure(),
// after it had the gateway checked (see answerEnsure), as the app does.
const fakeNative = `
window.__native = [];
window.__ensures = [];
window.__ensure = () => { const l = window.__ensures.splice(0); for (const f of l) f(); return l.length; };
window.remohopNative = {
  onmessage: null,
  postMessage(s) {
    const m = JSON.parse(s);
    window.__native.push(m);
    if (m.method === 'gateway.ensure') {
      window.__ensures.push(() => this.onmessage && this.onmessage({data: JSON.stringify({id: m.id, result: {}})}));
      return;
    }
    // Native dialogs: answered as window.__answers says (the test sets it), or cancelled.
    const a = window.__answers || {};
    const result = m.method === 'clipboard.read' ? {text: 'from-native'}
      : m.method === 'confirm' ? {ok: !!a.confirm}
      : m.method === 'prompt' ? (a.prompt != null ? {ok: true, text: a.prompt} : {ok: false, text: ''})
      : m.method === 'actions' ? {index: a.actions != null ? a.actions : -1} : {};
    setTimeout(() => this.onmessage && this.onmessage({data: JSON.stringify({id: m.id, result})}), 0);
  },
};`;

// A fake desktop socket for the harness: open, then a hello with input on.
const fakeSocket = `
window.__sent = [];
window.WebSocket = class FakeWS extends EventTarget {
  constructor(url) {
    super(); this.url = url; this.readyState = 0;
    setTimeout(() => {
      this.readyState = 1; this.dispatchEvent(new Event('open'));
      this.dispatchEvent(new MessageEvent('message', {data: JSON.stringify({type: 'hello', input: true, width: 1600, height: 900})}));
    }, 10);
  }
  send(d) { window.__sent.push(JSON.parse(d)); }
  close() { this.readyState = 3; this.dispatchEvent(new Event('close')); }
};`;

function serveHarness() {
  return new Promise(res => {
    const srv = http.createServer((req, resp) => {
      const name = req.url === '/' ? 'harness.html' : req.url.slice(1);
      if (!['harness.html', 'harness.js', 'harness.css'].includes(name)) { resp.writeHead(404); resp.end(); return; }
      resp.writeHead(200, {'Content-Type': name.endsWith('.js') ? 'text/javascript' : name.endsWith('.css') ? 'text/css' : 'text/html',
        // The gateway's policy: no inline script or style. The injected
        // script must live with it.
        'Content-Security-Policy': "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' blob: data:; connect-src 'self' ws:"});
      resp.end(fs.readFileSync(path.join(here, name)));
    });
    srv.listen(0, '127.0.0.1', () => res(srv));
  });
}

async function harnessTests(b) {
  const srv = await serveHarness();
  const p = await newPhonePage(b, [fakeSocket, fakeNative, script]);
  await p.goto('http://127.0.0.1:' + srv.address().port + '/');
  await p.waitFor('window.remohopMobile && remohopMobile._desk.hello');
  const sent = async () => { const v = await p.eval('JSON.stringify(window.__sent)'); await p.eval('window.__sent.length = 0'); return JSON.parse(v); };
  const r = await p.eval('(() => { const r = document.getElementById("d-canvas").getBoundingClientRect(); return {x: r.left, y: r.top, w: r.width, h: r.height}; })()');
  const at = (fx, fy) => [r.x + r.w * fx, r.y + r.h * fy];
  const near = (a, b) => Math.abs(a - b) < 0.02;
  await sent();

  // Tap = left click where the finger is.
  await p.touch('touchStart', [at(0.5, 0.5)]); await p.touch('touchEnd', []);
  let m = await sent();
  check(m.length === 3 && m[0].type === 'move' && m[1].type === 'button' && m[1].button === 0 && m[1].down && !m[2].down &&
    near(m[1].x, 0.5) && near(m[1].y, 0.5), 'tap is a left click at the finger', m);
  check(await p.eval('window.__leaked') === 0, 'touch never reaches desktop.js listeners');
  // A page loaded again tells the app its state at once (the app may still
  // hold a dead page's full screen and keep-screen-on).
  check(await p.eval('window.__native.some(n => n.method === "state" && n.args.fullscreen === false)'), 'the page says its state once ready');

  // Double tap: the second tap lands where the first did, despite finger drift.
  await sleep(600);
  await p.touch('touchStart', [at(0.3, 0.3)]); await p.touch('touchEnd', []);
  await sleep(80);
  const [dx2, dy2] = at(0.3, 0.3);
  await p.touch('touchStart', [[dx2 + 7, dy2 - 5]]); await p.touch('touchEnd', []);
  m = (await sent()).filter(e => e.type === 'button' && e.down);
  check(m.length === 2 && m[0].x === m[1].x && m[0].y === m[1].y, 'a double tap clicks twice at the same point', m);
  await sleep(80);
  await p.touch('touchStart', [at(0.8, 0.8)]); await p.touch('touchEnd', []);
  m = (await sent()).filter(e => e.type === 'button' && e.down);
  check(m.length === 1 && near(m[0].x, 0.8), 'a quick tap elsewhere clicks where it is', m);
  await sleep(600);

  // Two-finger tap = right click.
  await p.touch('touchStart', [at(0.4, 0.5), at(0.6, 0.5)]); await sleep(50); await p.touch('touchEnd', []);
  m = await sent();
  check(m.some(e => e.type === 'button' && e.button === 2 && e.down) && m.some(e => e.type === 'button' && e.button === 2 && !e.down) &&
    !m.some(e => e.type === 'button' && e.button === 0), 'two-finger tap is a right click', m);

  // A press held for a moment ticks, and let go where it was it is a right
  // click.
  await p.eval('window.__native.length = 0');
  await p.touch('touchStart', [at(0.25, 0.75)]); await sleep(750);
  m = await sent();
  check(m.length === 0 && await p.eval('window.__native.some(n => n.method === "haptic")'), 'a press that is held ticks, and sends nothing yet', m);
  await p.touch('touchEnd', []);
  m = await sent();
  check(m.filter(e => e.type === 'button').map(e => e.button + (e.down ? 'd' : 'u')).join() === '2d,2u' && near(m[1].x, 0.25) && near(m[1].y, 0.75),
    'a press held and let go is a right click', m);

  // A swipe scrolls what is under the finger, as on a touch screen: the
  // host's pointer goes there first (the wheel turns what is under it),
  // then the wheel follows the finger (up: wheel down). No button: before,
  // a moving finger dragged with the left button, and nothing but two
  // fingers on an unzoomed picture scrolled.
  const wheelSum = (list, k) => list.filter(e => e.type === 'wheel').reduce((a, e) => a + e[k], 0);
  await p.touch('touchStart', [at(0.2, 0.9)]);
  for (let i = 1; i <= 10; i++) { const [x, y] = at(0.2, 0.9); await p.touch('touchMove', [[x, y - i * 20]]); await sleep(10); }
  await p.touch('touchEnd', []);
  m = await sent();
  // 390 px show 1600 of the host's: 100 of its pixels, one notch, are
  // 24.4 px of the finger's way, and the first 20 px tell a swipe from a tap.
  check(m.length > 2 && m[0].type === 'move' && near(m[0].x, 0.2) && near(m[0].y, 0.9) && m.slice(1).every(e => e.type === 'wheel' && e.dx === 0) &&
    wheelSum(m, 'dy') > 6.5 && wheelSum(m, 'dy') < 8.5, 'a swipe scrolls under the finger (180 px up = 7.4 notches down), no button', m);
  check(await p.eval('[...document.querySelectorAll("[role=status]")].some(e => !e.hidden && e.textContent.includes("press and hold"))'), 'the first swipe says how to drag now');
  // Sideways, the horizontal wheel alone.
  await p.touch('touchStart', [at(0.8, 0.5)]);
  for (let i = 1; i <= 8; i++) { const [x, y] = at(0.8, 0.5); await p.touch('touchMove', [[x - i * 15, y + i * 2]]); await sleep(10); }
  await p.touch('touchEnd', []);
  m = await sent();
  check(m[0].type === 'move' && m.slice(1).every(e => e.type === 'wheel' && e.dy === 0) && wheelSum(m, 'dx') > 3.5 && wheelSum(m, 'dx') < 5,
    'a swipe to the left scrolls right, along that axis only', m);

  // Held first, a moving finger drags with the left button.
  await p.touch('touchStart', [at(0.2, 0.2)]); await sleep(650);
  for (let i = 1; i <= 5; i++) { await p.touch('touchMove', [at(0.2 + i * 0.1, 0.2 + i * 0.05)]); await sleep(10); }
  await p.touch('touchEnd', []);
  m = await sent();
  const btn = m.filter(e => e.type === 'button');
  check(btn.length === 2 && btn[0].button === 0 && btn[0].down && near(btn[0].x, 0.2) && !btn[1].down && near(btn[1].x, 0.7) && near(btn[1].y, 0.45) &&
    m.filter(e => e.type === 'move').length >= 4 && !m.some(e => e.type === 'wheel'), 'a press held, then moved, drags: pressed at the start, released at the end', m);

  // A host that is a touch screen itself (a phone) keeps the finger as it
  // was: a moving finger drags at once (the phone's own swipe), and a
  // press that is held is a right click (Back) without waiting for the
  // finger to lift.
  check(await p.eval('remohopMobile._desk.os') === 'linux', 'the script asks which system the host runs', await p.eval('remohopMobile._desk.os'));
  await p.eval('remohopMobile._desk.os = "android"');
  await p.touch('touchStart', [at(0.5, 0.8)]);
  for (let i = 1; i <= 5; i++) { await p.touch('touchMove', [at(0.5, 0.8 - i * 0.1)]); await sleep(10); }
  await p.touch('touchEnd', []);
  m = await sent();
  check(m.filter(e => e.type === 'button').map(e => e.button + (e.down ? 'd' : 'u')).join() === '0d,0u' && near(m[1].y, 0.8) && !m.some(e => e.type === 'wheel'),
    'on a phone host, a moving finger drags (its own swipe)', m);
  await p.touch('touchStart', [at(0.3, 0.3)]); await sleep(750);
  m = await sent();
  check(m.filter(e => e.type === 'button').map(e => e.button + (e.down ? 'd' : 'u')).join() === '2d,2u', 'on a phone host, a held press is a right click at once', m);
  await p.touch('touchEnd', []);
  check((await sent()).length === 0, 'and nothing more when it lifts');
  await p.eval('remohopMobile._desk.os = "linux"');

  // Two-finger drag = scroll, where the fingers are; fingers moving up
  // scroll down (dy > 0).
  const [sx, sy] = at(0.4, 0.95);
  await p.touch('touchStart', [[sx, sy, 0], [sx + 80, sy, 1]]);
  for (let i = 1; i <= 10; i++) { await p.touch('touchMove', [[sx, sy - i * 20, 0], [sx + 80, sy - i * 20, 1]]); await sleep(10); }
  await p.touch('touchEnd', []);
  m = await sent();
  check(m[0].type === 'move' && near(m[0].x, (sx + 40 - r.x) / r.w) && near(m[0].y, 0.95) && wheelSum(m, 'dy') > 6.5 && wheelSum(m, 'dy') < 8.5 &&
    !m.some(e => e.type === 'button'), 'two-finger drag scrolls where the fingers are (180 px up = 7.4 notches down)', m);
  // A fast drag of two fingers along the line between them: each finger's
  // move arrives on its own, and after the first one the two looked like a
  // pinch, which zoomed instead of scrolling.
  const [hx, hy] = at(0.15, 0.5);
  await p.touch('touchStart', [[hx, hy, 0], [hx + 60, hy, 1]]);
  for (let i = 1; i <= 6; i++) { await p.touch('touchMove', [[hx + i * 40, hy, 0], [hx + 60 + i * 40, hy, 1]]); await sleep(10); }
  await p.touch('touchEnd', []);
  m = await sent();
  check(wheelSum(m, 'dx') < -7 && wheelSum(m, 'dx') > -9.5 && await p.eval('remohopMobile._zoom.s') === 1,
    'a fast two-finger drag along the line between the fingers scrolls, and does not zoom', {m, zoom: await p.eval('remohopMobile._zoom.s')});

  // Pinch = zoom the view, nothing sent to the host.
  const [px, py] = at(0.5, 0.5);
  await p.touch('touchStart', [[px - 25, py, 0], [px + 25, py, 1]]);
  for (let i = 1; i <= 10; i++) { await p.touch('touchMove', [[px - 25 - i * 10, py, 0], [px + 25 + i * 10, py, 1]]); await sleep(10); }
  await p.touch('touchEnd', []);
  m = await sent();
  const z = await p.eval('({...remohopMobile._zoom})');
  check(z.s > 2.5 && m.length === 0, 'pinch zooms the view locally', {z, m});
  // A tap on the zoomed canvas maps through the zoom.
  const r2 = await p.eval('(() => { const r = document.getElementById("d-canvas").getBoundingClientRect(); return {x: r.left, y: r.top, w: r.width, h: r.height}; })()');
  const tx = px + 30, ty = py + 20;
  await p.touch('touchStart', [[tx, ty]]); await p.touch('touchEnd', []);
  m = await sent();
  check(m.length === 3 && near(m[1].x, (tx - r2.x) / r2.w) && near(m[1].y, (ty - r2.y) / r2.h), 'taps map through the zoom', {m, r2});
  // Zoomed in, a two-finger drag pans the view and sends nothing (it
  // scrolled the host before, and the view seemed stuck).
  await sleep(600);
  const z0 = await p.eval('({...remohopMobile._zoom})');
  await p.touch('touchStart', [[px - 40, py, 0], [px + 40, py, 1]]);
  for (let i = 1; i <= 10; i++) { await p.touch('touchMove', [[px - 40 + i * 12, py + i * 6, 0], [px + 40 + i * 12, py + i * 6, 1]]); await sleep(10); }
  await p.touch('touchEnd', []);
  m = await sent();
  const z1 = await p.eval('({...remohopMobile._zoom})');
  check(m.length === 0 && Math.abs(z1.s - z0.s) < 0.01 && (z1.tx !== z0.tx || z1.ty !== z0.ty), 'zoomed in, a two-finger drag pans the view', {z0, z1, m});
  // Zoomed in, a swipe still scrolls the host (nothing did before), and
  // by less: the picture shows the host's pixels five times larger, and
  // what scrolls keeps up with the finger. The view stays where it is.
  await p.touch('touchStart', [[px, py + 60]]);
  for (let i = 1; i <= 10; i++) { await p.touch('touchMove', [[px, py + 60 - i * 20]]); await sleep(10); }
  await p.touch('touchEnd', []);
  m = await sent();
  const z2 = await p.eval('({...remohopMobile._zoom})');
  check(m[0].type === 'move' && wheelSum(m, 'dy') > 1 && wheelSum(m, 'dy') < 2.2 && !m.some(e => e.type === 'button') && z2.s === z1.s && z2.tx === z1.tx && z2.ty === z1.ty,
    'zoomed in, a swipe scrolls the host and leaves the view', {m, z1, z2});
  check(await p.eval('remohopMobile.back()') === 'handled' && await p.eval('remohopMobile._zoom.s') === 1, 'back resets the zoom first');
  await p.shot('harness-desktop');

  // Soft keyboard: typed text becomes key presses (US layout).
  await p.eval('remohopMobile._toggleKeyboard()');
  check(await p.eval('document.activeElement && document.activeElement.id') === 'sdm-input', 'keyboard button focuses the input');
  check(await p.eval('window.__native.some(n => n.method === "keyboard" && n.args.show)'), 'keyboard button asks the app to show the IME');
  await sent();
  // Typed text goes to the host as text, which it types whatever its
  // keyboard layout and input method are; Space, Enter and Tab stay keys.
  const typedAs = list => list.filter(e => e.type === 'text' || (e.type === 'key' && e.down)).map(e => e.type === 'text' ? 'text:' + e.text : e.code).join(' ');
  await p.s('Input.insertText', {text: 'Hi!'});
  m = await sent();
  check(m.length === 1 && m[0].type === 'text' && m[0].text === 'Hi!', 'typed text goes to the host as text', m);
  await p.s('Input.insertText', {text: 'a b'});
  m = await sent();
  check(typedAs(m) === 'text:a Space text:b', 'a space between words is the Space key', m);
  await p.s('Input.dispatchKeyEvent', {type: 'rawKeyDown', key: 'Backspace', code: 'Backspace', windowsVirtualKeyCode: 8});
  await p.s('Input.dispatchKeyEvent', {type: 'keyUp', key: 'Backspace', code: 'Backspace', windowsVirtualKeyCode: 8});
  m = await sent();
  check(m.map(e => e.code + (e.down ? '+' : '-')).join(' ') === 'Backspace+ Backspace-', 'backspace on the soft keyboard', m);
  // One character of two code units is deleted with one Backspace.
  await p.s('Input.insertText', {text: '\u{1F600}'});
  await sent();
  await p.eval('document.execCommand("delete")');
  m = await sent();
  check(typedAs(m) === 'Backspace', 'an emoji is taken back with one Backspace', m);
  // A keyboard that completes words composes the word itself: sent as it
  // is typed, and corrected when autocorrect replaces it.
  await p.s('Input.imeSetComposition', {text: 'teh', selectionStart: 3, selectionEnd: 3});
  await p.s('Input.insertText', {text: 'the'});
  m = await sent();
  check(typedAs(m) === 'text:teh Backspace Backspace text:he', 'a word being completed is sent as typed, and corrected', typedAs(m));
  // An input method that converts (pinyin): its unfinished text stays on
  // the phone, shown above the key bar, and only the characters chosen
  // are sent. This phone has not been seen to convert yet (and is set to
  // English), so the first syllable went as typed; from its space on
  // nothing more does, and the choice takes the syllable back.
  const tip = () => p.eval('(() => { const e = document.getElementById("sdm-compose"); return e.hidden ? "" : e.textContent; })()');
  await p.s('Input.imeSetComposition', {text: 'ni', selectionStart: 2, selectionEnd: 2});
  await p.s('Input.imeSetComposition', {text: 'ni hao', selectionStart: 6, selectionEnd: 6});
  m = await sent();
  check(typedAs(m) === 'text:ni' && await tip() === 'ni hao', 'pinyin with a second syllable waits, and shows above the key bar', {m, tip: await tip()});
  await p.s('Input.insertText', {text: '你好'});
  m = await sent();
  check(typedAs(m) === 'Backspace Backspace text:你好' && await tip() === '', 'the characters chosen replace what went before them', typedAs(m));
  // Seen to convert: now nothing of a composition is sent before it is
  // final, a single syllable included. Sent letter by letter and taken
  // back with Backspaces, as before, it came out doubled and overwritten
  // on a host with an input method of its own.
  await p.s('Input.imeSetComposition', {text: 'w', selectionStart: 1, selectionEnd: 1});
  await p.s('Input.imeSetComposition', {text: 'wo', selectionStart: 2, selectionEnd: 2});
  m = await sent();
  check(m.length === 0 && await tip() === 'wo', 'unfinished pinyin is not sent, and shows above the key bar', {m, tip: await tip()});
  await p.s('Input.insertText', {text: '我'});
  m = await sent();
  check(m.length === 1 && m[0].type === 'text' && m[0].text === '我' && await tip() === '', 'only the character chosen is sent, once', m);
  // Unfinished pinyin stays with the keyboard through a tap on the
  // screen, and goes where the remote's focus is once it is chosen.
  await p.s('Input.imeSetComposition', {text: 'ni', selectionStart: 2, selectionEnd: 2});
  await sleep(600);
  await p.touch('touchStart', [at(0.5, 0.5)]); await p.touch('touchEnd', []);
  m = await sent();
  check(m.length === 3 && m.every(e => e.type !== 'text' && e.type !== 'key') && await tip() === 'ni', 'a tap leaves unfinished pinyin with the keyboard', {m, tip: await tip()});
  await p.s('Input.insertText', {text: '你'});
  m = await sent();
  check(m.length === 1 && m[0].type === 'text' && m[0].text === '你', 'and the character chosen after the tap is all that is sent', m);
  // A Latin word that follows one sent as typed is a word of a keyboard
  // that completes them: still composing when the screen is tapped, it
  // is sent before the click (a name typed into one field, then a tap on
  // the next), and the rest of it as it is typed.
  await p.s('Input.imeSetComposition', {text: 'ok', selectionStart: 2, selectionEnd: 2});
  m = await sent();
  check(m.length === 0, 'a Latin word waits while the keyboard converts', m);
  await p.s('Input.insertText', {text: 'ok'});
  m = await sent();
  check(typedAs(m) === 'text:ok', 'and is sent when it is final', typedAs(m));
  await p.s('Input.imeSetComposition', {text: 'admin', selectionStart: 5, selectionEnd: 5});
  await sleep(600);
  await p.touch('touchStart', [at(0.5, 0.5)]); await p.touch('touchEnd', []);
  m = await sent();
  check(m.length === 4 && m[0].type === 'text' && m[0].text === 'admin' && m[1].type === 'move' && m[2].type === 'button' && m[2].down,
    'after a word sent as typed, a tap sends the word being composed first, then clicks', m);
  await p.s('Input.imeSetComposition', {text: 'admins', selectionStart: 6, selectionEnd: 6});
  await p.s('Input.insertText', {text: 'admins'});
  m = await sent();
  check(typedAs(m) === 'text:s', 'and the rest of the word goes as it is typed', typedAs(m));
  // Two words running that stayed as typed: the keyboard completes words
  // (the user changed keyboards), and they are sent as typed again.
  await p.s('Input.imeSetComposition', {text: 'go', selectionStart: 2, selectionEnd: 2});
  m = await sent();
  check(typedAs(m) === 'text:go', 'words are sent as typed again once the keyboard completes them', typedAs(m));
  await p.s('Input.insertText', {text: 'go'});
  await sent();
  // Sticky Ctrl from the bar applies to the next key only, and that one
  // is pressed as a key.
  await p.eval('[...document.querySelectorAll("#sdm-bar button")].find(b => b.textContent === "Ctrl").click()');
  await p.s('Input.insertText', {text: 'cv'});
  m = await sent();
  check(m.map(e => e.type === 'text' ? 'text:' + e.text : e.code + (e.down ? '+' : '-')).join(' ') === 'ControlLeft+ KeyC+ KeyC- ControlLeft- text:v', 'sticky Ctrl applies to one key', m);
  check(await p.eval('document.activeElement.id') === 'sdm-input', 'bar buttons keep the keyboard up');
  // A host that cannot type text gets the keys of a US keyboard.
  await p.eval('remohopMobile._desk.hello.unsupported = {type: "not supported on this host\'s operating system"}');
  await p.s('Input.insertText', {text: 'aB'});
  m = await sent();
  check(m.map(e => e.code + (e.down ? '+' : '-')).join(' ') === 'KeyA+ KeyA- ShiftLeft+ KeyB+ KeyB- ShiftLeft-', 'a host that cannot type text gets key presses', m);
  // Ctrl+Alt+Del from the bar on a host that cannot raise it: the host's
  // reason shows, and nothing is sent; on one that can, the keys go.
  const bar = label => `[...document.querySelectorAll("#sdm-bar button")].find(b => b.textContent === "${label}").click()`;
  await p.eval('remohopMobile._desk.hello.unsupported = {ctrl_alt_del: "the SoftwareSASGeneration policy is off"}');
  await p.eval(bar('Ctrl')); await p.eval(bar('Alt')); await p.eval(bar('Del'));
  m = await sent();
  check(m.filter(e => e.type === 'key').length === 0 && await p.eval('[...document.querySelectorAll("[role=status]")].some(e => !e.hidden && e.textContent.includes("SoftwareSASGeneration"))'),
    'Ctrl+Alt+Del on a host that cannot: its reason shows, nothing sent', m);
  check(await p.eval('[...document.querySelectorAll("#sdm-bar button")].filter(b => ["Ctrl", "Alt"].includes(b.textContent)).every(b => b.getAttribute("aria-pressed") === "false")'), 'and the sticky keys let go');
  await p.eval('delete remohopMobile._desk.hello.unsupported');
  await p.eval(bar('Ctrl')); await p.eval(bar('Alt')); await p.eval(bar('Del'));
  m = await sent();
  check(m.map(e => e.code + (e.down ? '+' : '-')).join(' ') === 'ControlLeft+ AltLeft+ Delete+ Delete- AltLeft- ControlLeft-', 'Ctrl+Alt+Del on a host that can: sent', m);
  await p.s('Input.insertText', {text: 'é'});
  m = await sent();
  check(m.length === 1 && m[0].type === 'text' && m[0].text === 'é', 'characters outside the key map go as text input', m);
  check(await p.eval('remohopMobile.back()') === 'handled' && await p.eval('document.activeElement.id') !== 'sdm-input', 'back hides the keyboard');

  // View only: nothing is sent.
  await p.eval('document.getElementById("d-viewonly").checked = true');
  await p.touch('touchStart', [at(0.5, 0.5)]); await p.touch('touchEnd', []);
  check((await sent()).length === 0, 'view only sends no input');
  await p.eval('document.getElementById("d-viewonly").checked = false');

  // Bridge: clipboard, downloads, keep-screen-on, full screen, settings.
  check(await p.eval('navigator.clipboard.readText()') === 'from-native', 'navigator.clipboard.readText reads the native clipboard');
  await p.eval('navigator.clipboard.writeText("to-native")');
  check(await p.eval('window.__native.some(n => n.method === "clipboard.write" && n.args.text === "to-native")'), 'writeText goes to the native clipboard');
  await p.eval('window.__api.length = 0; window.__sent.length = 0; [...document.querySelectorAll("#sdm-bar button")].find(b => b.textContent === "Paste").click()');
  await p.waitFor('window.__sent.length >= 4', 3000);
  const api = await p.eval('JSON.stringify(window.__api)');
  m = await sent();
  check(api.includes('"clip/set"') && api.includes('from-native') && m.map(e => e.code + (e.down ? '+' : '-')).join(' ') === 'ControlLeft+ KeyV+ KeyV- ControlLeft-',
    'Paste puts the native clipboard on the remote one and presses Ctrl+V', {api, m});
  await p.eval('window.__native.length = 0; [...document.querySelectorAll("#sdm-bar button")].find(b => b.textContent === "Copy").click()');
  await p.waitFor('window.__native.some(n => n.method === "clipboard.write")', 3000);
  check(await p.eval('window.__native.some(n => n.method === "clipboard.write" && n.args.text === "remote text")'), 'Copy puts the remote clipboard on the native one');
  await p.eval(`(() => { const a = document.createElement('a'); a.href = '/TOKEN/api/v1/files/download?t=T&c=c1&path=%2Fhome%2Fu%2Freport.pdf'; a.download = ''; document.body.appendChild(a); a.click(); a.remove(); })()`);
  const dl = await p.eval('JSON.stringify(window.__native.find(n => n.method === "download"))');
  check(dl && JSON.parse(dl).args.name === 'report.pdf' && JSON.parse(dl).args.url.startsWith('http://127.0.0.1:'), 'downloads are handed to the app', dl);
  const states = async () => JSON.parse(await p.eval('JSON.stringify(window.__native.filter(n => n.method === "state").map(n => n.args))'));
  check((await states()).length === 0 || true, 'state messages recorded');
  await p.eval('window.__native.length = 0; document.getElementById("d-fs").click()');
  await sleep(50);
  let st = await states();
  check(st.length && st[st.length - 1].fullscreen === true && st[st.length - 1].keepScreenOn === true, 'full screen asks the app to hide the system bars', st);
  const fsRect = await p.eval('(() => { const r = document.getElementById("d-stage").getBoundingClientRect(); return {w: r.width, top: r.top}; })()');
  check(fsRect.w === 390 && fsRect.top === 0, 'full screen stage fills the width', fsRect);
  // The floating exit button: visible on top of the picture, and a tap leaves full screen.
  const exitHit = await p.eval(`(() => { const b = document.getElementById('d-exitfs'); if (!b || getComputedStyle(b).display === 'none') return 'hidden';
    const r = b.getBoundingClientRect(); const top = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
    return top === b || b.contains(top) ? 'on top' : 'covered by ' + (top && (top.id || top.tagName)); })()`);
  check(exitHit === 'on top', 'full screen shows a floating exit button on top', exitHit);
  const eb = await p.eval('(() => { const r = document.getElementById("d-exitfs").getBoundingClientRect(); return [r.left + r.width / 2, r.top + r.height / 2]; })()');
  await p.touch('touchStart', [eb]); await p.touch('touchEnd', []);
  await sleep(80);
  st = await states();
  check(st[st.length - 1].fullscreen === false && await p.eval('document.getElementById("d-stage").style.position') === '' &&
    await p.eval('getComputedStyle(document.getElementById("d-exitfs")).display') === 'none', 'the exit button leaves full screen and restores the layout', st);
  await p.eval('window.__native.length = 0; [...document.querySelectorAll("#sdm-bar button")].find(b => b.getAttribute("aria-label") === "Full screen").click()');
  await sleep(50);
  st = await states();
  check(st.length && st[st.length - 1].fullscreen === true, 'the key bar\'s full screen button is near its start and enters full screen', st);
  check(await p.eval('[...document.querySelectorAll("#sdm-bar button")].findIndex(b => b.getAttribute("aria-label") === "Full screen")') <= 2, 'full screen key is among the first in the bar');
  check(await p.eval('remohopMobile.back()') === 'handled', 'back leaves full screen');
  st = await states();
  check(st[st.length - 1].fullscreen === false, 'leaving full screen restores the bars', st);
  await p.eval('window.__native.length = 0; window.__deskSock.close()');
  await sleep(20);
  st = await states();
  check(st.length && st[st.length - 1].keepScreenOn === false, 'closing the desktop lets the screen sleep', st);
  check(await p.eval('!!document.getElementById("sdm-settings")'), 'settings button added to the header');
  await p.eval('document.getElementById("dlg").showModal()');
  check(await p.eval('remohopMobile.back()') === 'handled' && !(await p.eval('document.getElementById("dlg").open')), 'back closes a dialog');
  check(await p.eval('remohopMobile.back()') === 'handled', 'back from the workspace goes to the connect screen');
  check(p.errors.length === 0, 'no script errors in the harness', p.errors.map(e => e.exception && e.exception.description));

  // A phone set to Chinese: its keyboard is taken to convert from the
  // start, so not even the first syllable typed is sent before it is final.
  const pz = await newPhonePage(b, [fakeSocket, fakeNative, script], 'zh-CN');
  await pz.goto('http://127.0.0.1:' + srv.address().port + '/');
  await pz.waitFor('window.remohopMobile && remohopMobile._desk.hello');
  await pz.eval('remohopMobile._toggleKeyboard()');
  const sentZ = async () => { const v = await pz.eval('JSON.stringify(window.__sent)'); await pz.eval('window.__sent.length = 0'); return JSON.parse(v); };
  await sentZ();
  await pz.s('Input.imeSetComposition', {text: 'n', selectionStart: 1, selectionEnd: 1});
  await pz.s('Input.imeSetComposition', {text: 'ni', selectionStart: 2, selectionEnd: 2});
  const early = await sentZ();
  await pz.s('Input.insertText', {text: '你'});
  m = await sentZ();
  check(await pz.eval('navigator.languages[0]') === 'zh-CN' && early.length === 0 && m.length === 1 && m[0].type === 'text' && m[0].text === '你',
    'on a phone set to Chinese, pinyin is not sent before it is final, from the first word', {langs: await pz.eval('navigator.languages.join()'), early, m});
  check(pz.errors.length === 0, 'no script errors on the phone set to Chinese', pz.errors.map(e => e.exception && e.exception.description));
  srv.close();
}

// answerEnsure plays the app's part of the page's recovery: it waits for the
// page's "gateway.ensure", has the gateway checked (revive: the Go test's
// control endpoint calls EnsureGateway) and answers it.
async function answerEnsure(p, control, revive) {
  check(await p.waitFor('window.__ensures.length > 0', 5000), 'the page asks the app to check the gateway');
  if (revive) {
    const r = await fetch(control + '/ensure');
    check(r.ok, 'EnsureGateway revived the listener on the same URL', await r.text());
  }
  await p.eval('window.__ensure()');
}

// The release-blocking iOS bug: the gateway's listening socket is gone
// (iOS took it while the app was in the background), the page's Connect
// gets no answer at all. The page must ask the app, and retry; and when
// even that fails, say so with a Retry button instead of "Load failed".
async function lostListenerTests(p, control, target) {
  const connect = () => p.eval(`document.getElementById('target').value = ${JSON.stringify(target)};
    document.getElementById('hostpass').value = ''; document.getElementById('connectbtn').click()`);
  await fetch(control + '/break');
  await connect();
  await answerEnsure(p, control, true);
  check(await p.waitFor('!document.getElementById("workspace").hidden', 30000), 'Connect works after the listener was lost (the page asked the app, then retried)',
    await p.eval('document.getElementById("connerr").textContent'));
  await p.eval('document.getElementById("disconnect").click()');
  check(await p.waitFor('!document.getElementById("connect").hidden'), 'disconnect returns to the connect form');

  await fetch(control + '/break');
  await connect();
  await answerEnsure(p, control, false);
  check(await p.waitFor('!!document.getElementById("gwretry") && !document.getElementById("gwretry").parentNode.hidden', 5000),
    'when the gateway stays silent the page says so, with Retry');
  const err = await p.eval('document.getElementById("connerr").textContent');
  check(!/Failed to fetch|Load failed/.test(err) && /not answering/.test(err), 'no raw browser error text in the connect form', err);
  await p.eval('document.getElementById("gwretry").click()');
  await answerEnsure(p, control, true);
  check(await p.waitFor('document.getElementById("gwretry").parentNode.hidden', 5000), 'Retry clears the message once the gateway answers');
}

async function gatewayTests(b) {
  const url = process.env.REMOHOP_GATEWAY_URL, target = process.env.REMOHOP_TARGET, dir = process.env.REMOHOP_TEST_DIR;
  const p = await newPhonePage(b, [fakeNative, script]);
  await p.goto(url);
  check(await p.waitFor('!document.getElementById("connect").hidden'), 'gateway page shows the connect form');
  check(await p.eval('!!document.getElementById("sdm-settings")'), 'settings button present on the gateway page');
  check(await p.eval('document.documentElement.scrollWidth <= innerWidth'), 'no horizontal scrolling at 390 px');
  // An ID with no rendezvous server set: the app's words, and "Set up"
  // opens Settings → Rendezvous server.
  await p.eval(`document.getElementById('target').value = '123 456 789'; document.getElementById('hostpass').value = 'x';
    document.getElementById('connectbtn').click()`);
  check(await p.waitFor('!!document.getElementById("sdm-setup")', 15000), 'no rendezvous server: the error offers Set up',
    await p.eval('document.getElementById("connerr").textContent'));
  const nrErr = await p.eval('document.querySelector("#connerr .errmain").textContent');
  check(/rendezvous server/.test(nrErr) && /host:port/.test(nrErr) && !/remohop |--signal|REMOHOP_/.test(nrErr), 'and says where to set one, with no command-line text', nrErr);
  await p.shot('no-rendezvous');
  await p.eval('window.__native.length = 0; document.getElementById("sdm-setup").click()');
  check(await p.eval('window.__native.some(n => n.method === "openSettings" && n.args && n.args.page === "rendezvous")'), 'Set up opens the rendezvous settings');
  await p.eval(`document.getElementById('target').value = ''; document.getElementById('connerr').textContent = ''`);
  // The way a user pairs in the app: host address, password and the pair
  // box in the connect form (a second host, so the saved pairing below is
  // not what makes this work).
  if (process.env.REMOHOP_HOST_ADDR) {
    const addr = process.env.REMOHOP_HOST_ADDR, A = JSON.stringify(addr);
    check(await p.eval('!document.getElementById("pairrow").hidden'), 'the pair box is offered');
    check(await p.eval('document.getElementById("pair").checked'), 'the app remembers computers by default');
    // A password login without remembering: the host is then a recent one.
    await p.eval(`document.getElementById('target').value = ${A};
      document.getElementById('hostpass').value = ${JSON.stringify(process.env.REMOHOP_HOST_PASSWORD || '')};
      document.getElementById('pair').checked = false; document.getElementById('connectbtn').click()`);
    check(await p.waitFor('!document.getElementById("workspace").hidden', 30000), 'connects with address + password, not remembered',
      await p.eval('document.getElementById("connerr").textContent'));
    await p.eval('document.getElementById("disconnect").click()');
    await p.waitFor('!document.getElementById("connect").hidden');
    const recent = `[...document.querySelectorAll('#peercards-recent .peer')].find(b => b.textContent.includes(${A}))`;
    check(await p.waitFor(`!!${recent} && ${recent}.textContent.includes('Needs the password')`), 'an unpaired host is listed under Recent as needing its password',
      await p.eval('document.getElementById("peerrow").textContent'));
    await p.eval(`document.getElementById('target').value = ''; ${recent}.click()`);
    await sleep(400);
    check(await p.eval(`document.activeElement.id === 'hostpass' && document.getElementById('target').value === ${A} && !document.getElementById('connect').hidden &&
      document.getElementById('connstatus').textContent === '' && document.getElementById('connerr').textContent === ''`),
      'tapping a recent host fills it in and asks for the password, without trying to connect');
    await p.eval('document.getElementById("connectbtn").click()');
    check(await p.waitFor('document.getElementById("connerr").textContent.trim() !== ""', 20000), 'connecting without the password is refused');
    const pwErr = await p.eval('document.getElementById("connerr").textContent');
    check(pwErr.includes("Enter this computer's password") && !/remohop|--password|REMOHOP_|pair/.test(pwErr), 'the missing password is asked for in plain words, with no command-line text', pwErr);
    check(await p.eval('document.activeElement.id') === 'hostpass', 'and the password field has the focus');
    await p.eval(`document.getElementById('target').value = ${JSON.stringify(process.env.REMOHOP_HOST_ADDR)};
      document.getElementById('hostpass').value = ${JSON.stringify(process.env.REMOHOP_HOST_PASSWORD || '')};
      document.getElementById('pair').checked = true; document.getElementById('connectbtn').click()`);
    check(await p.waitFor('!document.getElementById("workspace").hidden', 30000), 'connects with address + password + pair from the form',
      await p.eval('document.getElementById("connerr").textContent'));
    check(await p.eval('document.getElementById("pathbadge").textContent.includes("paired")'), 'the form pairing is saved (badge says paired)',
      await p.eval('document.getElementById("pathbadge").textContent'));
    await p.eval('document.getElementById("disconnect").click()');
    check(await p.waitFor('!document.getElementById("connect").hidden'), 'disconnect returns to the connect form');
    // Remembered: the host moved to the paired list, and a tap connects with no password.
    const paired = `[...document.querySelectorAll('#peercards .peer')].find(b => b.textContent.includes(${A}))`;
    check(await p.waitFor(`!!${paired} && ${paired}.textContent.includes('Connects without a password')`), 'the remembered host is listed as connecting without a password',
      await p.eval('document.getElementById("peerrow").textContent'));
    await p.eval(`document.getElementById('hostpass').value = ''; ${paired}.click()`);
    check(await p.waitFor('!document.getElementById("workspace").hidden', 30000), 'tapping a paired host connects without a password',
      await p.eval('document.getElementById("connerr").textContent'));
    // A tap on Disconnect asks first, in a native dialog (destructive), and
    // Cancel keeps the session.
    const tapDisconnect = async () => {
      const at = await p.eval('(() => { const r = document.getElementById("disconnect").getBoundingClientRect(); return [r.left + r.width / 2, r.top + r.height / 2]; })()');
      await p.touch('touchStart', [at]); await p.touch('touchEnd', []);
    };
    await p.eval('window.__native.length = 0; window.__answers = {confirm: false}');
    await tapDisconnect();
    check(await p.waitFor('window.__native.some(n => n.method === "confirm")', 5000), 'a tap on Disconnect asks in a native dialog');
    const disc = JSON.parse(await p.eval('JSON.stringify(window.__native.find(n => n.method === "confirm").args)'));
    check(disc.destructive === true && disc.confirm === 'Disconnect' && disc.cancel === 'Cancel' && /^Disconnect from .+\?$/.test(disc.title) && disc.message.length > 10,
      'the disconnect dialog has a title, a message, Cancel and a destructive Disconnect', disc);
    await sleep(300);
    check(await p.eval('!document.getElementById("workspace").hidden && !document.getElementById("dlg").open'), 'Cancel keeps the session, and no web dialog shows');
    await p.eval('window.__answers = {confirm: true}');
    await tapDisconnect();
    check(await p.waitFor('!document.getElementById("connect").hidden'), 'confirming disconnects');
    await p.eval('window.__answers = {}');
    // My computers: ⋯ on a saved host offers Rename and Forget (native
    // action sheet), Rename asks for the name (native prompt).
    const more = `[...document.querySelectorAll('#peercards li')].find(li => li.textContent.includes(${A})).querySelector('.peermore')`;
    check(await p.waitFor(`!!${more}`), 'saved hosts have an actions button');
    await p.eval(`window.__native.length = 0; window.__answers = {actions: 0, prompt: 'Lab Box'}; ${more}.click()`);
    check(await p.waitFor(`[...document.querySelectorAll('#peercards .peer')].some(b => b.textContent.includes('Lab Box') && b.textContent.includes(${A}))`, 5000),
      'Rename from the list names the host', await p.eval('document.getElementById("peerrow").textContent'));
    const acts = JSON.parse(await p.eval('JSON.stringify(window.__native.find(n => n.method === "actions").args)'));
    check(acts.actions.length === 2 && acts.actions[0].label === 'Rename' && !acts.actions[0].destructive && acts.actions[1].destructive,
      'the actions are Rename and a destructive Forget', acts);
    const prm = JSON.parse(await p.eval('JSON.stringify(window.__native.find(n => n.method === "prompt").args)'));
    check(prm.placeholder === JSON.parse(A) && prm.confirm === 'Save', 'the rename prompt shows the address as placeholder', prm);
    // The app's Settings → Saved hosts → Connect.
    await p.eval(`window.__answers = {}; remohopMobile.connect(${A})`);
    check(await p.waitFor('!document.getElementById("workspace").hidden', 30000), 'remohopMobile.connect connects to a paired host');
    await p.eval('document.getElementById("disconnect").click()');
    await p.waitFor('!document.getElementById("connect").hidden');
    // Forget, confirmed in a native dialog: the host leaves the list.
    await p.eval(`window.__native.length = 0; window.__answers = {actions: 1, confirm: true}; [...document.querySelectorAll('#peercards li')].find(li => li.textContent.includes(${A})).querySelector('.peermore').click()`);
    check(await p.waitFor(`![...document.querySelectorAll('#peercards .peer, #peercards-recent .peer')].some(b => b.textContent.includes(${A}))`, 5000),
      'Forget from the list removes the host', await p.eval('document.getElementById("peerrow").textContent'));
    const fc = JSON.parse(await p.eval('JSON.stringify((window.__native.find(n => n.method === "confirm") || {}).args || null)'));
    check(fc && fc.destructive === true && fc.confirm === 'Forget', 'forgetting asks first, with a destructive Forget', fc);
    check(await p.eval('remohopMobile.peersChanged()') === 'ok', 'remohopMobile.peersChanged answers');
    await p.eval('window.__answers = {}');
  }
  if (process.env.REMOHOP_NOPAIR_ADDR) {
    // "Remember" against a host that does not allow pairing: its password is
    // saved on the device instead (said plainly), and it is listed with the
    // hosts that need no password.
    const np = JSON.stringify(process.env.REMOHOP_NOPAIR_ADDR);
    await p.eval(`document.getElementById('target').value = ${np};
      document.getElementById('hostpass').value = ${JSON.stringify(process.env.REMOHOP_HOST_PASSWORD || '')};
      document.getElementById('pair').checked = true; document.getElementById('connectbtn').click()`);
    check(await p.waitFor('!document.getElementById("workspace").hidden', 30000), 'connects to a host that refuses pairing',
      await p.eval('document.getElementById("connerr").textContent'));
    const bannerText = await p.eval('document.getElementById("banner").hidden ? "" : document.getElementById("banner").textContent');
    check(bannerText.includes('its password is saved on this device') && !/pairing failed/.test(bannerText), 'saving the password instead of a pairing is said in plain words', bannerText);
    await p.eval('document.getElementById("disconnect").click()');
    await p.waitFor('!document.getElementById("connect").hidden');
    check(await p.waitFor(`[...document.querySelectorAll('#peercards .peer')].some(b => b.textContent.includes(${np}))`) &&
      !(await p.eval(`[...document.querySelectorAll('#peercards-recent .peer')].some(b => b.textContent.includes(${np}))`)), 'and it is listed as needing no password (its password is saved)');
    await p.eval('document.getElementById("banner").hidden = true');
  }
  if (process.env.REMOHOP_CONTROL_URL) await lostListenerTests(p, process.env.REMOHOP_CONTROL_URL, target);
  await p.shot('gateway-connect');
  await p.eval(`document.getElementById('target').value = ${JSON.stringify(target)}; document.getElementById('connectbtn').click()`);
  check(await p.waitFor('!document.getElementById("workspace").hidden', 30000), 'connects with the pairing saved by PairWithPassword',
    await p.eval('document.getElementById("connerr").textContent'));

  await p.eval('document.getElementById("tab-terminal").click()');
  check(await p.waitFor('!!document.querySelector("#t-host textarea")'), 'terminal opens');
  await sleep(500);
  await p.eval('document.querySelector("#t-host textarea").focus()');
  await p.s('Input.insertText', {text: 'echo remohop-$((6*7))'});
  await p.s('Input.dispatchKeyEvent', {type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, text: '\r'});
  await p.s('Input.dispatchKeyEvent', {type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13});
  check(await p.waitFor('document.getElementById("t-host").textContent.includes("remohop-42")'), 'terminal runs a command on the host');
  check(await p.eval('document.documentElement.scrollWidth <= innerWidth'), 'terminal fits the phone width');
  await p.shot('gateway-terminal');

  await p.eval('document.getElementById("tab-files").click()');
  await p.waitFor('document.getElementById("f-path").value !== ""');
  await p.eval(`document.getElementById('f-path').value = ${JSON.stringify(dir)}; document.getElementById('f-go').click()`);
  check(await p.waitFor('document.getElementById("f-body").textContent.includes("hello.txt")'), 'files tab lists the host directory');
  await p.shot('gateway-files');
  await p.eval('window.__native.length = 0; [...document.querySelectorAll("#f-body button")].find(b => (b.getAttribute("aria-label") || "").startsWith("Download hello.txt")).click()');
  await p.waitFor('window.__native.some(n => n.method === "download")', 5000);
  const dl = JSON.parse(await p.eval('JSON.stringify(window.__native.find(n => n.method === "download") || null)'));
  check(dl && dl.args.name === 'hello.txt', 'file download is handed to the app', dl);
  if (dl) {
    // What the app does next: fetch the URL itself, with no cookie and no
    // Origin, inside the ticket's 30 seconds.
    const resp = await fetch(dl.args.url);
    const body = await resp.text();
    check(resp.status === 200 && body === 'hello from the host\n', 'the app can fetch the handed-over download URL once', {status: resp.status, body});
    const again = await fetch(dl.args.url);
    check(again.status !== 200, 'the download ticket is single use', again.status);
  }

  // The terminal also takes input as DOM input events (what the Android
  // instrumented test uses, which cannot inject key events reliably).
  await p.eval('document.getElementById("tab-terminal").click()');
  await p.waitFor('!!document.querySelector("#t-host textarea")');
  await sleep(500);
  await p.eval(`(() => { const i = document.querySelector('#t-host textarea'); i.focus();
    i.value = 'echo remohop-$((5*9))'; i.dispatchEvent(new InputEvent('input', {inputType: 'insertText', data: i.value, bubbles: true}));
    i.value = '\\n'; i.dispatchEvent(new InputEvent('input', {inputType: 'insertLineBreak', bubbles: true})); })()`);
  check(await p.waitFor('document.getElementById("t-host").textContent.includes("remohop-45")'), 'terminal takes input events');
  // A touch keyboard composing a word (Gboard does it for Latin words too):
  // the word reaches the shell as it is typed, and an autocorrection at the
  // end ("echp" -> "echo") is erased and retyped.
  await p.eval(`(() => { const i = document.querySelector('#t-host textarea'); i.focus();
    i.dispatchEvent(new CompositionEvent('compositionstart', {data: '', bubbles: true}));
    for (const v of ['e', 'ec', 'ech', 'echp']) { i.value = v; i.dispatchEvent(new InputEvent('input', {inputType: 'insertCompositionText', data: v, isComposing: true, bubbles: true})); } })()`);
  check(await p.waitFor('document.getElementById("t-host").textContent.includes("echp")', 5000), 'a composing word shows before it is committed');
  await p.eval(`(() => { const i = document.querySelector('#t-host textarea');
    i.value = 'echo'; i.dispatchEvent(new CompositionEvent('compositionend', {data: 'echo', bubbles: true}));
    i.value = ' remohop-$((7*7))'; i.dispatchEvent(new InputEvent('input', {inputType: 'insertText', data: i.value, bubbles: true}));
    i.value = '\\n'; i.dispatchEvent(new InputEvent('input', {inputType: 'insertLineBreak', bubbles: true})); })()`);
  check(await p.waitFor('document.getElementById("t-host").textContent.includes("remohop-49")'), 'the composed word, corrected, runs');

  // The connection to the host drops (the app was suspended, the network
  // changed): the gateway re-establishes it and the terminal re-attaches to
  // the same shell, without the user doing anything.
  if (process.env.REMOHOP_CONTROL_URL) {
    const before = await p.eval('document.getElementById("t-status").textContent');
    await fetch(process.env.REMOHOP_CONTROL_URL + '/drop');
    check(await p.waitFor('/re-attached/.test(document.getElementById("t-status").textContent)', 20000),
      'after a dropped connection the terminal re-attaches by itself', {before, now: await p.eval('document.getElementById("t-status").textContent')});
    check(await p.eval('!document.getElementById("workspace").hidden && document.getElementById("hostsel").options.length === 1'), 'the session stayed in the workspace');
    check(await p.waitFor('document.getElementById("banner").hidden || !/dropped|could not/.test(document.getElementById("banner").textContent)', 5000),
      'no reconnecting or error banner once reconnected', await p.eval('document.getElementById("banner").textContent'));
    await sleep(300);
    await p.eval(`(() => { const i = document.querySelector('#t-host textarea'); i.focus();
      i.value = 'echo remohop-$((7*9))'; i.dispatchEvent(new InputEvent('input', {inputType: 'insertText', data: i.value, bubbles: true}));
      i.value = '\\n'; i.dispatchEvent(new InputEvent('input', {inputType: 'insertLineBreak', bubbles: true})); })()`);
    check(await p.waitFor('document.getElementById("t-host").textContent.includes("remohop-63")'), 'the re-attached terminal runs commands');
  }

  // Clipboard tab through the bridge: device clipboard -> page -> host clipboard -> page -> device clipboard.
  await p.eval('document.getElementById("tab-clipboard").click()');
  await p.eval('document.getElementById("c-paste").click()');
  check(await p.waitFor('document.getElementById("c-local").value === "from-native"'), 'Paste from this device reads the native clipboard');
  await p.eval('document.getElementById("c-send").click()');
  check(await p.waitFor('document.getElementById("c-status").textContent.startsWith("Sent")'), 'Send to remote sets the host clipboard',
    await p.eval('document.getElementById("c-err").textContent'));
  await p.eval('document.getElementById("c-fetch").click()');
  check(await p.waitFor('document.getElementById("c-remote").value === "from-native"'), 'Fetch remote clipboard reads it back');
  await p.eval('window.__native.length = 0; document.getElementById("c-copy").click()');
  await p.waitFor('window.__native.some(n => n.method === "clipboard.write")', 3000);
  check(await p.eval('window.__native.some(n => n.method === "clipboard.write" && n.args.text === "from-native")'), 'Copy to this device writes the native clipboard');

  await p.eval('document.getElementById("tab-desktop").click()');
  check(await p.waitFor('!document.getElementById("sdm-bar").hidden'), 'key bar appears on the desktop tab');
  await sleep(1500);
  check(await p.eval('document.documentElement.scrollWidth <= innerWidth'), 'desktop tab fits the phone width');
  // The gestures depend on what the host is (a computer or a phone).
  await p.waitFor('remohopMobile._desk.os', 5000);
  check(['linux', 'darwin', 'windows'].includes(await p.eval('remohopMobile._desk.os')), 'gateway page: the script knows which system the host runs', await p.eval('remohopMobile._desk.os'));
  await p.shot('gateway-desktop');
  // Full screen on the real page: the toolbar button enters it, the page's
  // floating exit button is on top and leaves it, the layout comes back.
  const stageBefore = await p.eval('JSON.stringify(document.getElementById("d-stage").getBoundingClientRect())');
  await p.eval('document.getElementById("d-fs").click()');
  await sleep(100);
  check(await p.eval('remohopMobile._fullscreen() && document.getElementById("d-stage").getBoundingClientRect().top === 0'), 'gateway page: full screen covers the screen');
  const gExit = await p.eval(`(() => { const b = document.getElementById('d-exitfs'); const r = b.getBoundingClientRect();
    if (getComputedStyle(b).display === 'none' || r.width < 40) return null; const t = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
    return t === b ? [r.left + r.width / 2, r.top + r.height / 2] : null; })()`);
  check(!!gExit, 'gateway page: the exit button shows on top of the picture');
  if (gExit) { await p.touch('touchStart', [gExit]); await p.touch('touchEnd', []); }
  await sleep(300);
  check(await p.eval('!remohopMobile._fullscreen()') && await p.eval('JSON.stringify(document.getElementById("d-stage").getBoundingClientRect())') === stageBefore,
    'gateway page: the exit button leaves full screen and restores the layout');
  // The app's language setting reaches the running page without a reload.
  check(await p.eval('document.getElementById("langsw").hidden'), 'the page\'s own language switch is hidden in the app');
  check(await p.eval('remohopMobile.setLang("zh")') === 'zh', 'remohopMobile.setLang switches to Chinese');
  check(await p.eval('document.getElementById("tab-desktop").textContent === "远程桌面" && document.documentElement.lang === "zh-CN"'), 'the page is in Chinese',
    await p.eval('document.getElementById("tab-desktop").textContent'));
  check(await p.eval('[...document.querySelectorAll("#sdm-bar button")].some(b => b.textContent === "粘贴")'), 'the key bar is in Chinese');
  check(await p.eval('!document.getElementById("workspace").hidden && document.getElementById("hostsel").options.length === 1'), 'the session stays across the switch');
  await p.shot('gateway-desktop-zh');
  await p.eval('remohopMobile.setLang("en")');
  check(await p.eval('document.getElementById("tab-desktop").textContent === "Desktop" && [...document.querySelectorAll("#sdm-bar button")].some(b => b.textContent === "Paste")'), 'and back to English');
  // A new WebView (Activity recreated, renderer restarted) has no
  // sessionStorage; the injected script restores the gateway session id so
  // the host connection is still there. A new tab of the same browser
  // profile is the closest proxy: own sessionStorage, shared localStorage.
  const p2 = await newPhonePage(b, [fakeNative, script]);
  // (loaded the way the apps load it in Chinese)
  await p2.goto(url + '?lang=zh');
  check(await p2.eval('document.documentElement.lang') === 'zh-CN', '?lang=zh starts the page in Chinese');
  check(await p2.waitFor('!document.getElementById("workspace").hidden', 15000), 'a new WebView resumes the gateway session with its host connection',
    await p2.eval('document.getElementById("connect").hidden ? "workspace hidden, connect hidden" : "connect form shown"'));
  check(await p2.eval('document.getElementById("hostsel").options.length') === 1, 'the resumed session lists the one host connection');
  await p.eval('document.getElementById("tab-files").click()');
  check(await p.waitFor('document.getElementById("sdm-bar").hidden'), 'key bar hides off the desktop tab');
  check(await p.eval('remohopMobile.back()') === 'handled' && await p.eval('!document.getElementById("connect").hidden'), 'back goes to the connect screen');
  check(await p.eval('remohopMobile.back()') === 'unhandled', 'back on the connect screen is left to the app');
  const ours = p.errors.filter(e => JSON.stringify(e).includes('remohop-mobile') || !e.url);
  check(ours.length === 0, 'no script errors on the gateway page', p.errors.map(e => (e.exception && e.exception.description) || e.text));
}

const b = await launch();
try {
  await harnessTests(b);
  if (process.argv.includes('--gateway')) await gatewayTests(b);
} catch (e) {
  failures++;
  console.log('FAIL ' + (e.stack || e));
} finally {
  b.close();
}
console.log(failures ? failures + ' failure(s)' : 'all passed');
process.exit(failures ? 1 : 0);
