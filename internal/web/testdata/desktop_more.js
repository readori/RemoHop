// Drives the Desktop tab's toolbar in headless Chromium (Playwright),
// against the stand-in gateway of runDesktopScript, for More: the controls
// that are used less are folded at first and the toolbar is one row; More
// shows them on a row of their own and the choice is remembered over a
// page load; one that is switched on (Stats) stays while the rest is
// folded; a phone app's page (html.app) shows them all and no More; and
// the button's words in English and Chinese. Prints "RESULT <json>".
'use strict';
const {chromium} = require('playwright');
const sleep = ms => new Promise(r => setTimeout(r, ms));

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox']});
  const page = await browser.newPage({viewport: {width: 1200, height: 800}});
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  const out = {};
  // What shows of the toolbar's controls, on how many rows, and whether
  // the folded controls have a row to themselves.
  const look = () => page.evaluate(() => {
    const bar = document.querySelector('#panel-desktop .toolbar');
    const shown = [...bar.querySelectorAll('button, select, input')].filter(e => e.getClientRects().length > 0);
    const tops = new Set(shown.map(e => Math.round(e.getBoundingClientRect().top / 20)));
    const top = id => document.getElementById(id).getBoundingClientRect().top;
    const less = shown.filter(e => e.closest('#d-morebox'));
    let stored = null;
    try { stored = localStorage.getItem('sd.more'); } catch (e) { /* storage off */ }
    return {expanded: document.getElementById('d-more').getAttribute('aria-expanded'), shown: shown.map(e => e.id), rows: tops.size,
      moreRow: less.length > 0 && less.every(e => e.getBoundingClientRect().top > top('d-more') + 10), stored: stored || ''};
  });
  const start = async () => {
    await page.goto(process.env.PAGE_URL + '?fold=1');
    await page.evaluate(() => window.SD.tabs.desktop.show('c1'));
    for (let i = 0; i < 100 && await page.evaluate(() => window.__wss.length) < 1; i++) await sleep(50);
    await page.evaluate(() => window.__wss[window.__wss.length - 1].onmessage({data: JSON.stringify(
      {type: 'hello', input: true, codec: 'avc1.42001f', width: 640, height: 480, encoder: 'libx264', displays: [{width: 640, height: 480}]})}));
    await sleep(300);
  };
  try {
    await start();
    out.first = await look();
    await page.click('#d-more');
    await sleep(150);
    out.open = await look();
    await page.click('#d-stats');
    await page.click('#d-more');
    await sleep(150);
    out.statsOn = await look();
    await page.click('#d-stats');
    await sleep(150);
    out.statsOff = await look();
    // The choice over a page load: open, then closed.
    await page.click('#d-more');
    await start();
    out.reloaded = await look();
    await page.click('#d-more');
    await start();
    out.foldedReload = await look();
    // The words.
    out.texts = {};
    for (const lang of ['zh', 'en']) {
      await page.evaluate(lang => window.SDI18n.set(lang), lang);
      out.texts[lang] = await page.evaluate(() => { const b = document.getElementById('d-more'); return [b.textContent, b.title]; });
    }
    // A phone app's page.
    await page.evaluate(() => document.documentElement.classList.add('app'));
    await sleep(150);
    out.app = await look();
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  out.errors = errors;
  console.log('RESULT ' + JSON.stringify(out));
  await browser.close();
})();
