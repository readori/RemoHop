// A host session that the host ends, in headless Chromium (Playwright):
// the real index.html, style.css and scripts from PAGE_URL, with the phone
// apps' remohop-mobile.js (MOBILE_JS) injected as they inject it, against a
// stand-in gateway answered here (page.route) whose one session the test
// turns "failed" as the gateway does when someone at the host ends it.
// In English and Chinese it checks that the end is said in the page's
// words only (no gateway English in Chinese, no "the host ended the
// session" twice), with the host's reason; that the status dot leaves
// green; that the list of open sessions on the host list says the session
// is over and connects again on a tap; and that the first-connection notice
// goes once the session is left. Prints "RESULT <json>" with the problems
// found; none is a pass.
'use strict';
const fs = require('fs');
const {chromium} = require('playwright');
const sleep = ms => new Promise(r => setTimeout(r, ms));

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox']});
  const out = {problems: [], errors: [], checked: 0};
  const check = (ok, where, what, detail) => {
    out.checked++;
    if (!ok) out.problems.push(where + ': ' + what + (detail !== undefined ? ' (' + JSON.stringify(detail) + ')' : ''));
  };
  const mobile = fs.readFileSync(process.env.MOBILE_JS, 'utf8');
  // English words in a Chinese message (the product's name aside).
  const english = s => /[A-Za-z]{3,}/.test(String(s).replace(/RemoHop/g, ''));
  const hostEnded = {code: 'host_disconnected', message: 'the host ended the session: disconnected on the phone'};
  try {
    for (const lang of ['en', 'zh']) {
      const where = lang;
      const ctx = await browser.newContext({viewport: {width: 390, height: 800}, deviceScaleFactor: 1, hasTouch: true});
      // The gateway's state: one session, connected, to a host seen for the
      // first time; connects are counted.
      const gw = {state: 'connected', error: null, connects: [], newHost: true};
      const conn = () => ({key: 'c1', target: '123456789', path: 'lan', auth: 'token', paired: true, new_host: gw.newHost,
        host_fingerprint: 'SHA256:9b2e771c0aa4d3f1', state: gw.state, error: gw.error || undefined});
      await ctx.route('**/api/v1/**', async route => {
        const req = route.request();
        const p = new URL(req.url()).pathname.replace(/^\/api\/v1\//, '');
        let body;
        if (p === 'session') body = {csrf: 'x', mode: 'loopback', version: 'v0.0.0-test', sid: 'sidsidsidsidsidsid', conns: [conn()], saved_peers: true};
        else if (p === 'connections') body = {conns: [conn()]};
        else if (p === 'peers') body = {peers: [{target: '123456789', alias: 'Studio', paired: true}]};
        else if (p === 'ticket') body = {ticket: 'tk'};
        else if (p === 'info') body = {info: {hostname: 'studio', os: 'linux', display: true}, conn: conn()};
        else if (p === 'connect' && req.method() === 'POST') { gw.connects.push(JSON.parse(req.postData() || '{}')); body = {attempt: 'a1'}; }
        else if (p === 'connect/a1') { gw.state = 'connected'; gw.error = null; gw.newHost = false; body = {state: 'connected', conn: conn(), notices: []}; }
        else body = {};
        await route.fulfill({status: 200, contentType: 'application/json', body: JSON.stringify(body)});
      });
      await ctx.addInitScript(() => {
        window.__wss = [];
        window.WebSocket = class {
          constructor(url) { this.url = url; this.readyState = 1; window.__wss.push(this); }
          send() {} close() { this.readyState = 3; }
          addEventListener() {}
        };
        // Some codec to ask for, whatever this Chromium decodes.
        window.VideoDecoder = class { static async isConfigSupported(c) { return {supported: true, config: c}; } };
      });
      await ctx.addInitScript({content: mobile});
      const page = await ctx.newPage();
      page.on('pageerror', e => out.errors.push(where + ': ' + String(e)));
      await page.goto(process.env.PAGE_URL + '?lang=' + lang);
      await page.waitForSelector('#workspace:not([hidden])');
      await page.waitForFunction(() => window.__wss.some(w => /desktop\/ws/.test(w.url)), null, {timeout: 10000});

      const look = () => page.evaluate(() => {
        const b = document.getElementById('banner'), pb = document.getElementById('pathbadge');
        const box = document.getElementById('sdm-active');
        const item = box && box.querySelector('button.peer');
        return {
          banner: b.hidden ? '' : b.textContent, bannerKey: b.hidden ? '' : b.getAttribute('data-i18n'),
          badge: pb.textContent, badgeClass: pb.className, dot: getComputedStyle(pb, '::before').backgroundColor,
          desk: document.getElementById('d-msg').hidden ? '' : document.getElementById('d-msgtext').textContent,
          item: item ? item.textContent : null, itemClass: item ? item.className : null,
          connect: !document.getElementById('connect').hidden,
        };
      });

      // Connected, first time: the key notice, a green dot.
      let l = await look();
      check(l.bannerKey === 'sess.firstkey', where, 'the first-connection notice shows', l);
      const green = l.dot;
      check(!/ended|pending/.test(l.badgeClass), where, 'a connected session\'s badge is not marked ended', l);

      // Back to the host list: the notice goes; the session is listed as connected.
      await page.click('#newconn');
      await sleep(200);
      l = await look();
      check(l.connect && l.banner === '', where, 'the first-connection notice goes with the session', l);
      check(l.item !== null && l.itemClass.includes('live') && /tap to return|轻点返回/.test(l.item), where, 'the open session is listed as connected', l);
      // And back to it: the notice is not news again.
      await page.click('#sdm-active button.peer');
      await page.waitForSelector('#workspace:not([hidden])');
      await sleep(200);
      l = await look();
      check(l.bannerKey !== 'sess.firstkey', where, 'the first-connection notice is not shown again on return', l);

      // The host ends the session: the desktop socket says so first.
      await page.waitForFunction(() => window.__wss.some(w => /desktop\/ws/.test(w.url) && w.readyState === 1 && w.onmessage), null, {timeout: 10000});
      gw.state = 'failed'; gw.error = hostEnded;
      // As the socket of a session that is already over says it too (the
      // gateway's "disconnected" with the host's words): before, "此会话已结束：
      // the host ended the session: disconnected on the phone".
      for (const code of ['host_disconnected', 'disconnected']) {
        const desk = await page.evaluate(m => {
          const ws = window.__wss.filter(w => /desktop\/ws/.test(w.url)).pop();
          ws.onmessage({data: JSON.stringify(m)});
          return document.getElementById('d-msgtext').textContent;
        }, {type: 'end', code, error: hostEnded.message});
        if (lang === 'zh') check(desk && !english(desk), where, code + ': the end message on the desktop is all Chinese', desk);
        check(desk && !/the host ended the session/i.test(desk), where, code + ': the end message does not carry the gateway\'s words', desk);
        check(/phone|手机/.test(desk), where, code + ': the end message keeps the host\'s reason', desk);
      }
      await sleep(300);
      l = await look();
      // Then the page sees the session failed and the tab says so in its words.
      if (lang === 'zh') check(l.desk && !english(l.desk), where, 'the desktop\'s message once the page saw the end is all Chinese', l.desk);
      check(l.bannerKey === 'sess.hostended', where, 'the banner says the host ended the session', l);
      check(l.badgeClass.includes('ended') && /Not connected|未连接/.test(l.badge), where, 'the badge says not connected', l);
      check(l.dot !== green, where, 'the status dot is no longer green', {green, now: l.dot});
      // The tab's own message after the state change (app.js calls ended):
      const ended = await page.evaluate(() => { window.SD.tabs.desktop.ended('c1', {code: 'timeout', message: {k: 'reason.timeout', fb: 'timed out'}});
        return document.getElementById('d-msgtext').textContent; });
      if (lang === 'zh') check(!english(ended), where, 'a session that could not come back is said in Chinese', ended);

      // Errors that carry the gateway's words, in the page's words.
      const errs = await page.evaluate(() => [
        window.SD.errText({code: 'disconnected', message: 'the host ended the session: disconnected at the host'}),
        window.SD.errText({code: 'host_disconnected', message: 'the host ended the session: ended by the host\'s owner (remohop host panic)'}),
        window.SD.errText({code: 'disconnected', message: 'the host ended the session: something new'}),
        window.SD.errText({code: 'host_disconnected', message: 'the host ended the session'}),
      ]);
      for (const e of errs) check(!/the host ended the session/i.test(e), where, 'an error with the gateway\'s words is said in the page\'s', e);
      check(errs[2].includes('something new'), where, 'an unknown reason keeps the host\'s words', errs[2]);
      if (lang === 'zh') for (const e of [errs[0], errs[1], errs[3]]) check(!english(e), where, 'a known reason is all Chinese', e);

      // Back on the host list: the session is listed as over, not as
      // connected, and a tap connects again.
      await page.click('#newconn');
      await sleep(200);
      l = await look();
      check(l.item !== null && l.itemClass.includes('ended') && !/tap to return|轻点返回/.test(l.item) && /connect again|重新连接/.test(l.item),
        where, 'the ended session is listed as disconnected, with connect again', l);
      check(l.bannerKey === 'sess.hostended', where, 'the host list keeps saying the host ended it', l);
      await page.click('#sdm-active button.peer');
      await page.waitForSelector('#workspace:not([hidden])', {timeout: 5000}).catch(() => {});
      await sleep(400);
      l = await look();
      check(gw.connects.length === 1 && gw.connects[0].target, where, 'the tap connects to the host again', gw.connects);
      check(!l.connect && l.banner === '' && !/ended/.test(l.badgeClass), where, 'connected again: no ended banner, badge back', l);
      // The phone was locked: said in the page's words, with the host's reason.
      const lockedMsg = 'the host ended the session: the phone was locked';
      const locked = await page.evaluate(m => window.SD.errText({code: 'host_disconnected', message: m}), lockedMsg);
      check(!/the host ended the session/i.test(locked), where, 'locked: the gateway\'s words are not carried', locked);
      if (lang === 'zh') check(locked.includes('对方手机已锁屏，共享已结束；需要对方重新开始共享。') && !english(locked), where, 'locked: said in Chinese', locked);
      else check(locked.includes('The other phone was locked, so sharing ended. They need to start sharing again.'), where, 'locked: said in English', locked);
      await ctx.close();
    }
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  await browser.close();
  console.log('RESULT ' + JSON.stringify(out));
})();
