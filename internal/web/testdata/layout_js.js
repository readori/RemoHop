// Checks the web console's layout in headless Chromium (Playwright): the
// real index.html, style.css and scripts from PAGE_URL, against a stand-in
// gateway (layout_test.go) with one connected host, and a fake WebSocket
// that gives the terminal a shell. It looks for the kinds of fault a CSS
// rule leaking out of its component causes: controls outside their
// container, a page that scrolls sideways, rows whose buttons wrap or do
// not line up, fine print under fields and tables. Prints "RESULT <json>"
// with the problems found; none is a pass.
'use strict';
const {chromium} = require('playwright');
const sleep = ms => new Promise(r => setTimeout(r, ms));

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox']});
  const out = {problems: [], errors: [], checked: 0};
  const bad = (where, what) => out.problems.push(where + ': ' + what);
  try {
    for (const lang of ['en', 'zh']) {
      for (const [w, h] of [[1280, 820], [900, 640], [390, 760]]) {
        const where = lang + ' ' + w;
        const ctx = await browser.newContext({viewport: {width: w, height: h}, deviceScaleFactor: 1});
        await ctx.addInitScript(() => {
          window.WebSocket = class {
            constructor(url) {
              this.url = url; this.readyState = 1;
              if (/term\/ws/.test(url)) setTimeout(() => this.onmessage && this.onmessage({data: JSON.stringify({type: 'attached', session: 's1', created: true})}), 20);
            }
            send() {} close() { this.readyState = 3; }
          };
        });
        const page = await ctx.newPage();
        page.on('pageerror', e => out.errors.push(String(e)));
        const sideways = async state => {
          const sw = await page.evaluate(() => document.documentElement.scrollWidth - innerWidth);
          if (sw > 1) bad(where + ' ' + state, 'the page scrolls sideways by ' + sw + 'px');
        };

        // Connect, with saved hosts.
        await page.goto(process.env.PAGE_URL + '?lang=' + lang + '&noconn=1');
        await page.waitForSelector('#connect:not([hidden])');
        await sleep(150);
        await sideways('connect');
        const fine = await page.evaluate(() => {
          // No fine print: a field's help is its accessible description,
          // not a small line under it.
          const shown = el => { const r = el.getBoundingClientRect(); return r.width > 1 && r.height > 1; };
          return [...document.querySelectorAll('#connect .fieldhint')].filter(shown).map(el => el.id);
        });
        if (fine.length) bad(where + ' connect', 'fine print under fields: ' + fine.join(', '));
        const mono = await page.evaluate(() => {
          const s = document.querySelector('.peertext small');
          return s ? getComputedStyle(s).fontFamily : '';
        });
        if (/monospace/.test(mono)) bad(where + ' connect', 'a saved host\'s state line is set in monospace');
        out.checked++;

        // The workspace: each tab.
        await page.goto(process.env.PAGE_URL + '?lang=' + lang);
        await page.waitForSelector('#workspace:not([hidden])');
        for (const tab of ['desktop', 'terminal', 'files', 'clipboard', 'info']) {
          await page.click('#tab-' + tab);
          await sleep(250);
          await sideways(tab);
          const leaks = await page.evaluate(tab => {
            const panel = document.getElementById('panel-' + tab);
            const pr = panel.getBoundingClientRect();
            const found = [];
            for (const el of panel.querySelectorAll('button, select, input:not([type=file]), label, textarea')) {
              const r = el.getBoundingClientRect();
              if (!r.width || el.closest('.vh')) continue;
              if (r.left < pr.left - 1 || r.right > pr.right + 1) found.push((el.id || el.textContent.trim()).slice(0, 30));
            }
            return found;
          }, tab);
          if (leaks.length) bad(where + ' ' + tab, 'outside the panel: ' + leaks.join(', '));
          out.checked++;
        }

        // Desktop: View only sits on the toolbar row like its buttons.
        await page.click('#tab-desktop');
        await sleep(150);
        const vo = await page.evaluate(() => {
          const l = document.getElementById('d-viewonly').closest('label').getBoundingClientRect();
          const b = document.getElementById('d-fit').getBoundingClientRect();
          return {dy: Math.abs((l.top + l.height / 2) - (b.top + b.height / 2)), lh: l.height, bh: b.height,
            margin: getComputedStyle(document.getElementById('d-viewonly').closest('label')).marginTop};
        });
        if (vo.margin !== '0px' || vo.lh > vo.bh + 1) bad(where + ' desktop', 'View only is taller than the toolbar buttons or has a form\'s margins: ' + JSON.stringify(vo));
        if (w >= 900 && vo.dy > 1) bad(where + ' desktop', 'View only is not centred on the toolbar row: ' + JSON.stringify(vo));

        // Files: a row's actions on one line at the end of the row, so
        // Rename lines up from row to row; on a phone, one column of
        // equal buttons.
        await page.click('#tab-files');
        await page.waitForSelector('#f-body tr');
        await sleep(150);
        const rows = await page.evaluate(() => {
          const lines = el => { const rg = document.createRange(); rg.selectNodeContents(el); return new Set([...rg.getClientRects()].map(r => Math.round(r.top))).size; };
          return [...document.querySelectorAll('#f-body tr')].map(tr => {
          const td = tr.querySelector('td.act').getBoundingClientRect();
          const bs = [...tr.querySelectorAll('td.act button')].map(b => { const r = b.getBoundingClientRect(); return {t: b.textContent, top: Math.round(r.top), left: Math.round(r.left), right: Math.round(r.right), w: Math.round(r.width)}; });
          const mt = tr.querySelector('td.mtime');
          return {td: {left: td.left, right: td.right}, bs, mtimeLines: mt && mt.offsetParent ? lines(mt) : 0};
        });
        });
        const renames = [];
        for (const r of rows) {
          for (const b of r.bs) if (b.left < r.td.left - 1 || b.right > r.td.right + 1) bad(where + ' files', b.t + ' leaves its cell');
          if (!r.bs.length) continue;
          if (w > 700) {
            if (new Set(r.bs.map(b => b.top)).size > 1) bad(where + ' files', 'a row\'s actions wrap: ' + r.bs.map(b => b.t).join(' '));
            if (r.mtimeLines > 1) bad(where + ' files', 'the date wraps');
          } else if (new Set(r.bs.map(b => b.w)).size > 1) bad(where + ' files', 'a phone row\'s actions differ in width: ' + r.bs.map(b => b.t + ' ' + b.w).join(', '));
          if (r.bs.length >= 2) renames.push(r.bs[r.bs.length - 2].right);
        }
        if (new Set(renames).size > 1) bad(where + ' files', 'Rename does not line up from row to row: ' + renames.join(','));
        const tip = await page.evaluate(() => {
          const t = document.querySelector('#f-drop > .hint:not(#f-empty)');
          const shown = () => t.getBoundingClientRect().height > 0;
          const idle = shown();
          document.getElementById('f-drop').classList.add('over');
          const over = shown();
          document.getElementById('f-drop').classList.remove('over');
          return {idle, over};
        });
        if (tip.idle || !tip.over) bad(where + ' files', 'the drop tip should show only while files are dragged over: ' + JSON.stringify(tip));
        out.checked++;

        // A dialog with several actions: on a phone the wrapped buttons
        // fill their rows.
        await page.evaluate(() => { window.SD.menu({title: 'A host with a long name', actions: [{label: 'Rename', value: 1}, {label: 'Show saved password', value: 2}, {label: 'Delete saved password', value: 3, destructive: true}, {label: 'Forget this computer', value: 4, destructive: true}]}); });
        await sleep(150);
        const dlg = await page.evaluate(() => {
          const box = document.getElementById('dlg-buttons').getBoundingClientRect();
          const rows = {};
          for (const b of document.querySelectorAll('#dlg-buttons button')) {
            const r = b.getBoundingClientRect();
            (rows[Math.round(r.top)] = rows[Math.round(r.top)] || []).push(r);
          }
          return {left: box.left, right: box.right, rows: Object.values(rows).map(rs => ({left: Math.min(...rs.map(r => r.left)), right: Math.max(...rs.map(r => r.right))}))};
        });
        for (const r of dlg.rows) {
          if (r.left < dlg.left - 1 || r.right > dlg.right + 1) bad(where + ' dialog', 'buttons leave the dialog');
          if (w < 480 && (r.left > dlg.left + 1 || r.right < dlg.right - 1)) bad(where + ' dialog', 'a row of buttons does not fill the dialog on a phone');
        }
        await page.keyboard.press('Escape');
        out.checked++;

        // Info: the version's label is the product's name.
        await page.click('#tab-info');
        await page.waitForSelector('#i-list dt');
        const dts = await page.evaluate(() => [...document.querySelectorAll('#i-list dt')].map(d => d.textContent));
        if (!dts.includes('RemoHop')) bad(where + ' info', 'no RemoHop row: ' + dts.join(', '));
        out.checked++;
        await ctx.close();
      }
    }
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  await browser.close();
  console.log('RESULT ' + JSON.stringify(out));
})();
