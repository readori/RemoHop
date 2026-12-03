// The restart banner across sessions, in headless Chromium (Playwright):
// the real index.html, style.css and scripts from PAGE_URL against a
// stand-in gateway answered here (page.route) with two sessions, the first
// of which waits for its host to restart. The banner counts for that one;
// it goes when the user switches to the other session (it kept coming
// back every second over the other one), and comes back, still counting,
// when the user returns. In English and Chinese. Prints "RESULT <json>"
// with the problems found; none is a pass.
'use strict';
const {chromium} = require('playwright');
const sleep = ms => new Promise(r => setTimeout(r, ms));

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox']});
  const out = {problems: [], errors: [], checked: 0};
  const check = (ok, where, what, detail) => {
    out.checked++;
    if (!ok) out.problems.push(where + ': ' + what + (detail !== undefined ? ' (' + JSON.stringify(detail) + ')' : ''));
  };
  try {
    for (const lang of ['en', 'zh']) {
      const where = lang;
      const ctx = await browser.newContext({viewport: {width: 1200, height: 800}, deviceScaleFactor: 1});
      // The gateway counts from when the restart was asked, 30 s before.
      const asked = Date.now() - 30000;
      const conns = () => [
        {key: 'c1', target: '111111111', path: 'lan', auth: 'token', paired: true, state: 'restarting',
          restart_elapsed: Math.floor((Date.now() - asked) / 1000)},
        {key: 'c2', target: '222222222', path: 'lan', auth: 'token', paired: true, state: 'connected'},
      ];
      await ctx.route('**/api/v1/**', async route => {
        const req = route.request();
        const p = new URL(req.url()).pathname.replace(/^\/api\/v1\//, '');
        let body, status = 200;
        if (p === 'session') body = {csrf: 'x', mode: 'loopback', version: 'v0.0.0-test', sid: 'sidsidsidsidsidsid', conns: conns(), saved_peers: true};
        else if (p === 'connections') body = {conns: conns()};
        else if (p === 'peers') body = {peers: []};
        else if (p === 'ticket') body = {ticket: 'tk'};
        else if (p === 'info') {
          const c = new URL(req.url()).searchParams.get('c');
          if (c === 'c1') { status = 503; body = {error: {code: 'restarting', message: 'the host\'s computer is restarting'}}; }
          else body = {info: {hostname: 'two', os: 'linux', display: true}, conn: conns()[1]};
        }
        else body = {};
        await route.fulfill({status, contentType: 'application/json', body: JSON.stringify(body)});
      });
      await ctx.addInitScript(() => {
        try { sessionStorage.setItem('sd.tab', 'desktop'); } catch (e) { /* storage blocked */ }
        window.__wss = [];
        window.WebSocket = class {
          constructor(url) { this.url = url; this.readyState = 1; window.__wss.push(this); }
          send() {} close() { this.readyState = 3; }
          addEventListener() {}
        };
        window.VideoDecoder = class { static async isConfigSupported(c) { return {supported: true, config: c}; } };
      });
      const page = await ctx.newPage();
      page.on('pageerror', e => out.errors.push(where + ': ' + String(e)));
      await page.goto(process.env.PAGE_URL + '?lang=' + lang);
      await page.waitForSelector('#workspace:not([hidden])');
      const look = () => page.evaluate(() => {
        const b = document.getElementById('banner');
        return {cur: window.SD.cur(), banner: b.hidden ? '' : b.textContent, bannerKey: b.hidden ? '' : b.getAttribute('data-i18n'),
          desk: document.getElementById('d-msg').hidden ? '' : document.getElementById('d-msgtext').textContent};
      });
      const sel = async key => { await page.selectOption('#hostsel', key); };
      if ((await look()).cur !== 'c1') await sel('c1');
      await sleep(1300);
      let l = await look();
      check(l.bannerKey === 'sess.restarting', where, 'the restarting session shows the restart banner', l);
      check(/0:3[0-9]/.test(l.banner), where, 'the banner counts from the time the gateway gave', l);
      check(/0:3[0-9]/.test(l.desk), where, 'the stage counts too', l);
      if (lang === 'zh') check(/正在重启/.test(l.banner), where, 'the banner is in Chinese', l);

      // Another session: the count does not follow it there.
      await sel('c2');
      await sleep(2300);
      l = await look();
      check(l.cur === 'c2', where, 'switched to the other session', l);
      check(l.bannerKey !== 'sess.restarting', where, 'the restart banner does not come back over another session', l);

      // Back: the count again, still going.
      await sel('c1');
      await sleep(1300);
      l = await look();
      check(l.bannerKey === 'sess.restarting', where, 'the restart banner is back on return', l);
      check(/0:3[2-9]|0:4[0-9]/.test(l.banner), where, 'it is still counting on return', l);
      check(/d\.restarting|Restarting|正在重启/.test(l.desk), where, 'the stage says restarting on return, not a refused connect', l);
      await ctx.close();
    }
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  console.log('RESULT ' + JSON.stringify(out));
  await browser.close();
})();
