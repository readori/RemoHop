// Drives the Desktop tab's "Restart this computer…" item in headless
// Chromium (Playwright), against the stand-in gateway of runDesktopScript:
// it shows only for a session that may control the host, asks the host
// first, warns in the confirmation when the host will not come back by
// itself, sends the restart only once confirmed, and then shows the
// waiting state with a count that goes up until the session is back.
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
  const page = await browser.newPage({viewport: {width: 1400, height: 800}});
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  await page.addInitScript(fakeDecoder);
  const out = {};
  const deliver = m => page.evaluate(m => window.__wss[window.__wss.length - 1].onmessage({data: JSON.stringify(m)}), m);
  const hello = extra => Object.assign({type: 'hello', input: true, codec: 'avc1.42001f', width: 320, height: 240, encoder: 'x'}, extra);
  const look = () => page.evaluate(() => {
    const b = document.getElementById('d-restart'), t = document.getElementById('d-toast'), m = document.getElementById('d-msg');
    return {shown: !b.hidden, disabled: b.disabled, text: b.textContent,
      toast: t.hidden ? '' : t.textContent, msg: m.hidden ? '' : document.getElementById('d-msgtext').textContent,
      asked: window.__asked || null, api: window.__api.slice()};
  });
  // click presses the item and waits for the page to be done with it.
  const click = async () => {
    await page.click('#d-restart');
    for (let i = 0; i < 50 && await page.evaluate(() => document.getElementById('d-restart').disabled); i++) await sleep(20);
  };
  try {
    await page.goto(process.env.PAGE_URL);
    await page.evaluate(() => {
      window.__api = []; window.__info = {supported: true, unattended: false, relogin: true}; window.__answer = false;
      window.SD.json = async (method, path, body, params) => {
        window.__api.push({method, path, body: body || null, params: params || null});
        if (method === 'GET') return window.__info;
        return {ok: true, supported: true, delay_ms: 5000};
      };
      window.SD.confirm = async (title, message, ok, opts) => {
        window.__asked = {title, message, ok, destructive: !!(opts && opts.destructive)};
        return window.__answer;
      };
    });
    await page.evaluate(() => window.SD.tabs.desktop.show('P'));
    for (let i = 0; i < 100 && await page.evaluate(() => window.__wss.length) < 1; i++) await sleep(50);
    out.beforeHello = await look();
    await deliver(hello({}));
    await sleep(100);
    out.offered = await look();
    // A host with input off for this session: not offered.
    await deliver(hello({input: false, input_error: 'switched off'}));
    await sleep(100);
    out.noInput = await look();
    await deliver(hello({}));
    await sleep(100);
    // View only: not offered either.
    await page.click('#d-viewonly');
    await sleep(100);
    out.viewOnly = await look();
    await page.click('#d-viewonly');
    for (let i = 0; i < 100 && await page.evaluate(() => window.__wss.length) < 2; i++) await sleep(50);
    await deliver(hello({}));
    await sleep(100);

    // A host under a user account: the dialog warns; the user cancels.
    await click();
    out.appCancelled = await look();
    // A host that runs as a service: no warning; confirmed this time.
    await page.evaluate(() => { window.__info = {supported: true, unattended: true, relogin: true}; window.__answer = true; window.__api = []; window.__asked = null; });
    await click();
    out.confirmed = await look();
    await sleep(1300);
    out.counting = await look();
    // The session's state tells how long it has been (a reload, say).
    await page.evaluate(() => window.SD.tabs.desktop.restarting('P', 65));
    out.resumed = await look();
    // Back: the tab opens the desktop again and the count stops.
    await page.evaluate(() => window.SD.tabs.desktop.show('P'));
    for (let i = 0; i < 100 && await page.evaluate(() => window.__wss.length) < 4; i++) await sleep(50);
    await deliver(hello({}));
    await sleep(1200);
    out.back = await look();
    // A locked Windows host whose session used its temporary password: the
    // dialog says applications close without saving and that the new
    // password will be needed; the request carries the consent to force.
    await page.evaluate(() => window.SD.tabs.desktop.show('P'));
    for (let i = 0; i < 100 && await page.evaluate(() => window.__wss.length) < 5; i++) await sleep(50);
    await deliver(hello({}));
    await sleep(100);
    await page.evaluate(() => { window.__info = {supported: true, unattended: true, force: true, relogin: false}; window.__answer = true; window.__api = []; window.__asked = null; });
    await click();
    out.forced = await look();
    await page.evaluate(() => window.SD.tabs.desktop.show('P'));
    for (let i = 0; i < 100 && await page.evaluate(() => window.__wss.length) < 6; i++) await sleep(50);
    await deliver(hello({}));
    await sleep(100);
    // A host that may not restart: the page's words, no dialog.
    await page.evaluate(() => { window.__info = {supported: false, unattended: false, code: 'restart_not_permitted', message: 'polkit says no'}; window.__api = []; window.__asked = null; });
    await click();
    out.notPermitted = await look();
    out.zh = await page.evaluate(() => {
      const I = window.SDI18n, l = I.lang();
      I.set('zh');
      const s = {item: I.t('d.restart'), app: I.t('d.restart.msg.app'), waiting: I.t('d.restarting', {t: '1:05'}),
        notPermitted: I.t('err.restart_not_permitted'), timeout: I.t('err.restart_timeout'), timeoutAttended: I.t('err.restart_timeout_attended'),
        polkit: I.t('err.restart_not_permitted_polkit'), automation: I.t('err.restart_not_permitted_automation'),
        privilege: I.t('err.restart_not_permitted_privilege'), force: I.t('d.restart.msg.force'), newpw: I.t('d.restart.msg.newpw'),
        noRelogin: I.t('err.restart_no_relogin')};
      I.set(l);
      return s;
    });
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  out.errors = errors;
  console.log('RESULT ' + JSON.stringify(out));
  await browser.close();
})();
