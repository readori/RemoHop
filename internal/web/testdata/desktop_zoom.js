// Drives the Desktop tab's own zoom in headless Chromium (Playwright),
// against the stand-in gateway of runDesktopScript and a stand-in video
// decoder whose frames are a test pattern that says, in each pixel's
// colour, which stream pixel it is. On a desktop (devicePixelRatio 2,
// mouse and a trackpad's pinch) and on a phone (devicePixelRatio 3, touch):
// the canvas holds the box's device pixels when zoomed in; what it shows
// at 2x and 4x is the stream's pixels at their place; a click or a tap
// reaches the host at the stream pixel under it; a pinch zooms the picture
// and not the page, and clicks nothing; past one stream pixel per device
// pixel the pixels are sharp. And in the phone apps, whose injected
// remohop-mobile.js has its own touch gestures, a pinch zooms the same
// way (no CSS transform of the canvas, which blurred it). Prints
// "RESULT <json>".
'use strict';
const {chromium} = require('playwright');
const path = require('path');
const sleep = ms => new Promise(r => setTimeout(r, ms));

const W = 1920, H = 1080;

// The pattern: red and green are the stream pixel's x and y (low 8 bits),
// blue their high bits.
function fakeDecoder({W, H}) {
  const c = new OffscreenCanvas(W, H), g = c.getContext('2d');
  const img = g.createImageData(W, H);
  for (let y = 0; y < H; y++) for (let x = 0; x < W; x++) {
    const i = (y * W + x) * 4;
    img.data[i] = x & 255; img.data[i + 1] = y & 255; img.data[i + 2] = ((x >> 8) << 4) | (y >> 8); img.data[i + 3] = 255;
  }
  g.putImageData(img, 0, 0);
  window.VideoDecoder = class {
    constructor(init) { this.init = init; this.state = 'unconfigured'; this.decodeQueueSize = 0; }
    static async isConfigSupported(config) { return {supported: true, config}; }
    configure() { this.state = 'configured'; }
    decode(chunk) { const f = new VideoFrame(c, {timestamp: chunk.timestamp}); setTimeout(() => this.init.output(f), 0); }
    close() { this.state = 'closed'; }
    reset() {} flush() { return Promise.resolve(); }
  };
}

// app runs the page as the phone apps show it, with remohop-mobile.js
// injected, and pinches the picture.
async function app(browser) {
  const ctx = await browser.newContext({viewport: {width: 390, height: 760}, deviceScaleFactor: 3, hasTouch: true, isMobile: true});
  const page = await ctx.newPage();
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  await page.addInitScript(fakeDecoder, {W, H});
  await page.addInitScript({path: path.join(__dirname, '..', '..', '..', 'mobile', 'shared', 'remohop-mobile.js')});
  await page.goto(process.env.PAGE_URL);
  await page.evaluate(() => window.SD.tabs.desktop.show('c1'));
  for (let i = 0; i < 100 && !await page.evaluate(() => window.__wss.length); i++) await sleep(50);
  await page.evaluate(m => window.__wss[window.__wss.length - 1].onmessage({data: JSON.stringify(m)}),
    {type: 'hello', input: true, cursor: true, codec: 'avc1.42001f', width: W, height: H, screen_width: W, screen_height: H, encoder: 'x', displays: []});
  await sleep(200);
  const b = await page.evaluate(() => { const r = document.getElementById('d-canvas').getBoundingClientRect(); return {x: r.left + r.width / 2, y: r.top + r.height / 2}; });
  const cdp = await ctx.newCDPSession(page);
  const tp = d => [{x: b.x - d, y: b.y, id: 0}, {x: b.x + d, y: b.y, id: 1}];
  await cdp.send('Input.dispatchTouchEvent', {type: 'touchStart', touchPoints: tp(20)});
  for (let i = 1; i <= 10; i++) { await cdp.send('Input.dispatchTouchEvent', {type: 'touchMove', touchPoints: tp(20 + i * 10)}); await sleep(16); }
  await cdp.send('Input.dispatchTouchEvent', {type: 'touchEnd', touchPoints: []});
  await sleep(200);
  const out = await page.evaluate(() => ({app: document.documentElement.classList.contains('app'), zoom: window.remohopDesktop.view().zoom,
    mobileZoom: window.remohopMobile && window.remohopMobile._zoom.s, transform: document.getElementById('d-canvas').style.transform,
    pageScale: visualViewport.scale}));
  out.errors = errors;
  await ctx.close();
  return out;
}

async function run(browser, phone) {
  const ctx = await browser.newContext(phone
    ? {viewport: {width: 390, height: 760}, deviceScaleFactor: 3, hasTouch: true, isMobile: true}
    : {viewport: {width: 1200, height: 800}, deviceScaleFactor: 2});
  const page = await ctx.newPage();
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  await page.addInitScript(fakeDecoder, {W, H});
  await page.goto(process.env.PAGE_URL);
  const out = {errors};
  const deliver = m => page.evaluate(m => window.__wss[window.__wss.length - 1].onmessage({data: JSON.stringify(m)}), m);
  const frame = n => page.evaluate(n => {
    const b = new ArrayBuffer(31), dv = new DataView(b);
    dv.setUint8(0, 0x56); dv.setUint8(1, 1); dv.setUint32(2, n); dv.setBigInt64(6, BigInt(n * 1000));
    window.__wss[window.__wss.length - 1].onmessage({data: b});
  }, n);
  await page.evaluate(() => {
    window.__views = [];
    document.getElementById('d-canvas').addEventListener('remohop-view', e => window.__views.push(e.detail));
    window.SD.tabs.desktop.show('c1');
  });
  for (let i = 0; i < 100 && !await page.evaluate(() => window.__wss.length); i++) await sleep(50);
  await deliver({type: 'hello', input: true, cursor: true, codec: 'avc1.42001f', width: W, height: H, screen_width: W, screen_height: H, encoder: 'x', displays: []});
  await sleep(200);
  await frame(1);
  await sleep(200);

  // The canvas's state: its box, its backing store, and what the pixel
  // at a page point shows (the stream pixel, decoded from the pattern).
  const look = (pts) => page.evaluate(pts => {
    const c = document.getElementById('d-canvas'), r = c.getBoundingClientRect();
    const g = c.getContext('2d');
    const at = ([x, y]) => {
      const px = Math.floor((x - r.left) * c.width / r.width), py = Math.floor((y - r.top) * c.height / r.height);
      const d = g.getImageData(px, py, 1, 1).data;
      return {x: d[0] | ((d[2] >> 4) << 8), y: d[1] | ((d[2] & 15) << 8)};
    };
    return {box: {l: r.left, t: r.top, w: r.width, h: r.height}, backing: {w: c.width, h: c.height}, dpr: devicePixelRatio,
      view: window.remohopDesktop.view(), smooth: g.imageSmoothingEnabled, px: (pts || []).map(at),
      pageScale: window.visualViewport ? visualViewport.scale : 1, scrollW: document.documentElement.scrollWidth - innerWidth};
  }, pts);
  const sent = () => page.evaluate(() => window.__sent.splice(0).filter(m => m.type === 'button' || m.type === 'move'));

  out.fitted = await look();
  // Hidden and shown again (the desktop app's tab for this host), the
  // canvas's pixels dropped meanwhile: the picture is drawn again from the
  // frame kept, and a key frame is asked for. And the same stream after a
  // change of mode (a new hello, control granted): a key frame is asked
  // for rather than awaited.
  {
    await page.evaluate(() => { window.__sent.length = 0; document.getElementById('panel-desktop').hidden = true; });
    await sleep(150);
    await page.evaluate(() => {
      const c = document.getElementById('d-canvas');
      c.getContext('2d').clearRect(0, 0, c.width, c.height);
      document.getElementById('panel-desktop').hidden = false;
    });
    await sleep(150);
    const b = (await look()).box;
    const px = (await look([[b.l + b.w / 2, b.t + b.h / 2]])).px[0];
    const keyframes = await page.evaluate(() => window.__sent.splice(0).filter(m => m.type === 'keyframe').length);
    await deliver({type: 'hello', input: false, cursor: true, codec: 'avc1.42001f', width: W, height: H, screen_width: W, screen_height: H, encoder: 'x', displays: []});
    await sleep(100);
    await deliver({type: 'hello', input: true, cursor: true, codec: 'avc1.42001f', width: W, height: H, screen_width: W, screen_height: H, encoder: 'x', displays: []});
    await sleep(1200);
    const modeKeyframes = await page.evaluate(() => window.__sent.splice(0).filter(m => m.type === 'keyframe').length);
    await frame(2);
    await sleep(200);
    out.reshown = {px, keyframes, modeKeyframes};
  }
  for (const z of [2, 4]) {
    // Zoom in about a point a third of the way into the picture.
    await page.evaluate(z => { const r = document.getElementById('d-canvas').getBoundingClientRect(); window.remohopDesktop.zoomAt(z, r.left + r.width / 3, r.top + r.height / 3); }, z);
    await sleep(100);
    const b = (await look()).box;
    const pts = [[b.l + b.w * 0.25, b.t + b.h * 0.4], [b.l + b.w * 0.8, b.t + b.h * 0.7]];
    const l = await look(pts);
    // Clicks at those points.
    await sent();
    const clicks = [];
    for (const [x, y] of pts) {
      if (phone) await page.touchscreen.tap(x, y); else await page.mouse.click(x, y);
      await sleep(phone ? 250 : 50);
      const m = (await sent()).filter(m => m.type === 'button' && m.down);
      clicks.push(m.length ? {x: m[0].x * (W - 1), y: m[0].y * (H - 1)} : null);
    }
    out['zoom' + z] = {look: l, clicks};
  }
  // The remote pointer drawn by the page (the mouse is outside the
  // picture): where the canvas shows its stream pixel.
  if (!phone) {
    const b = (await look()).box, at = [b.l + b.w * 0.6, b.t + b.h * 0.3];
    const p = (await look([at])).px[0];
    await page.mouse.move(2, 2);
    await deliver({type: 'cursor', state: {id: 0, x: p.x, y: p.y, visible: true}});
    await sleep(100);
    out.pointer = {at, overlay: await page.evaluate(() => window.remohopDesktop.cursor().overlay),
      cell: await page.evaluate(() => window.remohopDesktop.view().devicePixelsPerStreamPixel / devicePixelRatio)};
    // Outside the part shown: not drawn.
    await deliver({type: 'cursor', state: {id: 0, x: 2, y: 2, visible: true}});
    await sleep(100);
    out.pointerOutside = await page.evaluate(() => window.remohopDesktop.cursor().overlay);
  }
  // Smooth pixels when asked for.
  await page.selectOption('#d-quality', 'crisp');
  await sleep(50);
  out.smoothOption = (await look()).smooth;
  await page.selectOption('#d-quality', 'crisp');

  // Fit shows the whole picture again.
  await page.click('#d-fit');
  await sleep(100);
  out.afterFit = (await look()).view;

  if (phone) {
    // A pinch on the picture: zoom about its centre, nothing sent.
    const cdp = await ctx.newCDPSession(page);
    const b = (await look()).box, cx = b.l + b.w / 2, cy = b.t + b.h / 2;
    const before = (await look([[cx, cy]])).px[0];
    await sent();
    const tp = (d) => [{x: cx - d, y: cy, id: 0}, {x: cx + d, y: cy, id: 1}];
    await cdp.send('Input.dispatchTouchEvent', {type: 'touchStart', touchPoints: tp(20)});
    for (let i = 1; i <= 10; i++) { await cdp.send('Input.dispatchTouchEvent', {type: 'touchMove', touchPoints: tp(20 + i * 8)}); await sleep(16); }
    await cdp.send('Input.dispatchTouchEvent', {type: 'touchEnd', touchPoints: []});
    await sleep(200);
    const after = await look([[cx, cy]]);
    out.pinch = {before, after: after.px[0], zoom: after.view.zoom, pageScale: after.pageScale, scrollW: after.scrollW, sent: await sent()};
  } else {
    // A trackpad's pinch: a wheel with Ctrl, no Ctrl key held.
    await sent();
    const b = (await look()).box;
    await page.evaluate(([x, y]) => { for (let i = 0; i < 10; i++) document.getElementById('d-canvas').dispatchEvent(new WheelEvent('wheel', {deltaY: -10, ctrlKey: true, clientX: x, clientY: y, bubbles: true, cancelable: true})); }, [b.l + b.w / 2, b.t + b.h / 2]);
    await sleep(100);
    const l = await look();
    out.trackpad = {zoom: l.view.zoom, sent: (await page.evaluate(() => window.__sent.splice(0))).filter(m => m.type === 'wheel').length};
  }
  out.views = await page.evaluate(() => window.__views.length);
  await ctx.close();
  return out;
}

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox']});
  const res = {};
  try {
    res.desktop = await run(browser, false);
    res.phone = await run(browser, true);
    res.app = await app(browser);
  } catch (e) {
    res.fatal = String(e && e.stack || e);
  }
  await browser.close();
  console.log('RESULT ' + JSON.stringify(res));
})();
