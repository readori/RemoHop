// Drives the Desktop tab's Privacy button in headless Chromium (Playwright),
// against the stand-in gateway of runDesktopScript: it shows only for a
// host whose hello sets privacy and a session with input, sends the switch,
// follows the answer and the hello's privacy_on, stays while it is on even
// in view only (to switch it off), and says why when the host refuses.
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
  const hello = extra => Object.assign({type: 'hello', input: true, codec: 'avc1.42001f', width: 320, height: 240, encoder: 'x'}, extra);
  const look = () => page.evaluate(() => {
    const b = document.getElementById('d-privacy'), t = document.getElementById('d-toast');
    return {shown: !b.hidden, pressed: b.getAttribute('aria-pressed') === 'true', disabled: b.disabled, text: b.textContent,
      toast: t.hidden ? '' : t.textContent,
      sent: window.__sent.filter(m => m.type === 'privacy')};
  });
  try {
    await page.goto(process.env.PAGE_URL);
    await page.evaluate(() => window.SD.tabs.desktop.show('P'));
    for (let i = 0; i < 100 && await page.evaluate(() => window.__wss.length) < 1; i++) await sleep(50);
    await deliver(hello({}));
    await sleep(100);
    out.older = await look();
    await deliver(hello({privacy: true}));
    await sleep(100);
    out.offered = await look();
    await page.click('#d-privacy');
    out.asking = await look();
    await deliver({type: 'privacy', on: true});
    await sleep(100);
    out.on = await look();
    // View only: the switch stays, to take the cover down.
    await page.click('#d-viewonly');
    await sleep(100);
    out.viewOnlyOn = await look();
    await page.click('#d-privacy');
    await deliver({type: 'privacy', on: false});
    await sleep(100);
    out.viewOnlyOff = await look();
    await page.click('#d-viewonly');
    await sleep(100);
    // A hello says the cover is up (a restart of the stream).
    await deliver(hello({privacy: true, privacy_on: true}));
    await sleep(100);
    out.fromHello = await look();
    // The host refuses.
    await deliver(hello({privacy: true}));
    await page.click('#d-privacy');
    await deliver({type: 'privacy', on: true, error: 'cannot hide the cover'});
    await sleep(100);
    out.refused = await look();
    // The host's session locked: privacy mode ended, and the page says why.
    await deliver(hello({privacy: true, privacy_on: true}));
    await sleep(100);
    await deliver(hello({privacy: true, privacy_ended: 'locked'}));
    await sleep(100);
    out.locked = await look();
    // The owner switched input off: the host dropped privacy mode.
    await deliver(hello({privacy: false, input: false, input_error: 'switched off'}));
    await sleep(100);
    out.noInput = await look();
    // Ended by the host in a stats message (sent at once, not waiting
    // for a key frame): off, with the reason.
    await deliver(hello({privacy: true, privacy_on: true}));
    await sleep(100);
    await deliver({type: 'stats', host: {fps: 0, privacy_ended: 'secure'}, rtt_ms: 1});
    await sleep(100);
    out.endedByStats = await look();
    // Refused while locked or on a secure screen: the page's own words.
    await deliver(hello({privacy: true}));
    await page.click('#d-privacy');
    await deliver({type: 'privacy', on: true, error: "desktop: host: the host's screen is locked; privacy mode can be switched on once it is unlocked"});
    await sleep(100);
    out.refusedLocked = await look();
    await page.click('#d-privacy');
    await deliver({type: 'privacy', on: true, error: 'desktop: host: the host shows a secure screen (sign-in, Ctrl+Alt+Del, UAC); privacy mode can be switched on once its desktop is back'});
    await sleep(100);
    out.refusedSecure = await look();
    out.refusedZh = await page.evaluate(() => { const l = window.SDI18n.lang(); window.SDI18n.set('zh'); const s = [window.SDI18n.t('d.privacy.refused.locked'), window.SDI18n.t('d.privacy.refused.secure')]; window.SDI18n.set(l); return s; });
    // Windows' secure screen pauses the picture: the page's own words.
    await deliver({type: 'stats', host: {paused: 'Windows is showing a secure screen (a UAC prompt, the lock or sign-in screen, or Ctrl+Alt+Del), which only the RemoHop service with unattended access can capture; the picture comes back when it closes'}});
    await sleep(100);
    out.paused = await page.evaluate(() => { const p = document.getElementById('d-paused'); return p.hidden ? '' : p.textContent; });
    await deliver({type: 'stats', host: {paused: 'something else'}});
    await sleep(100);
    out.pausedOther = await page.evaluate(() => document.getElementById('d-paused').textContent);
    out.pausedZh = await page.evaluate(() => { window.SDI18n.set('zh'); return window.SDI18n.t('d.paused.secure'); });
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  out.errors = errors;
  console.log('RESULT ' + JSON.stringify(out));
  await browser.close();
})();
