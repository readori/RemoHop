// Drives the Desktop tab on a phone-sized page (390x760, touch) in headless
// Chromium (Playwright), against the stand-in gateway of runDesktopScript:
// a session the host lets only watch says so on the picture itself, with
// Request control and ⓘ inside the stage (so also when the toolbar is out
// of sight), Request control asks the gateway and reopens the desktop, a
// host that cannot be controlled at all says why behind ⓘ without offering
// to ask, and a session with input (or one the user chose to only watch)
// shows no such bar. Prints "RESULT <json>".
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
  const ctx = await browser.newContext({viewport: {width: 390, height: 760}, deviceScaleFactor: 3, hasTouch: true, isMobile: true});
  const page = await ctx.newPage();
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
  const hello = (input, why) => ({type: 'hello', input, input_error: why, codec: 'avc1.42001f', width: 320, height: 240, encoder: 'mediacodec',
    displays: [{width: 320, height: 240}]});
  // look: the view-only bar, its button and ⓘ text, and the toolbar's button.
  const look = () => page.evaluate(() => {
    const $ = id => document.getElementById(id);
    const box = el => { const r = el.getBoundingClientRect(); return {x: r.left, y: r.top, w: r.width, h: r.height}; };
    const seen = el => { const r = el.getBoundingClientRect(); return r.width > 1 && r.height > 1 && getComputedStyle(el).visibility !== 'hidden'; };
    const bar = $('d-viewbar'), ask = $('d-askctl2'), why = $('d-viewwhytext');
    return {bar: seen(bar), barBox: box(bar), stage: box($('d-stage')), ask: seen(ask), askBox: box(ask), askText: ask.textContent,
      why: seen(why), whyText: why.textContent, toolbarAsk: !$('d-askctl').hidden, fontPx: parseFloat(getComputedStyle(bar).fontSize),
      inner: {w: innerWidth, h: innerHeight}};
  });
  try {
    await page.goto(process.env.PAGE_URL);
    await page.evaluate(() => {
      window.__api = [];
      window.SD.api = async (method, path, body) => { window.__api.push({method, path, body}); return {}; };
    });

    // Admitted view-only by the host's owner (the phone's owner did not tick control).
    await page.evaluate(() => window.SD.tabs.desktop.show('P'));
    await waitWS(1);
    out.before = await look();
    await deliver(hello(false, 'the host\'s owner switched keyboard and mouse control off (feature "input")'));
    await sleep(300);
    out.limited = await look();
    await page.click('#d-viewwhy');
    out.limitedWhy = await look();
    // Request control, on the picture: the gateway is asked, the desktop reopens.
    const n = await nws();
    await page.tap('#d-askctl2');
    await waitWS(n + 1);
    out.api = await page.evaluate(() => window.__api);
    // Allowed: the next hello has input, and the bar goes.
    await deliver(hello(true, ''));
    await sleep(200);
    out.controlling = await look();

    // A host that cannot be controlled at all: why, and nothing to ask.
    await page.evaluate(() => window.SD.tabs.desktop.show('Q'));
    await waitWS(n + 2);
    await deliver(hello(false, 'this device cannot be controlled, only viewed'));
    await sleep(200);
    await page.click('#d-viewwhy');
    out.cannot = await look();

    // The user chose view only: no bar.
    await page.evaluate(() => { const cb = document.getElementById('d-viewonly'); cb.checked = true; cb.dispatchEvent(new Event('change')); window.SD.tabs.desktop.show('R'); });
    await waitWS(n + 3);
    await deliver(hello(false, 'view-only session'));
    await sleep(200);
    out.chosen = await look();
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  out.errors = errors;
  console.log('RESULT ' + JSON.stringify(out));
  await browser.close();
})();
