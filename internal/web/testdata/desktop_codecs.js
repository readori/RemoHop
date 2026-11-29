// Drives the web console's desktop.js in headless Chromium (Playwright),
// like desktop_js.js, for codecs: what the page says it decodes, an HEVC
// stream it cannot decode after all (headless Chromium has no HEVC
// decoder; WebCodecs is faked to claim one) and the codec fallback, a
// 10-bit stream in Stats and the quality menu's "10-bit colour", and an
// older host that cannot switch codecs. Prints "RESULT <json>".
'use strict';
const {chromium} = require('playwright');
const sleep = ms => new Promise(r => setTimeout(r, ms));

// The hvcC record of internal/svc/desktop/testdata/hevc_main.hevc (98x50).
const hvcC = 'AQFgAAAAkAAAAAAAHvAA/P34+AAADwMgAAEAGEABDAH//wFgAAADAJAAAAMAAAMAHroCQCEAAQAtQgEBAWAAAAMAkAAAAwAAAwAeoDiBBxERlukpMLwFuAgICCAAAAMAIAAAAwPBIgABAAZEAcBxgxI=';

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox']});
  const page = await browser.newPage({viewport: {width: 1200, height: 800}});
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  await page.addInitScript(() => {
    const check = VideoDecoder.isConfigSupported.bind(VideoDecoder);
    VideoDecoder.isConfigSupported = c => /^(hvc1|hev1)\./.test(c.codec) ? Promise.resolve({supported: true, config: c}) : check(c);
  });
  const out = {};
  const ws = () => page.evaluate(() => window.__wss.length);
  async function waitWS(n) {
    for (let i = 0; i < 100 && await ws() < n; i++) await sleep(50);
    if (await ws() < n) throw new Error('no WebSocket ' + n);
  }
  async function until(what, fn) {
    for (let i = 0; i < 200; i++) {
      const v = await page.evaluate(fn);
      if (v) return v;
      await sleep(50);
    }
    throw new Error('timeout waiting for ' + what);
  }
  const deliver = m => page.evaluate(m => window.__wss[window.__wss.length - 1].onmessage({data: JSON.stringify(m)}), m);
  const sent = type => page.evaluate(type => window.__sent.filter(m => m.type === type), type);
  const hevcHello = fallback => Object.assign({type: 'hello', input: true, codec: 'hvc1.1.6.L30.90', codec_config: hvcC, width: 98, height: 50,
                                              encoder: 'libx265', displays: []}, fallback ? {codec_fallback: true} : {});
  try {
    await page.goto(process.env.PAGE_URL);
    await page.evaluate(() => window.SD.tabs.desktop.show('c1'));
    await waitWS(1);
    out.url = await page.evaluate(() => window.__wss[0].url);

    // An HEVC stream this browser only claimed to decode: the page asks
    // the host for another codec; the host agrees.
    await deliver(hevcHello(true));
    out.decodeError = await until('decode_error', () => window.__sent.find(m => m.type === 'decode_error'));
    await deliver({type: 'decode_error', codec: out.decodeError.codec});
    out.toast = await until('the toast', () => !document.getElementById('d-toast').hidden && document.getElementById('d-toast').textContent);

    // A 10-bit AV1 stream from a host that can switch 10-bit off and on.
    await deliver({type: 'hello', input: true, codec: 'av01.0.04M.10', width: 320, height: 240, encoder: 'av1_nvenc', hardware: true,
                   bit_depth: 10, ten_bit_available: true, codec_fallback: true, displays: []});
    await sleep(300);
    await page.click('#d-stats');
    await sleep(700);
    const option = () => page.evaluate(() => {
      const o = document.getElementById('d-tenbit');
      return {text: o.textContent, disabled: o.disabled, quality: document.getElementById('d-quality').value};
    });
    out.hud = await page.evaluate(() => document.getElementById('d-hud').textContent);
    out.optionBefore = await option();
    await page.evaluate(() => { window.__sent.length = 0; });
    await page.selectOption('#d-quality', '720');
    await page.selectOption('#d-quality', 'tenbit');
    out.optionOn = await option();
    out.configs = await sent('config');
    out.stored = await page.evaluate(() => localStorage.getItem('sd.tenbit'));

    // "Compatible capture": only offered by a host whose hello sets
    // capture_mode; it asks for the other capture now and in the next
    // session, and the next hello says which one runs.
    const capture = () => page.evaluate(() => {
      const o = document.getElementById('d-capture');
      return o ? o.textContent : '';
    });
    out.captureNone = await capture();
    await deliver({type: 'hello', input: true, codec: 'av01.0.04M.10', width: 320, height: 240, encoder: 'av1_nvenc', hardware: true,
                   bit_depth: 10, ten_bit_available: true, codec_fallback: true, displays: [], capture_mode: 'auto'});
    await sleep(200);
    out.captureOff = await capture();
    await page.evaluate(() => { window.__sent.length = 0; });
    await page.selectOption('#d-quality', 'capture');
    out.captureConfigs = await sent('config');
    out.captureStored = await page.evaluate(() => localStorage.getItem('sd.capture'));
    out.captureQuality = await page.evaluate(() => document.getElementById('d-quality').value);
    await deliver({type: 'hello', input: true, codec: 'av01.0.04M.10', width: 320, height: 240, encoder: 'av1_nvenc', hardware: true,
                   bit_depth: 10, ten_bit_available: true, codec_fallback: true, displays: [], capture_mode: 'compatible'});
    await sleep(200);
    out.captureOn = await capture();
    // The next session asks for it from the start.
    await page.evaluate(() => { window.SD.tabs.desktop.hide(); window.SD.tabs.desktop.show('c1'); });
    await waitWS(2);
    out.url2 = await page.evaluate(() => window.__wss[1].url);

    // An older host (no codec_fallback): nothing to ask; the page says it
    // cannot decode the stream.
    await page.evaluate(() => { window.__sent.length = 0; });
    await deliver(hevcHello(false));
    out.oldHost = await until('the message', () => {
      const t = document.getElementById('d-msg').textContent;
      return t.startsWith('d.cannot') && t;
    });
    out.oldHostSent = await sent('decode_error');
    out.captureOldHost = await capture();
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  out.errors = errors;
  console.log('RESULT ' + JSON.stringify(out));
  await browser.close();
})();
