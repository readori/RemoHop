// Drives the quick-support page in headless Chromium. Run by
// TestPageInBrowser (browser_test.go), which serves the page with a scripted
// controller and passes:
//   argv[2]  the page URL (with the access token)
//   argv[3]  the scenario endpoint: POST <endpoint>?step=NAME changes what
//            the controller reports, GET <endpoint>?log=1 returns its call log
//   argv[4]  a foreign origin serving /attack.html (the cross-site test)
//   argv[5]  directory for screenshots, or ""
const { chromium } = require('playwright');
const path = require('path');

const [url, scenario, foreign, shots] = process.argv.slice(2);
const problems = [];

async function step(name) {
  const r = await fetch(scenario + '?step=' + name, { method: 'POST' });
  if (!r.ok) throw new Error('scenario step ' + name + ': ' + r.status);
}
async function log() { return (await fetch(scenario + '?log=1')).text(); }
function check(ok, what) { if (!ok) throw new Error('check failed: ' + what); }
async function waitLog(page, text) {
  for (let i = 0; i < 100; i++) {
    if ((await log()).includes(text)) return;
    await page.waitForTimeout(50);
  }
  throw new Error('the controller never saw "' + text + '"; log: ' + (await log()));
}

async function open(browser, lang, opts) {
  const ctx = await browser.newContext(Object.assign({ viewport: { width: 480, height: 820 }, deviceScaleFactor: 1, locale: 'en-US' }, opts || {}));
  const page = await ctx.newPage();
  page.on('console', (m) => {
    // A refused action (HTTP 409) is logged by the browser; the page shows it.
    if (m.type() === 'error' && !m.text().includes('409')) problems.push('console: ' + m.text());
  });
  page.on('pageerror', (e) => problems.push('pageerror: ' + e.message));
  page.on('dialog', (d) => { problems.push('dialog: ' + d.message()); d.dismiss(); });
  await page.goto(url + (lang ? '?lang=' + lang : ''));
  await page.waitForSelector('#status.ok, #status.wait, #status.live, #status.bad, #setup:not([hidden]), #message:not([hidden])');
  return page;
}

// Layout checks for what is on screen: no sideways scrolling, nothing
// sticking out of its card, no text wider than its box. (The ⓘ buttons'
// hit boxes overhang their rows on purpose.)
async function layout(page, what) {
  const bad = await page.evaluate(() => {
    const out = [];
    const de = document.documentElement;
    if (de.scrollWidth > de.clientWidth) out.push('the page scrolls sideways (' + de.scrollWidth + ' > ' + de.clientWidth + ')');
    const shown = (e) => { const r = e.getBoundingClientRect(); return r.width > 0 && r.height > 0 && getComputedStyle(e).visibility !== 'hidden'; };
    const name = (e) => e.tagName.toLowerCase() + (e.id ? '#' + e.id : '') + (e.className && typeof e.className === 'string' ? '.' + e.className.trim().replace(/\s+/g, '.') : '');
    const boxes = '.card, .ask, .notice, .status, .cred, label.choice, .more, .top, .bottom, .app, .buttons, .credbuttons, .list li, .ffrow, .check-row';
    for (const e of document.querySelectorAll('body *')) {
      if (!shown(e) || e.closest('.vh') || e.matches('svg *, button.info') || (e.closest('details:not([open])') && !e.closest('summary'))) continue;
      const c = e.parentElement.closest(boxes);
      if (c) {
        const r = e.getBoundingClientRect(), b = c.getBoundingClientRect();
        if (r.left < b.left - 0.5 || r.right > b.right + 0.5 || r.top < b.top - 0.5 || r.bottom > b.bottom + 0.5) out.push(name(e) + ' sticks out of ' + name(c));
      }
      if (!e.children.length && e.textContent.trim() && getComputedStyle(e).display !== 'inline' && e.scrollWidth > e.clientWidth + 1) out.push(name(e) + ' text is wider than its box');
    }
    return out;
  });
  check(bad.length === 0, what + ': ' + bad.join('; '));
}

async function shot(page, name) {
  if (!shots) return;
  await page.mouse.move(0, 0);
  await page.screenshot({ path: path.join(shots, name + '.png'), fullPage: true });
}

(async () => {
  const browser = await chromium.launch();
  try {
    // --- English: the whole flow -------------------------------------
    let page = await open(browser, 'en');
    check(await page.title() === 'RemoHop Quick Support', 'title');
    check(await page.textContent('#id') === '123 456 789', 'ID shown');
    check(await page.textContent('#pw') === 'abcd-efgh', 'password shown');
    check((await page.textContent('#statustext')).startsWith('Ready'), 'ready status');
    check(await page.isChecked('#opt-input') && await page.isChecked('#opt-files') && !(await page.isChecked('#opt-advanced')), 'default options');
    // No fine print: what "commands and network" covers opens with ⓘ.
    check(await page.isHidden('#adv-help'), 'the advanced option has no fine print');
    await page.click('#adv-info');
    check((await page.textContent('#adv-help')).includes('Terminal, port forwarding'), 'ⓘ explains the advanced option');
    check(!(await page.isChecked('#opt-advanced')), 'and ⓘ does not tick it');
    await page.click('#adv-info');
    check(await page.isHidden('#adv-help'), 'ⓘ closes it again');
    check(!(await page.isVisible('.hint.block')), 'no hint lines under the options');
    const idSize = await page.$eval('#id', (e) => parseFloat(getComputedStyle(e).fontSize));
    check(idSize >= 30, 'the ID is shown large (' + idSize + 'px)');
    check(await page.$eval('#id', (e) => e.scrollWidth <= e.clientWidth), 'the ID fits its box');
    await layout(page, 'ready');
    // The option with an ⓘ is spaced like the others.
    const gaps = await page.$$eval('#ready label.check input', (els) =>
      els.map((e) => e.getBoundingClientRect().top).map((y, i, a) => i ? Math.round(y - a[i - 1]) : 0).slice(1));
    check(gaps.length === 3 && gaps.every((g) => g === gaps[0]), 'the options are evenly spaced: ' + gaps);
    await shot(page, 'quick-ready-en');

    await page.click('#regen');
    await page.waitForFunction(() => document.getElementById('pw').textContent === 'wxyz-2345');

    // A connection request: named, with the key, Allow not clickable at once.
    await step('request');
    await page.waitForSelector('.ask');
    check((await page.textContent('.ask h2')) === 'helper-laptop wants to connect', 'request title');
    check((await page.textContent('.ask')).includes('3f9a:01c2:77de:b0a4:5e16'), 'device key shown');
    check((await page.textContent('.ask')).includes('203.0.113.5'), 'address shown');
    check(await page.isDisabled('.ask .allow'), 'Allow starts disabled');
    check((await page.title()).startsWith('●'), 'title flags the request');
    check((await page.textContent('#statustext')).includes('asking to connect'), 'status says someone is asking');
    await page.waitForSelector('.ask .allow:not([disabled])');
    check(/Refused automatically in \d+\s+s/.test(await page.textContent('.ask .left')), 'countdown');
    // What to check before allowing is said in the card's own words.
    check((await page.$$('.ask .hint')).length === 0, 'no fine print in the request card');
    check(await page.$eval('.ask .say', (e) => parseFloat(getComputedStyle(e).fontSize) >= parseFloat(getComputedStyle(document.body).fontSize)), 'the request card\'s advice is body text');
    await layout(page, 'request');
    await shot(page, 'quick-request-en');
    await page.click('.ask .allow');
    await waitLog(page, 'decide 7 true');
    await page.waitForSelector('.ask', { state: 'detached' });
    await page.waitForSelector('#sessions li');
    check((await page.textContent('#sessions li .name')) === 'helper-laptop', 'session listed');
    check((await page.textContent('#statustext')).includes('shared with 1 person'), 'sharing status');
    await shot(page, 'quick-connected-en');

    // Text from the other side is text, whatever it contains.
    await step('hostile');
    await page.waitForSelector('.ask');
    check((await page.textContent('.ask h2')).includes('<img src=x onerror=alert(1)>'), 'hostile name shown literally');
    check((await page.$$('.ask img, .ask script, .ask a')).length === 0, 'no markup from a name');
    await page.waitForSelector('.ask .allow:not([disabled])');
    await page.click('.ask .deny');
    await waitLog(page, 'decide 8 false');
    await page.waitForSelector('.ask', { state: 'detached' });
    check((await page.$$('#sessions li')).length === 1, 'denied request opened no session');

    // An action of a granted session asks differently.
    await step('action');
    await page.waitForSelector('.ask');
    check((await page.textContent('.ask h2')) === 'ci-agent asks for your permission', 'action request title');
    check((await page.textContent('.ask')).includes('exec: git push'), 'action shown');
    await page.waitForSelector('.ask .allow:not([disabled])');
    await page.click('.ask .deny');
    await page.waitForSelector('.ask', { state: 'detached' });

    await page.uncheck('#opt-input');
    await waitLog(page, 'option input false');
    await page.check('#opt-advanced');
    await waitLog(page, 'option advanced true');

    await page.click('#sessions li button');
    await waitLog(page, 'disconnect 7');
    await page.waitForSelector('#sessions li', { state: 'detached' });
    check(await page.isVisible('#nosessions'), 'nobody connected again');

    // Details in plain language.
    await page.click('summary');
    const net = await page.textContent('#net');
    check(net.includes('rendezvous.example.net') && net.includes('end-to-end encrypted') && net.includes('60 seconds'), 'connection details: ' + net);

    // No ffmpeg here: the page says what the helper can still do.
    check(!(await page.isVisible('#noffmpeg')), 'no ffmpeg notice while ffmpeg is there');
    await step('noffmpeg');
    await page.waitForSelector('#noffmpeg:not([hidden])');
    check((await page.textContent('#noffmpeg')).includes('Screen sharing needs ffmpeg, which is not installed on this computer'), 'ffmpeg notice');
    // ... and offers to install it, with its progress.
    check((await page.textContent('#ffmpeg-install')) === 'Install screen sharing component (ffmpeg, about\u00a0195\u00a0MB)', 'install button');
    // The ⓘ stays beside the install button in the narrow window.
    const ib = await page.$eval('#ffmpeg-install', (e) => e.getBoundingClientRect().toJSON());
    const ii = await page.$eval('#ffmpeg-info', (e) => e.getBoundingClientRect().toJSON());
    check(ii.top + ii.height / 2 > ib.top && ii.top + ii.height / 2 < ib.bottom, 'the ⓘ is on the install button\'s line');
    await layout(page, 'no ffmpeg');
    // Where it comes from is not fine print: it opens with ⓘ.
    check(await page.isHidden('#ffmpeg-src') && await page.isHidden('#ffmpeg-note'), 'no fine print under the install button');
    await page.click('#ffmpeg-info');
    check(await page.isVisible('#ffmpeg-src') && (await page.textContent('#ffmpeg-src')).includes('ffmpeg 9.0.2 from BtbN/FFmpeg-Builds'), 'ⓘ: where ffmpeg comes from');
    check(await page.getAttribute('#ffmpeg-info', 'aria-expanded') === 'true', 'the ⓘ says it is open');
    await shot(page, 'quick-no-ffmpeg-en');
    await page.click('#ffmpeg-install');
    await waitLog(page, 'ffmpeg install');
    await page.waitForSelector('#ffmpeg-install[disabled]');
    check((await page.textContent('#ffmpeg-status')) === 'Downloading… 42%', 'download progress');
    await step('ffmpegverify');
    await page.waitForFunction(() => document.getElementById('ffmpeg-status').textContent === 'Checking the download…');
    await step('ffmpegfail');
    await page.waitForSelector('#ffmpeg-install:not([disabled])');
    check((await page.textContent('#ffmpeg-status')).includes('The install did not work: downloading ffmpeg 9.0.2: github.com: HTTP 404'), 'failure shown');
    await layout(page, 'ffmpeg install failed with a long address');
    // Switched off by an administrator: the notice, without the button.
    await step('ffmpegoff');
    await page.waitForSelector('#ffmpeg-install', { state: 'hidden' });
    check(await page.isHidden('#ffmpeg-row'), 'no empty row');
    check((await page.textContent('#ffmpeg-note')).includes('REMOHOP_FFMPEG_DOWNLOAD=off'), 'switched off');
    // Installed: the notice goes.
    await step('ffmpeg');
    await page.waitForSelector('#noffmpeg', { state: 'hidden' });

    // Server lost.
    await step('offline');
    await page.waitForSelector('#status.bad');
    check((await page.textContent('#statustext')).includes('Lost contact'), 'offline status');
    await step('online');
    await page.waitForSelector('#status.ok');

    // --- Chinese ------------------------------------------------------
    await page.click('#lang');
    check(await page.title() === 'RemoHop 快速协助', 'Chinese title');
    check((await page.textContent('#stop')) === '停止共享', 'Chinese stop button');
    check(await page.getAttribute('html', 'lang') === 'zh-CN', 'lang attribute');
    await step('noffmpeg');
    await page.waitForSelector('#noffmpeg:not([hidden])');
    check((await page.textContent('#ffmpeg-install')) === '安装屏幕共享组件（ffmpeg，约 195\u00a0MB）', 'Chinese install button');
    await layout(page, 'no ffmpeg (Chinese)');
    await shot(page, 'quick-no-ffmpeg-zh');
    await step('ffmpeg');
    await page.close();

    await step('reset');
    page = await open(browser, 'zh');
    check((await page.textContent('#statustext')).startsWith('已就绪'), 'Chinese status');
    await shot(page, 'quick-ready-zh');
    await step('request');
    await page.waitForSelector('.ask .allow:not([disabled])');
    check((await page.textContent('.ask h2')) === 'helper-laptop 请求连接', 'Chinese request');
    await layout(page, 'request (Chinese)');
    await shot(page, 'quick-request-zh');
    await page.click('.ask .allow');
    await page.waitForSelector('#sessions li');
    await layout(page, 'connected (Chinese)');
    await shot(page, 'quick-connected-zh');
    await page.close();

    // The choice made with the switch is kept by the process: a new page
    // (as after a restart, on another port, with empty storage) opens in
    // it, whatever the browser's language.
    await step('reset');
    page = await open(browser, '', { locale: 'en-US' });
    check(await page.title() === 'RemoHop 快速协助', 'the language picked in the window is kept by the process');
    check(await page.getAttribute('#lang', 'aria-label') === '语言：切换到英文', 'the switch has a Chinese accessible name');
    await page.click('#lang');
    check(await page.title() === 'RemoHop Quick Support', 'switched back to English');
    await page.close();
    page = await open(browser, '', { locale: 'zh-CN' });
    check(await page.title() === 'RemoHop Quick Support', 'the server-side language (en) wins over the browser locale');
    await page.close();

    // Dark colour scheme renders too.
    page = await open(browser, 'en', { colorScheme: 'dark' });
    await layout(page, 'ready (dark)');
    await shot(page, 'quick-ready-dark-en');
    await page.close();

    // --- Other phases ---------------------------------------------------
    await step('connecting');
    page = await open(browser, 'en');
    check((await page.textContent('#id')).includes('Getting an ID'), 'no ID yet');
    check((await page.textContent('#statustext')).includes('Still trying to reach rendezvous.example.net. Check the address with your helper.'), 'slow registration explained');
    check(!(await page.isVisible('#stop')), 'no "Stop sharing" before sharing has started');
    check(await page.isDisabled('#copyid'), 'nothing to copy before there is an ID');
    await layout(page, 'connecting');
    await shot(page, 'quick-connecting-en');
    // A server that does not answer (a typo?) can be corrected from here.
    await page.click('#changeserver');
    await page.waitForSelector('#setup:not([hidden])');
    check(await page.inputValue('#server') === 'rendezvous.example.net', 'the current server is offered for correction');
    check(!(await page.isVisible('#ready')), 'the setup form replaces the credentials');
    await page.click('#setupcancel');
    await page.waitForSelector('#ready:not([hidden])');
    await page.click('#changeserver');
    await page.fill('#server', 'support.example.org');
    await page.click('#setupform button');
    await waitLog(page, 'configure support.example.org');
    await page.waitForSelector('#ready:not([hidden])');
    await page.waitForFunction(() => document.getElementById('statustext').textContent.includes('support.example.org'));
    await step('setup');
    await page.waitForSelector('#setup:not([hidden])');
    check(!(await page.isVisible('#ready')), 'no credentials in setup');
    // The same choice as the desktop app's wizard, the official server first.
    check(await page.isChecked('input[name=mode][value=official]'), 'the official server is the default choice');
    check(!(await page.isVisible('#setup .hint.block')), 'no fine print under the choices');
    check((await page.textContent('#setup details')).includes('run by RemoHop'), 'the official server is described under "Why is this needed?"');
    check(!(await page.textContent('#setup')).includes('signal.remohop.com'), 'its address is not shown');
    check(!(await page.textContent('#setup')).includes('has no server of its own'), 'no "RemoHop has no server" text');
    await layout(page, 'setup');
    await shot(page, 'quick-setup-en');
    await step('failconfigure');
    // Typing in the address field picks "my helper gave me an address".
    await page.fill('#server', 'bad address');
    check(await page.isChecked('input[name=mode][value=custom]'), 'typing an address picks that choice');
    await page.click('#setupform button');
    await page.waitForFunction(() => document.getElementById('setuperr').textContent.includes('not a server address'));
    // In Chinese the choice and the refusal are in Chinese.
    const zhPage = await open(browser, 'zh');
    check((await zhPage.textContent('#setup')).includes('使用官方服务器'), 'Chinese: the official server choice');
    await shot(zhPage, 'quick-setup-zh');
    await zhPage.click('input[name=mode][value=custom]');
    await zhPage.fill('#server', 'bad address');
    await zhPage.click('#setupform button');
    await zhPage.waitForFunction(() => document.getElementById('setuperr').textContent.includes('不是有效的服务器地址'));
    await layout(zhPage, 'setup refused (Chinese)');
    await zhPage.close();
    await step('okconfigure');
    await page.fill('#server', 'support.example.net');
    await page.click('#setupform button');
    await waitLog(page, 'configure support.example.net');
    await page.waitForSelector('#ready:not([hidden])');
    // The default choice and "no server" reach the controller as such.
    await step('setup');
    await page.waitForSelector('#setup:not([hidden])');
    await page.click('input[name=mode][value=official]');
    await page.click('#setupform button');
    await waitLog(page, 'configure official');
    await step('setup');
    await page.waitForSelector('#setup:not([hidden])');
    await page.click('input[name=mode][value=none]');
    await page.click('#setupform button');
    await waitLog(page, 'configure none');
    await page.waitForSelector('#ready:not([hidden])');
    // No server: the first card holds this computer's address, which is
    // longer than an ID. It fits, its port is not split, and it can be
    // copied; the advice names the address.
    await step('noserver');
    await page.waitForFunction(() => document.getElementById('idlabel').textContent === 'Your address');
    check((await page.textContent('#id')) === '[2001:db8:85a3::8a2e:370:7334]:21118', 'the address is shown');
    check(await page.$eval('#id .port', (e) => e.getClientRects().length === 1), 'the port stays on one line');
    check(!(await page.isDisabled('#copyid')), 'the address can be copied');
    check((await page.textContent('#credshint')).startsWith('Give the address and the password'), 'the advice names the address');
    await layout(page, 'no server, an IPv6 address');
    await shot(page, 'quick-address-en');
    await step('running');
    await page.waitForSelector('#message:not([hidden])');
    check((await page.textContent('#msgtitle')).includes('already running'), 'already-running message');
    check((await page.textContent('#msgdetail')).includes('987 654 321'), 'other host ID shown');
    check(!(await page.isVisible('#stop')), 'nothing to stop');
    check(!(await page.$eval('#msgdetail', (e) => e.classList.contains('hint'))), 'the other copy\'s ID is not fine print');
    await layout(page, 'already running');
    await shot(page, 'quick-already-running-en');
    await page.close();

    // --- Cross-site: another origin on this machine cannot act -------------
    await step('reset');
    const ctx = await browser.newContext();
    const attacker = await ctx.newPage();
    await attacker.goto(foreign + '/attack.html');
    const results = await attacker.evaluate(async (target) => {
      const out = {};
      const tryFetch = async (name, path, init) => {
        try { const r = await fetch(target + path, init); out[name] = r.type === 'opaque' ? 'opaque' : r.status; }
        catch (e) { out[name] = 'blocked'; }
      };
      await tryFetch('read', 'api/state', {});
      await tryFetch('json', 'api/stop', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' });
      await tryFetch('simple', 'api/stop', { method: 'POST', mode: 'no-cors', headers: { 'Content-Type': 'text/plain' }, body: '{}' });
      await tryFetch('hello', 'api/hello', { method: 'POST', mode: 'no-cors', body: '{}' });
      out.frame = await new Promise((resolve) => {
        const f = document.createElement('iframe');
        f.src = target;
        f.onload = () => { try { resolve(f.contentDocument ? 'readable' : 'blank'); } catch (e) { resolve('cross'); } };
        f.onerror = () => resolve('error');
        document.body.appendChild(f);
        setTimeout(() => resolve('timeout'), 3000);
      });
      out.events = await new Promise((resolve) => {
        const es = new EventSource(target + 'api/events');
        es.onmessage = () => { es.close(); resolve('data'); };
        es.onerror = () => { es.close(); resolve('blocked'); };
        setTimeout(() => resolve('timeout'), 3000);
      });
      return out;
    }, url);
    check(results.read === 'blocked', 'cross-site read: ' + JSON.stringify(results));
    check(results.json === 'blocked', 'cross-site JSON POST: ' + JSON.stringify(results));
    check(results.events === 'blocked', 'cross-site event stream: ' + JSON.stringify(results));
    check(results.frame !== 'readable', 'framing: ' + JSON.stringify(results));
    await attacker.waitForTimeout(300);
    check(!(await log()).includes('stop'), 'a cross-site request stopped sharing; log: ' + (await log()));
    await ctx.close();

    // --- Stop sharing, and closing the window ---------------------------------
    page = await open(browser, 'en');
    await page.click('#stop');
    await waitLog(page, 'stop');
    await page.waitForSelector('#message:not([hidden])');
    check((await page.textContent('#msgtitle')) === 'Sharing has stopped', 'stopped message');
    check(!(await page.isVisible('#ready')), 'credentials hidden once stopped');
    await shot(page, 'quick-stopped-en');
    await page.close().catch(() => {});

    await step('reset');
    page = await open(browser, 'en');
    await page.close({ runBeforeUnload: true });
    await new Promise((r) => setTimeout(r, 500));

    if (problems.length) throw new Error('page problems:\n' + problems.join('\n'));
    console.log('PAGE TEST OK');
  } finally {
    await browser.close();
  }
})().catch((e) => { console.error(e.stack || String(e)); process.exit(1); });
