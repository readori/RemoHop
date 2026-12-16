// Drives the Desktop tab's full screen in headless Chromium (Playwright),
// against the stand-in gateway of runDesktopScript: the toolbar folds into
// a small handle at the top edge and unfolds while the pointer is on it,
// one Esc on the picture reaches the host and holding it leaves full
// screen, F11 on the picture goes in and out without reaching the host,
// the floating exit button leaves, and in view only F11 and one Esc work. Prints "RESULT <json>".
'use strict';
const {chromium} = require('playwright');
const sleep = ms => new Promise(r => setTimeout(r, ms));

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox']});
  const page = await browser.newPage({viewport: {width: 1200, height: 800}});
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  const out = {};
  const nws = () => page.evaluate(() => window.__wss.length);
  async function waitWS(n) {
    for (let i = 0; i < 100 && await nws() < n; i++) await sleep(50);
    if (await nws() < n) throw new Error('no WebSocket ' + n);
  }
  const deliver = m => page.evaluate(m => window.__wss[window.__wss.length - 1].onmessage({data: JSON.stringify(m)}), m);
  // look: where the toolbar is and whether it shows, the handle's box,
  // and the kind of full screen.
  const look = () => page.evaluate(() => {
    const $ = id => document.getElementById(id);
    const box = el => { const r = el.getBoundingClientRect(); return {x: r.left, y: r.top, w: r.width, h: r.height}; };
    const tb = document.querySelector('.toolbar'), st = $('d-stage');
    return {real: document.fullscreenElement === st, pseudo: st.classList.contains('pseudo-fs'),
      folded: tb.parentNode === $('d-fsbar'), aboveStage: tb.nextElementSibling === st,
      barHidden: $('d-fsbar').hidden, toolbarSeen: getComputedStyle(tb).visibility !== 'hidden' && box(tb).h > 1,
      toolbar: box(tb), handle: box($('d-fshandle')), inner: {w: innerWidth, h: innerHeight}};
  });
  // key sends a key event to the picture as the page gets it.
  const key = (type, code, repeat) => page.evaluate(([type, code, repeat]) => {
    const c = document.getElementById('d-canvas');
    c.focus();
    c.dispatchEvent(new KeyboardEvent(type, {code, key: code === 'Escape' ? 'Escape' : code, repeat, bubbles: true, cancelable: true}));
  }, [type, code, repeat]);
  const keysSent = () => page.evaluate(() => window.__sent.filter(m => m.type === 'key').map(m => m.code + (m.down ? '+' : '-')));
  try {
    await page.goto(process.env.PAGE_URL);
    await page.evaluate(() => window.SD.tabs.desktop.show('c1'));
    await waitWS(1);
    await deliver({type: 'hello', input: true, codec: 'avc1.42001f', width: 640, height: 480, encoder: 'libx264', displays: [{width: 640, height: 480}]});
    await sleep(300);
    out.before = await look();

    // Full screen from the toolbar: the bar folds into the handle.
    await page.click('#d-fs');
    await sleep(400);
    out.folded = await look();
    // The pointer on the handle unfolds the bar; away, it folds again.
    const h = out.folded.handle;
    await page.mouse.move(h.x + h.w / 2, h.y + h.h / 2);
    await sleep(150);
    out.hover = await look();
    await page.mouse.move(600, 500);
    await sleep(800);
    out.away = await look();
    // A tap on the handle unfolds it too; a click on the picture folds it.
    await page.evaluate(() => document.getElementById('d-fshandle').click());
    await page.mouse.move(600, 500);
    await sleep(150);
    out.tapped = await look();
    await page.evaluate(() => document.getElementById('d-canvas').dispatchEvent(new PointerEvent('pointerdown', {bubbles: true, pointerId: 1})));
    await sleep(800);
    out.tappedAway = await look();

    // One Esc goes to the host; full screen stays.
    await page.evaluate(() => { window.__sent.length = 0; });
    await key('keydown', 'Escape', false);
    await key('keyup', 'Escape', false);
    await sleep(100);
    out.escOnce = {sent: await keysSent(), look: await look()};
    // Esc held for over a second leaves; its repeats are not sent.
    await page.evaluate(() => { window.__sent.length = 0; });
    await key('keydown', 'Escape', false);
    for (let i = 0; i < 6; i++) { await sleep(100); await key('keydown', 'Escape', true); }
    out.escShort = await look();
    for (let i = 0; i < 8; i++) { await sleep(100); await key('keydown', 'Escape', true); }
    await key('keyup', 'Escape', false);
    await sleep(400);
    out.escHeld = {sent: await keysSent(), look: await look()};

    // F11 on the picture: in, then out, and the host never sees it.
    await page.evaluate(() => { window.__sent.length = 0; });
    await key('keydown', 'F11', false);
    await key('keyup', 'F11', false);
    await sleep(400);
    out.f11On = await look();
    await key('keydown', 'F11', false);
    await key('keyup', 'F11', false);
    await sleep(400);
    out.f11Off = {sent: await keysSent(), look: await look()};

    // The floating exit button.
    await page.click('#d-fs');
    await sleep(400);
    await page.evaluate(() => document.getElementById('d-exitfs').click());
    await sleep(400);
    out.exitButton = await look();

    // View only: the picture's keys do not reach the host, so F11 still
    // goes in and one Esc leaves.
    await page.click('#d-viewonly');
    await sleep(100);
    await page.evaluate(() => { window.__sent.length = 0; });
    await key('keydown', 'F11', false);
    await key('keyup', 'F11', false);
    await sleep(400);
    out.viewOnlyF11 = await look();
    await key('keydown', 'Escape', false);
    await key('keyup', 'Escape', false);
    await sleep(400);
    out.viewOnlyEsc = {sent: await keysSent(), look: await look()};
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  out.errors = errors;
  console.log('RESULT ' + JSON.stringify(out));
  await browser.close();
})();
