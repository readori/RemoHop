// Drives the Desktop tab's connecting and switching in headless Chromium
// (Playwright), against the stand-in gateway of runDesktopScript and a
// stand-in video decoder whose frames are solid red. The tab shown for
// another host keeps nothing of the last one (picture, Stats, monitors,
// paused banner, zoom); connecting says what it waits for, offers Retry
// and Cancel after a while (timings shortened through
// window.remohopDesktop.timings) and gives up in the end; an "end" after
// the host session ended shows that, with Reconnect, never "connecting";
// a drop keeps the same host's last picture under the message. Prints
// "RESULT <json>".
'use strict';
const {chromium} = require('playwright');
const sleep = ms => new Promise(r => setTimeout(r, ms));

function fakeDecoder() {
  const c = new OffscreenCanvas(320, 240), g = c.getContext('2d');
  g.fillStyle = '#f00'; g.fillRect(0, 0, 320, 240);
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
  const page = await browser.newPage({viewport: {width: 1000, height: 700}, deviceScaleFactor: 1});
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  await page.addInitScript(fakeDecoder);
  const out = {};
  const nws = () => page.evaluate(() => window.__wss.length);
  async function waitWS(n) {
    for (let i = 0; i < 100 && await nws() < n; i++) await sleep(50);
    if (await nws() < n) throw new Error('no WebSocket ' + n);
  }
  const deliver = m => page.evaluate(m => window.__wss[window.__wss.length - 1].onmessage({data: JSON.stringify(m)}), m);
  const frame = n => page.evaluate(n => {
    const b = new ArrayBuffer(31), dv = new DataView(b);
    dv.setUint8(0, 0x56); dv.setUint8(1, 1); dv.setUint32(2, n); dv.setBigInt64(6, BigInt(n * 1000));
    window.__wss[window.__wss.length - 1].onmessage({data: b});
  }, n);
  const hello = (encoder, displays) => ({type: 'hello', input: true, codec: 'avc1.42001f', width: 320, height: 240, encoder,
    displays: Array.from({length: displays}, () => ({width: 320, height: 240}))});
  // look: what the tab shows. red: how many of 25 points across the
  // canvas are red (the picture), msg: the message's text, buttons: the
  // message's buttons.
  const look = () => page.evaluate(() => {
    const c = document.getElementById('d-canvas'), g = c.getContext('2d');
    let red = 0;
    for (let i = 1; i <= 5; i++) for (let j = 1; j <= 5; j++) {
      const d = g.getImageData(Math.floor(c.width * i / 6), Math.floor(c.height * j / 6), 1, 1).data;
      if (d[0] > 200 && d[1] < 50) red++;
    }
    const m = document.getElementById('d-msg'), ds = document.getElementById('d-display');
    return {red, msg: m.hidden ? '' : document.getElementById('d-msgtext').textContent,
      buttons: [...m.querySelectorAll('button')].map(b => b.textContent),
      why: !!m.querySelector('.msgwhy') && !m.querySelector('.msgwhy').hidden,
      hud: document.getElementById('d-hud').textContent, monitors: ds.options.length, monitorsHidden: ds.hidden,
      paused: !document.getElementById('d-paused').hidden, zoom: window.remohopDesktop.view().zoom,
      reconnect: !document.getElementById('d-reconnect').hidden};
  });
  // streaming shows host c with a picture, Stats and a paused banner, zoomed in.
  async function streaming(c, n) {
    await page.evaluate(c => window.SD.tabs.desktop.show(c), c);
    await waitWS(n);
    out[c + 'Opening'] = await look();
    await deliver({type: 'waiting', reason: 'screen'});
    out[c + 'Screen'] = await look();
    await deliver(hello('mediacodec', 2));
    await sleep(200);
    await frame(1);
    await deliver({type: 'stats', host: {fps: 30, bitrate: 4e6, paused: 'the screen is locked', restarts: 2, restart_why: 'probing the frame rate or bitrate back up: 60 fps',
      restart_counts: {'probing the frame rate or bitrate back up': 2}, capture: 'console-session helper (GDI)', cap_fps: 16, cap_changed_fps: 12, grab_ms: 41, pipe_ms: 6, cap_dropped: 3}, rtt_ms: 12});
    await sleep(700);
    await page.evaluate(() => { const r = document.getElementById('d-canvas').getBoundingClientRect(); window.remohopDesktop.zoomAt(2, r.left + r.width / 2, r.top + r.height / 2); });
    await sleep(100);
    return look();
  }
  try {
    await page.goto(process.env.PAGE_URL);
    await page.evaluate(() => {
      window.__again = []; window.__beats = 0;
      window.SD.connectAgain = c => window.__again.push(c);
      window.SD.heartbeat = () => { window.__beats++; };
      document.getElementById('d-stats').click(); // the Stats HUD on
    });

    // Host A streams; then the tab is hidden and shown for host B.
    out.a = await streaming('A', 1);
    await page.evaluate(() => { window.SD.tabs.desktop.hide(); window.SD.tabs.desktop.show('B'); });
    await waitWS(2);
    await sleep(700); // the HUD's refresh
    out.b = await look();
    // B streams; then the tab is shown for C without being hidden first.
    await deliver(hello('libx264', 1));
    await sleep(200);
    await frame(1);
    await sleep(200);
    out.bStreaming = await look();
    await page.evaluate(() => window.SD.tabs.desktop.show('C'));
    await waitWS(3);
    await sleep(700);
    out.c = await look();

    // The host says why it waits.
    await deliver({type: 'waiting', reason: 'approval', detail: 'the owner has not started sharing'});
    out.approval = await look();
    await deliver({type: 'waiting', reason: 'host', detail: 'Windows is showing a secure screen'});
    out.hostWait = await look();

    // No hello: Retry and Cancel after the soft limit, ⓘ explains, Retry
    // opens again; the hard limit gives up.
    await page.evaluate(() => Object.assign(window.remohopDesktop.timings, {soft: 300, hard: 1500}));
    await page.evaluate(() => window.SD.tabs.desktop.show('D'));
    await waitWS(4);
    out.early = await look();
    await sleep(500);
    out.slow = await look();
    await page.evaluate(() => [...document.querySelectorAll('#d-msg button')].find(b => b.textContent === 'd.why.btn').click());
    out.whyOpen = await look();
    const before = await nws();
    await page.evaluate(() => [...document.querySelectorAll('#d-msg button')].find(b => b.textContent === 'd.retry').click());
    await waitWS(before + 1);
    out.retried = {sockets: (await nws()) - before, look: await look(), oldClosed: await page.evaluate(n => window.__wss[n - 1].readyState === 3, before)};
    await sleep(1700);
    out.gaveUp = await look();
    out.gaveUpClosed = await page.evaluate(() => window.__wss[window.__wss.length - 1].readyState === 3);
    // Cancel stops waiting.
    await page.evaluate(() => document.getElementById('d-reconnect').click());
    await waitWS(before + 2);
    await sleep(500);
    await page.evaluate(() => [...document.querySelectorAll('#d-msg button')].find(b => b.textContent === 'd.cancel').click());
    out.canceled = await look();
    out.canceledClosed = await page.evaluate(() => window.__wss[window.__wss.length - 1].readyState === 3);
    await page.evaluate(() => Object.assign(window.remohopDesktop.timings, {soft: 15000, hard: 75000}));

    // A drop of the same host's session keeps its picture under the
    // message; Reconnect reopens it.
    await streaming('E', (await nws()) + 1);
    await deliver({type: 'end', code: 'conn_lost', error: 'the connection to the host ended'});
    out.dropped = await look();
    const n = await nws();
    await page.evaluate(() => document.getElementById('d-reconnect').click());
    await waitWS(n + 1);
    out.reopened = await look();

    // The host ended the session: the end says so, with Reconnect, which
    // connects to the host again.
    await deliver(hello('mediacodec', 1));
    await sleep(200);
    await frame(2);
    await sleep(200);
    await page.evaluate(() => { window.__beats = 0; });
    await deliver({type: 'end', code: 'host_disconnected', error: 'the host ended the session: disconnected on the phone'});
    await sleep(100);
    out.hostEnded = await look();
    await page.evaluate(() => document.getElementById('d-reconnect').click());
    out.again = await page.evaluate(() => ({again: window.__again, beats: window.__beats}));
    // The app says the session is over (app.js followState).
    await page.evaluate(() => window.SD.tabs.desktop.ended('E', {code: 'host_disconnected', message: 'the host ended the session'}));
    out.endedHook = await look();
    await sleep(300);
    out.endedLater = await look();

    // The strings are in English and Chinese.
    out.strings = await page.evaluate(() => {
      const I = window.SDI18n, keys = ['d.st.opening', 'd.st.screen', 'd.st.approval', 'd.st.host', 'd.st.reconnecting', 'd.retry', 'd.cancel',
        'd.why', 'd.why.btn', 'd.why.label', 'd.timeout', 'd.canceled', 'd.connlost', 'd.hostended', 'd.lost', 'd.gone'];
      // The apps' tests wait for a message that does not start so.
      const stages = keys.filter(k => k.startsWith('d.st.'));
      const en = stages.every(k => I.t(k).startsWith('Connecting'));
      I.set('zh', {persist: false});
      const zh = stages.every(k => I.t(k).startsWith('正在'));
      I.set('en', {persist: false});
      return {missing: keys.filter(k => !I.has(k, 'en') || !I.has(k, 'zh')), connecting: en && zh};
    });
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  out.errors = errors;
  console.log('RESULT ' + JSON.stringify(out));
  await browser.close();
})();
