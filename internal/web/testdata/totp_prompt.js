// The two-step code prompt (docs/design/host-totp.md), in headless Chromium
// (Playwright): the real index.html, style.css and scripts from PAGE_URL,
// against a stand-in gateway answered here (page.route) whose connect
// attempt asks for a code after the password. In English and Chinese, in
// the browser's layout and in the phone apps' (their remohop-mobile.js,
// MOBILE_JS, injected as they inject it; iOS and Android idioms), it checks
// that the code field appears with the right keyboard hints and the page's
// own words, that a malformed code is caught in the page, that the code
// goes to connect/{id}/totp without spaces and the session opens, that
// the field fits the screen, that a wrong code the dial asks again for is
// said to be wrong, and that a code refused for good ends in the page's
// explanation. Prints "RESULT <json>" with the problems found; none is a
// pass.
'use strict';
const fs = require('fs');
const {chromium} = require('playwright');

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox']});
  const out = {problems: [], errors: [], checked: 0};
  const check = (ok, where, what, detail) => {
    out.checked++;
    if (!ok) out.problems.push(where + ': ' + what + (detail !== undefined ? ' (' + JSON.stringify(detail) + ')' : ''));
  };
  const mobile = process.env.MOBILE_JS ? fs.readFileSync(process.env.MOBILE_JS, 'utf8') : '';
  // English words in a Chinese message (the product's name aside).
  const english = s => /[A-Za-z]{3,}/.test(String(s).replace(/RemoHop/g, ''));
  const layouts = [{name: 'browser', viewport: {width: 1200, height: 800}}];
  if (mobile) {
    layouts.push({name: 'android', viewport: {width: 390, height: 800}, app: true, hasTouch: true});
    layouts.push({name: 'ios', viewport: {width: 375, height: 700}, app: true, hasTouch: true,
      userAgent: 'Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148'});
  }
  try {
    for (const layout of layouts) {
      for (const lang of ['en', 'zh']) {
        for (const outcome of ['right', 'wrong']) {
          const where = layout.name + '/' + lang + '/' + outcome;
          const ctx = await browser.newContext({viewport: layout.viewport, deviceScaleFactor: 1, hasTouch: !!layout.hasTouch,
            userAgent: layout.userAgent});
          // The gateway: no session yet; a connect dials, then asks for a
          // code, then connects (or fails with totp_failed).
          const gw = {polls: 0, codes: [], connected: false, failed: false, lost: false};
          const conn = {key: 'c1', target: '123456789', path: 'lan', auth: 'password', state: 'connected'};
          // Later the session drops and its reconnection meets the host's
          // two-step check, which nobody is there to answer.
          const lost = () => Object.assign({}, conn, {state: 'failed',
            error: {code: 'totp_required', message: 'login to 123456789 needs a 6-digit code from the authenticator app after the password'}});
          await ctx.route('**/api/v1/**', async route => {
            const req = route.request();
            const p = new URL(req.url()).pathname.replace(/^\/api\/v1\//, '');
            let body, status = 200;
            if (p === 'session') body = {csrf: 'x', mode: 'loopback', version: 'v0.0.0-test', sid: 'sidsidsidsidsidsid', conns: [], saved_peers: true};
            else if (p === 'connections') body = {conns: gw.lost ? [lost()] : gw.connected ? [conn] : []};
            else if (p === 'peers') body = {peers: []};
            else if (p === 'ticket') body = {ticket: 'tk'};
            else if (p === 'info') body = {info: {hostname: 'studio', os: 'linux', display: true}, conn};
            else if (p === 'connect' && req.method() === 'POST') body = {attempt: 'a1', state: 'dialing', notices: []};
            else if (p === 'connect/a1/totp' && req.method() === 'POST') {
              gw.codes.push(JSON.parse(req.postData() || '{}').code);
              // A wrong code is asked again once (as the dial does), then
              // the attempt fails.
              if (outcome === 'right') gw.connected = true; else if (gw.codes.length >= 2) gw.failed = true;
              body = {attempt: 'a1', state: 'dialing', notices: []};
            } else if (p === 'connect/a1') {
              gw.polls++;
              if (gw.connected) body = {attempt: 'a1', state: 'connected', conn, notices: []};
              else if (gw.failed) body = {attempt: 'a1', state: 'failed', notices: [],
                error: {code: 'totp_failed', message: 'login to 123456789 failed: the password was right, but the code from the authenticator app was wrong or already used'}};
              else if (gw.polls < 2) body = {attempt: 'a1', state: 'dialing', notices: []};
              else if (gw.codes.length === 1) body = {attempt: 'a1', state: 'totp_required', totp: {n: 2, retry: true}, notices: []};
              else body = {attempt: 'a1', state: 'totp_required', totp: {n: 1}, notices: []};
            } else body = {};
            await route.fulfill({status, contentType: 'application/json', body: JSON.stringify(body)});
          });
          await ctx.addInitScript(() => {
            window.WebSocket = class {
              constructor(url) { this.url = url; this.readyState = 1; }
              send() {} close() { this.readyState = 3; }
              addEventListener() {}
            };
            window.VideoDecoder = class { static async isConfigSupported(c) { return {supported: true, config: c}; } };
          });
          if (layout.app) await ctx.addInitScript({content: mobile});
          const page = await ctx.newPage();
          page.on('pageerror', e => out.errors.push(where + ': ' + String(e)));
          await page.goto(process.env.PAGE_URL + '?lang=' + lang);
          await page.waitForSelector('#connect:not([hidden])');
          if (layout.app) check(await page.evaluate(() => document.documentElement.classList.contains('app')), where, 'not in the apps\' layout');
          check(await page.isHidden('#totpform'), where, 'code form shown before it is asked for');

          await page.fill('#target', '123456789');
          await page.fill('#hostpass', 'abcd-efgh');
          await page.click('#connectbtn');
          await page.waitForSelector('#totpform:not([hidden])', {timeout: 10000});
          const look = await page.evaluate(() => {
            const f = document.getElementById('totpcode'), r = f.getBoundingClientRect();
            const lab = document.querySelector('label[for=totpcode]');
            return {
              status: document.getElementById('connstatus').textContent, label: lab.textContent,
              inputmode: f.getAttribute('inputmode'), ac: f.getAttribute('autocomplete'), focused: document.activeElement === f,
              left: r.left, right: r.right, height: r.height, vw: window.innerWidth,
              scroll: document.scrollingElement.scrollWidth, btn: document.getElementById('totpbtn').textContent,
              cancel: !document.getElementById('cancelconn').hidden,
            };
          });
          check(look.inputmode === 'numeric' && look.ac === 'one-time-code', where, 'keyboard hints', look);
          if (!layout.hasTouch) check(look.focused, where, 'the code field is not focused');
          check(look.left >= 0 && look.right <= look.vw && look.scroll <= look.vw, where, 'the code field does not fit the screen', look);
          check(look.height >= 40, where, 'the code field is too small to tap', look.height);
          check(look.cancel, where, 'no way to cancel while asked for a code');
          if (lang === 'zh') {
            check(!english(look.status) && !english(look.label) && !english(look.btn), where, 'English in the Chinese prompt', look);
            check(/验证码/.test(look.status), where, 'status does not ask for the code', look.status);
          } else {
            check(/6-digit code/.test(look.status) && /authenticator app/.test(look.label), where, 'prompt words', look);
          }
          // A malformed code stays in the page.
          await page.fill('#totpcode', '12 3');
          await page.click('#totpbtn');
          const bad = await page.textContent('#connerr');
          check(gw.codes.length === 0, where, 'a malformed code was sent', gw.codes);
          check(lang === 'zh' ? /6 位/.test(bad) : /6 digits/.test(bad), where, 'malformed code not explained', bad);
          // The code goes as digits only, with Enter.
          await page.fill('#totpcode', '123 456');
          await page.press('#totpcode', 'Enter');
          if (outcome === 'right') {
            await page.waitForSelector('#workspace:not([hidden])', {timeout: 10000});
            check(gw.codes.length === 1 && gw.codes[0] === '123456', where, 'code sent', gw.codes);
            check(await page.isHidden('#totpform'), where, 'code form left open after connecting');
            check(await page.evaluate(() => document.getElementById('totpcode').value === ''), where, 'code kept in the field');
            // The reconnection stops at the code: said once, plainly.
            gw.lost = true;
            await page.evaluate(() => window.SD.heartbeat()); // the next poll now, not in 15 s
            await page.waitForFunction(() => document.getElementById('banner').getAttribute('data-i18n') === 'sess.lost.totp', null, {timeout: 20000}).catch(() => {});
            const b = await page.evaluate(() => ({key: document.getElementById('banner').getAttribute('data-i18n'), text: document.getElementById('banner').textContent}));
            check(b.key === 'sess.lost.totp', where, 'the reconnect banner', b);
            const again = (b.text.match(lang === 'zh' ? /重新连接/g : /connect again/gi) || []).length;
            check(again === 1, where, '"connect again" said ' + again + ' times', b.text);
            if (lang === 'zh') check(!english(b.text), where, 'English in the Chinese banner', b.text);
          } else {
            // Asked again, saying the last code was wrong, with an empty field.
            await page.waitForFunction(() => !document.getElementById('totpform').hidden &&
              document.getElementById('connstatus').getAttribute('data-i18n') === 'connect.totp.retry', null, {timeout: 10000}).catch(() => {});
            const again = await page.evaluate(() => ({status: document.getElementById('connstatus').textContent,
              open: !document.getElementById('totpform').hidden, value: document.getElementById('totpcode').value}));
            check(again.open && again.value === '', where, 'the form is not open again for the next code', again);
            check(lang === 'zh' ? /错误或已用过/.test(again.status) && !english(again.status) : /Wrong or already used/.test(again.status), where, 'the retry is not said', again.status);
            await page.fill('#totpcode', '654321');
            await page.press('#totpcode', 'Enter');
            await page.waitForFunction(() => document.getElementById('connerr').textContent.trim() !== '' &&
              document.getElementById('totpform').hidden, null, {timeout: 10000});
            const err = await page.evaluate(() => document.querySelector('#connerr .errmain').textContent);
            check(gw.codes.length === 2 && gw.codes[1] === '654321', where, 'codes sent', gw.codes);
            if (lang === 'zh') check(!english(err) && /验证码/.test(err), where, 'wrong-code message', err);
            else check(/code was wrong or already used/.test(err), where, 'wrong-code message', err);
            check(!(await page.isDisabled('#connectbtn')), where, 'cannot connect again after a wrong code');
          }
          await ctx.close();
        }
      }
    }
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  await browser.close();
  console.log('RESULT ' + JSON.stringify(out));
})();
