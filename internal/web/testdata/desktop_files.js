// Drives the Desktop tab's files (desktop.js "Files", xfer.js) in headless
// Chromium (Playwright), against the stand-in gateway of runDesktopScript
// and a stub of the page's API calls: a drop with a folder goes to the
// host's Downloads (files/dest) with the folders made first and a taken
// folder name avoided; Ctrl+V with files copied here uploads them to a
// staging folder and puts them on the host's clipboard, and the key never
// reaches the host, while Ctrl+V with text goes to the host as before; a
// session without the file feature says so and can ask for it; a
// view-only session sends nothing; files copied on the host are offered,
// downloaded only when asked. Prints "RESULT <json>".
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
  const page = await (await browser.newContext({viewport: {width: 1000, height: 700}})).newPage();
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  await page.addInitScript(fakeDecoder);
  const uploads = [];
  await page.route('**/api/files/upload**', route => {
    const u = new URL(route.request().url());
    const dir = u.searchParams.get('dir'), name = u.searchParams.get('name');
    uploads.push({dir, name, size: (route.request().postDataBuffer() || []).length});
    route.fulfill({status: 200, contentType: 'application/json', body: JSON.stringify({name, path: dir + '/' + name, size: 1, renamed: false})});
  });
  const out = {};
  const nws = () => page.evaluate(() => window.__wss.length);
  async function waitWS(n) {
    for (let i = 0; i < 100 && await nws() < n; i++) await sleep(50);
    if (await nws() < n) throw new Error('no WebSocket ' + n);
  }
  const deliver = m => page.evaluate(m => window.__wss[window.__wss.length - 1].onmessage({data: JSON.stringify(m)}), m);
  const hello = {type: 'hello', input: true, codec: 'avc1.42001f', width: 320, height: 240, encoder: 'x', displays: [{width: 320, height: 240}]};
  const panel = () => page.evaluate(() => {
    const $ = id => document.getElementById(id);
    return {shown: !$('d-xfer').hidden, title: $('d-xfertitle').textContent, msg: $('d-xfermsg').textContent,
      rows: [...$('d-xferlist').children].map(li => li.textContent), buttons: [...$('d-xferact').children].map(b => b.textContent)};
  });
  async function settle(cond) {
    for (let i = 0; i < 100; i++) { if (await cond()) return; await sleep(50); }
  }
  try {
    await page.goto(process.env.PAGE_URL);
    await page.evaluate(() => {
      window.__api = []; window.__opened = []; window.__clicks = [];
      window.__answers = {}; // path -> error to throw (once)
      const SD = window.SD;
      SD.url = (p, q) => new URL('/api/' + p + '?' + new URLSearchParams(q), location.href);
      SD.headers = () => ({});
      SD.fmtSize = n => n + ' B';
      SD.ticket = async () => 'tk' + window.__api.length;
      SD.openFiles = p => window.__opened.push(p);
      SD.errVar = e => (e && e.message) || String(e);
      SD.api = async (method, path, body, params) => {
        window.__api.push({method, path, body, params});
        const q = window.__answers[path + (body && body.path ? ':' + body.path : '')] || window.__answers[path];
        if (q && q.length) { const er = q.shift(); throw Object.assign(new Error(er.message), er); }
        const res = {
          'files/dest': {dir: '/home/u/Downloads', sep: '/'},
          'files/clip/stage': {dir: '/tmp/remohop-paste/p1', sep: '/'},
        }[path] || {ok: true};
        return {json: async () => res};
      };
      SD.json = async (m, p, b, q) => (await SD.api(m, p, b, q)).json();
      HTMLAnchorElement.prototype.click = function () { window.__clicks.push(this.href); };
    });
    await page.evaluate(() => window.SD.tabs.desktop.show('P'));
    await waitWS(1);
    await deliver(hello);
    await sleep(200);
    out.asked = await page.evaluate(() => window.__sent.filter(m => m.type === 'host_files'));

    // Dragging over the picture: a dragleave at every child the pointer
    // crosses, with relatedTarget null as in WebKit, must not make the
    // hint flicker; leaving the page hides it shortly after.
    out.drag = await page.evaluate(async () => {
      const hint = document.getElementById('d-drop'), canvas = document.getElementById('d-canvas');
      const dt = () => ({types: ['Files'], items: [], files: [], dropEffect: ''});
      const fire = (el, type) => {
        const ev = new Event(type, {bubbles: true, cancelable: true});
        Object.defineProperty(ev, 'dataTransfer', {value: dt()});
        Object.defineProperty(ev, 'relatedTarget', {value: null});
        el.dispatchEvent(ev);
      };
      let toggles = 0;
      const mo = new MutationObserver(() => toggles++);
      mo.observe(hint, {attributes: true, attributeFilter: ['hidden']});
      fire(canvas, 'dragenter'); fire(canvas, 'dragover');
      const shown = !hint.hidden;
      for (let i = 0; i < 10; i++) {
        fire(canvas, 'dragleave'); fire(canvas, 'dragenter');
        await new Promise(r => setTimeout(r, 50));
        fire(canvas, 'dragover');
      }
      await new Promise(r => setTimeout(r, 0));
      const during = toggles, stillShown = !hint.hidden;
      fire(canvas, 'dragleave');
      await new Promise(r => setTimeout(r, 250));
      mo.disconnect();
      return {shown, toggles: during, stillShown, goneAfterLeave: hint.hidden};
    });

    // A drop: a file and a folder (photos/a.jpg, photos/raw/b.raw), where
    // "photos" is taken in Downloads.
    await page.evaluate(() => {
      window.__answers['files/mkdir:/home/u/Downloads/photos'] = [{code: 'exists', message: 'exists'}];
      const file = (name, text) => new File([text], name);
      const fe = f => ({isFile: true, isDirectory: false, name: f.name, file: ok => ok(f)});
      const de = (name, kids) => ({isFile: false, isDirectory: true, name, createReader() { let done = false; return {readEntries(ok) { const r = done ? [] : kids; done = true; setTimeout(() => ok(r), 0); }}; }});
      const tree = [fe(file('notes.txt', 'hello')), de('photos', [fe(file('a.jpg', 'jpeg!')), de('raw', [fe(file('b.raw', 'rawdata'))])])];
      const dt = {types: ['Files'], items: tree.map(t => ({kind: 'file', webkitGetAsEntry: () => t})), files: []};
      const canvas = document.getElementById('d-canvas');
      for (const type of ['dragenter', 'dragover']) {
        const ev = new Event(type, {bubbles: true, cancelable: true});
        Object.defineProperty(ev, 'dataTransfer', {value: Object.assign({dropEffect: ''}, dt)});
        canvas.dispatchEvent(ev);
      }
      window.__hint = !document.getElementById('d-drop').hidden;
      const ev = new Event('drop', {bubbles: true, cancelable: true});
      Object.defineProperty(ev, 'dataTransfer', {value: dt});
      canvas.dispatchEvent(ev);
      window.__dropPrevented = ev.defaultPrevented;
      window.__hintAfter = !document.getElementById('d-drop').hidden;
    });
    await settle(async () => (await panel()).buttons.length > 0);
    out.drop = Object.assign(await panel(), await page.evaluate(() => ({hint: window.__hint, hintAfter: window.__hintAfter, prevented: window.__dropPrevented,
      api: window.__api.map(a => a.path + (a.body && a.body.path ? ' ' + a.body.path : ''))})));
    out.dropUploads = uploads.splice(0);
    await page.click('#d-xferact button');
    out.opened = await page.evaluate(() => window.__opened.slice());

    // Ctrl+V with files copied on this computer (the paste event's
    // clipboardData is the test's): uploaded, put on the clipboard, and
    // V never reaches the host.
    await page.evaluate(() => {
      window.__api.length = 0; window.__sent.length = 0;
      window.__pasteFiles = [new File(['a'], 'one.txt'), new File(['bb'], 'two.txt')];
      document.addEventListener('paste', e => {
        if (!window.__pasteFiles) return;
        const files = window.__pasteFiles;
        Object.defineProperty(e, 'clipboardData', {value: {items: files.map(f => ({kind: 'file', getAsFile: () => f})), files}});
      }, true);
    });
    await page.focus('#d-canvas');
    await page.keyboard.down('Control'); await page.keyboard.press('KeyV'); await page.keyboard.up('Control');
    await settle(async () => /d\.x\.pasted/.test((await panel()).msg));
    out.paste = Object.assign(await panel(), await page.evaluate(() => ({
      keys: window.__sent.filter(m => m.type === 'key').map(m => m.code + (m.down ? '+' : '-')),
      api: window.__api.map(a => ({path: a.path, paths: a.body && a.body.paths}))})));
    out.pasteUploads = uploads.splice(0);

    // Ctrl+V with text: the key goes to the host, nothing is sent.
    await page.evaluate(() => { window.__pasteFiles = null; window.__api.length = 0; window.__sent.length = 0; });
    await page.focus('#d-canvas');
    await page.keyboard.down('Control'); await page.keyboard.press('KeyV'); await page.keyboard.up('Control');
    await sleep(200);
    out.textPaste = await page.evaluate(() => ({keys: window.__sent.filter(m => m.type === 'key').map(m => m.code + (m.down ? '+' : '-')),
      api: window.__api.length}));

    // The file feature switched off on the host: said so, and nothing to
    // ask for (asking cannot switch it back on).
    const dropX = () => page.evaluate(() => {
      const dt = {types: ['Files'], items: [], files: [new File(['x'], 'x.txt')]};
      const ev = new Event('drop', {bubbles: true, cancelable: true});
      Object.defineProperty(ev, 'dataTransfer', {value: dt});
      document.getElementById('d-canvas').dispatchEvent(ev);
    });
    await page.evaluate(() => {
      window.__api.length = 0;
      window.__answers['files/dest'] = [{code: 'feature_off', message: 'the host does not allow fs (feature "file" is switched off; its owner can allow it with `remohop config feature file on`)'}];
    });
    await dropX();
    await settle(async () => /off\.file/.test((await panel()).msg));
    out.featureOff = await panel();

    // Files not given to this session: said so, with Request file access.
    await page.evaluate(() => {
      window.__api.length = 0;
      window.__answers['files/dest'] = [{code: 'host_refused', message: 'the host\'s owner did not allow this session fs (feature "file"); ask for it with the access request'}];
    });
    await dropX();
    await settle(async () => (await panel()).buttons.length > 0);
    out.off = await panel();
    await page.click('#d-xferact button');
    await settle(async () => /d\.x\.allowed/.test((await panel()).msg));
    out.offAsked = Object.assign(await panel(), await page.evaluate(() => ({api: window.__api.map(a => ({path: a.path, body: a.body}))})));
    out.offUploads = uploads.splice(0);

    // View only: nothing goes.
    await page.evaluate(() => { window.__api.length = 0; });
    await page.click('#d-viewonly');
    await page.evaluate(() => {
      const ev = new Event('drop', {bubbles: true, cancelable: true});
      Object.defineProperty(ev, 'dataTransfer', {value: {types: ['Files'], items: [], files: [new File(['x'], 'x.txt')]}});
      document.getElementById('d-canvas').dispatchEvent(ev);
    });
    await sleep(200);
    out.viewOnly = await page.evaluate(() => ({toast: document.getElementById('d-toast').textContent, api: window.__api.length}));
    await page.click('#d-viewonly');

    // Files copied on the host.
    await page.evaluate(() => { window.__api.length = 0; });
    await deliver({type: 'host_files', files: [{name: 'a.pdf', path: '/h/a.pdf', size: 10}, {name: 'b <i>.txt', path: '/h/b <i>.txt', size: 20}, {name: 'dir', path: '/h/dir', dir: true}]});
    out.offer = await page.evaluate(() => ({button: !document.getElementById('d-hostfiles').hidden, text: document.getElementById('d-hostfiles').textContent,
      panel: !document.getElementById('d-hf').hidden, clicks: window.__clicks.length}));
    await page.click('#d-hostfiles');
    out.offerOpen = await page.evaluate(() => ({panel: !document.getElementById('d-hf').hidden,
      rows: [...document.querySelectorAll('#d-hflist li')].map(li => li.textContent), italic: document.querySelectorAll('#d-hflist i').length,
      all: !document.getElementById('d-hfall').hidden}));
    await page.click('#d-hfall');
    await settle(async () => (await page.evaluate(() => window.__clicks.length)) >= 2);
    await sleep(400);
    out.downloads = await page.evaluate(() => window.__clicks.map(h => { const u = new URL(h); return u.pathname + ' ' + u.searchParams.get('path') + ' ' + u.searchParams.get('c'); }));
    await page.click('#d-hflist li:last-child button');
    out.openedDir = await page.evaluate(() => window.__opened.slice(-1)[0]);
    await deliver({type: 'host_files', files: []});
    out.offerGone = await page.evaluate(() => ({button: !document.getElementById('d-hostfiles').hidden, panel: !document.getElementById('d-hf').hidden}));
    await deliver({type: 'host_files', files: [{name: 'c', path: '/h/c', size: 1}]});
    await deliver({type: 'host_files', error: 'switched off', code: 'feature_off'});
    out.offerOff = await page.evaluate(() => !document.getElementById('d-hostfiles').hidden);

    // Hidden: the gateway stops watching.
    await page.evaluate(() => { window.__sent.length = 0; window.SD.tabs.desktop.hide(); });
    out.hidden = await page.evaluate(() => ({button: !document.getElementById('d-hostfiles').hidden, panel: !document.getElementById('d-xfer').hidden}));
    // A feature switched off on the host, in the page's words (the
    // clipboard tab and the Files tab show these through SD.refusal): no
    // host English on a Chinese page.
    out.offWords = await page.evaluate(() => {
      const I = window.SDI18n, res = {};
      const msg = f => 'the host does not allow ' + f + ' (feature "' + f + '" is switched off; its owner can allow it with `remohop config feature ' + f + ' on`)';
      for (const l of ['en', 'zh']) {
        I.set(l, {persist: false});
        res[l] = {};
        for (const f of ['clip', 'file', 'shell', 'usb']) { const v = I.known(msg(f)); res[l][f] = v ? I.t(v.k, v.v) : null; }
      }
      I.set('en', {persist: false});
      return res;
    });
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  out.errors = errors;
  console.log('RESULT ' + JSON.stringify(out));
  await browser.close();
})();
