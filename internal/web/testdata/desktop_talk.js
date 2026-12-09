// Drives the Desktop tab's Talk button in headless Chromium (Playwright)
// with Chromium's fake microphone, against the stand-in gateway of
// runDesktopScript: Talk shows only for a host whose hello sets talk and a
// session with input; a click opens the microphone with echo cancellation
// and noise suppression and asks the gateway; once answered, Opus packets
// go as binary 'T' messages; a click off, the host's end, view only, a
// refusal, the session's end and a dropped socket each stop the
// microphone's tracks. Prints "RESULT <json>".
'use strict';
const {chromium} = require('playwright');
const sleep = ms => new Promise(r => setTimeout(r, ms));

function setup() {
  window.VideoDecoder = class {
    constructor(init) { this.init = init; this.state = 'unconfigured'; this.decodeQueueSize = 0; }
    static async isConfigSupported(config) { return {supported: true, config}; }
    configure() { this.state = 'configured'; }
    decode() {}
    close() { this.state = 'closed'; }
    reset() {} flush() { return Promise.resolve(); }
  };
  // Every microphone the page opens, to see that its tracks stop.
  window.__streams = []; window.__asked = [];
  const gum = navigator.mediaDevices.getUserMedia.bind(navigator.mediaDevices);
  navigator.mediaDevices.getUserMedia = async c => {
    window.__asked.push(c);
    const s = await gum(c);
    window.__streams.push(s);
    return s;
  };
}

// opus20: the packet (after 'T') is Opus with 20 ms frames (RFC 6716
// section 3.1: the TOC byte's configuration).
const opus20 = p => p.length >= 2 && p[0] === 84 && [1, 5, 9, 13, 15, 19, 23, 27, 31].includes(p[1] >> 3);

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox', '--use-fake-ui-for-media-stream', '--use-fake-device-for-media-stream', '--autoplay-policy=no-user-gesture-required']});
  const page = await browser.newPage({viewport: {width: 1200, height: 800}});
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  await page.addInitScript(setup);
  const out = {};
  const deliver = m => page.evaluate(m => window.__wss[window.__wss.length - 1].onmessage({data: JSON.stringify(m)}), m);
  const hello = extra => Object.assign({type: 'hello', input: true, codec: 'avc1.42001f', width: 320, height: 240, encoder: 'x'}, extra);
  const look = () => page.evaluate(() => {
    const b = document.getElementById('d-talk'), t = document.getElementById('d-toast');
    return {shown: !b.hidden, pressed: b.getAttribute('aria-pressed') === 'true', text: b.textContent,
      toast: t.hidden ? '' : t.textContent,
      sent: window.__sent.filter(m => m.type === 'talk'),
      live: window.__streams.flatMap(s => s.getTracks()).filter(t => t.readyState === 'live').length,
      mics: window.__streams.length, state: window.remohopDesktop.talk()};
  });
  const bins = () => page.evaluate(() => window.__bin.length);
  // talk starts Talk and waits for the page's request.
  const talk = async () => {
    const n = await page.evaluate(() => window.__sent.filter(m => m.type === 'talk').length);
    await page.click('#d-talk');
    for (let i = 0; i < 100 && await page.evaluate(() => window.__sent.filter(m => m.type === 'talk').length) === n; i++) await sleep(50);
  };
  const answered = async () => { await talk(); await deliver({type: 'talk', on: true}); await sleep(300); };
  try {
    await page.goto(process.env.PAGE_URL);
    await page.evaluate(() => window.SD.tabs.desktop.show('P'));
    for (let i = 0; i < 100 && await page.evaluate(() => window.__wss.length) < 1; i++) await sleep(50);
    await deliver(hello({}));
    await sleep(100);
    out.older = await look();
    await deliver(hello({input: false, talk: true}));
    await sleep(100);
    out.noInput = await look();
    await deliver(hello({talk: true}));
    await sleep(100);
    out.offered = await look();

    // Asked: the microphone is open, nothing goes before the answer.
    await talk();
    await sleep(300);
    out.asking = await look();
    out.asked = await page.evaluate(() => window.__asked[0]);
    out.binBefore = await bins();
    await deliver({type: 'talk', on: true});
    await sleep(1000);
    out.on = await look();
    const packets = await page.evaluate(() => window.__bin);
    out.packets = packets.length;
    out.allOpus = packets.length > 0 && packets.every(opus20);
    out.firstPacket = packets.length ? packets[0].slice(0, 4) : [];
    // Click off: the tracks stop, the gateway is told, the packets stop.
    await page.click('#d-talk');
    await sleep(200);
    out.off = await look();
    const n = await bins();
    await sleep(400);
    out.binAfterOff = (await bins()) - n;

    // The host's end of it.
    await answered();
    await deliver({type: 'talk_end', code: 'off', error: 'switched off'});
    await sleep(200);
    out.hostEnded = await look();
    // A refusal.
    await talk();
    await deliver({type: 'talk', on: false, code: 'no_control', error: 'this session may not control'});
    await sleep(200);
    out.refused = await look();
    // View only.
    await answered();
    await page.click('#d-viewonly');
    await sleep(200);
    out.viewOnly = await look();
    await page.click('#d-viewonly');
    await sleep(100);
    // The owner switched input off: a hello without input.
    await answered();
    await deliver(hello({talk: true, input: false, input_error: 'switched off'}));
    await sleep(200);
    out.inputOff = await look();
    await deliver(hello({talk: true}));
    await sleep(100);
    // The session ends.
    await answered();
    await deliver({type: 'end', code: 'host_disconnected', error: 'the host ended the session'});
    await sleep(200);
    out.ended = await look();
    // The socket drops.
    await page.evaluate(() => window.SD.tabs.desktop.show('Q'));
    for (let i = 0; i < 100 && await page.evaluate(() => window.__wss.length) < 2; i++) await sleep(50);
    await deliver(hello({talk: true}));
    await sleep(100);
    out.otherHost = await look();
    await answered();
    out.beforeDrop = await look();
    await page.evaluate(() => { const w = window.__wss[window.__wss.length - 1]; w.readyState = 3; w.onclose({code: 1006}); });
    await sleep(200);
    out.dropped = await look();
    // A browser without an Opus encoder says so, and opens no microphone.
    await page.evaluate(() => window.SD.tabs.desktop.show('R'));
    for (let i = 0; i < 100 && await page.evaluate(() => window.__wss.length) < 3; i++) await sleep(50);
    await deliver(hello({talk: true}));
    await sleep(100);
    const mics = await page.evaluate(() => window.__streams.length);
    await page.evaluate(() => { window.__encoder = window.AudioEncoder; window.AudioEncoder = undefined; });
    await page.click('#d-talk');
    await sleep(300);
    out.noEncoder = await look();
    out.noEncoderMics = (await page.evaluate(() => window.__streams.length)) - mics;
    await page.evaluate(() => { window.AudioEncoder = window.__encoder; });
    // The phone apps do not offer it.
    await page.evaluate(() => document.documentElement.classList.add('app'));
    await deliver(hello({talk: true}));
    await sleep(100);
    out.inApp = await look();
    await page.evaluate(() => document.documentElement.classList.remove('app'));
    // Nor the desktop app (the console embedded) on Linux, whose web
    // engine cannot give the microphone. This browser's user agent is Linux.
    await page.evaluate(() => document.documentElement.classList.add('embed'));
    await deliver(hello({talk: true}));
    await sleep(100);
    out.embedded = await look();
    // The app on macOS (WKWebView) offers it.
    await page.evaluate(() => Object.defineProperty(navigator, 'userAgent', {configurable: true, get: () => 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko)'}));
    await deliver(hello({talk: true}));
    await sleep(100);
    out.embeddedMac = await look();
    await page.evaluate(() => { delete navigator.userAgent; });
    await page.evaluate(() => document.documentElement.classList.remove('embed'));
    out.zh = await page.evaluate(() => { window.SDI18n.set('zh'); return [window.SDI18n.t('d.talk'), window.SDI18n.t('d.talk.nocontrol')]; });
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  out.errors = errors;
  console.log('RESULT ' + JSON.stringify(out));
  await browser.close();
})();
