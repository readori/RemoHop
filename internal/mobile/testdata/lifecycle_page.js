// lifecycle_page.js drives the gateway's page in headless Chromium
// (Playwright) through a connection's whole life, against the in-process
// gateway and hosts of TestScenarioPage, which answers for the hosts'
// owners at CONTROL_URL. Video decoding is stood in for (solid frames), so
// the checks are about what the page says and offers, not the codec.
// Prints "ok"/"FAIL" per check and "all passed" at the end; never the
// gateway's URL, which holds its token (CI logs are public). TRACE=1 also
// prints what the page fetched and was sent, for debugging.
'use strict';
const {chromium} = require('playwright');
const sleep = ms => new Promise(r => setTimeout(r, ms));
const GW = process.env.GATEWAY_URL, CTL = process.env.CONTROL_URL;
const A = process.env.HOST_A, B = process.env.HOST_B, PW = process.env.HOST_PASSWORD;
const P = process.env.HOST_P, PPW = process.env.PHONE_PASSWORD;

let failures = 0;
function check(cond, what, detail) {
  if (cond) console.log('ok   ' + what);
  else { failures++; console.log('FAIL ' + what + (detail !== undefined ? ': ' + JSON.stringify(detail) : '')); }
  return cond;
}

async function ctl(path) {
  const r = await fetch(CTL + path);
  const t = await r.text();
  if (!r.ok) throw new Error(path.split('?')[0] + ': ' + r.status + ' ' + t);
  return JSON.parse(t);
}
// pending waits for exactly one request at host h and returns it.
async function pending(h, ms = 15000) {
  const end = Date.now() + ms;
  for (;;) {
    const p = await ctl('/pending?h=' + h);
    if (p.length === 1) return p[0];
    if (p.length > 1) throw new Error('requests at host ' + h + ': ' + p.length);
    if (Date.now() > end) throw new Error('no request reached host ' + h);
    await sleep(50);
  }
}
const answer = (h, n, allow, control) => ctl(`/answer?h=${h}&n=${n}&allow=${allow ? 1 : 0}&control=${control ? 1 : 0}`);
async function session(h) {
  const s = await ctl('/sessions?h=' + h);
  const ids = Object.keys(s);
  return ids.length === 1 ? {id: +ids[0], control: s[ids[0]]} : null;
}

function fakeDecoder() {
  const c = new OffscreenCanvas(64, 36), g = c.getContext('2d');
  g.fillStyle = '#f00'; g.fillRect(0, 0, 64, 36);
  window.VideoDecoder = class {
    constructor(init) { this.init = init; this.state = 'unconfigured'; this.decodeQueueSize = 0; }
    static async isConfigSupported(config) { return {supported: true, config}; }
    configure() { this.state = 'configured'; }
    decode(chunk) { const f = new VideoFrame(c, {timestamp: chunk.timestamp}); setTimeout(() => this.init.output(f), 0); }
    close() { this.state = 'closed'; }
    reset() {} flush() { return Promise.resolve(); }
  };
}

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox']});
  const page = await browser.newPage({viewport: {width: 1100, height: 760}, locale: 'en-US'});
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  await page.addInitScript(fakeDecoder);
  // The page's sockets, so that a test can take one away as iOS does to a
  // suspended app's.
  await page.addInitScript(() => {
    const W = window.WebSocket;
    window.__socks = [];
    window.WebSocket = function (u, p) { const w = new W(u, p); window.__socks.push(w); return w; };
    window.WebSocket.prototype = W.prototype;
    for (const k of ['CONNECTING', 'OPEN', 'CLOSING', 'CLOSED']) window.WebSocket[k] = W[k];
  });
  if (process.env.TRACE) {
    page.on('console', m => console.log('page: ' + m.text()));
    await page.addInitScript(() => {
      const t0 = Date.now(), log = (...a) => console.log(((Date.now() - t0) / 1000).toFixed(2), ...a);
      const f = window.fetch;
      window.fetch = async (u, o) => { const r = await f(u, o); if (/connections/.test(String(u))) r.clone().json().then(j => log('conns', j.conns.map(c => c.target.slice(-5) + ':' + c.state + '/' + (c.reconnects || 0)).join(' '))); return r; };
      const W = window.WebSocket;
      window.WebSocket = function (u, p) { const w = new W(u, p); log('ws open', /desktop/.test(u) ? 'desktop' : 'other'); w.addEventListener('message', e => { if (typeof e.data === 'string' && !/"stats"|"cursor"/.test(e.data)) log('ws', e.data.slice(0, 160)); }); w.addEventListener('close', () => log('ws closed')); return w; };
      window.WebSocket.prototype = W.prototype; window.WebSocket.OPEN = 1;
    });
  }

  // What the page shows, in one look.
  const look = () => page.evaluate(() => {
    const $ = id => document.getElementById(id);
    const vis = id => { const e = $(id); return !!e && !e.hidden && e.offsetParent !== null; };
    const st = window.remohopDesktop ? window.remohopDesktop.stats() : {};
    return {
      connect: vis('connect'), workspace: vis('workspace'),
      connstatus: $('connstatus').textContent, connerr: $('connerr').textContent,
      connectEnabled: !$('connectbtn').disabled, cancel: vis('cancelconn'),
      banner: $('banner').hidden ? '' : $('banner').textContent,
      msg: $('d-msg').hidden ? '' : $('d-msgtext').textContent,
      msgButtons: $('d-msg').hidden ? [] : [...$('d-msg').querySelectorAll('button')].map(b => b.textContent),
      reconnect: !$('d-reconnect').hidden,
      viewbar: !$('d-viewbar').hidden, askctl: !$('d-askctl2').hidden, askText: $('d-askctl2').textContent,
      viewonly: $('d-viewonly').checked, viewonlyDisabled: $('d-viewonly').disabled,
      width: st.hello ? st.hello.width : 0, input: !!(st.hello && st.hello.input), decoded: st.decoded || 0,
      target: $('target').value,
    };
  });
  // until polls look() until cond holds, within ms; it returns the last look.
  async function until(what, cond, ms = 15000) {
    const end = Date.now() + ms;
    let l;
    for (;;) {
      l = await look();
      if (cond(l)) { check(true, what); return l; }
      if (Date.now() > end) { check(false, what, l); return l; }
      await sleep(100);
    }
  }
  // never fails if cond holds at any look within ms.
  async function never(what, cond, ms) {
    const end = Date.now() + ms;
    while (Date.now() < end) {
      const l = await look();
      if (cond(l)) { check(false, what, l); return; }
      await sleep(100);
    }
    check(true, what);
  }
  // picture: the desktop of a host of width w shows, with no message over it.
  // What the banner may say over a live picture: the first connection's
  // notes, never a drop or an end.
  const calm = b => !/dropped|Reconnecting|ended|lost|waiting/i.test(b);
  const picture = (what, w, ms) => until(what, l => l.workspace && l.width === w && l.decoded > 0 && !l.msg && calm(l.banner), ms);
  async function connect(target, pw = PW) {
    await page.fill('#target', target);
    await page.fill('#hostpass', pw);
    if (await page.isVisible('#pair')) await page.uncheck('#pair');
    await page.click('#connectbtn');
  }

  try {
    await page.goto(GW);
    await until('the connect form shows', l => l.connect);

    // ---- Denied: said in plain words, and the form is ready again.
    await connect(A);
    let l = await until('waiting for the host\'s owner is said, with Cancel', l => /Waiting for the host.s owner/.test(l.connstatus) && l.cancel);
    await answer('a', await pending('a'), false, false);
    await until('a denial is said, the form is ready again', l => /denied/.test(l.connerr) && l.connectEnabled && !l.cancel && !l.connstatus);

    // ---- Cancel while waiting: the request leaves the host at once.
    await connect(A);
    await pending('a');
    await page.click('#cancelconn');
    const t0 = Date.now();
    while ((await ctl('/pending?h=a')).length && Date.now() - t0 < 5000) await sleep(50);
    check((await ctl('/pending?h=a')).length === 0, 'Cancel takes the request off the host\'s screen');
    await until('Cancel leaves the form ready', l => l.connectEnabled && !l.cancel && !l.connstatus);

    // ---- Nobody answers (host B gives up after 2 s).
    await connect(B);
    await pending('b');
    await until('an unanswered request is said', l => /denied|nobody answered/.test(l.connerr) && l.connectEnabled, 10000);

    // ---- Allowed view only: the picture, and the view-only bar with Request control.
    await connect(A);
    await answer('a', await pending('a'), true, false);
    l = await picture('the picture of host A shows', 1280);
    await until('view only: the bar says so and offers Request control', l => l.viewbar && l.askctl && !l.input && l.viewonly && l.viewonlyDisabled);

    // ---- Request control, denied.
    await page.click('#d-askctl2');
    await until('asking is said on the button', l => /Asking/.test(l.askText), 5000);
    await answer('a', await pending('a'), false, false);
    await until('a refusal is said', l => /Control was not given/.test(l.msg));
    await until('the refusal goes by itself, the picture stays', l => !l.msg && l.viewbar && l.decoded > 0, 10000);

    // ---- Request control, allowed (after the host's cooldown).
    await sleep(10500);
    await page.click('#d-askctl2');
    await answer('a', await pending('a'), true, true);
    await until('allowed: input, no view-only bar', l => l.input && !l.viewbar && !l.viewonly && !l.viewonlyDisabled && !l.msg);
    let s = await session('a');
    check(s && s.control, 'the host session has control', s);

    // ---- Control taken away at the host.
    await ctl(`/control?h=a&n=${s.id}&on=0`);
    await until('control taken away: the view-only bar is back', l => !l.input && l.viewbar && l.askctl && l.viewonly);

    // ---- The connection drops: the page says so, the owner is asked
    // again (this host asks every time), and the picture comes back.
    const before = (await look()).decoded;
    await ctl('/drop');
    l = await until('the drop is said', l => /dropped|Reconnecting|re-established/.test(l.banner + ' ' + l.msg), 10000);
    await answer('a', await pending('a'), true, true);
    l = await picture('the picture is back after the drop', 1280, 20000);
    await until('back with control, nothing contradicts it', l => l.input && !l.viewbar && calm(l.banner) && !l.msg);
    await never('no stale message after the drop', l => !calm(l.banner) || !!l.msg, 2000);

    // ---- The app goes to the background and comes back.
    await ctl('/pause');
    await page.evaluate(() => {
      Object.defineProperty(document, 'hidden', {configurable: true, get: () => true});
      document.dispatchEvent(new Event('visibilitychange'));
    });
    await sleep(500);
    await ctl('/ensure');
    await page.evaluate(() => {
      Object.defineProperty(document, 'hidden', {configurable: true, get: () => false});
      document.dispatchEvent(new Event('visibilitychange'));
    });
    const d0 = (await look()).decoded;
    await until('after the background the picture goes on', l => l.decoded > d0 && !l.msg && calm(l.banner), 10000);
    check((await ctl('/pending?h=a')).length === 0, 'coming back did not ask the host\'s owner');

    // iOS takes a suspended app's sockets away: the desktop's socket to the
    // gateway closes while the page is hidden. Back in view, the picture
    // comes back by itself (the host session never ended).
    await page.evaluate(() => {
      Object.defineProperty(document, 'hidden', {configurable: true, get: () => true});
      document.dispatchEvent(new Event('visibilitychange'));
      for (const w of window.__socks) if (/desktop\/ws/.test(w.url) && w.readyState === 1) w.close();
    });
    await sleep(500);
    await page.evaluate(() => {
      Object.defineProperty(document, 'hidden', {configurable: true, get: () => false});
      document.dispatchEvent(new Event('visibilitychange'));
    });
    const d2 = (await look()).decoded;
    await until('back in view after the socket was taken away, the picture comes back by itself', l => l.decoded > d2 + 5 && !l.msg, 10000);
    // And a socket that closes while the page is in view (the gateway
    // restarted under it) is opened again too.
    await page.evaluate(() => { for (const w of window.__socks) if (/desktop\/ws/.test(w.url) && w.readyState === 1) w.close(); });
    const d3 = (await look()).decoded;
    await until('a socket closed in view is opened again', l => l.decoded > d3 + 5 && !l.msg, 10000);

    // ---- A second host, then back: each shows its own picture.
    await page.click('#newconn');
    await until('Connect another shows the form', l => l.connect);
    await connect(B);
    await answer('b', await pending('b', 1800), true, true);
    await picture('the picture of host B shows', 800);
    const opts = () => page.evaluate(() => [...document.getElementById('hostsel').options].map(o => o.textContent));
    const first = await opts();
    check(first.length === 2, 'two sessions in the host menu', first.length);
    await sleep(16000); // a heartbeat or two
    check(JSON.stringify(await opts()) === JSON.stringify(first), 'the host menu keeps its order');
    const keyOf = async target => page.evaluate(t => [...document.getElementById('hostsel').options].find(o => o.textContent === t).value, target);
    const keys = [await keyOf(A), await keyOf(B)];
    // Back to A: never B's picture under A.
    await page.selectOption('#hostsel', keys[0]);
    await never('switching to A never shows B\'s picture', l => l.width === 800 && l.decoded > 0 && !l.msg, 1500);
    await picture('switched back: A\'s picture', 1280);
    await page.selectOption('#hostsel', keys[1]);
    await picture('switched again: B\'s picture', 800);
    await page.selectOption('#hostsel', keys[0]);
    await picture('and A\'s again', 1280);

    // ---- The host ends the session: said, with Reconnect; never "connecting".
    s = await session('a');
    await ctl(`/end?h=a&n=${s.id}`);
    l = await until('the end is said, with Reconnect', l => /ended/.test(l.msg) && l.reconnect, 10000);
    await until('the banner says the host ended it', l => /ended the connection/.test(l.banner), 5000);
    await never('no "Connecting" after the end', l => /Connecting/.test(l.msg + l.banner), 3000);
    check((await ctl('/pending?h=a')).length === 0, 'no reconnection is attempted after the owner ended it');

    // ---- Reconnect: the connect form for that host; connecting works.
    await page.click('#d-reconnect');
    l = await until('Reconnect shows the form for that host', l => l.connect && l.target === A);
    await page.fill('#hostpass', PW);
    await page.click('#connectbtn');
    await answer('a', await pending('a'), true, true);
    await picture('connected again after Reconnect', 1280);
    await until('with control', l => l.input && !l.viewbar);

    // ---- The phone, whose owner has not shared the screen yet: the
    // picture waits for them, saying so, and comes when they allow it.
    await page.click('#newconn');
    await until('Connect another shows the form again', l => l.connect);
    await connect(P, PPW);
    await answer('p', await pending('p'), true, true);
    await until('the phone\'s desktop opens first, waiting for its owner to share', l => l.workspace && /someone at the host/.test(l.msg), 15000);
    await never('no picture and no error while the owner decides', l => l.decoded > 0 || /ended|refused|lost/.test(l.msg), 2000);
    await ctl('/sharing?on=1');
    await picture('the phone\'s picture once its owner shares', 864, 15000);
    await until('the phone gives control', l => l.input && !l.viewbar);
    // A drop: the phone lets the device it allowed back in by itself.
    // It can be over before the page looks: what matters is that the
    // picture runs again, by itself.
    await ctl('/drop');
    await sleep(1000);
    const d1 = (await look()).decoded;
    await until('the phone\'s picture runs again after the drop', l => l.width === 864 && l.decoded > d1 + 5 && !l.msg && calm(l.banner), 20000);
    check((await ctl('/pending?h=p')).length === 0, 'the phone\'s owner was not asked again');
    await until('back with control', l => l.input && !l.viewbar);
    // The owner disconnects on the phone.
    s = await session('p');
    await ctl(`/end?h=p&n=${s.id}`);
    await until('the phone ending the session is said, with Reconnect', l => /ended/.test(l.msg) && l.reconnect, 10000);
    await until('and in the banner', l => /ended the connection/.test(l.banner), 5000);
    await never('no "Connecting" after the phone ended it', l => /Connecting/.test(l.msg + l.banner), 3000);
  } catch (e) {
    failures++;
    console.log('FAIL ' + String(e && e.message || e).replace(/127\.0\.0\.1:\d+\/[A-Za-z0-9_-]{16,}\//g, '<gateway>/'));
  }
  check(errors.length === 0, 'no script errors on the page', errors);
  await browser.close();
  if (failures) { console.log(failures + ' failed'); process.exit(1); }
  console.log('all passed');
})();
