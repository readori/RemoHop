// Drives the Desktop tab in a narrow window (420 px) in headless Chromium
// (Playwright): with the transfer box open over the picture, showing a
// refusal, the picture's size must settle. A box that made the stage
// scroll used to fit the picture smaller, which removed the scrollbar,
// which fitted it larger again, many times a second. Prints
// "RESULT <json>".
'use strict';
const {chromium} = require('playwright');
const sleep = ms => new Promise(r => setTimeout(r, ms));

function fakeDecoder() {
  const c = new OffscreenCanvas(1920, 1080), g = c.getContext('2d');
  g.fillStyle = '#f00'; g.fillRect(0, 0, 1920, 1080);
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
  // Classic scrollbars, which take room as on a desktop with a mouse:
  // headless Chromium hides them unless asked not to.
  const browser = await chromium.launch({args: ['--no-sandbox'], ignoreDefaultArgs: ['--hide-scrollbars']});
  const page = await (await browser.newContext({viewport: {width: 420, height: 330}})).newPage();
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  await page.addInitScript(fakeDecoder);
  const out = {};
  try {
    await page.goto(process.env.PAGE_URL);
    await page.evaluate(() => {
      const SD = window.SD;
      SD.fmtSize = n => n + ' B';
      SD.errVar = e => (e && e.message) || String(e);
      SD.api = async (method, path) => {
        if (path === 'files/dest') throw Object.assign(new Error('the host\'s owner did not allow this session fs (feature "file"); ask for it with the access request'), {code: 'host_refused'});
        return {json: async () => ({})};
      };
      SD.json = async (m, p, b, q) => (await SD.api(m, p, b, q)).json();
      SD.tabs.desktop.show('P');
    });
    for (let i = 0; i < 100 && await page.evaluate(() => window.__wss.length) < 1; i++) await sleep(50);
    await page.evaluate(() => window.__wss[0].onmessage({data: JSON.stringify({type: 'hello', input: true, codec: 'avc1.42001f', width: 1920, height: 1080, encoder: 'x'})}));
    await sleep(300);
    await page.evaluate(() => {
      const ev = new Event('drop', {bubbles: true, cancelable: true});
      Object.defineProperty(ev, 'dataTransfer', {value: {types: ['Files'], items: [], files: [new File(['x'], 'x.txt')]}});
      document.getElementById('d-canvas').dispatchEvent(ev);
    });
    await sleep(500);
    out.open = await page.evaluate(() => !document.getElementById('d-xfer').hidden && document.querySelectorAll('#d-xferact button').length);
    // A box taller than the stage, as the owner's Mac had it (WebKit gave
    // it 268 px in a 219 px stage): it must not make the stage scroll.
    await page.addStyleTag({content: '#d-xfer { max-height: none !important; height: 260px; top: 10px; bottom: auto; }'});
    await sleep(100);
    out.changes = await page.evaluate(async () => {
      const c = document.getElementById('d-canvas');
      let n = 0;
      const mo = new MutationObserver(ms => { n += ms.length; });
      mo.observe(c, {attributes: true, attributeFilter: ['width', 'height', 'style']});
      await new Promise(r => setTimeout(r, 1500));
      mo.disconnect();
      const st = document.getElementById('d-stage');
      return {n, scrollH: st.scrollHeight, clientH: st.clientHeight, scrollW: st.scrollWidth, clientW: st.clientWidth,
        offsetW: st.offsetWidth, offsetH: st.offsetHeight};
    });
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  out.errors = errors;
  console.log('RESULT ' + JSON.stringify(out));
  await browser.close();
})();
