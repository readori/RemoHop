// desktop.js: the Desktop tab. The WebCodecs viewer logic is a copy of the
// minimal parts of internal/svc/desktop/viewer.html (video down a WebSocket,
// acks and input up), adapted to the gateway's WebSocket protocol.
'use strict';
(function () {
  const $ = id => document.getElementById(id);
  const SD = window.SD;
  const P = window.RemoHopPointer; // pointer.js, shared with the standalone viewer
  const A = window.RemoHopAudio;   // audio.js, likewise
  const canvas = $('d-canvas'), g = canvas.getContext('2d', {alpha: false, desynchronized: true});
  // Wall-clock microseconds, the clock the gateway stamps capture times
  // with. performance.timeOrigin + performance.now() is not that clock: the
  // monotonic clock stops while the device sleeps or the app is suspended
  // (iOS), so after a while it lags the wall clock by seconds. Date.now()
  // is resynchronised every second for its milliseconds; performance.now()
  // adds the fraction between.
  let wallOff = Date.now() - performance.now();
  setInterval(() => { wallOff = Date.now() - performance.now(); }, 1000);
  const nowUs = () => (performance.now() + wallOff) * 1000;
  // A decoder with more than two frames queued for longer than behindMs,
  // or more than maxDecodeQueue at once, is behind: the page skips to the
  // next key frame and tells the host, which lowers its frame rate. A
  // burst of frames (Wi-Fi power saving delivers them in clumps) drains far
  // faster than that on any hardware decoder, and is no reason to skip,
  // which costs the host an encoder restart.
  const maxDecodeQueue = 6, behindMs = 100;
  let queuedSince = 0;
  // Heights to step down through when the decoder cannot take the stream
  // at the size the host sends (a phone that decodes 1440p but not 4K).
  const fallbackHeights = [2160, 1440, 1080, 720, 480];

  let ws = null, decoder = null, cfg = null, hello = null, gen = 0, conn = null;
  let configuring = false, pending = [], waitKey = true, ended = false;
  // viewOnly is the user's choice (the checkbox); a host that gives no
  // input makes the session view-only without changing it, so the next
  // session (to that host once fixed, or to another) has input again.
  // openedViewOnly: this session was opened view-only.
  let viewOnly = false, openedViewOnly = false, hostInput = false, fit = true, skippedSeq = -1;
  // Decoder errors with no frame decoded in between, and whether the
  // decoder was moved to software because of them (see newDecoder).
  let decodeErrors = 0, softwareDecode = false;
  // 10-bit video (the quality menu's "10-bit colour"), remembered on this
  // device; fallingBack while the host is asked for another codec.
  let tenBit = false, fallingBack = false;
  try { tenBit = localStorage.getItem('sd.tenbit') === '1'; } catch (e) { /* storage off */ }
  // How the video travels (the quality menu's "Real-time video"): auto
  // (QUIC datagrams with error correction where the path carries them),
  // realtime or stream; remembered on this device.
  const TRANSPORTS = ['auto', 'realtime', 'stream'];
  const TRANSPORT_KEYS = {auto: 'd.q.transport.auto', realtime: 'd.q.transport.realtime', stream: 'd.q.transport.stream'};
  let transport = 'auto';
  try { const v = localStorage.getItem('sd.transport'); if (TRANSPORTS.includes(v)) transport = v; } catch (e) { /* storage off */ }
  // swallowed: codes of the page's own shortcuts, kept from the host.
  const meta = new Map(), pressed = new Set(), buttons = new Set(), swallowed = new Set();
  const stats = {decoded: 0, skipped: 0, errors: 0, fps: 0, mbps: 0, latency: 0, rtt: 0, host: null, rt: null, wf: 0, wb: 0, ws: performance.now(), bytes: 0};
  window.remohopDesktop = {stats: () => Object.assign({}, stats, {hello, configured: !!decoder && decoder.state === 'configured'}),
                          cursor: () => cursorInfo(),
                          audio: () => Object.assign({}, sound.stats(), {on: sound.on, muted: sound.muted, wanted: au.wanted, ctxState: sound.ctxState()})};

  // The frame rate asked of the host: the menu's choice, or with Auto the
  // display's refresh rate when it is high (90, 120 Hz and more, capped at
  // 120), else 60. The refresh rate is measured from animation frames once
  // the page shows; the choice is remembered on this device.
  let displayHz = 60;
  function measureHz() {
    const d = []; let last = 0;
    const step = t => {
      if (last) d.push(t - last);
      last = t;
      if (d.length < 40) { requestAnimationFrame(step); return; }
      d.sort((a, b) => a - b);
      const med = d[d.length >> 1];
      if (med > 0) displayHz = Math.round(1000 / med);
    };
    requestAnimationFrame(step);
  }
  measureHz();
  const wantFPS = () => { const v = +$('d-fps').value; return v || (displayHz >= 85 ? Math.min(displayHz, 120) : 60); };
  try { const v = localStorage.getItem('sd.fps'); if (v && [...$('d-fps').options].some(o => o.value === v)) $('d-fps').value = v; } catch (e) { /* storage off */ }

  // msg shows key (with vars) over the picture; no key clears it.
  const msg = (key, vars, canRetry) => { SD.say($('d-msg'), key, vars); $('d-reconnect').hidden = !canRetry; };
  const send = o => { if (ws && ws.readyState === 1) ws.send(JSON.stringify(o)); };
  // toast shows key (with vars) for a few seconds: hints, never fine
  // print under the controls.
  let toastTimer = 0;
  function toast(key, vars) {
    const t = $('d-toast');
    SD.say(t, key, vars); t.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => { t.hidden = true; }, 5000);
  }
  const ewma = (o, v) => o === 0 ? v : o + (v - o) / 8;

  function b64(s) { const b = atob(s), a = new Uint8Array(b.length); for (let i = 0; i < b.length; i++) a[i] = b.charCodeAt(i); return a; }
  async function supported(c) { try { return (await VideoDecoder.isConfigSupported(c)).supported; } catch (e) { return false; } }

  // The codecs this browser decodes, and those it decodes at 10 bits
  // (AV1 at 10 bits, HEVC Main 10).
  async function decodable() {
    const out = {decode: [], decode10: []};
    if (typeof VideoDecoder === 'undefined') return out;
    for (const [name, codec, codec10] of [['av1', 'av01.0.08M.08', 'av01.0.08M.10'], ['hevc', 'hvc1.1.6.L123.90', 'hvc1.2.4.L123.90'], ['h264', 'avc1.42001f', '']]) {
      if (!await supported({codec})) continue;
      out.decode.push(name);
      if (codec10 && await supported({codec: codec10})) out.decode10.push(name);
    }
    return out;
  }
  // codecLabel names the stream's codec: AV1, HEVC or H.264, 10-bit when
  // it is, and the codec string.
  function codecLabel(h) {
    const c = h.codec || '';
    const name = c.startsWith('av01') ? 'AV1' : c.startsWith('avc1') ? 'H.264' : /^(hvc1|hev1)/.test(c) ? 'HEVC' : c;
    return `${name}${h.bit_depth === 10 ? ' ' + SD.t('d.hud.10bit') : ''} (${c})`;
  }
  // The host answers a decode_error (see codecFallback).
  let fallbackDone = null;
  // codecFallback asks the host for another codec (or for 8 bits instead
  // of 10) when this browser cannot decode the stream after all; true when
  // the host switches and a new hello follows, false for a host that
  // cannot (an older one) or has nothing else.
  async function codecFallback(h) {
    if (!h || !h.codec_fallback || fallingBack) return false;
    fallingBack = true;
    const r = await new Promise(resolve => {
      fallbackDone = resolve;
      send({type: 'decode_error', codec: h.codec});
      setTimeout(() => resolve({error: 'no answer'}), 15000);
    });
    fallbackDone = null; fallingBack = false;
    if (r.error) return false;
    toast(h.bit_depth === 10 ? 'd.fallback10' : 'd.fallback', {codec: codecLabel(h)});
    return true;
  }
  // cannotDecode runs when the decoder cannot take the stream: another
  // codec first, then the next smaller size, and with neither the page
  // says so instead of retrying forever.
  async function cannotDecode(h, height) {
    resetDecoder(); cfg = null;
    if (await codecFallback(h)) return;
    if (stepDown(height)) return;
    ended = true;
    msg('d.cannot', {codec: h ? codecLabel(h) : ''}, false); if (ws) ws.close();
  }

  function resetDecoder() {
    if (decoder && decoder.state !== 'closed') decoder.close();
    decoder = null; meta.clear(); pending = []; waitKey = true;
  }
  // A decoder can accept a configuration and then fail on every frame
  // (hardware decoders, Android's in particular). Two errors with no frame
  // decoded between move it to software; two more (or a decoder that
  // refuses the configuration in software too) ask the host for another
  // codec, then for the next smaller size (cannotDecode).
  function newDecoder() {
    decoder = new VideoDecoder({output: onFrame, error: e => {
      stats.errors++; decodeErrors++;
      if (!cfg) return;
      const unsupported = e && e.name === 'NotSupportedError';
      if (!softwareDecode && (decodeErrors >= 2 || unsupported)) {
        softwareDecode = true;
        cfg = Object.assign({}, cfg, {hardwareAcceleration: 'prefer-software'});
      } else if (decodeErrors >= 4 || unsupported) {
        decodeErrors = 0;
        cannotDecode(hello, cfg.codedHeight);
        return;
      }
      newDecoder(); decoder.configure(cfg); waitKey = true; requestKey();
    }});
  }
  // stepDown asks the host for the next size below height (it follows with
  // a new hello), and keeps it in the quality menu so a reconnect starts
  // there instead of stepping down again. false if there is none.
  function stepDown(height) {
    const next = fallbackHeights.find(v => v < height);
    if (!next || height <= 480) return false;
    resetDecoder(); cfg = null;
    if ([...$('d-quality').options].some(o => +o.value === next)) $('d-quality').value = String(next);
    send({type: 'config', max_height: next});
    return true;
  }
  // "behind" and "keyframe" go at most once a second each. One asked for
  // sooner is sent when the second is up, if the page still waits for a
  // key frame then: dropping it left the picture frozen until the host's
  // scheduled key frame when the decoder fell behind twice in a row.
  function limited(type) {
    const r = {last: -1e9, timer: null};
    const fire = () => { r.timer = null; r.last = performance.now(); send({type}); };
    r.send = force => {
      const wait = r.last + 1000 - performance.now();
      if (force || wait <= 0) { clearTimeout(r.timer); fire(); }
      else if (!r.timer) r.timer = setTimeout(() => { if (waitKey) fire(); else r.timer = null; }, wait);
    };
    return r;
  }
  const behindMsg = limited('behind'), keyMsg = limited('keyframe');
  const behind = () => behindMsg.send();
  const requestKey = force => keyMsg.send(force);
  setInterval(() => { if (skippedSeq >= 0 && (!decoder || decoder.decodeQueueSize === 0)) { send({type: 'ack', seq: skippedSeq}); skippedSeq = -1; } }, 50);

  async function open() {
    const my = ++gen;
    close(false);
    ended = false;
    msg('d.connecting', null, false);
    let t, dec;
    try { [t, dec] = await Promise.all([SD.ticket('ws'), decodable()]); } catch (e) { msg('raw', {s: SD.errVar(e)}, true); return; }
    if (my !== gen) return;
    if (!dec.decode.length) { msg('d.nocodec', null, false); return; }
    openedViewOnly = viewOnly;
    const params = {t, c: conn, decode: dec.decode.join(','), view_only: viewOnly ? '1' : '0'};
    if (dec.decode10.length) params.decode10 = dec.decode10.join(',');
    if (tenBit) params.ten_bit = '1';
    params.transport = transport;
    const mh = +$('d-quality').value; if (mh) params.max_height = mh;
    params.fps = wantFPS();
    // This page draws the host's pointer (see "The remote pointer").
    if (P) params.cursor = '1';
    const sock = new WebSocket(SD.wsURL('desktop/ws', params));
    sock.binaryType = 'arraybuffer';
    ws = sock;
    sock.onmessage = e => {
      if (my !== gen) return;
      if (typeof e.data === 'string') onText(JSON.parse(e.data));
      else if (A.isAudio(e.data)) sound.packet(e.data);
      else onVideo(e.data);
    };
    sock.onclose = () => { if (my !== gen) return; releaseAll(); resetDecoder(); resetCursor(); stopSound(); if (!ended) msg('d.disconnected', null, true); };
  }

  function close(clear) {
    if (ws) { try { ws.close(); } catch (e) { /* ignore */ } ws = null; }
    resetDecoder(); cfg = null; resetCursor(); stopSound();
    if (clear) msg(null);
  }

  function onText(m) {
    if (m.type === 'hello') onHello(m);
    else if (m.type === 'cursor') onCursor(m);
    else if (m.type === 'decode_error') { if (fallbackDone) fallbackDone(m); }
    else if (m.type === 'audio') onAudio(m);
    else if (m.type === 'audio_end') {
      sound.reset(); au.wanted = false; au.requesting = false;
      toast('d.audio.ended', {err: m.error || {k: 'd.closed'}});
      audioButtons();
    }
    else if (m.type === 'transport') { if (m.error) toast('d.transport.fail', {err: m.error}); }
    else if (m.type === 'stats') {
      stats.host = m.host; stats.rtt = m.rtt_ms; stats.rt = m.realtime || null;
      // The host cannot capture its screen right now (Windows' secure
      // desktop: a UAC prompt, the lock screen); the session goes on.
      const p = $('d-paused'), why = m.host && m.host.paused;
      if (why) SD.say(p, 'd.paused', {s: why});
      p.hidden = !why;
    } else if (m.type === 'end') {
      ended = true;
      $('d-paused').hidden = true;
      if (m.refused) msg('d.refused', {err: m.error}, true);
      else ended_(m.error);
      if (ws) ws.close();
    }
  }
  // ended_ shows why the session ended: the message's first part, with the
  // host's technical detail (every X display it tried, say) under Details.
  function ended_(err) {
    if (!err) { msg('d.ended', {err: {k: 'd.closed'}}, true); return; }
    const i = err.indexOf(' Details: ');
    msg('d.ended', {err: i < 0 ? err : err.slice(0, i)}, true);
    if (i < 0) return;
    const d = document.createElement('details');
    d.className = 'errdetail';
    const sum = document.createElement('summary');
    SD.say(sum, 'connect.details');
    const code = document.createElement('code');
    code.textContent = err.slice(i + 10);
    d.append(sum, code);
    $('d-msg').appendChild(d);
  }

  async function onHello(h) {
    hello = h;
    hostInput = !!h.input;
    // A session opened view-only has no input from the host either; the
    // box stays the user's to untick (which reopens the session).
    const cb = $('d-viewonly');
    cb.disabled = !hostInput && !openedViewOnly;
    cb.checked = viewOnly || !hostInput;
    // The host's owner let this session only watch (the desktop app's
    // default for a device it does not know): it can ask for control.
    $('d-askctl').hidden = hostInput || openedViewOnly;
    if (cur.locked && (!inputOK() || !h.relative)) document.exitPointerLock();
    lockButtons();
    scheduleCursor();
    if (au.wanted && !sound.on && !au.requesting) setAudio(true);
    // The monitor menu is rebuilt from every hello: another host has other
    // monitors.
    const ds = $('d-display');
    ds.textContent = '';
    if (h.displays && h.displays.length > 1) {
      const all = document.createElement('option'); all.value = '-1'; SD.say(all, 'd.monitor.all'); if (!(h.unsupported || {}).all_monitors) ds.appendChild(all);
      h.displays.forEach((d, i) => { const o = document.createElement('option'); o.value = String(i + 1); SD.say(o, 'd.monitor.n', {n: i + 1, w: d.width, h: d.height}); ds.appendChild(o); });
      ds.value = String(h.all_displays ? -1 : (h.display || 1));
    }
    ds.hidden = ds.options.length < 2;
    tenBitOption();
    const want = {codec: h.codec, codedWidth: h.width, codedHeight: h.height, optimizeForLatency: true, hardwareAcceleration: softwareDecode ? 'prefer-software' : 'prefer-hardware'};
    if (h.codec_config) want.description = b64(h.codec_config);
    // The same stream only if the avcC record is the same too: hardware
    // encoders change their SPS (HRD parameters) with the bitrate.
    const sameDesc = (a, b) => (!a && !b) || (a && b && a.length === b.length && a.every((v, i) => v === b[i]));
    if (cfg && cfg.codec === want.codec && cfg.codedWidth === want.codedWidth && cfg.codedHeight === want.codedHeight &&
        sameDesc(cfg.description, want.description) && decoder && decoder.state === 'configured') { waitKey = true; return; }
    configuring = true;
    if (!await supported(want)) {
      want.hardwareAcceleration = 'no-preference';
      if (!await supported(want)) {
        // Another codec, or a size this decoder takes (4K on a phone that
        // tops out at 1440p, say), which the host sends with a new hello,
        // rather than give up.
        configuring = false;
        cannotDecode(h, h.height);
        return;
      }
    }
    cfg = want; canvas.width = h.width; canvas.height = h.height; layout();
    if (!decoder || decoder.state === 'closed') newDecoder();
    decoder.configure(cfg);
    waitKey = true; configuring = false;
    msg(null);
    const q = pending; pending = []; q.forEach(onVideo);
    canvas.focus({preventScroll: true});
  }

  function onVideo(buf) {
    if (configuring) { pending.push(buf); return; }
    const dv = new DataView(buf);
    if (buf.byteLength < 30 || dv.getUint8(0) !== 0x56) return;
    const key = (dv.getUint8(1) & 1) === 1, seq = dv.getUint32(2), pts = Number(dv.getBigInt64(6)), cap = Number(dv.getBigInt64(14)), arr = Number(dv.getBigInt64(22));
    const data = new Uint8Array(buf, 30);
    stats.wb += data.length;
    const skip = () => { stats.skipped++; skippedSeq = seq; };
    if (!decoder || decoder.state !== 'configured') return skip();
    if (waitKey && !key) return skip();
    if (decoder.decodeQueueSize <= 2) queuedSince = 0;
    else if (!queuedSince) queuedSince = performance.now();
    if (!key && (decoder.decodeQueueSize > maxDecodeQueue || (queuedSince && performance.now() - queuedSince > behindMs))) {
      waitKey = true; queuedSince = 0; behind(); return skip();
    }
    waitKey = false;
    meta.set(pts, {seq, cap, arr});
    if (meta.size > 240) meta.delete(meta.keys().next().value);
    try { decoder.decode(new EncodedVideoChunk({type: key ? 'key' : 'delta', timestamp: pts, data})); }
    catch (e) { stats.errors++; waitKey = true; requestKey(); skip(); }
  }

  // A decoded frame is acknowledged before it is drawn: the decoder keeps
  // up, and the host's flow control should not wait on the page's paint.
  function onFrame(frame) {
    const m = meta.get(frame.timestamp); meta.delete(frame.timestamp);
    stats.decoded++; decodeErrors = 0;
    if (m) {
      send({type: 'ack', seq: Math.max(m.seq, skippedSeq)});
      if (m.seq >= skippedSeq) skippedSeq = -1;
    }
    g.drawImage(frame, 0, 0, canvas.width, canvas.height);
    frame.close(); stats.wf++;
    if (m && m.cap > 0) {
      const ms = (nowUs() - m.cap) / 1000;
      if (ms > -50 && ms < 10000) stats.latency = ewma(stats.latency, Math.max(ms, 0.1));
    }
  }

  function layout() {
    const stage = $('d-stage');
    if (!fit) {
      // Actual size: one stream pixel on one device pixel, so the picture
      // stays sharp on a HiDPI screen instead of being magnified by
      // devicePixelRatio.
      const dpr = window.devicePixelRatio || 1;
      canvas.style.width = canvas.width / dpr + 'px'; canvas.style.height = canvas.height / dpr + 'px';
    } else {
      const w = stage.clientWidth, h = stage.clientHeight;
      const s = Math.min(w / canvas.width, h / canvas.height);
      canvas.style.width = Math.max(1, Math.floor(canvas.width * s)) + 'px';
      canvas.style.height = Math.max(1, Math.floor(canvas.height * s)) + 'px';
    }
    scheduleCursor();
  }
  addEventListener('resize', layout);
  $('d-stage').addEventListener('scroll', () => scheduleCursor());

  // ---- The remote pointer. A host that can (hello.cursor) leaves its
  // pointer out of the video and sends its shape, position and visibility
  // instead. The page shows that shape as the picture's CSS cursor, which
  // the browser moves at the mouse's own rate however long frames take to
  // come back, scaled to the picture's size on screen and sharp at the
  // display's pixel ratio. It also draws the pointer where the host says
  // it is (#d-rcursor) when the local one cannot stand for it: in a
  // view-only session, while the mouse is outside the picture or locked,
  // on a touch screen, and after a remote application moved the pointer
  // itself, until the mouse moves again. A hidden remote pointer (a game)
  // hides the local one over the picture too, and the page offers to lock
  // the mouse. The same as the standalone viewer (viewer.html), with the
  // shared parts in pointer.js.
  const cur = {
    shapes: P.shapes(() => scheduleCursor()),
    cssNow: null,
    state: null,         // {id, x, y, visible}: host pixels from the captured area's top-left
    inside: false,       // a mouse is over the picture
    warped: false,       // the remote pointer is not where this page put it
    placed: P.placed(),  // where this page recently put the pointer
    locked: false,       // the mouse is locked to the picture (Pointer Lock)
    hiddenAt: 0,         // when the remote pointer was hidden, 0 while it shows
    suggested: false,    // the lock was suggested for this hiding
    suggestTimer: 0,
    auto: false,         // Auto lock: the next click locks while the remote pointer is hidden
    overlay: null, raf: 0,
  };
  try { cur.auto = localStorage.getItem('sd.autolock') === '1'; } catch (e) { /* storage off */ }

  function resetCursor() {
    cur.state = null; cur.warped = false; cur.hiddenAt = 0; cur.suggested = false;
    cur.shapes.clear(); cur.placed.clear();
    if (cur.locked) document.exitPointerLock();
    scheduleCursor();
  }
  function onCursor(m) {
    cur.shapes.add(m.shapes);
    const s = m.state;
    if (!s) return;
    if (!s.visible && !cur.hiddenAt) cur.hiddenAt = performance.now();
    if (s.visible) { cur.hiddenAt = 0; cur.suggested = false; }
    cur.warped = remoteMoved(s);
    cur.state = s;
    scheduleCursor();
  }
  // CSS pixels per host pixel.
  function cursorScale() {
    if (!hello || !hello.screen_width) return 1;
    return canvas.getBoundingClientRect().width / hello.screen_width || 1;
  }
  // remoteMoved tells whether the pointer's new position is one this page
  // did not put it at: an application (or someone at the host) moved it.
  function remoteMoved(s) {
    const prev = cur.state;
    if (!prev || (prev.x === s.x && prev.y === s.y)) return cur.warped;
    if (!inputOK() || cur.locked) return false;
    const tol = 2 + 1 / Math.max(cursorScale(), 0.01);
    return !cur.placed.near(s.x, s.y, tol, 1000 + stats.rtt);
  }
  // noteSent records where an absolute move puts the remote pointer (p in
  // fractions of the picture, as sent).
  function noteSent(p) {
    if (!hello || !hello.cursor) return;
    cur.placed.add(Math.round(p.x * (hello.screen_width - 1)), Math.round(p.y * (hello.screen_height - 1)));
    if (cur.warped) { cur.warped = false; scheduleCursor(); }
  }
  function scheduleCursor() {
    if (!cur.raf) cur.raf = requestAnimationFrame(() => { cur.raf = 0; applyCursor(); });
  }
  function applyCursor() {
    const k = cursorScale(), h = hello || {};
    const v = P.look({on: !!h.cursor, input: inputOK(), state: cur.state, shapes: cur.shapes, k,
                      w: h.screen_width, h: h.screen_height, locked: cur.locked, inside: cur.inside,
                      warped: cur.warped, inVideo: inputOK() ? 'crosshair' : 'default'});
    if (cur.cssNow !== v.css) { cur.cssNow = v.css; P.setCSS(canvas, v.css); }
    drawOverlay(v.overlay ? cur.state : null, v.shape, k);
    suggestLock();
  }
  // drawOverlay draws the remote pointer where the host says it is (s
  // null: nowhere), with shape sh or a plain arrow. It lives in the stage,
  // so it scrolls and goes full screen with the picture.
  function drawOverlay(s, sh, k) {
    const o = $('d-rcursor');
    if (!s) { o.hidden = true; cur.overlay = null; return; }
    const hot = P.paint(o, sh, k);
    const st = $('d-stage'), r = canvas.getBoundingClientRect(), sr = st.getBoundingClientRect();
    const x = r.left - sr.left - st.clientLeft + st.scrollLeft + s.x * k;
    const y = r.top - sr.top - st.clientTop + st.scrollTop + s.y * k;
    o.style.transform = `translate(${x - hot.x}px, ${y - hot.y}px)`;
    o.hidden = false;
    cur.overlay = {x: r.left + s.x * k, y: r.top + s.y * k, id: sh ? s.id : 0};
  }
  // suggestLock offers the mouse lock once the remote pointer has been
  // hidden for a moment (a game hid it) while the mouse is over the
  // picture.
  function suggestLock() {
    if (!cur.hiddenAt || cur.suggested || cur.locked || !cur.inside || !canLock()) return;
    const wait = cur.hiddenAt + 500 - performance.now();
    if (wait > 0) {
      if (!cur.suggestTimer) cur.suggestTimer = setTimeout(() => { cur.suggestTimer = 0; scheduleCursor(); }, wait + 10);
      return;
    }
    cur.suggested = true;
    toast(cur.auto ? 'd.hidden.auto' : 'd.hidden');
  }
  function cursorInfo() {
    return {on: !!(hello && hello.cursor), css: canvas.style.cursor, state: cur.state, shapes: cur.shapes.size(),
            decoded: cur.shapes.decoded(), overlay: cur.overlay, overlayTransform: $('d-rcursor').style.transform,
            locked: cur.locked, warped: cur.warped, inside: cur.inside, auto: cur.auto};
  }

  // Mouse lock (Pointer Lock) for games and 3D apps: the mouse's movement
  // goes to the host as relative moves (move_by), its buttons without a
  // position (rel), and the local pointer disappears. Only for a host
  // that takes relative input (hello.relative), with input on.
  const canLock = () => !!(hello && hello.relative && inputOK() && canvas.requestPointerLock);
  function lockPointer() {
    if (!canLock() || cur.locked) return;
    canvas.focus();
    P.lock(canvas, e => toast('d.lockfail', {err: String(e && e.message || e)}));
  }
  function toggleLock() {
    if (cur.locked) document.exitPointerLock();
    else lockPointer();
  }
  function lockButtons() {
    const b = $('d-plock');
    b.disabled = !canLock() && !cur.locked;
    b.setAttribute('aria-pressed', String(cur.locked));
    SD.say(b, cur.locked ? 'd.punlock' : 'd.plock');
    SD.sayAttr(b, 'title', hello && !inputOK() ? 'd.plock.noinput' : hello && !hello.relative ? 'd.plock.norel' : 'd.plock.title');
    $('d-plauto').setAttribute('aria-pressed', String(cur.auto));
  }
  document.addEventListener('pointerlockchange', () => {
    const was = cur.locked;
    cur.locked = document.pointerLockElement === canvas;
    if (cur.locked !== was) {
      lockButtons();
      if (cur.locked) toast('d.locked');
    }
    scheduleCursor();
  });
  document.addEventListener('pointerlockerror', () => toast('d.lockrefused'));
  $('d-plock').addEventListener('click', () => toggleLock());
  $('d-plauto').addEventListener('click', () => {
    cur.auto = !cur.auto;
    try { localStorage.setItem('sd.autolock', cur.auto ? '1' : '0'); } catch (e) { /* storage off */ }
    lockButtons();
    canvas.focus();
  });
  lockButtons();

  // ---- Audio: the host's sound, played by audio.js (shared with the
  // standalone viewer). The gateway opens the host's audio stream when
  // the page asks, and says why when the host cannot give it.
  const sound = A.player(nowUs, () => stats.latency);
  const au = {wanted: false, requesting: false};
  function audioButtons() {
    const b = $('d-audio'), m = $('d-mute');
    b.setAttribute('aria-pressed', String(sound.on || au.requesting));
    SD.say(b, sound.stalled() ? 'd.audio.stalled' : 'd.audio');
    m.hidden = !sound.on;
    m.setAttribute('aria-pressed', String(sound.muted));
    SD.say(m, sound.muted ? 'd.unmute' : 'd.mute');
  }
  setInterval(audioButtons, 500);
  // Browsers start sound only after a user gesture on the page.
  for (const ev of ['pointerdown', 'keydown']) {
    addEventListener(ev, () => { if (sound.ctxState() === 'suspended') sound.resume().then(audioButtons); }, true);
  }
  async function setAudio(on) {
    if (!on) {
      au.wanted = false; au.requesting = false;
      send({type: 'audio', on: false});
      sound.reset(); audioButtons();
      return;
    }
    const why = await A.unsupported();
    if (why) { toast(why === 'nodecoder' ? 'd.audio.nodecoder' : 'd.audio.noopus'); return; }
    au.wanted = true; au.requesting = true;
    sound.prepare();
    send({type: 'audio', on: true});
    audioButtons();
  }
  function onAudio(m) {
    au.requesting = false;
    if (m.error) {
      au.wanted = false; sound.reset();
      toast('d.audio.failed', {err: m.error});
    } else if (m.on && au.wanted) {
      sound.begin();
      if (m.audio && m.audio.warning) toast('raw', {s: m.audio.warning});
    }
    audioButtons();
  }
  // stopSound: the session ended; the page asks again on the next hello
  // (a reconnect) if the sound is still wanted.
  function stopSound() { sound.reset(); au.requesting = false; audioButtons(); }
  $('d-audio').addEventListener('click', () => { setAudio(!(sound.on || au.requesting)); canvas.focus(); });
  $('d-mute').addEventListener('click', () => { sound.mute(!sound.muted); audioButtons(); canvas.focus(); });
  document.addEventListener('fullscreenchange', () => {
    if (!document.fullscreenElement && navigator.keyboard && navigator.keyboard.unlock) navigator.keyboard.unlock();
    layout();
  });

  // Sliding window of counter samples for the "last 10 s" HUD values.
  const WINDOW_MS = 10000;
  let samples = [];
  const num = v => (typeof v === 'number' && isFinite(v) && v > 0) ? v : 0;
  function recentDeltas(t, dropped, skipped) {
    dropped = num(dropped); skipped = num(skipped);
    const last = samples[samples.length - 1];
    if (last && (dropped < last.dropped || skipped < last.skipped)) samples = []; // counter reset
    samples.push({t, dropped, skipped});
    // Keep the newest sample at or before now-10s as baseline; drop older ones.
    let i = 0;
    while (i + 1 < samples.length && samples[i + 1].t <= t - WINDOW_MS) i++;
    if (i > 0) samples = samples.slice(i);
    const base = samples[0];
    return {dropped: Math.max(0, dropped - base.dropped), skipped: Math.max(0, skipped - base.skipped)};
  }

  setInterval(() => {
    const t = performance.now(), dt = (t - stats.ws) / 1000;
    if (dt >= 0.5) { stats.fps = stats.wf / dt; stats.mbps = stats.wb * 8 / dt / 1e6; stats.wf = 0; stats.wb = 0; stats.ws = t; }
    if (!hello) return;
    const h = stats.host || {}, tr = SD.t;
    // Sampled while the HUD is hidden too, so that opening it shows the
    // last 10 s rather than everything since it was last open.
    const recent = recentDeltas(t, h.dropped, stats.skipped);
    if ($('d-hud').hidden) return;
    $('d-hud').textContent = `${hello.width}×${hello.height} ${codecLabel(hello)}\n${hello.encoder}${hello.hardware ? ' (GPU)' : ' (CPU)'} ${((h.bitrate || hello.bitrate || 0) / 1e6).toFixed(0)} Mbit/s\n` +
      `${stats.fps.toFixed(0)} fps ${stats.mbps.toFixed(2)} Mbit/s` + (h.pipeline_ms ? ` (${tr('d.hud.encode')} ${h.pipeline_ms.toFixed(0)} ms)` : '') + `\n${tr('d.hud.latency')} ${stats.latency ? stats.latency.toFixed(0) + ' ms' : tr('d.hud.na')} ${tr('d.hud.rtt')} ${stats.rtt.toFixed(1)} ms\n` +
      tr('d.hud.host', {fps: (h.fps || 0).toFixed(0), total: num(h.dropped), recent: recent.dropped}) + (h.restarts ? ' ' + tr('d.hud.restarts', {n: h.restarts}) : '') +
      (stats.skipped ? ' ' + tr('d.hud.skipped', {total: num(stats.skipped), recent: recent.skipped}) : '') + '\n' + tr(inputOK() ? 'd.hud.input' : 'd.hud.viewonly') +
      ' ' + tr(hello.cursor ? 'd.hud.ptr.page' : 'd.hud.ptr.video') + (cur.locked ? ' ' + tr('d.hud.locked') : '') +
      (sound.on ? '\n' + tr('d.hud.audio', {buf: sound.stats().bufMs.toFixed(0), delay: sound.stats().delayMs.toFixed(0)}) : '') +
      (h.transport === 'realtime' ? '\n' + tr('d.hud.realtime', {loss: (h.loss_pct || 0).toFixed(1), fec: (h.fec_pct || 0).toFixed(0), fixed: num((stats.rt || {}).recovered || 0), lost: num((stats.rt || {}).lost || 0)})
        : h.transport === 'stream' ? '\n' + tr('d.hud.stream') : '');
  }, 500);

  // ---- input ----
  const inputOK = () => hostInput && !viewOnly;
  function pos(e) {
    const r = canvas.getBoundingClientRect();
    return {x: Math.min(1, Math.max(0, (e.clientX - r.left) / r.width)), y: Math.min(1, Math.max(0, (e.clientY - r.top) / r.height))};
  }
  // Buttons follow e.buttons, compared with what was sent: Pointer Events
  // fire pointerdown only for the first button pressed and pointerup only
  // for the last one released, and report a second button as a
  // pointermove, so a chord (left held, right clicked) would otherwise
  // lose the right press and leave the left one stuck down on the host.
  const bitButton = [0, 2, 1, 3, 4]; // bits of e.buttons -> DOM button numbers
  let btnMask = 0;
  function syncButtons(e, mask) {
    const changed = mask ^ btnMask;
    if (!changed) return false;
    // A locked mouse has no position: its buttons act where the remote
    // pointer is.
    const p = cur.locked ? {rel: true} : pos(e);
    if (!cur.locked) noteSent(p);
    bitButton.forEach((b, i) => {
      if (!(changed & (1 << i))) return;
      const down = !!(mask & (1 << i));
      if (down) buttons.add(b); else buttons.delete(b);
      send({type: 'button', button: b, down, ...p});
    });
    btnMask = mask;
    return true;
  }
  function maskOf(e, down) {
    if (typeof e.buttons === 'number' && (e.buttons || !down)) return e.buttons & 31;
    const i = bitButton.indexOf(e.button);
    if (i < 0) return btnMask;
    return down ? btnMask | (1 << i) : btnMask & ~(1 << i);
  }
  // A mouse over the picture shows the CSS cursor; a touch has none, so
  // the page keeps drawing the remote pointer for it.
  const hover = e => e.pointerType === 'mouse';
  canvas.addEventListener('pointermove', e => {
    if (!inputOK()) return;
    if (cur.locked) {
      if (!syncButtons(e, maskOf(e, false)) && (e.movementX || e.movementY)) {
        send({type: 'move_by', dx: e.movementX, dy: e.movementY});
      }
      return;
    }
    if (hover(e) && !cur.inside) { cur.inside = true; scheduleCursor(); }
    if (syncButtons(e, maskOf(e, false))) return;
    const p = pos(e);
    noteSent(p);
    send({type: 'move', ...p});
  });
  canvas.addEventListener('pointerenter', e => { if (hover(e)) { cur.inside = true; scheduleCursor(); } });
  canvas.addEventListener('pointerleave', e => { if (hover(e)) { cur.inside = false; scheduleCursor(); } });
  canvas.addEventListener('pointerdown', e => {
    canvas.focus();
    if (!inputOK()) return;
    e.preventDefault();
    // Auto lock: a click while the remote pointer is hidden locks the
    // mouse, and is not passed on.
    if (cur.auto && !cur.locked && cur.hiddenAt && hello && hello.cursor && canLock()) {
      lockPointer();
      return;
    }
    if (!cur.locked) canvas.setPointerCapture(e.pointerId);
    syncButtons(e, maskOf(e, true));
  });
  canvas.addEventListener('pointerup', e => {
    if (!inputOK()) return;
    e.preventDefault();
    syncButtons(e, maskOf(e, false));
  });
  // A cancelled pointer (a touch taken over by the browser) lets go.
  canvas.addEventListener('pointercancel', e => { if (inputOK()) syncButtons(e, 0); });
  canvas.addEventListener('contextmenu', e => e.preventDefault());
  canvas.addEventListener('wheel', e => {
    if (!inputOK()) return;
    e.preventDefault();
    const k = e.deltaMode === 1 ? 1 / 3 : e.deltaMode === 2 ? 1 : 1 / 100;
    send({type: 'wheel', dx: e.deltaX * k, dy: e.deltaY * k});
  }, {passive: false});
  // A held key repeats: the browser's repeated keydowns are forwarded (not
  // for modifiers), because only an X11 host repeats an injected key by
  // itself (and ignores the extra presses); Windows and macOS produce
  // autorepeat below where input is injected.
  const noRepeat = new Set(['ShiftLeft', 'ShiftRight', 'ControlLeft', 'ControlRight', 'AltLeft', 'AltRight',
                            'MetaLeft', 'MetaRight', 'OSLeft', 'OSRight', 'CapsLock', 'NumLock', 'ScrollLock', 'Fn']);
  canvas.addEventListener('keydown', e => {
    if (!inputOK()) return;
    e.preventDefault(); e.stopPropagation();
    if (!e.code) return;
    // The page's own shortcut, kept from the host: Ctrl+Alt+Shift+M locks
    // or releases the mouse.
    if (P.isLockKey(e)) {
      if (!e.repeat) toggleLock();
      swallowed.add(e.code);
      return;
    }
    if (e.repeat && pressed.has(e.code) && noRepeat.has(e.code)) return;
    pressed.add(e.code); send({type: 'key', code: e.code, down: true});
  });
  canvas.addEventListener('keyup', e => {
    if (!inputOK()) return;
    e.preventDefault();
    if (!e.code || swallowed.delete(e.code)) return;
    pressed.delete(e.code); send({type: 'key', code: e.code, down: false});
  });
  function releaseAll() { btnMask = 0; swallowed.clear(); if (pressed.size || buttons.size) { pressed.clear(); buttons.clear(); send({type: 'release_all'}); } }
  canvas.addEventListener('blur', releaseAll);
  addEventListener('blur', releaseAll);
  document.addEventListener('visibilitychange', () => { if (document.hidden) releaseAll(); });

  // ---- toolbar ----
  $('d-viewonly').addEventListener('change', () => {
    viewOnly = $('d-viewonly').checked;
    // A session opened view-only has no input on the host: input needs a
    // new one.
    if (!viewOnly && openedViewOnly) { open(); return; }
    if (viewOnly) releaseAll();
    send({type: 'view_only', on: viewOnly});
    if (viewOnly && cur.locked) document.exitPointerLock();
    lockButtons();
    scheduleCursor();
  });
  $('d-fit').addEventListener('click', () => { fit = !fit; $('d-fit').setAttribute('aria-pressed', String(fit)); SD.say($('d-fit'), fit ? 'd.fit' : 'd.actual'); layout(); });
  $('d-key').addEventListener('click', () => { requestKey(true); canvas.focus(); });
  $('d-stats').addEventListener('click', () => { const h = $('d-hud'); h.hidden = !h.hidden; $('d-stats').setAttribute('aria-pressed', String(!h.hidden)); });
  $('d-reconnect').addEventListener('click', open);
  $('d-askctl').addEventListener('click', async () => {
    const b = $('d-askctl'), c = conn;
    b.disabled = true;
    SD.say(b, 'd.asking');
    try {
      await SD.api('POST', 'access', {c, features: ['input']});
      if (c === conn) open(); // a new stream gets the input the host now allows
    } catch (e) { msg('d.askfailed', {msg: SD.errVar(e)}, false); setTimeout(() => { if (c === conn && !ended) msg(null); }, 6000); }
    finally { b.disabled = false; SD.say(b, 'd.askctl'); }
  });
  // The quality menu: a size limit, or "10-bit colour", which switches
  // 10-bit video on or off (smoother gradients where the host's encoder
  // and this browser can; the colours stay SDR) and leaves the size as it
  // was.
  let qualityValue = $('d-quality').value;
  function tenBitOption() {
    const o = $('d-tenbit');
    if (!o) return;
    SD.say(o, tenBit ? 'd.q.tenbit.on' : 'd.q.tenbit.off');
    o.disabled = !(hello && (hello.ten_bit_available || hello.bit_depth === 10));
    if (o.disabled) SD.sayAttr(o, 'title', 'd.q.tenbit.na'); else { o.removeAttribute('title'); o.removeAttribute('data-i18n-title'); }
  }
  tenBitOption();
  // "Real-time video" cycles auto, on (realtime) and off (stream), and
  // switches the running session.
  function transportOption() {
    const o = $('d-transport');
    if (o) SD.say(o, TRANSPORT_KEYS[transport]);
  }
  transportOption();
  $('d-quality').addEventListener('change', () => {
    if ($('d-quality').value === 'transport') {
      $('d-quality').value = qualityValue;
      transport = TRANSPORTS[(TRANSPORTS.indexOf(transport) + 1) % TRANSPORTS.length];
      try { localStorage.setItem('sd.transport', transport); } catch (e) { /* storage off */ }
      transportOption();
      send({type: 'transport', transport});
      return;
    }
    if ($('d-quality').value === 'tenbit') {
      $('d-quality').value = qualityValue;
      tenBit = !tenBit;
      try { localStorage.setItem('sd.tenbit', tenBit ? '1' : '0'); } catch (e) { /* storage off */ }
      tenBitOption();
      send({type: 'config', ten_bit: tenBit});
      return;
    }
    qualityValue = $('d-quality').value;
    const v = +qualityValue; send({type: 'config', max_height: v || -1});
  });
  $('d-fps').addEventListener('change', () => {
    try { localStorage.setItem('sd.fps', $('d-fps').value); } catch (e) { /* storage off */ }
    send({type: 'config', fps: wantFPS()});
  });
  $('d-display').addEventListener('change', () => send({type: 'display', display: +$('d-display').value}));
  $('d-cad').addEventListener('click', () => {
    if (!hostInput) { msg('d.noinput', null, true); return; }
    // A host that cannot raise the secure attention sequence says why
    // (a Windows host outside the unattended service, say).
    const no = hello && (hello.unsupported || {}).ctrl_alt_del;
    if (no) { const p = $('d-paused'); SD.say(p, 'raw', {s: 'Ctrl+Alt+Del: ' + no}); p.hidden = false; setTimeout(() => { p.hidden = true; }, 5000); return; }
    for (const c of ['ControlLeft', 'AltLeft', 'Delete']) send({type: 'key', code: c, down: true});
    for (const c of ['Delete', 'AltLeft', 'ControlLeft']) send({type: 'key', code: c, down: false});
    canvas.focus();
  });
  // Full screen: the Fullscreen API where the browser has it for any
  // element; otherwise (iPhone Safari) the stage covers the window. Either
  // way the stage shows a floating exit button (#d-exitfs), so a touch
  // screen without an Esc key can always get out.
  const pseudoOn = () => $('d-stage').classList.contains('pseudo-fs');
  function pseudoFs(on) {
    $('d-stage').classList.toggle('pseudo-fs', on);
    document.documentElement.classList.toggle('pseudo-fs', on);
    SD.say($('d-fs'), on ? 'd.exitfs' : 'd.fs');
    layout();
  }
  function exitFs() {
    if (document.fullscreenElement) document.exitFullscreen().catch(() => {});
    else if (pseudoOn()) pseudoFs(false);
  }
  $('d-fs').addEventListener('click', async () => {
    if (document.fullscreenElement || pseudoOn()) { exitFs(); return; }
    const st = $('d-stage');
    try {
      if (!st.requestFullscreen) throw new Error('no element full screen');
      await st.requestFullscreen();
    } catch (e) { pseudoFs(true); canvas.focus({preventScroll: true}); return; }
    if (navigator.keyboard && navigator.keyboard.lock) navigator.keyboard.lock().catch(() => {});
    canvas.focus();
  });
  $('d-exitfs').addEventListener('click', exitFs);
  document.addEventListener('keydown', e => { if (e.key === 'Escape' && pseudoOn() && document.activeElement !== canvas) pseudoFs(false); });
  document.addEventListener('fullscreenchange', () => SD.say($('d-fs'), document.fullscreenElement ? 'd.exitfs' : 'd.fs'));

  SD.tabs.desktop = {
    show(c) { conn = c; $('d-viewonly').checked = viewOnly; $('d-viewonly').disabled = false; layout(); open(); },
    hide() {
      gen++; close(true); hello = null; hostInput = false; lockButtons();
      au.wanted = false; audioButtons(); // another host: its sound only if asked for
      const ds = $('d-display'); ds.textContent = ''; ds.hidden = true;
      $('d-paused').hidden = true;
      if (pseudoOn()) pseudoFs(false);
    },
  };
})();
