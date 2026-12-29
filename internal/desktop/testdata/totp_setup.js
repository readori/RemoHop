// The two-step check's setup on the Settings page, in headless Chromium
// (Playwright), against the real app (PAGE_URL): in English and Chinese,
// the switch opens a dialog with a QR code drawn on a canvas and the key;
// a malformed code and a wrong code are explained there and leave the
// check off; the right code (made by the Go test from the key the page
// shows, through CODE_URL) turns it on; closing the dialog takes the key
// off the page; and the switch turns it off again. Prints "RESULT <json>".
'use strict';
const {chromium} = require('playwright');

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox']});
  const out = {problems: [], errors: [], checked: 0};
  const check = (ok, where, what, detail) => {
    out.checked++;
    if (!ok) out.problems.push(where + ': ' + what + (detail !== undefined ? ' (' + JSON.stringify(detail) + ')' : ''));
  };
  const english = s => /[A-Za-z]{3,}/.test(String(s).replace(/RemoHop|Google Authenticator|Microsoft Authenticator|1Password/g, ''));
  try {
    for (const lang of ['en', 'zh']) {
      const where = lang;
      const ctx = await browser.newContext({viewport: {width: 1100, height: 760}, deviceScaleFactor: 1, locale: lang === 'zh' ? 'zh-CN' : 'en-US'});
      const page = await ctx.newPage();
      page.on('pageerror', e => out.errors.push(where + ': ' + String(e)));
      await page.goto(process.env.PAGE_URL);
      await page.waitForFunction(() => !document.getElementById('v-computer').hidden || !document.getElementById('v-connect').hidden, null, {timeout: 15000});
      await page.click('#tab-settings');
      await page.waitForSelector('#v-settings:not([hidden])');
      await page.click('#set-index [data-sec="sp-conn"]');
      check(!(await page.isChecked('#totp-sw')), where, 'on by default');
      if (lang === 'zh') check(!english(await page.textContent('#totp-row')), where, 'English in the Chinese row', await page.textContent('#totp-row'));

      await page.click('#totp-row .switch');
      await page.waitForSelector('#dlg-totp[open]');
      const look = await page.evaluate(() => {
        const c = document.getElementById('totp-qr'), g = c.getContext('2d');
        const px = (x, y) => g.getImageData(x, y, 1, 1).data[0];
        // Dark modules: a finder pattern's corner, just inside the quiet zone.
        const scale = c.width / (Math.round(c.width / 6) || 1);
        let dark = 0;
        const d = g.getImageData(0, 0, c.width, c.height).data;
        for (let i = 0; i < d.length; i += 4) if (d[i] < 128) dark++;
        const r = c.getBoundingClientRect(), dlg = document.querySelector('#dlg-totp .dlg').getBoundingClientRect();
        return {w: c.width, dark, corner: px(1, 1), secret: document.getElementById('totp-secret').textContent,
          title: document.getElementById('totp-title').textContent, scan: document.querySelector('#dlg-totp [data-t="totp.scan"]').textContent,
          fits: r.left >= dlg.left && r.right <= dlg.right, focused: document.activeElement === document.getElementById('totp-code'),
          sw: document.getElementById('totp-sw').checked};
      });
      check(look.w >= 150 && look.dark > look.w * look.w / 5 && look.corner === 255, where, 'no QR code drawn', look);
      check(/^[A-Z2-7 ]{20,}$/.test(look.secret), where, 'the key is not shown', look.secret);
      check(look.fits && look.focused, where, 'dialog layout or focus', look);
      check(!look.sw, where, 'the switch shows on before a code was confirmed');
      if (lang === 'zh') check(!english(look.title) && !english(look.scan), where, 'English in the Chinese dialog', look);

      // Malformed, then wrong: explained, still off.
      await page.fill('#totp-code', '12a');
      await page.press('#totp-code', 'Enter');
      const bad = await page.textContent('#totp-err');
      check(lang === 'zh' ? /6 位/.test(bad) : /6 digits/.test(bad), where, 'malformed code', bad);
      const codes = await (await fetch(process.env.CODE_URL + '?secret=' + encodeURIComponent(look.secret))).json();
      await page.fill('#totp-code', codes.wrong);
      await page.click('#totp-ok');
      await page.waitForFunction(b => document.getElementById('totp-err').textContent !== b, bad);
      const wrong = await page.textContent('#totp-err');
      check(lang === 'zh' ? /不正确/.test(wrong) : /not right/.test(wrong), where, 'wrong code', wrong);
      check(await page.isVisible('#dlg-totp'), where, 'dialog closed on a wrong code');

      // Right: on.
      await page.fill('#totp-code', codes.right.slice(0, 3) + ' ' + codes.right.slice(3));
      await page.click('#totp-ok');
      await page.waitForSelector('#dlg-totp:not([open])', {state: 'attached'});
      await page.waitForFunction(() => document.getElementById('totp-sw').checked, null, {timeout: 5000}).catch(() => {});
      const after = await page.evaluate(() => ({sw: document.getElementById('totp-sw').checked, broken: !document.getElementById('totp-broken').hidden,
        secret: document.getElementById('totp-secret').textContent, html: document.documentElement.outerHTML}));
      check(after.sw && !after.broken, where, 'switch off after setup', after);
      check(after.secret === '' && !after.html.includes(look.secret.replace(/ /g, '').slice(0, 16)), where, 'the key stayed in the page');
      const st = await (await fetch(process.env.CODE_URL + '?state=1')).json();
      check(st.on, where, 'the app did not switch it on', st);

      // Off is asked first: cancelled, it stays on.
      await page.click('#totp-row .switch');
      await page.waitForSelector('#dlg-totpoff[open]');
      const q = await page.textContent('#totpoff-title');
      if (lang === 'zh') check(!english(q), where, 'English in the Chinese question', q);
      await page.click('#dlg-totpoff button[value=cancel]');
      await page.waitForSelector('#dlg-totpoff:not([open])', {state: 'attached'});
      const kept = await (await fetch(process.env.CODE_URL + '?state=1')).json();
      check(kept.on && await page.isChecked('#totp-sw'), where, 'off without asking, or cancel switched it off', kept);
      // Then confirmed: off.
      await page.click('#totp-row .switch');
      await page.waitForSelector('#dlg-totpoff[open]');
      await page.click('#totpoff-ok');
      await page.waitForFunction(() => !document.getElementById('totp-sw').checked, null, {timeout: 5000}).catch(() => {});
      const st2 = await (await fetch(process.env.CODE_URL + '?state=1')).json();
      check(!st2.on && !(await page.isChecked('#totp-sw')), where, 'not off again', st2);

      // Cancel leaves it off.
      await page.click('#totp-row .switch');
      await page.waitForSelector('#dlg-totp[open]');
      await page.click('#totp-cancel');
      await page.waitForSelector('#dlg-totp:not([open])', {state: 'attached'});
      check(!(await page.isChecked('#totp-sw')), where, 'on after cancel');
      await ctx.close();
    }
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  await browser.close();
  console.log('RESULT ' + JSON.stringify(out));
})();
