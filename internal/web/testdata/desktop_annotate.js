// Drives the Desktop tab's drawing tools in headless Chromium (Playwright),
// against the stand-in gateway of runDesktopScript: Draw shows only for a
// host whose hello sets annotate and a session with input; in draw mode a
// drag draws on the page's own canvas and goes to the host as an annotate
// stroke (fractions of the screen, the last piece final) instead of
// input; the tool bar works from the keyboard; Undo and Clear are sent;
// a refusal is said; view only takes draw mode away.
// Prints "RESULT <json>".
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

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox']});
  const page = await browser.newPage({viewport: {width: 1200, height: 800}});
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  await page.addInitScript(fakeDecoder);
  const out = {};
  const deliver = m => page.evaluate(m => window.__wss[window.__wss.length - 1].onmessage({data: JSON.stringify(m)}), m);
  const hello = extra => Object.assign({type: 'hello', input: true, codec: 'avc1.42001f', width: 320, height: 240, screen_width: 1920, screen_height: 1080, encoder: 'x'}, extra);
  const look = () => page.evaluate(() => {
    const b = document.getElementById('d-draw'), bar = document.getElementById('d-annbar'), t = document.getElementById('d-toast');
    const c = document.getElementById('d-anncanvas');
    let inked = 0;
    if (!c.hidden && c.width > 1) {
      const d = c.getContext('2d').getImageData(0, 0, c.width, c.height).data;
      for (let i = 3; i < d.length; i += 4) if (d[i]) inked++;
    }
    return {shown: !b.hidden, pressed: b.getAttribute('aria-pressed') === 'true', bar: !bar.hidden,
      barLabel: bar.getAttribute('aria-label'), canvas: !c.hidden, inked,
      toast: t.hidden ? '' : t.textContent,
      tools: [...bar.querySelectorAll('[data-tool]')].filter(x => x.getAttribute('aria-pressed') === 'true').map(x => x.dataset.tool),
      focus: document.activeElement && (document.activeElement.dataset.tool || document.activeElement.id),
      sent: window.__sent.filter(m => m.type === 'annotate'),
      input: window.__sent.filter(m => m.type === 'move' || m.type === 'button').length};
  });
  try {
    await page.goto(process.env.PAGE_URL);
    await page.evaluate(() => window.SD.tabs.desktop.show('P'));
    for (let i = 0; i < 100 && await page.evaluate(() => window.__wss.length) < 1; i++) await sleep(50);
    await deliver(hello({}));
    await sleep(100);
    out.older = await look();
    await deliver(hello({annotate: true}));
    await sleep(100);
    out.offered = await look();
    // Draw mode from the keyboard.
    await page.focus('#d-draw');
    await page.keyboard.press('Enter');
    await sleep(50);
    out.on = await look();
    // The tool bar: Tab reaches it, the arrow keys move along it.
    await page.focus('#d-annbar [data-tool="pen"]');
    await page.keyboard.press('ArrowRight');
    await page.keyboard.press('Enter');
    out.arrow = await look();
    // A drag over the picture draws an arrow.
    const r = await page.evaluate(() => { const b = document.getElementById('d-canvas').getBoundingClientRect(); return {x: b.left, y: b.top, w: b.width, h: b.height}; });
    await page.evaluate(() => { window.__sent.length = 0; });
    await page.mouse.move(r.x + r.w * 0.2, r.y + r.h * 0.5);
    await page.mouse.down();
    for (let i = 1; i <= 30; i++) { await page.mouse.move(r.x + r.w * (0.2 + i * 0.02), r.y + r.h * 0.5); }
    out.drawing = await look();
    await page.mouse.up();
    await sleep(100);
    out.drawn = await look();
    // The page's copy fades once the host's should be in the picture.
    await sleep(1200);
    out.faded = await look();
    // Undo, Clear; a refusal.
    await page.click('#d-annundo');
    await page.click('#d-annclear');
    out.undoClear = (await look()).sent.slice(-2);
    await deliver({type: 'annotate', op: 'stroke', id: 1, error: 'desktop: host: annotate: at most 200 strokes can be drawn at once'});
    await sleep(50);
    out.refused = await look();
    // Esc in the tool bar leaves draw mode.
    await page.focus('#d-annundo');
    await page.keyboard.press('Escape');
    out.escaped = await look();
    // View only: no Draw.
    await page.click('#d-draw');
    await page.click('#d-viewonly');
    await sleep(100);
    out.viewOnly = await look();
    out.zh = await page.evaluate(() => { const l = window.SDI18n.lang(); window.SDI18n.set('zh'); const s = [window.SDI18n.t('d.ann'), window.SDI18n.t('d.ann.tools')]; window.SDI18n.set(l); return s; });
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  out.errors = errors;
  console.log('RESULT ' + JSON.stringify(out));
  await browser.close();
})();
