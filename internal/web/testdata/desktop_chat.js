// Drives the Desktop tab's chat panel (chat.js) in headless Chromium
// (Playwright), against the stand-in page of runDesktopScript with a fake
// chat API: the Chat button shows once the host has chat, counts unread
// messages while the panel is closed, the panel sends with Enter (Shift+
// Enter is a new line), shows every text as text, says why a message was
// refused, takes taps on a touch screen, and starts over for another host.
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

// The fake gateway: per host session, a state and the messages.
function fakeChat() {
  const g = window.__chat = {hosts: {P: {state: 'open', msgs: []}, Q: {state: 'chat_off', msgs: []}}, sent: [], fail: null, n: 0};
  g.page = (c, after) => {
    const h = g.hosts[c];
    return {state: h.state, max: 2000, last: h.msgs.length ? h.msgs[h.msgs.length - 1].n : 0, messages: h.msgs.filter(m => m.n > after)};
  };
  g.host = (c, text) => { g.hosts[c].msgs.push({n: ++g.n, from: 'host', text, at: Date.now()}); };
  const install = () => {
    window.SD.json = async (method, path, body, params) => {
      if (method !== 'GET' || path !== 'chat') throw new Error('unexpected ' + method + ' ' + path);
      const after = Number(params.after);
      for (let i = 0; params.wait === '1' && i < 20 && !g.page(params.c, after).messages.length; i++) await new Promise(r => setTimeout(r, 25));
      return g.page(params.c, after);
    };
    window.SD.api = async (method, path, body) => {
      g.sent.push({method, path, body});
      if (g.fail) { const e = new Error(g.fail); e.code = g.fail; throw e; }
      g.hosts[body.c].msgs.push({n: ++g.n, from: 'me', text: body.text, at: Date.now()});
      return {ok: true};
    };
  };
  if (window.SD) install(); else document.addEventListener('DOMContentLoaded', install);
}

(async () => {
  const browser = await chromium.launch({args: ['--no-sandbox']});
  const ctx = await browser.newContext({viewport: {width: 1200, height: 800}, hasTouch: true});
  const page = await ctx.newPage();
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  await page.addInitScript(fakeDecoder);
  await page.addInitScript(fakeChat);
  const out = {};
  const look = () => page.evaluate(() => {
    const b = document.getElementById('d-chat'), badge = document.getElementById('d-chatbadge'), box = document.getElementById('d-chatbox');
    const items = [...document.querySelectorAll('#d-chatlist li')];
    return {button: !b.hidden, expanded: b.getAttribute('aria-expanded') === 'true', label: b.getAttribute('aria-label') || '',
      badge: badge.hidden ? '' : badge.textContent, open: !box.hidden,
      items: items.map(li => ({cls: li.className, text: li.querySelector('.ctext').textContent})),
      markup: !!document.querySelector('#d-chatlist img, #d-chatlist b'),
      state: document.getElementById('d-chatstate').hidden ? '' : document.getElementById('d-chatstate').textContent,
      err: document.getElementById('d-chaterr').textContent,
      input: document.getElementById('d-chatin').value, inputDisabled: document.getElementById('d-chatin').disabled,
      focus: document.activeElement && document.activeElement.id,
      sent: window.__chat.sent.map(s => s.body)};
  });
  const until = async (cond, what) => {
    for (let i = 0; i < 100; i++) { const l = await look(); if (cond(l)) return l; await sleep(30); }
    throw new Error('timed out waiting for ' + what + ': ' + JSON.stringify(await look()));
  };
  try {
    await page.goto(process.env.PAGE_URL);
    // The stand-in page leaves chat.js out (other tests count API calls).
    await page.addScriptTag({url: '/chat.js'});
    await page.evaluate(() => window.SD.tabs.desktop.show('P'));
    out.shown = await until(l => l.button, 'the Chat button');
    await page.evaluate(() => window.__chat.host('P', 'hello from the host'));
    out.unread = await until(l => l.badge === '1', 'an unread count');
    await page.evaluate(() => window.__chat.host('P', '<img src=x onerror="window.__xss=1"><b>bold</b>'));
    out.unread2 = await until(l => l.badge === '2', 'a second unread');
    await page.click('#d-chat');
    out.opened = await look();

    await page.fill('#d-chatin', 'first line');
    await page.press('#d-chatin', 'Shift+Enter');
    await page.type('#d-chatin', 'second line');
    out.multiline = await look();
    await page.press('#d-chatin', 'Enter');
    out.sent = await until(l => l.items.length === 3, 'the sent message');
    if (process.env.REMOHOP_SHOTS) await page.screenshot({path: require('path').join(process.env.REMOHOP_SHOTS, 'console-chat.png')});

    await page.fill('#d-chatin', 'x'.repeat(2001));
    await page.press('#d-chatin', 'Enter');
    out.tooLong = await look();
    await page.evaluate(() => { window.__chat.fail = 'chat_too_fast'; });
    await page.fill('#d-chatin', 'again');
    await page.click('#d-chatsend');
    out.tooFast = await until(l => l.err !== '', 'the refusal');
    await page.evaluate(() => { window.__chat.fail = null; });

    // Closed panel: a new message counts again; opening clears it.
    await page.click('#d-chatclose');
    await page.evaluate(() => window.__chat.host('P', 'are you there?'));
    out.closedUnread = await until(l => l.badge === '1', 'unread with the panel closed');

    // A tap on a touch screen reaches the text box, not the picture.
    await page.click('#d-chat');
    await page.tap('#d-chatin');
    out.tapped = await look();

    // Another tab and back: the conversation stays and is not news.
    await page.evaluate(() => { window.SD.tabs.desktop.hide(); window.SD.tabs.desktop.show('P'); });
    await sleep(200);
    out.back = await look();

    // Another host, with chat off: nothing carries over, no button.
    await page.evaluate(() => { window.SD.tabs.desktop.hide(); window.SD.tabs.desktop.show('Q'); });
    await sleep(300);
    out.other = await look();
    out.xss = await page.evaluate(() => !!window.__xss);
  } catch (e) {
    out.fatal = String(e && e.stack || e);
  }
  out.errors = errors;
  console.log('RESULT ' + JSON.stringify(out));
  await browser.close();
})();
