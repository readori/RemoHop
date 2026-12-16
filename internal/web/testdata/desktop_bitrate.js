// Drives the web console's desktop.js in headless Chromium (Playwright),
// like desktop_js.js, for the quality menu's "Bitrate": Auto at first,
// a fixed bitrate sent as a config message, Auto sent as -1, the choice
// remembered for the next session and the next page load, an unknown
// remembered value ignored, the bitrate in Stats, and the strings in
// English and Chinese. Prints "RESULT <json>".
'use strict';
const {chromium} = require('playwright');
const sleep = ms => new Promise(r => setTimeout(r, ms));

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox']});
  const page = await browser.newPage({viewport: {width: 1200, height: 800}});
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  const out = {};
  const ws = () => page.evaluate(() => window.__wss.length);
  async function waitWS(n) {
    for (let i = 0; i < 100 && await ws() < n; i++) await sleep(50);
    if (await ws() < n) throw new Error('no WebSocket ' + n);
  }
  const lastURL = () => page.evaluate(() => window.__wss[window.__wss.length - 1].url);
  const deliver = m => page.evaluate(m => window.__wss[window.__wss.length - 1].onmessage({data: JSON.stringify(m)}), m);
  const configs = () => page.evaluate(() => window.__sent.filter(m => m.type === 'config'));
  // The bitrate options' texts (the stub SD.say writes key and variables).
  const options = () => page.evaluate(() => [...document.getElementById('d-bitrate').children].map(o => o.textContent));
  const quality = () => page.evaluate(() => document.getElementById('d-quality').value);
  const stored = () => page.evaluate(() => localStorage.getItem('sd.bitrate'));
  const hud = () => page.evaluate(() => document.getElementById('d-hud').textContent);
  const hello = {type: 'hello', input: true, codec: 'avc1.42e01e', width: 320, height: 240, encoder: 'libx264', bitrate: 5000000, displays: []};
  try {
    await page.goto(process.env.PAGE_URL);
    await page.evaluate(() => localStorage.clear());
    await page.reload();
    await page.evaluate(() => window.SD.tabs.desktop.show('c1'));
    await waitWS(1);
    out.url = await lastURL();
    out.optionsAuto = await options();
    await deliver(hello);
    await sleep(200);
    await page.click('#d-stats');
    await sleep(700);
    out.hudAuto = await hud();

    // A fixed bitrate keeps the size limit chosen before it.
    await page.selectOption('#d-quality', '720');
    await page.evaluate(() => { window.__sent.length = 0; });
    await page.selectOption('#d-quality', 'br:8000000');
    out.fixed = {configs: await configs(), quality: await quality(), stored: await stored(), options: await options()};
    await sleep(700);
    out.hudFixed = await hud();

    // Auto again: -1 tells the host to pick the bitrate itself.
    await page.evaluate(() => { window.__sent.length = 0; });
    await page.selectOption('#d-quality', 'br:0');
    out.auto = {configs: await configs(), quality: await quality(), stored: await stored(), options: await options()};

    // The next session asks for the chosen bitrate from the start.
    await page.selectOption('#d-quality', 'br:16000000');
    await page.evaluate(() => { window.SD.tabs.desktop.hide(); window.SD.tabs.desktop.show('c1'); });
    await waitWS(2);
    out.url2 = await lastURL();

    // So does the next page load; a remembered value the menu does not
    // offer is ignored.
    await page.evaluate(() => localStorage.setItem('sd.bitrate', '4000000'));
    await page.reload();
    await page.evaluate(() => window.SD.tabs.desktop.show('c1'));
    await waitWS(1);
    out.url3 = await lastURL();
    out.options3 = await options();
    await page.evaluate(() => localStorage.setItem('sd.bitrate', '12345'));
    await page.reload();
    await page.evaluate(() => window.SD.tabs.desktop.show('c1'));
    await waitWS(1);
    out.url4 = await lastURL();

    // The real strings, in English and Chinese.
    out.strings = await page.evaluate(() => {
      const I = window.SDI18n, g = document.getElementById('d-bitrate');
      const r = {enLabel: g.label, enAuto: I.t('d.q.br.chosen', {s: {k: 'd.q.br.auto'}}), enHUD: I.t('d.hud.br.fixed', {n: 8})};
      I.set('zh', {persist: false});
      return Object.assign(r, {zhLabel: g.label, zhAuto: I.t('d.q.br.chosen', {s: {k: 'd.q.br.auto'}}), zhMbps: I.t('d.q.br.mbps', {n: 8}),
                               zhHUD: I.t('d.hud.br.auto', {n: 8})});
    });
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  out.errors = errors;
  console.log('RESULT ' + JSON.stringify(out));
  await browser.close();
})();
