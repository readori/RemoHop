// chat.js: chat with the person at the host, from the Desktop tab
// (docs/design/session-chat.md). The page long-polls the gateway for the
// host session's messages from the moment a desktop view opens, so the
// toolbar's Chat button can count unread ones while the panel is closed.
// Message text only ever goes in with textContent.
'use strict';
(function () {
  const $ = id => document.getElementById(id);
  const SD = window.SD;
  const btn = $('d-chat'), box = $('d-chatbox'), list = $('d-chatlist'), input = $('d-chatin'), badge = $('d-chatbadge');
  // conn: the host session the panel is for; gen: bumped at every change
  // of it, so an answer for an earlier one is dropped; last: the number of
  // the newest message shown; seen: the newest one the user has seen.
  // primed: the first answer for conn has come; what it brings is
  // history, not news (a reload, another tab's conversation).
  let conn = null, gen = 0, last = 0, seen = 0, max = 2000, state = '', unread = 0, sending = false, primed = false;
  const chat = window.remohopChat = {state: () => ({state, unread, last, open: !box.hidden})};

  function stateKey(s) {
    switch (s) {
      case 'chat_off': return 'd.chat.off';
      case 'no_chat': return 'd.chat.none';
      case 'closed': return 'd.chat.closed';
      case 'chat_refused': return 'd.chat.refused';
      case 'not_connected': return 'd.chat.notconn';
      case 'open': case '': return null;
    }
    return 'd.chat.unavailable';
  }
  function setState(s) {
    state = s;
    // The button shows once the host has answered about chat: with chat,
    // or without it (an older host, a phone, chat switched off), so that
    // the panel can say why there is none rather than the button being
    // missing. It stays if that changes while the panel matters.
    if (s === 'open' || s === 'no_chat' || s === 'chat_off') btn.hidden = false;
    const k = stateKey(s);
    SD.say($('d-chatstate'), k);
    $('d-chatstate').hidden = !k;
    const usable = s === 'open' || s === 'closed';
    input.disabled = !usable; $('d-chatsend').disabled = !usable || sending;
  }
  function setUnread(n) {
    unread = n;
    badge.hidden = !n;
    badge.textContent = n > 99 ? '99+' : String(n);
    if (n) SD.sayAttr(btn, 'aria-label', 'd.chat.unread', {n});
    else SD.sayAttr(btn, 'aria-label', 'd.chat');
  }
  function fmtTime(ms) {
    try { return new Date(ms).toLocaleTimeString([], {hour: '2-digit', minute: '2-digit'}); } catch (e) { return ''; }
  }
  function add(m) {
    const li = document.createElement('li');
    li.className = m.from === 'me' ? 'cmine' : 'ctheirs';
    const who = document.createElement('span'); who.className = 'who';
    SD.say(who, m.from === 'me' ? 'd.chat.me' : 'd.chat.host');
    const when = document.createElement('span'); when.className = 'hint';
    when.textContent = fmtTime(m.at);
    const text = document.createElement('div'); text.className = 'ctext';
    text.textContent = m.text;
    li.append(who, ' ', when, text);
    list.appendChild(li);
    while (list.children.length > 100) list.firstChild.remove();
    list.scrollTop = list.scrollHeight;
  }
  function take(pg) {
    max = pg.max || max;
    if (pg.last < last) { list.textContent = ''; last = 0; seen = 0; } // the gateway started over
    let fresh = 0;
    for (const m of pg.messages || []) {
      if (m.n <= last) continue;
      add(m);
      last = m.n;
      if (m.from !== 'me') fresh++;
    }
    if (!box.hidden && !document.hidden) seen = last;
    else if (fresh && primed) setUnread(unread + fresh);
    primed = true;
    setState(pg.state || '');
  }
  // The poll loop: at most one, for conn. Hiding the tab or another host
  // aborts it, its request in flight included: a long poll left hanging
  // holds one of the browser's few connections to the gateway.
  let loop = null; // {conn, ctrl}
  function startPoll() {
    if (loop && loop.conn === conn) return;
    stopPoll();
    const lp = loop = {conn, ctrl: new AbortController()};
    poll(lp);
  }
  function stopPoll() {
    if (loop) { loop.ctrl.abort(); loop = null; }
  }
  async function poll(lp) {
    const signal = lp.ctrl.signal;
    let wait = false, fails = 0;
    while (!signal.aborted) {
      try {
        const pg = await SD.json('GET', 'chat', undefined, {c: lp.conn, after: String(last), wait: wait ? '1' : '0'}, {signal});
        if (signal.aborted) return;
        take(pg);
        fails = 0;
        // A host without chat, or with it off, is asked again now and then
        // (the owner may switch it on), not held in a long poll.
        if (pg.state !== 'open' && pg.state !== 'closed') { await sleep(30000, signal); wait = false; continue; }
        wait = true;
      } catch (e) {
        if (signal.aborted) return;
        fails++;
        await sleep(Math.min(30000, 1000 * 2 ** Math.min(fails, 5)), signal);
        wait = false;
      }
    }
  }
  const sleep = (ms, signal) => new Promise(r => {
    const tm = setTimeout(r, ms);
    signal.addEventListener('abort', () => { clearTimeout(tm); r(); }, {once: true});
  });

  function openBox(on) {
    box.hidden = !on;
    btn.setAttribute('aria-expanded', String(on));
    if (on) {
      seen = last; setUnread(0);
      list.scrollTop = list.scrollHeight;
      SD.say($('d-chaterr'), null);
      if (!input.disabled) input.focus();
    }
  }
  btn.addEventListener('click', () => openBox(box.hidden));
  $('d-chatclose').addEventListener('click', () => { openBox(false); $('d-canvas').focus(); });
  document.addEventListener('visibilitychange', () => { if (!document.hidden && !box.hidden) { seen = last; setUnread(0); } });

  async function send() {
    const text = input.value.trim();
    if (!text || sending || !conn) return;
    if ([...text].length > max) { SD.say($('d-chaterr'), 'd.chat.toolong', {n: max}); return; }
    sending = true; $('d-chatsend').disabled = true;
    SD.say($('d-chaterr'), null);
    const c = conn;
    try {
      await SD.api('POST', 'chat', {c, text});
      if (c === conn) input.value = '';
    } catch (e) {
      if (c !== conn) return;
      const k = {chat_too_long: 'd.chat.toolong', chat_too_fast: 'd.chat.toofast', chat_off: 'd.chat.off', no_chat: 'd.chat.none',
        chat_closed: 'd.chat.closed', chat_bad_utf8: 'd.chat.bad', chat_refused: 'd.chat.refused', chat_failed: 'd.chat.unavailable',
        not_connected: 'd.chat.notconn', chat_empty: null}[e.code];
      if (k) SD.say($('d-chaterr'), k, {n: max});
      else if (k !== null) SD.say($('d-chaterr'), 'd.chat.failed', {msg: SD.errVar(e)});
    } finally {
      sending = false;
      setState(state);
      if (!box.hidden) input.focus();
    }
  }
  $('d-chatform').addEventListener('submit', e => { e.preventDefault(); send(); });
  // Enter sends; Shift+Enter starts a new line. Not while an input method
  // is composing (Chinese and Japanese input confirm with Enter).
  input.addEventListener('keydown', e => {
    if (e.key === 'Enter' && !e.shiftKey && !e.isComposing && e.keyCode !== 229) { e.preventDefault(); send(); }
  });

  // desktop.js calls these as its view opens for a host session, and as
  // it closes (another tab, another host). Closing pauses the poll and
  // keeps the conversation; the gateway keeps it too, so nothing is lost.
  chat.show = c => {
    if (c !== conn) {
      stopPoll();
      gen++; conn = c; last = 0; seen = 0; state = ''; primed = false;
      list.textContent = ''; input.value = '';
      setUnread(0); openBox(false); btn.hidden = true;
      SD.say($('d-chaterr'), null);
    }
    startPoll();
  };
  chat.hide = () => { stopPoll(); openBox(false); };
  SD.chat = chat;
})();
