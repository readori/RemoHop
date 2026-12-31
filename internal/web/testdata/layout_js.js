// Checks the web console's layout in headless Chromium (Playwright): the
// real index.html, style.css and scripts from PAGE_URL, against a stand-in
// gateway (layout_test.go) with one connected host, and a fake WebSocket
// that gives the terminal a shell. It looks for the kinds of fault a CSS
// rule leaking out of its component causes: controls outside their
// container, a page that scrolls sideways, rows whose buttons wrap or do
// not line up, fine print under fields and tables; and that the Desktop
// tab's picture and the terminal fit in the window however the header and
// toolbars wrap (in the desktop app's frame too, and on a phone with its
// keyboard up). Prints "RESULT <json>" with the problems found; none is a
// pass.
'use strict';
const {chromium} = require('playwright');
const sleep = ms => new Promise(r => setTimeout(r, ms));

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox']});
  const out = {problems: [], errors: [], checked: 0};
  const bad = (where, what) => out.problems.push(where + ': ' + what);
  try {
    for (const lang of ['en', 'zh']) {
      for (const [w, h, embed] of [[1280, 820], [900, 640], [390, 760], [800, 600, true]]) {
        const where = lang + ' ' + w + (embed ? ' embed' : '');
        const phone = w < 500;
        const ctx = await browser.newContext({viewport: {width: w, height: h}, deviceScaleFactor: 1, hasTouch: phone});
        await ctx.addInitScript(() => {
          window.__wss = [];
          window.WebSocket = class {
            constructor(url) {
              this.url = url; this.readyState = 1; window.__wss.push(this);
              if (/term\/ws/.test(url)) setTimeout(() => this.onmessage && this.onmessage({data: JSON.stringify({type: 'attached', session: 's1', created: true})}), 20);
            }
            send() {} close() { this.readyState = 3; }
          };
          // A stand-in for a phone's visual viewport, which the page
          // follows for the on-screen keyboard (setKeyboard).
          const vv = new EventTarget();
          vv.scale = 1; vv.offsetTop = 0;
          Object.defineProperty(vv, 'height', {get() { return vv.kb ? innerHeight - vv.kb : innerHeight; }});
          Object.defineProperty(window, 'visualViewport', {value: vv, configurable: true});
          window.setKeyboard = px => { vv.kb = px; vv.dispatchEvent(new Event('resize')); };
        });
        const page = await ctx.newPage();
        page.on('pageerror', e => out.errors.push(String(e)));
        const sideways = async state => {
          const sw = await page.evaluate(() => document.documentElement.scrollWidth - innerWidth);
          if (sw > 1) bad(where + ' ' + state, 'the page scrolls sideways by ' + sw + 'px');
        };

        // Connect, with saved hosts (not in the desktop app's frame, which
        // serves one host).
        if (!embed) {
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
        // The address field takes the focus with a mouse, not on a touch
        // screen, where the keyboard came up over the saved hosts.
        const focused = await page.evaluate(() => document.activeElement && document.activeElement.id);
        if (phone && focused === 'target') bad(where + ' connect', 'the address field took the focus on a touch screen (the keyboard covers the saved hosts)');
        if (!phone && focused !== 'target') bad(where + ' connect', 'the address field is not focused (focus on ' + focused + ')');
        // Back from the background with the session it waited for gone
        // (the page reloaded): it says so instead of a plain connect page.
        await page.evaluate(() => sessionStorage.setItem('sd.bg', JSON.stringify({target: '999888777', t: Date.now()})));
        await page.reload();
        await page.waitForSelector('#connect:not([hidden])');
        await sleep(150);
        const bg = await page.evaluate(() => {
          const b = document.getElementById('banner');
          return {shown: !b.hidden, key: b.getAttribute('data-i18n'), text: b.textContent, kept: sessionStorage.getItem('sd.bg')};
        });
        if (!bg.shown || bg.key !== 'sess.bgended' || !bg.text.includes('999888777') || bg.kept !== null) bad(where + ' connect', 'back from the background: ' + JSON.stringify(bg));
        out.checked += 2;
        }

        // The workspace: each tab.
        await page.goto(process.env.PAGE_URL + '?lang=' + lang + (embed ? '&embed=1&connect=123456789&parent=http://127.0.0.1:1' : ''));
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

        // Desktop: the picture fits in the window. A 1920x1080 stream,
        // with the toolbar wrapped (Mute shows once the sound is on).
        const fits = async (state, mayScroll) => {
          const f = await page.evaluate(() => {
            const r = id => { const b = document.getElementById(id).getBoundingClientRect(); return {l: b.left, t: b.top, r: b.right, b: b.bottom, w: b.width, h: b.height}; };
            const tb = [...document.querySelectorAll('#panel-desktop .toolbar > *')].filter(e => e.getBoundingClientRect().width);
            return {vw: document.documentElement.clientWidth, vh: innerHeight, stage: r('d-stage'), pic: r('d-canvas'),
              rows: new Set(tb.map(e => Math.round(e.getBoundingClientRect().top))).size,
              scroll: document.documentElement.scrollHeight - innerHeight};
          });
          const {stage: s, pic: p} = f;
          if (!mayScroll && (s.t < 0 || s.b > f.vh + 1 || s.r > f.vw + 1)) bad(where + ' desktop ' + state, 'the picture\'s box leaves the window: ' + JSON.stringify(f));
          if (p.l < s.l - 1 || p.t < s.t - 1 || p.r > s.r + 1 || p.b > s.b + 1) bad(where + ' desktop ' + state, 'the picture leaves its box: ' + JSON.stringify(f));
          // Fit: the picture takes the box's width or its height.
          if (Math.abs(p.w - s.w) > 1.5 && Math.abs(p.h - s.h) > 1.5) bad(where + ' desktop ' + state, 'the picture does not fill its box: ' + JSON.stringify(f));
          if (f.scroll > 1 && !mayScroll) bad(where + ' desktop ' + state, 'the page scrolls by ' + f.scroll + 'px');
          return f;
        };
        await page.waitForFunction(() => window.__wss.some(x => /desktop\/ws/.test(x.url)));
        await page.evaluate(() => window.__wss.filter(x => /desktop\/ws/.test(x.url)).pop().onmessage({data: JSON.stringify({type: 'hello', input: true,
          codec: 'avc1.42001f', width: 1920, height: 1080, encoder: 'libx264', displays: [{width: 1920, height: 1080}, {width: 2560, height: 1440}]})}));
        await page.waitForFunction(() => window.remohopDesktop.view().stream.w === 1920);
        await sleep(200);
        const one = await fits('picture');
        await page.evaluate(() => { document.getElementById('d-mute').hidden = false; });
        await sleep(200);
        const two = await fits('with Mute');
        // A narrow window: the picture comes first.
        if (phone && one.stage.h < 0.6 * one.vh) bad(where + ' desktop', 'the picture\'s box has ' + Math.round(one.stage.h) + ' of ' + one.vh + 'px');
        if (w > 700 && w <= 900 && two.rows < 2) bad(where + ' desktop', 'the toolbar did not wrap, the check proves nothing: ' + two.rows);
        if (one.rows !== two.rows && Math.abs(one.stage.h - two.stage.h) < 1) bad(where + ' desktop', 'the picture\'s box kept its height when the toolbar wrapped');
        // The footer's notice opened: less room, the picture follows.
        await page.evaluate(() => { const d = document.querySelector('.foot details'); if (d) d.open = true; });
        await sleep(200);
        // (A window too short for the notice and the picture's minimum
        // height scrolls: only the picture's fit is checked.)
        if (!embed) {
          const n = await fits('notice open', true);
          if (n.stage.h >= two.stage.h) bad(where + ' desktop', 'the picture\'s box kept its height when the notice opened');
        }
        await page.evaluate(() => { const d = document.querySelector('.foot details'); if (d) d.open = false; });
        // Full screen: the picture fills the screen.
        await page.click('#d-fs');
        await sleep(300);
        const fs = await page.evaluate(() => { const b = document.getElementById('d-canvas').getBoundingClientRect(); return {l: b.left, t: b.top, r: b.right, b: b.bottom, vw: innerWidth, vh: innerHeight}; });
        if (fs.l < -1 || fs.t < -1 || fs.r > fs.vw + 1 || fs.b > fs.vh + 1 || (fs.r - fs.l < fs.vw - 2 && fs.b - fs.t < fs.vh - 2)) bad(where + ' desktop', 'full screen picture ' + JSON.stringify(fs));
        await page.evaluate(() => document.fullscreenElement ? document.exitFullscreen() : document.getElementById('d-exitfs').click());
        await sleep(300);
        await fits('after full screen');
        // Actual size: a picture bigger than its box scrolls, all of it
        // within reach (its left and top edges too).
        await page.click('#d-fit');
        await sleep(200);
        const act = await page.evaluate(() => { const s = document.getElementById('d-stage').getBoundingClientRect(), p = document.getElementById('d-canvas').getBoundingClientRect(); return {dl: p.left - s.left, dt: p.top - s.top}; });
        if (act.dl < -1 || act.dt < -1) bad(where + ' desktop', 'at actual size part of the picture is out of scrolling reach: ' + JSON.stringify(act));
        await page.click('#d-fit');
        out.checked++;

        // Terminal: it and its keys fit, with a phone's keyboard up too.
        await page.click('#tab-terminal');
        await sleep(250);
        const term = async state => {
          const t = await page.evaluate(() => {
            const vh = window.visualViewport.height, k = document.getElementById('t-keys'), r = document.getElementById('t-host').getBoundingClientRect();
            return {vh, host: r.bottom, hostH: r.height, keys: k.offsetParent ? k.getBoundingClientRect().bottom : null};
          });
          if (t.host > t.vh + 1 || (t.keys !== null && t.keys > t.vh + 1)) bad(where + ' terminal ' + state, 'below the visible height: ' + JSON.stringify(t));
          return t;
        };
        const t0 = await term('');
        if (phone && t0.keys === null) bad(where + ' terminal', 'no extra keys on a phone');
        if (phone) {
          await page.evaluate(() => window.setKeyboard(300));
          await sleep(200);
          const t1 = await term('keyboard up');
          if (t1.hostH >= t0.hostH) bad(where + ' terminal', 'the terminal did not make room for the keyboard');
          await page.evaluate(() => window.setKeyboard(0));
        }
        out.checked++;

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
