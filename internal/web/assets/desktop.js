// desktop.js: the Desktop tab. The WebCodecs viewer logic is a copy of the
// minimal parts of internal/svc/desktop/viewer.html (video down a WebSocket,
// acks and input up), adapted to the gateway's WebSocket protocol.
'use strict';
(function () {
  const $ = id => document.getElementById(id);
  const SD = window.SD;
  const P = window.RemoHopPointer; // pointer.js, shared with the standalone viewer
  const A = window.RemoHopAudio;   // audio.js, likewise
  const TK = window.RemoHopTalk;   // talk.js: the microphone for Talk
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
  // shownConn: the connection whose picture and Stats the tab holds (see
  // wipe). gone: the host session itself has ended, so Reconnect has to
  // connect to the host again rather than reopen the desktop.
  let shownConn = null, gone = false;
  // lost: the socket to the gateway closed under a session that did not
  // end; reopens: how often it was opened again since the last hello (see
  // reopenSoon).
  let lost = false, reopens = 0;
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
  // The bitrate asked of the host (the quality menu's "Bitrate"), in bits
  // per second: 0 is automatic (the host picks one for the size and frame
  // rate and lowers it when the connection is busy), anything else a fixed
  // bitrate, which the host keeps. Remembered on this device.
  const BITRATES = [0, 2e6, 4e6, 8e6, 16e6, 30e6];
  let bitrate = 0;
  try { const v = +localStorage.getItem('sd.bitrate'); if (BITRATES.includes(v)) bitrate = v; } catch (e) { /* storage off */ }
  // swallowed: codes of the page's own shortcuts, kept from the host.
  const meta = new Map(), pressed = new Set(), buttons = new Set(), swallowed = new Set();
  const stats = {decoded: 0, skipped: 0, errors: 0, fps: 0, mbps: 0, latency: 0, rtt: 0, decodeMs: 0, presentMs: 0, host: null, rt: null, wf: 0, wb: 0, ws: performance.now(), bytes: 0};
  window.remohopDesktop = {stats: () => Object.assign({}, stats, {hello, configured: !!decoder && decoder.state === 'configured'}),
                          cursor: () => cursorInfo(),
                          audio: () => Object.assign({}, sound.stats(), {on: sound.on, muted: sound.muted, wanted: au.wanted, ctxState: sound.ctxState()}),
                          talk: () => ({on: talk.on, busy: talk.busy, mic: !!talk.mic, sent: talk.sent, dropped: talk.dropped})};
  // How long a connect may go without the host's hello: after soft the
  // page offers Retry and Cancel, after hard it gives up (see "Connecting").
  // Tests shorten them through window.remohopDesktop.timings.
  const timings = window.remohopDesktop.timings = {soft: 15000, hard: 75000};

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

  // msg shows key (with vars) over the picture; no key clears it. What
  // was added under the message (Details, the buttons of a slow connect)
  // goes with it. canRetry also puts Reconnect under the message: the
  // toolbar's button is at the end of a row that scrolls sideways on a
  // phone, off-screen (x 946 on a 430 pt iPhone in the round-2 test).
  const msg = (key, vars, canRetry) => {
    const box = $('d-msg');
    SD.say($('d-msgtext'), key, vars);
    for (const el of [...box.children]) if (el.id !== 'd-msgtext') el.remove();
    box.hidden = !key;
    $('d-reconnect').hidden = !canRetry;
    if (key && canRetry) {
      const row = document.createElement('div'), b = document.createElement('button');
      row.className = 'msgact msgreconnect';
      b.type = 'button'; b.className = 'primary';
      SD.say(b, 'd.reconnect');
      b.addEventListener('click', () => $('d-reconnect').click());
      row.appendChild(b);
      box.appendChild(row);
    }
  };
  const send = o => { if (ws && ws.readyState === 1) ws.send(JSON.stringify(o)); };
  // Privacy mode (docs/design/privacy-mode.md): on, the host's own screen
  // is covered and its local input blocked; busy while the host has not
  // answered. A session that ends takes the cover down on the host, so a
  // closed socket means off here too.
  const privacy = {on: false, busy: false};
  // Talk (see "Talk" below): on once the host plays what the microphone
  // says, busy while the microphone or the host is being asked; mic is
  // the open microphone (talk.js); gen tells a stale answer from the
  // current one.
  const talk = {on: false, busy: false, mic: null, gen: 0, sent: 0, dropped: 0};
  const PRIVACY_ENDED = {locked: 'd.privacy.ended.locked', secure: 'd.privacy.ended.secure', quiet: 'd.privacy.ended.quiet'};
  // Drawing on the host's screen (hello.annotate; see "Drawing" below):
  // on is draw mode, cur the stroke being drawn, strokes those the page
  // shows itself until the video brings the host's copy.
  const ann = {on: false, tool: 'pen', color: '#e53935', id: 0, cur: null, strokes: [], timer: 0, raf: 0};
  const annCanvas = $('d-anncanvas'), ag = annCanvas.getContext('2d');
  const ANN_CHUNK = 256, ANN_SEND_MS = 50, ANN_FADE_MS = 300;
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
    const my = gen;
    const switched = await codecFallback(h);
    // The host can take up to 15 s to answer: a session closed or replaced
    // meanwhile (another host) must not be stepped down or told it cannot
    // be decoded.
    if (my !== gen || switched) return;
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
    // qualityValue too: the menu's switches put it back after they act.
    if ([...$('d-quality').options].some(o => +o.value === next)) $('d-quality').value = qualityValue = String(next);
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

  // ---- Connecting. The page says what it waits for, in stages: opening
  // the session (until the gateway answers), the host starting its screen
  // (the gateway's "waiting"), and, when the host says so, someone at the
  // host allowing it, or the host's own words for why it cannot start yet.
  // After timings.soft without a hello it offers Retry and Cancel, with
  // why it can take that long behind ⓘ; after timings.hard it gives up and
  // says so (the gateway gives up a little later, desktopOpenTimeout). The
  // messages start with "Connecting" ("正在" in Chinese): the apps' tests
  // wait for the page to settle on that.
  const wait = {stage: null, detail: '', slow: false, why: false, soft: 0, hard: 0};
  const STAGES = {opening: 'd.st.opening', screen: 'd.st.screen', approval: 'd.st.approval', host: 'd.st.host'};
  function stopWaiting() {
    clearTimeout(wait.soft); clearTimeout(wait.hard);
    wait.soft = wait.hard = 0; wait.stage = null; wait.slow = false;
  }
  function startWaiting(my) {
    stopWaiting();
    Object.assign(wait, {stage: 'opening', detail: '', why: false});
    wait.soft = setTimeout(() => { if (my === gen && wait.stage) { wait.slow = true; showWaiting(); } }, timings.soft);
    wait.hard = setTimeout(() => { if (my === gen && wait.stage) giveUp(); }, timings.hard);
    showWaiting();
  }
  function onWaiting(m) {
    if (!wait.stage) return; // the picture is there already
    wait.stage = m.reason === 'approval' || m.reason === 'host' ? m.reason : 'screen';
    wait.detail = String(m.detail || '').slice(0, 300);
    showWaiting();
  }
  function showWaiting() {
    msg(STAGES[wait.stage], wait.stage === 'host' ? {s: wait.detail} : null, false);
    if (wait.slow) actions(true);
  }
  // actions adds Retry (and Cancel while still waiting) under the message,
  // and ⓘ, which shows why connecting can take long.
  function actions(cancel) {
    const box = $('d-msg'), row = document.createElement('div');
    row.className = 'msgact';
    const button = (key, fn, cls) => {
      const b = document.createElement('button');
      b.type = 'button'; if (cls) b.className = cls;
      SD.say(b, key);
      b.addEventListener('click', fn);
      row.appendChild(b);
      return b;
    };
    // After msg's Reconnect (a timeout) Retry would say the same again.
    if (!box.querySelector('.msgreconnect')) button('d.retry', () => open(), 'primary');
    if (cancel) button('d.cancel', cancelWaiting, 'secondary');
    const info = button('d.why.btn', () => {
      wait.why = why.hidden; why.hidden = !wait.why;
      info.setAttribute('aria-expanded', String(wait.why));
    }, 'infobtn');
    SD.sayAttr(info, 'aria-label', 'd.why.label'); SD.sayAttr(info, 'title', 'd.why.label');
    info.setAttribute('aria-expanded', String(wait.why));
    const why = document.createElement('p');
    why.className = 'msgwhy'; why.hidden = !wait.why;
    SD.say(why, 'd.why');
    box.append(row, why);
  }
  // cancelWaiting: the user stopped waiting.
  function cancelWaiting() {
    gen++; close(false); ended = true;
    msg('d.canceled', null, true);
  }
  // giveUp: no hello within timings.hard.
  function giveUp() {
    gen++; close(false); ended = true; wipe();
    msg('d.timeout', null, true);
    actions(false);
  }

  async function open() {
    const my = ++gen;
    close(false);
    ended = false; gone = false; lost = false;
    if (fallbackDone) fallbackDone({error: 'closed'}); // asked of the session this one replaces
    startWaiting(my);
    let t, dec;
    try { [t, dec] = await Promise.all([SD.ticket('ws'), decodable()]); } catch (e) { if (my === gen) { stopWaiting(); msg('raw', {s: SD.errVar(e)}, true); } return; }
    if (my !== gen) return;
    if (!dec.decode.length) { stopWaiting(); msg('d.nocodec', null, false); return; }
    openedViewOnly = viewOnly;
    const params = {t, c: conn, decode: dec.decode.join(','), view_only: viewOnly ? '1' : '0'};
    if (dec.decode10.length) params.decode10 = dec.decode10.join(',');
    if (tenBit) params.ten_bit = '1';
    params.transport = transport;
    if (compatCapture) params.capture = 'compatible';
    const mh = +$('d-quality').value; if (mh) params.max_height = mh;
    params.fps = wantFPS();
    if (bitrate) params.bitrate = bitrate;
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
    sock.onclose = () => {
      if (my !== gen) return;
      stopWaiting(); releaseAll(); resetDecoder(); resetCursor(); stopSound(); talkStop(false);
      if (ended) return;
      msg('d.disconnected', null, true);
      // The host session itself may have gone: the app's state follows.
      if (SD.heartbeat) SD.heartbeat();
      lost = true;
      reopenSoon(my);
    };
  }
  // A socket to the gateway that closed under a session that did not end
  // (iOS takes a suspended app's sockets away; the gateway restarted) is
  // opened again by itself: at once if the page is in view, else when it
  // comes back into view. Twice at most until a picture comes, so a
  // gateway that keeps closing it is not hammered; Reconnect stays.
  function reopenSoon(my) {
    if (document.hidden || reopens >= 2) return;
    reopens++;
    setTimeout(() => { if (my === gen && lost && !ended && !document.hidden) open(); }, 500 * reopens);
  }
  document.addEventListener('visibilitychange', () => { if (!document.hidden && lost && !ended && conn) reopenSoon(gen); });

  // wipe forgets the picture and everything shown about a session: the
  // canvas's pixels (and a region's base picture), the Stats text, the
  // monitor menu, the paused banner, the zoom and the sound. For another
  // host, and for a session that ended: nothing of it may show under the
  // next one's message. A drop (the gateway's socket closed, the host
  // session is being re-established) keeps the last picture of the same
  // host, dimmed under the message, until the session is back.
  function wipe() {
    if (shown) { shown.close(); shown = null; }
    shownRegion = null; base = null;
    hello = null; hostInput = false; cfg = null;
    viewBar();
    ann.strokes = []; annButton(); talkButton();
    view.z = 1; view.x = 0; view.y = 0;
    src = {w: 16, h: 9};
    Object.assign(stats, {decoded: 0, skipped: 0, errors: 0, fps: 0, mbps: 0, latency: 0, rtt: 0, host: null, rt: null, wf: 0, wb: 0, bytes: 0});
    samples = [];
    $('d-hud').textContent = '';
    const ds = $('d-display'); ds.textContent = ''; ds.hidden = true;
    $('d-paused').hidden = true;
    au.wanted = false; stopSound();
    forgetHostFiles();
    lockButtons(); tenBitOption(); captureOption();
    layout();
    g.fillStyle = '#000'; g.fillRect(0, 0, canvas.width, canvas.height);
  }

  function close(clear) {
    stopWaiting(); stopRestarting();
    if (ws) { try { ws.close(); } catch (e) { /* ignore */ } ws = null; }
    privacy.on = false; privacy.busy = false; privacyButton();
    annMode(false); ann.strokes = []; annButton();
    talkStop(true);
    roi.sent = null; clearTimeout(roi.timer);
    resetDecoder(); cfg = null; resetCursor(); stopSound();
    if (clear) msg(null);
  }

  function onText(m) {
    if (m.type === 'hello') onHello(m);
    else if (m.type === 'waiting') onWaiting(m);
    else if (m.type === 'cursor') onCursor(m);
    else if (m.type === 'decode_error') { if (fallbackDone) fallbackDone(m); }
    else if (m.type === 'audio') onAudio(m);
    else if (m.type === 'audio_end') {
      sound.reset(); au.wanted = false; au.requesting = false;
      toast('d.audio.ended', {err: m.error || {k: 'd.closed'}});
      audioButtons();
    }
    else if (m.type === 'transport') { if (m.error) toast('d.transport.fail', {err: m.error}); }
    else if (m.type === 'privacy') onPrivacy(m);
    else if (m.type === 'talk') onTalk(m);
    else if (m.type === 'talk_end') talkEnded(m);
    else if (m.type === 'annotate') annFailed(m);
    else if (m.type === 'host_files') onHostFiles(m);
    else if (m.type === 'stats') {
      stats.host = m.host; stats.rtt = m.rtt_ms; stats.rt = m.realtime || null;
      if (m.host && m.host.privacy_ended) privacyEnded(m.host.privacy_ended);
      // The host cannot capture its screen right now (Windows' secure
      // desktop: a UAC prompt, the lock screen); the session goes on.
      const p = $('d-paused'), why = m.host && m.host.paused;
      // Windows' secure screen (secure_windows.go's reason) in the page's
      // own words; other reasons as the host gives them.
      if (why && why.startsWith('Windows is showing a secure screen')) SD.say(p, 'd.paused.secure');
      else if (why) SD.say(p, 'd.paused', {s: why});
      p.hidden = !why;
    } else if (m.type === 'end') {
      // code (from newer gateways): conn_lost, the connection to the host
      // dropped; reconnecting, it is being re-established; host_disconnected
      // and disconnected, the host session is over; timeout, the host did
      // not start in time.
      ended = true; stopWaiting(); talkStop(false);
      $('d-paused').hidden = true;
      const drop = m.code === 'conn_lost' || m.code === 'reconnecting';
      gone = m.code === 'host_disconnected' || m.code === 'disconnected';
      if (!drop) wipe();
      if (m.refused) msg('d.refused', {err: m.error}, true);
      else if (m.code === 'reconnecting') msg('d.st.reconnecting', null, false);
      else if (m.code === 'conn_lost') msg('d.connlost', null, true);
      else if (m.code === 'timeout') { msg('d.timeout', null, true); actions(false); }
      else if (gone) msg('d.gone', {err: m.error || {k: 'd.closed'}}, true);
      else ended_(m.error);
      if (ws) ws.close();
      if ((drop || gone) && SD.heartbeat) SD.heartbeat();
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

  // viewBar: a session the host lets only watch, though the user did not
  // ask for view only, says so on the picture (the toolbar may be out of
  // sight: full screen, a phone), and offers Request control when asking
  // can help: the host's owner limited it (the desktop app's default for a
  // device it does not know, a phone's owner who did not tick control). A
  // host that cannot be controlled at all says why behind ⓘ instead.
  function viewBar() {
    const show = !!hello && !hostInput && !openedViewOnly;
    const why = show ? String(hello.input_error || '').slice(0, 300) : '';
    const askable = show && (!why || /feature "input"/.test(why));
    $('d-askctl').hidden = !askable;
    $('d-askctl2').hidden = !askable;
    const bar = $('d-viewbar'), p = $('d-viewwhytext');
    if (bar.hidden !== !show) { p.hidden = true; $('d-viewwhy').setAttribute('aria-expanded', 'false'); }
    bar.hidden = !show;
    if (askable) SD.say(p, 'd.viewwhy.ask'); else if (show) SD.say(p, 'd.viewwhy.host', {s: why});
  }

  async function onHello(h) {
    stopWaiting(); reopens = 0;
    const prev = hello;
    hello = h;
    hostFilesWanted(); // the gateway tells this page of files copied on the host
    roiHello(prev, h);
    hostInput = !!h.input;
    // A session opened view-only has no input from the host either; the
    // box stays the user's to untick (which reopens the session).
    const cb = $('d-viewonly');
    cb.disabled = !hostInput && !openedViewOnly;
    cb.checked = viewOnly || !hostInput;
    viewBar();
    if (cur.locked && (!inputOK() || !h.relative)) document.exitPointerLock();
    lockButtons();
    privacy.on = !!h.privacy_on; privacyButton();
    annButton(); talkButton();
    if (h.privacy_ended) privacyEnded(h.privacy_ended);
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
    tenBitOption(); captureOption();
    const want = {codec: h.codec, codedWidth: h.width, codedHeight: h.height, optimizeForLatency: true, hardwareAcceleration: softwareDecode ? 'prefer-software' : 'prefer-hardware'};
    if (h.codec_config) want.description = b64(h.codec_config);
    // The same stream only if the avcC record is the same too: hardware
    // encoders change their SPS (HRD parameters) with the bitrate.
    const sameDesc = (a, b) => (!a && !b) || (a && b && a.length === b.length && a.every((v, i) => v === b[i]));
    if (cfg && cfg.codec === want.codec && cfg.codedWidth === want.codedWidth && cfg.codedHeight === want.codedHeight &&
        sameDesc(cfg.description, want.description) && decoder && decoder.state === 'configured') {
      // The same stream after a change of mode (view only to control, say)
      // or a restarted encoder: the frames resume at a key frame, asked
      // for if it does not come right behind the hello (a restarted
      // encoder sends one; asking at once made a host that restarts for
      // key frames restart again, and again, every two seconds). A change
      // of region (see "Regions") is followed by its key frame too, given
      // longer.
      waitKey = true;
      const keyWait = sameRegion(prev && prev.region, h.region) ? 250 : 1000;
      setTimeout(() => { if (waitKey && hello === h) requestKey(); }, keyWait);
      return;
    }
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
    meta.set(pts, {seq, cap, arr, at: performance.now(), region: (hello && hello.region) || null});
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
    // Decoding (from handing the chunk to the decoder) and presenting
    // (from here to the next paint), for the HUD.
    const t = performance.now();
    if (m) stats.decodeMs = ewma(stats.decodeMs, Math.max(t - m.at, 0.01));
    requestAnimationFrame(() => { stats.presentMs = ewma(stats.presentMs, Math.max(performance.now() - t, 0.01)); });
    show(frame, m ? m.region : (hello && hello.region) || null); stats.wf++;
    if (m && m.cap > 0) {
      const ms = (nowUs() - m.cap) / 1000;
      if (ms > -50 && ms < 10000) stats.latency = ewma(stats.latency, Math.max(ms, 0.1));
    }
  }

  // ---- The picture's size, zoom and pan. The canvas's box is the
  // picture fitted to the stage (or, zoomed in, as much of the stage as the
  // zoomed picture covers), and the canvas shows the visible part of the
  // stream (view.x, view.y, view.sw, view.sh in stream pixels) drawn from
  // the decoded frame itself: zooming in samples the full-resolution frame
  // once, at device pixels, instead of magnifying an already scaled bitmap
  // (which is what zooming the page, or a CSS transform, does). The page
  // zooms the picture itself (pinch, a trackpad's pinch); the page around
  // it does not zoom.
  const view = {z: 1, x: 0, y: 0, sw: 16, sh: 9, k: 1};
  let src = {w: 16, h: 9};  // the stream's size
  let shown = null;         // the frame on screen, kept to draw it again at another zoom or size
  // shownRegion: the part of the host's screen the frame shown covers
  // (screen pixels; null: all of it). base: the last whole picture, kept
  // to fill the view around a region.
  let shownRegion = null, base = null;
  // The region asked of the host (see "Regions" below).
  const roi = {sent: null, lastAt: -1e9, timer: 0, settle: 0};
  // Zoomed in past one stream pixel per device pixel, the pixels show sharp
  // (the quality menu's "Sharp pixels when zoomed in"), smooth below.
  let crisp = true;
  try { crisp = localStorage.getItem('sd.crisp') !== '0'; } catch (e) { /* storage off */ }
  const clamp = (v, lo, hi) => Math.min(hi, Math.max(lo, v));
  const dpr = () => window.devicePixelRatio || 1;
  // geometry is the canvas's box at zoom z: CSS pixels per stream pixel
  // (k) and the box's size.
  function geometry(z) {
    const st = $('d-stage');
    if (!fit) return {k: 1 / dpr(), w: src.w / dpr(), h: src.h / dpr(), z: 1};
    const f = Math.min(st.clientWidth / src.w, st.clientHeight / src.h) || 1;
    z = clamp(z, 1, Math.max(1, 8, 4 * dpr() / f)); // up to 4 device pixels per stream pixel
    const k = f * z;
    return {k, z, w: Math.max(1, Math.floor(Math.min(st.clientWidth, src.w * k))), h: Math.max(1, Math.floor(Math.min(st.clientHeight, src.h * k)))};
  }
  function layout() {
    if (hello && hello.width && hello.height) src = {w: hello.width, h: hello.height};
    // Fitted, the picture never needs the stage to scroll, and the stage
    // must not: a scrollbar takes room from the box the picture is fitted
    // to, and anything over the picture that reaches past the stage's edge
    // (the transfer box, in WebKit) brought one in, the smaller picture
    // took it away again, and the picture changed size many times a
    // second. Actual size scrolls.
    const st = $('d-stage');
    if (st.classList.contains('fit') !== fit) {
      st.classList.toggle('fit', fit);
      if (fit) { st.scrollLeft = 0; st.scrollTop = 0; }
    }
    const gm = geometry(view.z);
    view.z = gm.z; view.k = gm.k;
    view.sw = Math.min(src.w, gm.w / gm.k); view.sh = Math.min(src.h, gm.h / gm.k);
    view.x = clamp(view.x, 0, src.w - view.sw); view.y = clamp(view.y, 0, src.h - view.sh);
    canvas.style.width = gm.w + 'px'; canvas.style.height = gm.h + 'px';
    // The canvas holds the box's device pixels, or the visible stream
    // pixels where there are more of those (the browser then scales the
    // bitmap down, as it always did).
    const bw = Math.max(1, Math.round(Math.max(gm.w * dpr(), view.sw))), bh = Math.max(1, Math.round(Math.max(gm.h * dpr(), view.sh)));
    if (canvas.width !== bw || canvas.height !== bh) { canvas.width = bw; canvas.height = bh; }
    draw();
    scheduleCursor();
    annPlace();
    viewChanged();
  }
  // WebKit (Safari, and the iPhone app's web view) ignores the source
  // rectangle when it draws a VideoFrame: drawImage(frame, sx, sy, sw, sh,
  // dx, dy, dw, dh) draws the whole frame into the destination. Zoomed in,
  // the iPhone showed the whole picture stretched to the canvas's box,
  // taller and blurred. Checked once with a small frame of two colours;
  // where it fails, a frame to crop is first copied to a canvas of its own
  // size, whose source rectangle every browser honours.
  let cropOK = null;
  function frameCropWorks() {
    if (cropOK !== null) return cropOK;
    cropOK = true;
    try {
      const c = document.createElement('canvas');
      c.width = 2; c.height = 2;
      const x = c.getContext('2d');
      x.fillStyle = '#ff0000'; x.fillRect(0, 0, 2, 2);
      x.fillStyle = '#0000ff'; x.fillRect(1, 1, 1, 1);
      const vf = new VideoFrame(c, {timestamp: 0});
      const o = document.createElement('canvas');
      o.width = 1; o.height = 1;
      const og = o.getContext('2d', {willReadFrequently: true});
      og.drawImage(vf, 1, 1, 1, 1, 0, 0, 1, 1);
      vf.close();
      const d = og.getImageData(0, 0, 1, 1).data;
      cropOK = d[2] > 128 && d[0] < 128;
    } catch (e) { cropOK = true; } // no VideoFrame here: nothing to work round
    return cropOK;
  }
  let copyCanvas = null, copiedFrame = null;
  // croppable is f, or (where frameCropWorks is false) a canvas holding f
  // at its display size, which is the same coordinates.
  function croppable(f) {
    if (typeof VideoFrame === 'undefined' || !(f instanceof VideoFrame) || frameCropWorks()) return f;
    if (copiedFrame === f) return copyCanvas;
    if (!copyCanvas) copyCanvas = document.createElement('canvas');
    if (copyCanvas.width !== f.displayWidth || copyCanvas.height !== f.displayHeight) {
      copyCanvas.width = f.displayWidth; copyCanvas.height = f.displayHeight;
    }
    copyCanvas.getContext('2d').drawImage(f, 0, 0, f.displayWidth, f.displayHeight);
    copiedFrame = f;
    return copyCanvas;
  }
  function draw() {
    const f = shown;
    if (!f) return;
    const sharp = n => crisp && view.z > 1.001 && view.k * dpr() / n > 1.001;
    const r = regionRect(shownRegion);
    if (!r) {
      const ax = f.displayWidth / src.w, ay = f.displayHeight / src.h;
      g.imageSmoothingEnabled = !sharp(1);
      // The whole picture needs no source rectangle (and no copy).
      const whole = view.x < 0.5 && view.y < 0.5 && view.sw > src.w - 1 && view.sh > src.h - 1;
      if (whole) g.drawImage(f, 0, 0, canvas.width, canvas.height);
      else g.drawImage(croppable(f), view.x * ax, view.y * ay, view.sw * ax, view.sh * ay, 0, 0, canvas.width, canvas.height);
      return;
    }
    // A region: the last whole picture underneath, for the margin the
    // view may have panned into, and the region's frame over the part of
    // the view it covers, at its own scale.
    const cx = canvas.width / view.sw, cy = canvas.height / view.sh;
    g.imageSmoothingEnabled = !sharp(1);
    if (base) g.drawImage(base, view.x, view.y, view.sw, view.sh, 0, 0, canvas.width, canvas.height);
    else { g.fillStyle = '#000'; g.fillRect(0, 0, canvas.width, canvas.height); }
    const x0 = Math.max(view.x, r.x), y0 = Math.max(view.y, r.y);
    const x1 = Math.min(view.x + view.sw, r.x + r.w), y1 = Math.min(view.y + view.sh, r.y + r.h);
    if (x1 <= x0 || y1 <= y0) return;
    const fx = f.displayWidth / r.w, fy = f.displayHeight / r.h; // frame pixels per stream pixel
    g.imageSmoothingEnabled = !sharp(fx);
    g.drawImage(croppable(f), (x0 - r.x) * fx, (y0 - r.y) * fy, (x1 - x0) * fx, (y1 - y0) * fy,
                (x0 - view.x) * cx, (y0 - view.y) * cy, (x1 - x0) * cx, (y1 - y0) * cy);
  }
  // regionRect is a region of the host's screen in stream pixels (null for
  // the whole screen).
  function regionRect(r) {
    const h = hello;
    if (!r || !h || !h.screen_width || !h.screen_height) return null;
    const kx = src.w / h.screen_width, ky = src.h / h.screen_height;
    return {x: r.x * kx, y: r.y * ky, w: r.w * kx, h: r.h * ky};
  }
  // show puts a decoded frame on screen, keeping it (and only it) to draw
  // again when the view changes before the next one comes. region is the
  // part of the screen it shows (null: all of it); the first region after
  // a whole picture keeps that picture, as base.
  function show(frame, region) {
    if (region && shown && !shownRegion) keepBase(shown);
    if (!region) base = null;
    if (shown) shown.close();
    shown = frame; shownRegion = region || null;
    draw();
  }
  // keepBase copies a whole picture (closed right after) to a canvas of
  // the stream's size: the decoder gets its frame back.
  function keepBase(f) {
    const c = document.createElement('canvas');
    c.width = src.w; c.height = src.h;
    try { c.getContext('2d').drawImage(f, 0, 0, src.w, src.h); base = c; } catch (e) { base = null; }
  }
  // toPicture maps a point on the page to the stream's picture, in
  // fractions of it (0..1, clamped unless raw), through the zoom and pan.
  function toPicture(cx, cy, raw) {
    const r = canvas.getBoundingClientRect();
    const x = (view.x + (cx - r.left) / (r.width || 1) * view.sw) / src.w, y = (view.y + (cy - r.top) / (r.height || 1) * view.sh) / src.h;
    return raw ? {x, y} : {x: clamp(x, 0, 1), y: clamp(y, 0, 1)};
  }
  // place zooms to z (1 = fitted) with the picture's point px, py
  // (fractions) at the page's point cx, cy, as far as the picture's edges
  // allow: a pinch keeps the point between the fingers under them.
  function place(z, px, py, cx, cy) {
    if (!fit) return;
    const gm = geometry(z), st = $('d-stage'), sr = st.getBoundingClientRect();
    // The canvas is centred in the stage (style.css).
    const left = sr.left + st.clientLeft + (st.clientWidth - gm.w) / 2, top = sr.top + st.clientTop + (st.clientHeight - gm.h) / 2;
    view.z = gm.z;
    view.x = px * src.w - (cx - left) / gm.k;
    view.y = py * src.h - (cy - top) / gm.k;
    layout();
  }
  function zoomAt(z, cx, cy) { const p = toPicture(cx, cy, true); place(z, p.x, p.y, cx, cy); }
  function panBy(dx, dy) { view.x -= dx / view.k; view.y -= dy / view.k; layout(); }
  function resetZoom() { view.z = 1; view.x = 0; view.y = 0; layout(); }
  // viewInfo: the zoom and the visible part of the picture, in stream
  // pixels and in host screen pixels. The page announces it (the
  // "remohop-view" event on the canvas) whenever it changes, for a host
  // that could send the visible part at full resolution.
  function viewInfo() {
    const h = hello || {}, sx = (h.screen_width || src.w) / src.w, sy = (h.screen_height || src.h) / src.h;
    return {zoom: view.z, devicePixelsPerStreamPixel: view.k * dpr(), crisp, fit,
      stream: {w: src.w, h: src.h}, rect: {x: view.x, y: view.y, w: view.sw, h: view.sh},
      screen: {x: view.x * sx, y: view.y * sy, w: view.sw * sx, h: view.sh * sy},
      backing: {w: canvas.width, h: canvas.height}, region: shownRegion, regionAsked: roi.sent};
  }
  let lastView = '';
  function viewChanged() {
    const v = viewInfo(), key = [v.zoom, v.rect.x, v.rect.y, v.rect.w, v.rect.h, v.stream.w, v.stream.h].map(n => n.toFixed(2)).join();
    if (key === lastView) return;
    lastView = key;
    canvas.dispatchEvent(new CustomEvent('remohop-view', {detail: v}));
    roiViewChanged();
  }

  // ---- Regions. Zoomed into a picture the host scaled down (a "Max
  // 1080p" stream of a 4K screen, a phone's smaller picture), the page
  // shows fewer of the host's screen pixels than it could. A host that
  // says so (hello.roi) sends the part of its screen the page shows at up
  // to full resolution, at the stream's size: the page asks with "roi"
  // (host screen pixels; w 0 for the whole screen), and every hello that
  // follows says which part the frames show (hello.region). The page
  // asks for the view grown by a quarter on each side, so that small pans
  // stay inside it; at most once every 250 ms, and only once the view has
  // settled (150 ms without change) or has left the region asked for last.
  // Input stays in fractions of the whole screen: the view is always in
  // the whole picture's pixels.
  const ROI_GAP_MS = 250, ROI_SETTLE_MS = 150;
  const roiCan = () => !!(hello && hello.roi && hello.screen_width && hello.screen_height && hello.width < hello.screen_width && fit);
  // roiWanted is the region to ask for now: null for the whole screen.
  function roiWanted() {
    const v = viewInfo(), h = hello;
    if (v.zoom <= 1.001 || v.devicePixelsPerStreamPixel <= 1) return null;
    // Barely past one device pixel per stream pixel: no change either way.
    if (v.devicePixelsPerStreamPixel < 1.2) return roi.sent;
    const s = v.screen, W = h.screen_width, H = h.screen_height;
    const x0 = clamp(s.x - s.w / 4, 0, W), y0 = clamp(s.y - s.h / 4, 0, H);
    const x1 = clamp(s.x + s.w * 1.25, 0, W), y1 = clamp(s.y + s.h * 1.25, 0, H);
    return {x: Math.floor(x0), y: Math.floor(y0), w: Math.ceil(x1 - x0), h: Math.ceil(y1 - y0)};
  }
  const covers = (a, s) => !!a && s.x >= a.x - 1 && s.y >= a.y - 1 && s.x + s.w <= a.x + a.w + 1 && s.y + s.h <= a.y + a.h + 1;
  function sameRegion(a, b) { return (!a && !b) || (!!a && !!b && a.x === b.x && a.y === b.y && a.w === b.w && a.h === b.h); }
  // roiCheck sends the region wanted when it differs enough from the one
  // asked for last: the view left it, it is much larger or smaller, or one
  // of them is the whole screen. Before the view settles, only for a view
  // that left it.
  function roiCheck(settled) {
    clearTimeout(roi.timer); roi.timer = 0;
    if (!roiCan()) return;
    const want = roiWanted(), left = !!roi.sent && !covers(roi.sent, viewInfo().screen);
    const differs = !want || !roi.sent ? !want !== !roi.sent : left || Math.abs(want.w / roi.sent.w - 1) > 0.15;
    if (!differs || (!settled && !left)) return;
    const wait = roi.lastAt + ROI_GAP_MS - performance.now();
    if (wait > 0) { roi.timer = setTimeout(() => roiCheck(true), wait); return; }
    roi.lastAt = performance.now(); roi.sent = want;
    send(want ? Object.assign({type: 'roi'}, want) : {type: 'roi', x: 0, y: 0, w: 0, h: 0});
  }
  function roiViewChanged() {
    clearTimeout(roi.settle);
    roi.settle = setTimeout(() => roiCheck(true), ROI_SETTLE_MS);
    roiCheck(false);
  }
  // roiHello: a new session, another stream size, or a host that no
  // longer takes regions starts from the whole screen.
  function roiHello(prev, h) {
    if (!prev || !h.roi || prev.width !== h.width || prev.height !== h.height || prev.screen_width !== h.screen_width) {
      roi.sent = null; roi.lastAt = -1e9;
      if (!h.region) clearTimeout(roi.timer);
    }
    setTimeout(() => roiCheck(true), 0);
  }
  Object.assign(window.remohopDesktop, {view: viewInfo, place, zoomAt, resetZoom, toPicture});

  // The stage's box changes with more than the window: the toolbar wraps
  // (Mute appears, a language with longer words), full screen, the
  // footer's notice opens, a phone's on-screen keyboard (app.js). The
  // picture follows the box itself.
  // The picture showing again (the Desktop tab, the desktop app's tab for
  // this host, the window), or a canvas whose pixels the browser dropped
  // while hidden (it may, to save memory), is drawn again from the frame
  // kept, and the host is asked for a key frame: a host whose screen does
  // not change sends nothing, and the picture stayed black until Refresh.
  let stageShown = false;
  function redrawShown() {
    draw();
    if (hello) requestKey(true);
  }
  function stageResized() {
    const st = $('d-stage'), on = st.clientWidth > 0 && st.clientHeight > 0;
    layout();
    if (on && !stageShown) redrawShown();
    stageShown = on;
  }
  if (window.ResizeObserver) new ResizeObserver(stageResized).observe($('d-stage'));
  else addEventListener('resize', stageResized);
  document.addEventListener('visibilitychange', () => { if (!document.hidden && stageShown) redrawShown(); });
  canvas.addEventListener('contextrestored', redrawShown);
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
    hiddenMove: 0,       // when the mouse first moved with it hidden, 0 before that
    suggested: false,    // the lock was suggested for this hiding
    auto: false,         // Auto lock: the next click locks while the remote pointer is hidden
    overlay: null, raf: 0,
  };
  try { cur.auto = localStorage.getItem('sd.autolock') === '1'; } catch (e) { /* storage off */ }

  function resetCursor() {
    cur.state = null; cur.warped = false; cur.hiddenAt = 0; cur.hiddenMove = 0; cur.suggested = false;
    cur.shapes.clear(); cur.placed.clear();
    if (cur.locked) document.exitPointerLock();
    scheduleCursor();
  }
  function onCursor(m) {
    cur.shapes.add(m.shapes);
    const s = m.state;
    if (!s) return;
    if (!s.visible && !cur.hiddenAt) cur.hiddenAt = performance.now();
    if (s.visible) { cur.hiddenAt = 0; cur.hiddenMove = 0; cur.suggested = false; }
    cur.warped = remoteMoved(s);
    cur.state = s;
    scheduleCursor();
  }
  // CSS pixels per host pixel.
  function cursorScale() {
    if (!hello || !hello.screen_width) return 1;
    return view.k * src.w / hello.screen_width || 1;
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
    followPointer();
    drawOverlay(v.overlay ? cur.state : null, v.shape, k);
  }
  // drawOverlay draws the remote pointer where the host says it is (s
  // null: nowhere), with shape sh or a plain arrow. It lives in the stage,
  // so it scrolls and goes full screen with the picture.
  function drawOverlay(s, sh, k) {
    const o = $('d-rcursor');
    if (!s) { o.hidden = true; cur.overlay = null; return; }
    // Where the host's point is on the canvas, through the zoom and pan;
    // nowhere while it is outside the part shown.
    const px = s.x * k - view.x * view.k, py = s.y * k - view.y * view.k;
    const st = $('d-stage'), r = canvas.getBoundingClientRect(), sr = st.getBoundingClientRect();
    if (px < -1 || py < -1 || px > r.width + 1 || py > r.height + 1) { o.hidden = true; cur.overlay = null; return; }
    const hot = P.paint(o, sh, k);
    const x = r.left - sr.left - st.clientLeft + st.scrollLeft + px;
    const y = r.top - sr.top - st.clientTop + st.scrollTop + py;
    o.style.transform = `translate(${x - hot.x}px, ${y - hot.y}px)`;
    o.hidden = false;
    cur.overlay = {x: r.left + px, y: r.top + py, id: sh ? s.id : 0};
  }
  // suggestLock offers the mouse lock when the remote pointer stays hidden
  // while the mouse moves over the picture, as in a game; it is called for
  // each move. Being hidden alone says little: Windows hides the pointer
  // while someone types, and menus and videos do for a while, but all of
  // them show it again as soon as the mouse moves.
  function suggestLock() {
    if (!cur.hiddenAt || cur.suggested || cur.locked || !cur.inside || !canLock()) return;
    const now = performance.now();
    if (!cur.hiddenMove) cur.hiddenMove = now;
    if (now - cur.hiddenMove < 1500) return;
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
      sound.begin(m.audio && m.audio.channels);
      if (m.audio && m.audio.warning) toast('raw', {s: m.audio.warning});
    }
    audioButtons();
  }
  // stopSound: the session ended; the page asks again on the next hello
  // (a reconnect) if the sound is still wanted.
  function stopSound() { sound.reset(); au.requesting = false; audioButtons(); }
  $('d-audio').addEventListener('click', () => { setAudio(!(sound.on || au.requesting)); canvas.focus(); });
  $('d-mute').addEventListener('click', () => { sound.mute(!sound.muted); audioButtons(); canvas.focus(); });

  // ---- Talk: the microphone on the host's speakers (talk.js;
  // docs/design/talk.md). A toggle, offered to a session that may control
  // a host whose hello sets talk; not in the phone apps, which do not give
  // their page the microphone. The microphone is open only while the
  // button is on: it stops when the button is clicked again, the session
  // ends, drops or goes view-only, another host is shown, or the page
  // goes away. Packets go only while the socket keeps up: a slow link
  // drops them rather than queueing sound to play late.
  const inApp = () => document.documentElement.classList.contains('app');
  // In the desktop app (the console embedded) WebView2 on Windows and
  // WKWebView in RemoHop.app on macOS give the page the microphone; the
  // app's WebKitGTK on Linux does not.
  const noMicHere = () => document.documentElement.classList.contains('embed') && !/Windows|Macintosh/.test(navigator.userAgent);
  function talkAllowed() { return !!(TK && hello && hello.talk && hostInput && !viewOnly && !inApp() && !noMicHere()); }
  function talkButton() {
    const b = $('d-talk');
    if (!b) return;
    if (!talkAllowed() && (talk.on || talk.busy)) talkStop(true);
    b.hidden = !talkAllowed();
    b.setAttribute('aria-pressed', String(talk.on || talk.busy));
    SD.say(b, talk.on ? 'd.talk.on' : talk.busy ? 'd.talk.starting' : 'd.talk');
  }
  // talkStop closes the microphone; tell: say so to the gateway (not
  // needed when the socket or the host's talk is gone).
  function talkStop(tell) {
    talk.gen++;
    if (talk.mic) { talk.mic.stop(); talk.mic = null; }
    const was = talk.on || talk.busy;
    talk.on = false; talk.busy = false;
    if (tell && was) send({type: 'talk', on: false});
    talkButton();
  }
  function talkPacket(b) {
    if (!talk.on) return;
    if (ws && ws.readyState === 1 && ws.bufferedAmount < 32768) { ws.send(b); talk.sent++; } else talk.dropped++;
  }
  // The host's and the gateway's refusals in the page's words.
  const TALK_CODES = {no_control: 'd.talk.nocontrol', off: 'd.talk.off', busy: 'd.talk.busy', unsupported: 'd.talk.unsupported'};
  const talkSay = (m, key) => toast(TALK_CODES[m.code] || key, {err: m.error || {k: 'd.closed'}});
  async function talkStart() {
    const my = ++talk.gen;
    talk.busy = true; talkButton();
    const why = await TK.unsupported();
    if (my !== talk.gen) return;
    if (why) { talk.busy = false; talkButton(); toast(why === 'insecure' ? 'd.talk.insecure' : 'd.talk.noencoder'); return; }
    let mic;
    try {
      mic = await TK.start(talkPacket, e => {
        if (my !== talk.gen) return;
        talkStop(true);
        toast('d.talk.nomic', {err: String((e && e.message) || e)});
      });
    } catch (e) {
      if (my !== talk.gen) return;
      talk.busy = false; talkButton();
      if (e && (e.name === 'NotAllowedError' || e.name === 'SecurityError')) toast('d.talk.denied');
      else toast('d.talk.nomic', {err: String((e && e.message) || e)});
      return;
    }
    if (my !== talk.gen) { mic.stop(); return; }
    talk.mic = mic;
    send({type: 'talk', on: true, sample_rate: mic.sampleRate, channels: mic.channels});
  }
  function onTalk(m) {
    if (!talk.busy || !talk.mic) return; // the answer to a talk stopped since
    if (!m.on) { talkStop(false); talkSay(m, 'd.talk.failed'); return; }
    talk.busy = false; talk.on = true; talkButton();
    toast('d.talk.started');
  }
  function talkEnded(m) {
    if (!talk.on && !talk.busy) return;
    talkStop(false);
    talkSay(m, 'd.talk.ended');
  }
  $('d-talk').addEventListener('click', () => {
    if (talk.on || talk.busy) talkStop(true);
    else if (talkAllowed()) talkStart();
    canvas.focus();
  });
  addEventListener('pagehide', () => talkStop(true));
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
    const mbps = (h.bitrate || hello.bitrate || 0) / 1e6;
    $('d-hud').textContent = `${hello.width}×${hello.height} ${codecLabel(hello)}\n${hello.encoder}${hello.hardware ? ' (GPU)' : ' (CPU)'} ` +
      tr(bitrate ? 'd.hud.br.fixed' : 'd.hud.br.auto', {n: mbps.toFixed(mbps < 10 ? 1 : 0)}) + '\n' +
      `${stats.fps.toFixed(0)} fps ${stats.mbps.toFixed(2)} Mbit/s` + (h.capture_ms || h.encode_ms ? ` (${tr('d.hud.split', {c: (h.capture_ms || 0).toFixed(0), e: (h.encode_ms || 0).toFixed(0)})})`
        : h.pipeline_ms ? ` (${tr('d.hud.encode')} ${h.pipeline_ms.toFixed(0)} ms)` : '') + `\n${tr('d.hud.latency')} ${stats.latency ? stats.latency.toFixed(0) + ' ms' : tr('d.hud.na')} ${tr('d.hud.rtt')} ${stats.rtt.toFixed(1)} ms${h.ack_ms ? ' ' + tr('d.hud.ack', {ms: h.ack_ms.toFixed(0)}) : ''}\n` +
      tr('d.hud.host', {fps: (h.fps || 0).toFixed(0), total: num(h.dropped), recent: recent.dropped}) + (h.restarts ? ' ' + tr('d.hud.restarts', {n: h.restarts}) : '') +
      (h.rate_changes ? ' ' + tr('d.hud.inplace', {n: h.rate_changes}) : '') + (h.passes_fps ? ' ' + tr('d.hud.passes', {fps: h.passes_fps}) : '') +
      (stats.skipped ? ' ' + tr('d.hud.skipped', {total: num(stats.skipped), recent: recent.skipped}) : '') +
      (h.restarts && h.restart_why ? '\n' + tr('d.hud.restartWhy', {why: h.restart_why}) : '') +
      (h.restarts && h.restart_counts ? '\n' + tr('d.hud.restartCounts', {list: Object.entries(h.restart_counts).map(([k, v]) => `${k} ×${v}`).join('; ')}) : '') +
      (h.cap_fps ? '\n' + tr('d.hud.capture', {name: h.capture || '?', fps: h.cap_fps.toFixed(0), changed: (h.cap_changed_fps || 0).toFixed(0), grab: (h.grab_ms || 0).toFixed(0), pipe: (h.pipe_ms || 0).toFixed(0)}) +
        (h.cap_dropped ? ' ' + tr('d.hud.capDropped', {n: h.cap_dropped}) : '')
        : h.capture ? '\n' + tr('d.hud.captureName', {name: h.capture}) : '') +
      '\n' + tr('d.hud.local', {dec: stats.decodeMs.toFixed(1), pres: stats.presentMs.toFixed(1), n: num(stats.decoded)}) +
      '\n' + tr(inputOK() ? 'd.hud.input' : 'd.hud.viewonly') +
      ' ' + tr(hello.cursor ? 'd.hud.ptr.page' : 'd.hud.ptr.video') + (cur.locked ? ' ' + tr('d.hud.locked') : '') +
      (view.z > 1.001 ? '\n' + tr('d.hud.zoom', {z: view.z.toFixed(1), px: (view.k * dpr()).toFixed(1)}) : '') +
      (shownRegion ? '\n' + tr('d.hud.region', {w: shownRegion.w, h: shownRegion.h, sw: hello.screen_width, sh: hello.screen_height}) : '') +
      (sound.on ? '\n' + tr('d.hud.audio', {buf: sound.stats().bufMs.toFixed(0), delay: sound.stats().delayMs.toFixed(0)}) : '') +
      (h.transport === 'realtime' ? '\n' + tr('d.hud.realtime', {loss: (h.loss_pct || 0).toFixed(1), fec: (h.fec_pct || 0).toFixed(0), fixed: num((stats.rt || {}).recovered || 0), lost: num((stats.rt || {}).lost || 0)})
        : h.transport === 'stream' ? '\n' + tr('d.hud.stream') : '');
  }, 500);

  // ---- input ----
  const inputOK = () => hostInput && !viewOnly;
  const pos = e => toPicture(e.clientX, e.clientY);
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
    suggestLock();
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
  // Where the keys go. On Windows the local input method (Microsoft
  // Pinyin in 中 mode, say) can stay on while the picture has the focus:
  // letters still reach the host by their key codes, but Enter commits the
  // local composition and never arrives. A password field turns any input
  // method off (英) while it has the focus, and its keys arrive as they
  // are, so there the keys go to a hidden one (#d-kbd): whatever focuses
  // the picture (a click, the page itself) passes the focus on to it. Only
  // in the desktop app (embed=1, in its tabs and windows), whose WebView2
  // is where it happens (Edge itself gives a canvas raw keys) and saves no
  // passwords: a browser could offer saved ones at the field. Not for a
  // touch: a field would bring up the on-screen keyboard.
  const kbd = $('d-kbd');
  const useKbd = !!kbd && /Windows/.test(navigator.userAgent) && new URLSearchParams(location.search).get('embed') === '1';
  let lastPointer = '';
  addEventListener('pointerdown', e => { lastPointer = e.pointerType; }, true);
  if (useKbd) {
    kbd.hidden = false;
    canvas.addEventListener('focus', () => { if (lastPointer !== 'touch') kbd.focus({preventScroll: true}); });
    // Keys never write into the field (onKeyDown). What does is text that
    // comes without keys (the emoji panel, dictation, another program's
    // "insert text"), and it is typed on the host.
    kbd.addEventListener('input', e => {
      const text = kbd.value;
      kbd.value = '';
      if (text && e.inputType === 'insertText' && inputOK()) send({type: 'text', text});
    });
  }
  // The picture has the keyboard: the canvas, or the field it passed it to.
  const keysHere = () => document.activeElement === canvas || (useKbd && document.activeElement === kbd);
  const keyTargets = useKbd ? [canvas, kbd] : [canvas];
  // A key event can come without a code: an on-screen keyboard, a remote
  // control tool or an automated browser sends the character alone. Keys
  // whose name is also their code go by it; a character is typed as text.
  const namedKeys = new Set(['Enter', 'Backspace', 'Tab', 'Escape', 'Delete', 'Insert', 'Home', 'End', 'PageUp', 'PageDown',
                             'ArrowLeft', 'ArrowRight', 'ArrowUp', 'ArrowDown']);
  const codeOf = e => e.code || (namedKeys.has(e.key) ? e.key : '');
  const charOf = e => !e.ctrlKey && !e.metaKey && !e.altKey && !e.isComposing && e.key && [...e.key].length === 1 ? e.key : '';
  const onKeyDown = e => {
    if (!inputOK()) return;
    // The paste shortcut: the browser may go ahead (its paste event can
    // bring files copied on this computer, see "Files" below), and the
    // key waits for that until the event has run.
    if (isPasteKey(e) && !e.repeat && e.code) {
      e.stopPropagation();
      holdPasteKey(e.code);
      return;
    }
    e.preventDefault(); e.stopPropagation();
    // The page's own shortcut, kept from the host: Ctrl+Alt+Shift+M locks
    // or releases the mouse.
    if (P.isLockKey(e)) {
      if (!e.repeat) toggleLock();
      swallowed.add(e.code || 'KeyM');
      return;
    }
    // F11 goes in or out of full screen here, as in a browser, instead of
    // reaching the host. (A browser usually keeps F11 for itself; the
    // desktop app's window passes it on.)
    if (e.code === 'F11' && !e.ctrlKey && !e.altKey && !e.metaKey && !e.shiftKey) {
      if (!e.repeat) $('d-fs').click();
      swallowed.add('F11');
      return;
    }
    if (e.code === 'Escape' && escHeld(e)) return;
    const code = codeOf(e);
    if (!code) {
      const text = charOf(e);
      if (text) send({type: 'text', text});
      return;
    }
    if (e.repeat && pressed.has(code) && noRepeat.has(code)) return;
    pressed.add(code); send({type: 'key', code, down: true});
  };
  const onKeyUp = e => {
    if (!inputOK()) return;
    e.preventDefault();
    const code = codeOf(e);
    if (swallowed.delete(code || 'KeyM') || !code) return;
    pressed.delete(code); send({type: 'key', code, down: false});
  };
  for (const el of keyTargets) { el.addEventListener('keydown', onKeyDown); el.addEventListener('keyup', onKeyUp); }
  function releaseAll() { btnMask = 0; swallowed.clear(); if (pressed.size || buttons.size) { pressed.clear(); buttons.clear(); send({type: 'release_all'}); } }
  // The shortcut works with the focus elsewhere on the Desktop tab too (a
  // toolbar button), but not in a text field.
  document.addEventListener('keydown', e => {
    if (keyTargets.includes(e.target) || $('panel-desktop').hidden || !P.isLockKey(e)) return;
    if (e.target.closest && e.target.closest('input, textarea, [contenteditable]')) return;
    e.preventDefault();
    if (!e.repeat) toggleLock();
  });
  // Losing the keyboard lets go of what is held; passing it between the
  // canvas and its field does not.
  for (const el of keyTargets) el.addEventListener('blur', e => { if (!keyTargets.includes(e.relatedTarget)) releaseAll(); });
  addEventListener('blur', releaseAll);
  document.addEventListener('visibilitychange', () => { if (document.hidden) releaseAll(); });

  // ---- Zooming the picture: touch and trackpad. A finger is the mouse
  // (a tap clicks, a drag drags with the left button); two fingers zoom and
  // pan the picture and send nothing to the host. A finger's press waits a
  // moment, or a move, before it reaches the host, so the first finger of
  // a pinch does not click. A trackpad's pinch (a wheel with Ctrl, while
  // no Ctrl key is held) and Safari's gesture events zoom at the pointer;
  // zoomed in, the picture follows the mouse to its edges and a locked
  // mouse's remote pointer. The apps bring their own touch gestures
  // (remohop-mobile.js), which zoom through place and toPicture, and keep
  // touches from reaching these.
  const stage = $('d-stage');
  const touch = {pts: new Map(), pend: null, down: false, pinch: null, gesture: false, last: null};
  const TAP_MS = 150, SLOP = 8;
  function touchCommit() {
    const t = touch.pend;
    if (!t) return;
    clearTimeout(t.timer); touch.pend = null;
    if (!inputOK()) return;
    const p = toPicture(t.x, t.y);
    noteSent(p);
    send({type: 'move', ...p});
    send({type: 'button', button: 0, down: true, ...p});
    buttons.add(0); touch.down = true;
  }
  function touchRelease() {
    if (!touch.down) return;
    const p = toPicture(touch.last.x, touch.last.y);
    touch.down = false; buttons.delete(0);
    send({type: 'button', button: 0, down: false, ...p});
  }
  function pinchCentre() {
    const [a, b] = [...touch.pts.values()];
    return {x: (a.x + b.x) / 2, y: (a.y + b.y) / 2, d: Math.max(1, Math.hypot(a.x - b.x, a.y - b.y))};
  }
  const onStage = (type, fn) => stage.addEventListener(type, e => {
    if (e.pointerType !== 'touch') return;
    // The message's own controls (Retry, Cancel, ⓘ, Details) take taps.
    // So does the chat panel (its text box and buttons).
    if (e.target.closest && e.target.closest('#d-msg :is(button, summary), #d-chatbox')) return;
    // Draw mode: a finger draws.
    if (ann.on && (e.target === annCanvas || e.target.closest('#d-annbar'))) return;
    e.stopPropagation();
    if (e.cancelable) e.preventDefault();
    fn(e);
  }, {capture: true, passive: false});
  onStage('pointerdown', e => {
    canvas.focus({preventScroll: true});
    try { stage.setPointerCapture(e.pointerId); } catch (er) { /* gone */ }
    touch.pts.set(e.pointerId, {x: e.clientX, y: e.clientY});
    if (touch.pts.size === 1) {
      touch.last = {x: e.clientX, y: e.clientY};
      if (e.target === canvas && !touch.gesture) touch.pend = {x: e.clientX, y: e.clientY, timer: setTimeout(touchCommit, TAP_MS)};
      return;
    }
    // A second finger: a pinch, not a click (a zoom only with a picture).
    if (touch.pend) { clearTimeout(touch.pend.timer); touch.pend = null; }
    touchRelease();
    touch.gesture = true;
    if (touch.pts.size === 2 && shown) { const c = pinchCentre(); touch.pinch = {p: toPicture(c.x, c.y, true), z: view.z, d: c.d}; }
  });
  onStage('pointermove', e => {
    const t = touch.pts.get(e.pointerId);
    if (!t) return;
    t.x = e.clientX; t.y = e.clientY;
    if (touch.pinch && touch.pts.size >= 2) {
      const c = pinchCentre();
      place(touch.pinch.z * c.d / touch.pinch.d, touch.pinch.p.x, touch.pinch.p.y, c.x, c.y);
      return;
    }
    if (touch.gesture) return;
    touch.last = {x: t.x, y: t.y};
    if (touch.pend && Math.hypot(t.x - touch.pend.x, t.y - touch.pend.y) > SLOP) touchCommit();
    if (touch.down && inputOK()) { const p = toPicture(t.x, t.y); noteSent(p); send({type: 'move', ...p}); }
  });
  const touchUp = e => {
    if (!touch.pts.has(e.pointerId)) return;
    if (touch.pend && e.type === 'pointerup') touchCommit(); // a tap
    if (touch.pend) { clearTimeout(touch.pend.timer); touch.pend = null; }
    touchRelease();
    touch.pts.delete(e.pointerId);
    if (touch.pts.size < 2) touch.pinch = null;
    if (!touch.pts.size) touch.gesture = false;
  };
  onStage('pointerup', touchUp);
  onStage('pointercancel', touchUp);
  // iOS: no page zoom from a pinch on the picture.
  for (const ev of ['touchstart', 'touchmove']) stage.addEventListener(ev, e => { if (e.touches.length > 1) e.preventDefault(); }, {passive: false});
  // A trackpad's pinch: a wheel with Ctrl, while no Ctrl key is held down
  // (a held one goes to the host with its wheel, to zoom there).
  stage.addEventListener('wheel', e => {
    if (!e.ctrlKey || pressed.has('ControlLeft') || pressed.has('ControlRight')) return;
    e.preventDefault(); e.stopPropagation();
    if (!fit || !shown) return;
    const dy = e.deltaMode === 1 ? e.deltaY * 16 : e.deltaY;
    zoomAt(view.z * Math.exp(-clamp(dy, -50, 50) / 100), e.clientX, e.clientY);
  }, {capture: true, passive: false});
  // Safari's pinch on a trackpad (on a touch screen the pointer events
  // above do it).
  let gestureZoom = 1;
  stage.addEventListener('gesturestart', e => { e.preventDefault(); gestureZoom = view.z; }, {passive: false});
  stage.addEventListener('gesturechange', e => {
    e.preventDefault();
    if (fit && shown && e.scale && touch.pts.size < 2) zoomAt(gestureZoom * e.scale, e.clientX, e.clientY);
  }, {passive: false});
  stage.addEventListener('gestureend', e => e.preventDefault(), {passive: false});
  // Zoomed in, the picture follows the mouse to its edges.
  stage.addEventListener('pointermove', e => {
    if (e.pointerType !== 'mouse' || view.z <= 1.001 || cur.locked || ann.on) return;
    const r = canvas.getBoundingClientRect(), b = 24;
    const edge = (v, lo, hi) => v < lo + b ? lo + b - v : v > hi - b ? hi - b - v : 0;
    const dx = edge(e.clientX, r.left, r.right), dy = edge(e.clientY, r.top, r.bottom);
    if (dx || dy) panBy(dx / 2, dy / 2);
  }, {capture: true});
  // followPointer keeps a locked mouse's remote pointer in the part shown.
  function followPointer() {
    const s = cur.state, h = hello;
    if (!cur.locked || view.z <= 1.001 || !s || !h || !h.screen_width) return;
    const x = s.x * src.w / h.screen_width, y = s.y * src.h / h.screen_height;
    if (x < view.x || x > view.x + view.sw || y < view.y || y > view.y + view.sh) {
      view.x = x - view.sw / 2; view.y = y - view.sh / 2;
      layout();
    }
  }

  // ---- toolbar ----
  // The controls that are used less (refresh, Ctrl+Alt+Del, restart, the
  // mouse lock, the frame rate, statistics) are folded behind More: the
  // toolbar is one row and the picture gets the room. The choice is
  // remembered. One that is switched on stays in the row while the rest is
  // folded (style.css), so it can be switched off where it shows. The
  // phone apps show them all in their row that scrolls (html.app).
  (() => {
    const b = $('d-more'), bar = b && b.closest('.toolbar');
    if (!bar) return;
    let open = false;
    try { open = localStorage.getItem('sd.more') === '1'; } catch (e) { /* storage off */ }
    const show = () => { bar.classList.toggle('more-open', open); b.setAttribute('aria-expanded', String(open)); };
    b.addEventListener('click', () => {
      open = !open;
      try { localStorage.setItem('sd.more', open ? '1' : '0'); } catch (e) { /* storage off */ }
      show();
    });
    show();
  })();
  $('d-viewonly').addEventListener('change', () => {
    viewOnly = $('d-viewonly').checked;
    // A session opened view-only has no input on the host: input needs a
    // new one.
    if (!viewOnly && openedViewOnly) { open(); return; }
    if (viewOnly) releaseAll();
    send({type: 'view_only', on: viewOnly});
    if (viewOnly && cur.locked) document.exitPointerLock();
    lockButtons(); privacyButton(); annButton(); talkButton();
    scheduleCursor();
  });
  // Privacy mode: offered only by a host whose hello sets privacy (it can
  // hide its cover from the capture, and this session may control it).
  // Switching it off is always offered while it is on, view only or not.
  function privacyButton() {
    const b = $('d-privacy');
    if (!b) return;
    const can = !!(hello && hello.privacy) && hostInput && !viewOnly;
    b.hidden = !(can || privacy.on);
    b.disabled = privacy.busy;
    b.setAttribute('aria-pressed', String(privacy.on));
    SD.say(b, privacy.on ? 'd.privacy.on' : 'd.privacy');
    restartButton();
  }
  // Restart this computer (docs/design/restart-reconnect.md): offered to a
  // session that may control the host. The host is asked first whether it
  // will come back by itself, and the confirmation says so; while the
  // computer restarts the stage says so and counts the time (app.js
  // follows the session's state and calls restarting).
  const restart = {busy: false, timer: 0, since: 0};
  function restartButton() {
    const b = $('d-restart');
    if (!b) return;
    b.hidden = !(hello && hostInput && !viewOnly);
    b.disabled = restart.busy;
  }
  const fmtElapsed = s => { s = Math.max(0, Math.floor(s)); return Math.floor(s / 60) + ':' + String(s % 60).padStart(2, '0'); };
  function stopRestarting() { clearInterval(restart.timer); restart.timer = 0; }
  function showRestarting(elapsed) {
    stopRestarting();
    restart.since = Date.now() - Math.max(0, elapsed || 0) * 1000;
    const tick = () => msg('d.restarting', {t: fmtElapsed((Date.now() - restart.since) / 1000)});
    tick();
    restart.timer = setInterval(tick, 1000);
  }
  // The host's and the gateway's refusals in the page's words (err.restart_*
  // in i18n.js), never the host's English on another language's page.
  const restartFail = e => toast('d.restart.fail', {err: SD.errVar(e)});
  $('d-restart').addEventListener('click', async () => {
    if (restart.busy || !conn || !(hello && hostInput && !viewOnly)) return;
    const c = conn;
    restart.busy = true; restartButton();
    try {
      let info;
      try { info = await SD.json('GET', 'restart', undefined, {c}); } catch (e) { restartFail(e); return; }
      if (!info.supported) { restartFail({code: info.code, message: info.message}); return; }
      // What the user is agreeing to: whether the computer comes back by
      // itself, whether its open applications close without saving (a
      // locked Windows session), whether its new password will be needed.
      const parts = [info.unattended ? 'd.restart.msg' : 'd.restart.msg.app'];
      if (info.force) parts.push('d.restart.msg.force');
      if (!info.relogin) parts.push('d.restart.msg.newpw');
      const ok = await SD.confirm(SD.t('d.restart.title'), parts.map(k => SD.t(k)).join(' '),
        SD.t('d.restart.ok'), {destructive: true});
      if (!ok || conn !== c) return;
      try { await SD.json('POST', 'restart', {c, force: !!info.force}); } catch (e) { restartFail(e); return; }
      if (conn === c) SD.tabs.desktop.restarting(c, 0);
      if (SD.heartbeat) SD.heartbeat();
    } finally {
      restart.busy = false; restartButton();
    }
  });
  // privacyEnded: the host ended privacy mode on its own (its screen
  // locked, a secure screen, nothing heard from here). It says so in a
  // stats message at once (a hello would wait for the next key frame),
  // or, from an older host of this kind, in the next hello.
  function privacyEnded(code) {
    privacy.on = false; privacy.busy = false; privacyButton();
    toast(PRIVACY_ENDED[code] || 'd.privacy.ended');
  }
  // The host's refusals that have the page's own words.
  function privacyRefusal(err) {
    const e = String(err || '');
    if (e.includes("the host's screen is locked")) return 'd.privacy.refused.locked';
    if (e.includes('shows a secure screen')) return 'd.privacy.refused.secure';
    return '';
  }
  function onPrivacy(m) {
    privacy.busy = false;
    const refused = m.error && privacyRefusal(m.error);
    if (refused) toast(refused);
    else if (m.error) toast('d.privacy.fail', {err: m.error});
    else { privacy.on = !!m.on; toast(privacy.on ? 'd.privacy.covered' : 'd.privacy.uncovered'); }
    privacyButton();
  }
  $('d-privacy').addEventListener('click', () => {
    if (privacy.busy) return;
    const on = !privacy.on;
    if (on && !(hello && hello.privacy && hostInput && !viewOnly)) return;
    privacy.busy = true; privacyButton();
    send({type: 'privacy', on});
    canvas.focus();
  });
  // ---- Drawing on the host's screen (hello.annotate) ----
  // Draw mode turns the pointer into a pen: a stroke goes to the host in
  // pieces of at most ANN_CHUNK points (fractions of the whole screen, as
  // input is), the host draws it over its own screen, where the person
  // there sees it, and the video brings it back. Meanwhile the page draws
  // the stroke itself on a canvas over the picture, and fades it out once
  // the host's copy has had time to arrive. Undo and Clear act on what this
  // session drew; the host clears it all when the session ends.
  function annAllowed() { return !!(hello && hello.annotate) && inputOK(); }
  function annButton() {
    const can = annAllowed();
    if (!can && ann.on) annMode(false);
    $('d-draw').hidden = !can;
  }
  function annMode(on) {
    if (!on) annEnd();
    ann.on = on;
    $('d-draw').setAttribute('aria-pressed', String(on));
    $('d-annbar').hidden = !on;
    annCanvas.classList.toggle('drawing', on);
    annPlace();
  }
  // annWidth is the line's width in host pixels: 4 on a 1080-line
  // screen, in proportion on others; a highlight is five times as wide.
  function annWidth(tool) {
    const w = Math.max(2, Math.round(((hello && hello.screen_height) || src.h) / 1080 * 4));
    return tool === 'highlight' ? w * 5 : w;
  }
  // annPlace lays the drawing canvas over the picture (it lives in the
  // stage, like the remote pointer, so it scrolls and goes full screen
  // with it) and redraws it.
  function annPlace() {
    const show = ann.on || ann.strokes.length > 0;
    annCanvas.hidden = !show;
    if (!show) return;
    const st = $('d-stage'), r = canvas.getBoundingClientRect(), sr = st.getBoundingClientRect();
    annCanvas.style.left = (r.left - sr.left - st.clientLeft + st.scrollLeft) + 'px';
    annCanvas.style.top = (r.top - sr.top - st.clientTop + st.scrollTop) + 'px';
    annCanvas.style.width = r.width + 'px'; annCanvas.style.height = r.height + 'px';
    const bw = Math.max(1, Math.round(r.width * dpr())), bh = Math.max(1, Math.round(r.height * dpr()));
    if (annCanvas.width !== bw || annCanvas.height !== bh) { annCanvas.width = bw; annCanvas.height = bh; }
    annDraw();
  }
  // annXY is the screen point p (fractions) on the drawing canvas.
  function annXY(p) { return [(p[0] * src.w - view.x) * annCanvas.width / view.sw, (p[1] * src.h - view.y) * annCanvas.height / view.sh]; }
  function annDraw() {
    cancelAnimationFrame(ann.raf); ann.raf = 0;
    ag.clearRect(0, 0, annCanvas.width, annCanvas.height);
    const now = performance.now();
    ann.strokes = ann.strokes.filter(s => !s.fadeAt || now < s.fadeAt + ANN_FADE_MS);
    for (const s of ann.strokes) {
      let a = s.tool === 'highlight' ? 0.4 : 1;
      if (s.fadeAt && now > s.fadeAt) a *= 1 - (now - s.fadeAt) / ANN_FADE_MS;
      annStroke(s, a);
    }
    if (ann.strokes.some(s => s.fadeAt)) ann.raf = requestAnimationFrame(annDraw);
    else if (!ann.strokes.length && !ann.on) annCanvas.hidden = true;
  }
  // annStroke draws s as the host does: round ends and joins, and for an
  // arrow a head along the line's last stretch.
  function annStroke(s, alpha) {
    if (!s.pts.length) return;
    const k = src.w / ((hello && hello.screen_width) || src.w) * annCanvas.width / view.sw;
    const pts = s.pts.map(annXY), w = s.width * k;
    ag.save();
    ag.globalAlpha = alpha; ag.strokeStyle = ag.fillStyle = s.color;
    ag.lineWidth = Math.max(1, w); ag.lineCap = 'round'; ag.lineJoin = 'round';
    ag.beginPath(); ag.moveTo(pts[0][0], pts[0][1]);
    for (const q of pts.slice(1)) ag.lineTo(q[0], q[1]);
    if (pts.length === 1) ag.lineTo(pts[0][0] + 0.01, pts[0][1]);
    ag.stroke();
    if (s.tool === 'arrow' && pts.length > 1) {
      const tip = pts[pts.length - 1], head = (3 * s.width + 10) * k;
      let from = pts[0];
      for (let i = pts.length - 2; i >= 0; i--) { from = pts[i]; if (Math.hypot(tip[0] - from[0], tip[1] - from[1]) >= head) break; }
      const d = Math.hypot(tip[0] - from[0], tip[1] - from[1]);
      if (d >= 1) {
        const ux = (tip[0] - from[0]) / d, uy = (tip[1] - from[1]) / d, bx = tip[0] - ux * head, by = tip[1] - uy * head, sw = head * 0.55;
        ag.beginPath(); ag.moveTo(tip[0], tip[1]); ag.lineTo(bx - uy * sw, by + ux * sw); ag.lineTo(bx + uy * sw, by - ux * sw); ag.closePath(); ag.fill();
      }
    }
    ag.restore();
  }
  // annSend sends what the host has not had of the stroke being drawn;
  // final ends it.
  function annSend(final) {
    clearTimeout(ann.timer); ann.timer = 0;
    const s = ann.cur;
    if (!s) return;
    let ended = false;
    while (s.sent < s.pts.length) {
      const pts = s.pts.slice(s.sent, s.sent + ANN_CHUNK);
      s.sent += pts.length;
      ended = final && s.sent === s.pts.length;
      send({type: 'annotate', ann: {op: 'stroke', id: s.id, tool: s.tool, color: s.color, width: s.width, pts, final: ended}});
    }
    if (final && !ended && s.sent) send({type: 'annotate', ann: {op: 'stroke', id: s.id, tool: s.tool, color: s.color, width: s.width, pts: [], final: true}});
  }
  function annAdd(e) {
    const s = ann.cur, last = s.client;
    if (last && Math.hypot(e.clientX - last.x, e.clientY - last.y) < 1.5) return;
    s.client = {x: e.clientX, y: e.clientY};
    const p = toPicture(e.clientX, e.clientY);
    s.pts.push([Math.round(p.x * 1e5) / 1e5, Math.round(p.y * 1e5) / 1e5]);
    if (s.pts.length - s.sent >= ANN_CHUNK) annSend(false);
    else if (!ann.timer) ann.timer = setTimeout(() => annSend(false), ANN_SEND_MS);
    annDraw();
  }
  // annEnd finishes the stroke being drawn; the page's copy fades once
  // the host's should be in the picture.
  function annEnd() {
    const s = ann.cur;
    if (!s) return;
    annSend(true);
    ann.cur = null;
    s.fadeAt = performance.now() + Math.min(3000, 400 + (stats.latency || 0) + (stats.rtt || 0));
    annDraw();
  }
  function annFailed(m) {
    ann.strokes = ann.strokes.filter(s => s.id !== m.id);
    if (ann.cur && ann.cur.id === m.id) ann.cur = null;
    annDraw();
    if (m.error) toast('d.ann.fail', {err: m.error});
  }
  annCanvas.addEventListener('pointerdown', e => {
    if (!ann.on || e.button !== 0) return;
    e.preventDefault();
    if (!annAllowed()) { annMode(false); return; }
    annEnd();
    try { annCanvas.setPointerCapture(e.pointerId); } catch (er) { /* gone */ }
    ann.id = ann.id >= 0xffffffff ? 1 : ann.id + 1;
    ann.cur = {id: ann.id, tool: ann.tool, color: ann.color, width: annWidth(ann.tool), pts: [], sent: 0, fadeAt: 0, pointer: e.pointerId, client: null};
    ann.strokes.push(ann.cur);
    annAdd(e);
  });
  annCanvas.addEventListener('pointermove', e => { if (ann.cur && e.pointerId === ann.cur.pointer) annAdd(e); });
  for (const ev of ['pointerup', 'pointercancel']) annCanvas.addEventListener(ev, e => { if (ann.cur && e.pointerId === ann.cur.pointer) annEnd(); });
  annCanvas.addEventListener('contextmenu', e => e.preventDefault());
  $('d-draw').addEventListener('click', () => { if (annAllowed() || ann.on) annMode(!ann.on); if (!ann.on) canvas.focus(); });
  for (const b of document.querySelectorAll('#d-annbar [data-tool]')) {
    b.addEventListener('click', () => {
      ann.tool = b.dataset.tool;
      for (const o of document.querySelectorAll('#d-annbar [data-tool]')) o.setAttribute('aria-pressed', String(o === b));
    });
  }
  for (const b of document.querySelectorAll('#d-annbar [data-color]')) {
    b.addEventListener('click', () => {
      ann.color = b.dataset.color;
      for (const o of document.querySelectorAll('#d-annbar [data-color]')) o.setAttribute('aria-pressed', String(o === b));
    });
  }
  $('d-annundo').addEventListener('click', () => {
    annEnd();
    send({type: 'annotate', ann: {op: 'undo'}});
    ann.strokes.pop(); annDraw();
  });
  $('d-annclear').addEventListener('click', () => {
    annEnd();
    send({type: 'annotate', ann: {op: 'clear'}});
    ann.strokes = []; annDraw();
  });
  $('d-anndone').addEventListener('click', () => { annMode(false); $('d-draw').focus(); });
  // The tool bar is one stop for Tab; the arrow keys, Home and End move
  // along it, and Esc leaves draw mode.
  $('d-annbar').addEventListener('keydown', e => {
    if (e.key === 'Escape') { e.preventDefault(); annMode(false); $('d-draw').focus(); return; }
    const bs = [...$('d-annbar').querySelectorAll('button')], i = bs.indexOf(document.activeElement);
    const j = {ArrowRight: i + 1, ArrowDown: i + 1, ArrowLeft: i - 1, ArrowUp: i - 1, Home: 0, End: bs.length - 1}[e.key];
    if (i < 0 || j === undefined) return;
    e.preventDefault();
    annFocus(bs[(j + bs.length) % bs.length]);
  });
  function annFocus(b) {
    for (const o of $('d-annbar').querySelectorAll('button')) o.tabIndex = o === b ? 0 : -1;
    b.focus();
  }
  $('d-annbar').addEventListener('focusin', e => { if (e.target.tagName === 'BUTTON') annFocus(e.target); });
  document.addEventListener('keydown', e => {
    if (ann.on && e.key === 'Escape' && !keyTargets.includes(e.target) && !$('panel-desktop').hidden && !(e.target.closest && e.target.closest('#d-annbar, input, textarea'))) annMode(false);
  });
  // Zoomed in, Fit shows the whole picture again.
  $('d-fit').addEventListener('click', () => { if (fit && view.z > 1.001) { resetZoom(); return; } fit = !fit; $('d-fit').setAttribute('aria-pressed', String(fit)); SD.say($('d-fit'), fit ? 'd.fit' : 'd.actual'); layout(); });
  $('d-key').addEventListener('click', () => { requestKey(true); canvas.focus(); });
  $('d-stats').addEventListener('click', () => { const h = $('d-hud'); h.hidden = !h.hidden; $('d-stats').setAttribute('aria-pressed', String(!h.hidden)); });
  // Reconnect reopens the desktop, or after the host session itself ended,
  // connects to the host again (app.js).
  $('d-reconnect').addEventListener('click', () => { if (gone && SD.connectAgain) SD.connectAgain(conn); else open(); });
  // Request control: in the toolbar and on the picture's view-only bar.
  async function askControl() {
    const bs = [$('d-askctl'), $('d-askctl2')], c = conn;
    for (const b of bs) { b.disabled = true; SD.say(b, 'd.asking'); }
    try {
      await SD.api('POST', 'access', {c, features: ['input']});
      if (c === conn) open(); // a new stream gets the input the host now allows
    } catch (e) {
      // Not over another host's picture: the owner can take a minute to
      // answer, and the user may have moved on.
      if (c !== conn || ended) return;
      msg('d.askfailed', {msg: SD.errVar(e)}, false);
      setTimeout(() => { if (c === conn && !ended) msg(null); }, 6000);
    }
    finally { for (const b of bs) { b.disabled = false; SD.say(b, 'd.askctl'); } }
  }
  $('d-askctl').addEventListener('click', askControl);
  $('d-askctl2').addEventListener('click', askControl);
  $('d-viewwhy').addEventListener('click', () => {
    const p = $('d-viewwhytext'), b = $('d-viewwhy');
    p.hidden = !p.hidden;
    b.setAttribute('aria-expanded', String(!p.hidden));
  });
  // The quality menu: a size limit, or "10-bit colour", which switches
  // 10-bit video on or off (smoother gradients where the host's encoder
  // and this browser can; the colours stay SDR) and leaves the size as it
  // was; so do the other switches and the bitrate choices.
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
  // "Compatible capture", offered by a host whose hello sets capture_mode
  // (the Windows unattended service capturing with Desktop Duplication):
  // its slower helper capture (GDI) instead, for when the faster one shows
  // a wrong picture or none. Remembered for the next sessions.
  let compatCapture = false;
  try { compatCapture = localStorage.getItem('sd.capture') === 'compatible'; } catch (e) { /* storage off */ }
  function captureOption() {
    let o = $('d-capture');
    if (!(hello && hello.capture_mode)) { if (o) o.remove(); return; }
    if (!o) {
      o = document.createElement('option'); o.value = 'capture'; o.id = 'd-capture';
      SD.sayAttr(o, 'title', 'd.q.capture.tip');
      $('d-quality').insertBefore(o, $('d-bitrate'));
    }
    SD.say(o, hello.capture_mode === 'compatible' ? 'd.q.capture.on' : 'd.q.capture.off');
  }
  function crispOption() { SD.say($('d-crisp'), crisp ? 'd.q.crisp.on' : 'd.q.crisp.off'); }
  crispOption();
  // "Bitrate": Auto or a fixed bitrate (options "br:<bits per second>");
  // the one in use carries a check mark.
  function bitrateOptions() {
    for (const o of $('d-bitrate').children) {
      const b = +o.value.slice(3), name = b ? {k: 'd.q.br.mbps', v: {n: b / 1e6}} : {k: 'd.q.br.auto'};
      if (b === bitrate) SD.say(o, 'd.q.br.chosen', {s: name}); else SD.say(o, name.k, name.v);
    }
  }
  bitrateOptions();
  $('d-quality').addEventListener('change', () => {
    if ($('d-quality').value.startsWith('br:')) {
      bitrate = +$('d-quality').value.slice(3);
      $('d-quality').value = qualityValue;
      try { localStorage.setItem('sd.bitrate', String(bitrate)); } catch (e) { /* storage off */ }
      bitrateOptions();
      send({type: 'config', bitrate: bitrate || -1});
      return;
    }
    if ($('d-quality').value === 'transport') {
      $('d-quality').value = qualityValue;
      transport = TRANSPORTS[(TRANSPORTS.indexOf(transport) + 1) % TRANSPORTS.length];
      try { localStorage.setItem('sd.transport', transport); } catch (e) { /* storage off */ }
      transportOption();
      send({type: 'transport', transport});
      return;
    }
    if ($('d-quality').value === 'capture') {
      $('d-quality').value = qualityValue;
      compatCapture = !(hello && hello.capture_mode === 'compatible');
      try { localStorage.setItem('sd.capture', compatCapture ? 'compatible' : 'auto'); } catch (e) { /* storage off */ }
      send({type: 'config', capture: compatCapture ? 'compatible' : 'auto'});
      return;
    }
    if ($('d-quality').value === 'crisp') {
      $('d-quality').value = qualityValue;
      crisp = !crisp;
      try { localStorage.setItem('sd.crisp', crisp ? '1' : '0'); } catch (e) { /* storage off */ }
      crispOption();
      draw(); viewChanged();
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
  // way a touch screen, which may have no Esc key, gets a floating exit
  // button (#d-exitfs, style.css); with a mouse, the bar at the top edge,
  // F11 and Esc held down leave, and nothing covers the host's corner.
  const pseudoOn = () => $('d-stage').classList.contains('pseudo-fs');
  // The picture is in full screen, of either kind.
  function fsOn() { return document.fullscreenElement === $('d-stage') || pseudoOn(); }
  function pseudoFs(on) {
    $('d-stage').classList.toggle('pseudo-fs', on);
    document.documentElement.classList.toggle('pseudo-fs', on);
    SD.say($('d-fs'), on ? 'd.exitfs' : 'd.fs');
    foldToolbar(on);
    layout();
  }
  // In full screen the toolbar goes with the picture, folded into a small
  // handle at the top edge (#d-fsbar), so that the picture has the whole
  // screen: pointing at the handle, tapping it or tabbing to it unfolds the
  // bar. The page's banner (app.js: the session is reconnecting, or lost)
  // goes onto the picture too, or a dropped connection would leave a
  // frozen picture that says nothing. Leaving full screen puts both back.
  const toolbar = document.querySelector('#panel-desktop > .toolbar'), fsbar = $('d-fsbar'), fshandle = $('d-fshandle');
  const bannerHome = document.createComment('banner');
  function fsbarOpen(on) {
    fsbar.classList.toggle('open', on);
    fshandle.setAttribute('aria-expanded', String(on));
  }
  function foldToolbar(on) {
    if (!toolbar || !fsbar || on === (toolbar.parentNode === fsbar)) return;
    if (on) fsbar.append(toolbar); else $('d-stage').before(toolbar);
    fsbar.hidden = !on;
    fsbar.classList.remove('focus');
    fsbarOpen(false);
    // The web console's page has the banner; the bare desktop panel may not.
    const banner = document.getElementById('banner');
    if (on && banner && !bannerHome.parentNode) { banner.before(bannerHome); $('d-stage').append(banner); }
    else if (!on && bannerHome.parentNode) bannerHome.replaceWith(banner || '');
  }
  if (fshandle) fshandle.addEventListener('click', () => fsbarOpen(!fsbar.classList.contains('open')));
  // A click on the picture folds the bar again.
  canvas.addEventListener('pointerdown', () => { if (fsbar && fsbar.classList.contains('open')) fsbarOpen(false); });
  if (fsbar) {
    // Focus that came from the keyboard (Tab to the handle) keeps the bar
    // open until it leaves the bar; a click does not, so the bar folds when
    // the mouse leaves it, and the keys go back to the picture. A menu
    // (Quality, Frame rate) stays open while it has the focus, its list
    // being outside the bar, and the bar folds once a choice is made.
    let clicked = false;
    fsbar.addEventListener('pointerdown', () => { clicked = true; setTimeout(() => { clicked = false; }, 0); }, true);
    fsbar.addEventListener('focusin', e => fsbar.classList.toggle('focus', !clicked || e.target.tagName === 'SELECT'));
    fsbar.addEventListener('focusout', e => { if (!fsbar.contains(e.relatedTarget)) fsbar.classList.remove('focus'); });
    fsbar.addEventListener('change', e => { if (e.target.tagName === 'SELECT') canvas.focus({preventScroll: true}); });
    fsbar.addEventListener('pointerleave', e => {
      if (e.pointerType === 'touch') return; // a tap ends with a pointerleave; the picture folds the bar
      fsbarOpen(false);
      if (fsbar.contains(document.activeElement) && !fsbar.classList.contains('focus')) canvas.focus({preventScroll: true});
    });
  }
  // Esc in full screen: one press reaches the host (where the browser's
  // keyboard lock or the desktop app lets the page have it), and holding
  // it down for a second leaves full screen. The repeats of a press that
  // began in full screen are not sent, also after it has left. The exit
  // button and the toolbar's Full screen button leave at once.
  const ESC_HOLD_MS = 1000;
  const esc = {at: 0, fs: false};
  function escHeld(e) {
    if (!e.repeat) { esc.fs = fsOn(); esc.at = performance.now(); return false; }
    if (!esc.fs) return false;
    if (esc.at && fsOn() && performance.now() - esc.at >= ESC_HOLD_MS) { esc.at = 0; exitFs(); }
    return true;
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
  // With the keyboard elsewhere on the page (a toolbar button), or on a
  // picture whose keys do not go to the host (view only), Esc leaves full
  // screen where the browser has not already (pseudo full screen, keyboard
  // lock), unless it is closing the drawing tools; F11 goes in or out, as
  // it does on the picture.
  document.addEventListener('keydown', e => {
    if (keysHere() && inputOK()) return;
    if (e.key === 'Escape' && fsOn() && !ann.on) exitFs();
    else if (e.code === 'F11' && !e.ctrlKey && !e.altKey && !e.metaKey && !e.shiftKey && !e.repeat && !$('panel-desktop').hidden) {
      e.preventDefault();
      $('d-fs').click();
    }
  }, true);
  document.addEventListener('fullscreenchange', () => {
    SD.say($('d-fs'), document.fullscreenElement ? 'd.exitfs' : 'd.fs');
    foldToolbar(fsOn());
  });

  // ---- Files: dropped on or pasted into the picture, and copied on the
  // host (docs/design/desktop-file-transfer.md). Dropped files go to the
  // host's Downloads folder; pasted ones to a staging folder on the host,
  // then onto its clipboard as files. Both are the Files tab's uploads
  // (xfer.js) and need the session's "file" feature; so does the offer of
  // files copied on the host, which the gateway watches only while this
  // tab shows.
  const xf = {busy: false, holdCode: null};
  // The paste shortcut: Ctrl+V, ⌘V or Shift+Insert.
  function isPasteKey(e) {
    if (e.shiftKey && !e.ctrlKey && !e.metaKey && !e.altKey && e.code === 'Insert') return true;
    return (e.ctrlKey || e.metaKey) && !e.altKey && !e.shiftKey && (e.code === 'KeyV' || String(e.key).toLowerCase() === 'v');
  }
  // holdPasteKey sends the key after the browser's paste event, unless
  // that event took files (pastedFiles): then the host never sees it.
  function holdPasteKey(code) {
    xf.holdCode = code;
    setTimeout(() => {
      if (xf.holdCode !== code) return;
      xf.holdCode = null;
      pressed.add(code); send({type: 'key', code, down: true});
    }, 0);
  }
  document.addEventListener('paste', e => {
    if ($('panel-desktop').hidden || !keysHere()) return;
    const snap = SD.xfer && e.clipboardData ? SD.xfer.snapshot(e.clipboardData) : null;
    if (!snap || !snap.count) {
      // Text: the shortcut goes to the host, which pastes its own
      // clipboard, as before. Nothing goes into the keyboard field.
      if (useKbd) e.preventDefault();
      return;
    }
    e.preventDefault();
    if (xf.holdCode) { swallowed.add(xf.holdCode); xf.holdCode = null; }
    sendFiles(snap, 'paste');
  });

  // The drop: anything with files dragged over the picture shows where it
  // goes; elsewhere on the tab a drop is refused, so the browser does not
  // open the file instead.
  const stageEl = $('d-stage'), dropHint = $('d-drop');
  const hasFiles = e => !!e.dataTransfer && Array.from(e.dataTransfer.types || []).includes('Files');
  // The hint goes away a moment after the last dragleave, unless a
  // dragenter or dragover (every ~50 ms while the pointer is over the page)
  // comes first. A dragleave fires at every child the pointer crosses (the
  // canvas, the pointer drawn over it) and says where it went to only in
  // some engines (relatedTarget is null in WebKit), so hiding at once made
  // the hint flicker.
  // Over the chat panel (chat.js) a drop is not for the host's Downloads.
  // Tested by the target and by position: the hint, once shown, covers the
  // panel, and a drop's position is not always given.
  const overChat = e => {
    const b = $('d-chatbox');
    if (!b || b.hidden) return false;
    if (e.target && e.target.closest && e.target.closest('#d-chatbox')) return true;
    const r = b.getBoundingClientRect();
    return e.clientX >= r.left && e.clientX <= r.right && e.clientY >= r.top && e.clientY <= r.bottom;
  };
  let hintTimer = 0;
  const hideHint = () => { clearTimeout(hintTimer); hintTimer = 0; dropHint.hidden = true; };
  for (const ev of ['dragenter', 'dragover']) {
    $('panel-desktop').addEventListener(ev, e => {
      if (!hasFiles(e)) return;
      e.preventDefault();
      clearTimeout(hintTimer); hintTimer = 0;
      const on = stageEl.contains(e.target) && !overChat(e) && !!conn && !ended;
      e.dataTransfer.dropEffect = on ? 'copy' : 'none';
      if (dropHint.hidden === on) dropHint.hidden = !on;
    });
  }
  $('panel-desktop').addEventListener('dragleave', () => {
    clearTimeout(hintTimer);
    hintTimer = setTimeout(hideHint, 100);
  });
  document.addEventListener('dragend', hideHint);
  $('panel-desktop').addEventListener('drop', e => {
    if (!hasFiles(e)) return;
    e.preventDefault();
    hideHint();
    if (!stageEl.contains(e.target) || overChat(e) || !conn || ended) return;
    sendFiles(SD.xfer.snapshot(e.dataTransfer), 'drop');
  });

  // The transfer panel on the picture: rows, a line saying how it went,
  // and its buttons.
  function xferPanel(titleKey, vars) {
    const box = $('d-xfer');
    $('d-xferlist').textContent = ''; $('d-xferact').textContent = '';
    SD.say($('d-xfertitle'), titleKey, vars);
    SD.say($('d-xfermsg'), null); $('d-xfermsg').className = 'hint';
    box.hidden = false;
  }
  function xferSay(key, vars, err) {
    const p = $('d-xfermsg');
    SD.say(p, key, vars); p.className = err ? 'err' : 'hint';
  }
  function xferButton(key, fn, primary) {
    const b = document.createElement('button');
    b.type = 'button'; if (primary) b.className = 'primary';
    SD.say(b, key); b.addEventListener('click', fn);
    $('d-xferact').appendChild(b);
    return b;
  }
  $('d-xferclose').addEventListener('click', () => { $('d-xfer').hidden = true; canvas.focus(); });
  const countOf = n => n === 1 ? {k: 'd.x.one'} : {k: 'd.x.many', v: {n}};

  // A refusal of the file feature. feature_off: the host's owner switched
  // files off on the host, for every session (`remohop config feature file
  // off`); asking cannot bring it back. notAllowed: the owner did not give
  // files to this session (a device the desktop app lets only watch);
  // Request file access asks for them.
  const featureOff = e => !!e && e.code === 'feature_off';
  const notAllowed = e => !!e && e.code === 'host_refused' && /did not allow this session .*\(feature "file"\)/.test(e.message || '');
  // sayRefusal says why files were refused, in the user's language for the
  // two above, the host's own words otherwise; false if e is no refusal.
  function sayRefusal(say, e) {
    if (featureOff(e)) say('off.file');
    else if (notAllowed(e)) say('d.x.notallowed');
    else if (e && (e.code === 'host_refused' || e.code === 'access_refused')) say('d.x.refused', {msg: e.message || SD.errVar(e)});
    else return false;
    return true;
  }
  function offerFileAccess(c) {
    const b = xferButton('d.x.askfiles', async () => {
      b.disabled = true; SD.say(b, 'd.x.asking');
      try {
        await SD.api('POST', 'access', {c, features: ['file']});
        if (c !== conn) return;
        b.remove(); xferSay('d.x.allowed');
        hostFilesWanted(true);
      } catch (er) {
        if (c !== conn) return;
        b.disabled = false; SD.say(b, 'd.x.askfiles');
        xferSay('d.x.askfailed', {msg: SD.errVar(er)}, true);
      }
    }, true);
  }

  // sendFiles sends what a drop or a paste (mode) carried.
  async function sendFiles(snap, mode) {
    const c = conn;
    if (!c || !SD.xfer) return;
    if (viewOnly) { toast('d.x.viewonly'); return; }
    if (xf.busy) { toast('d.x.busy'); return; }
    xf.busy = true;
    xferPanel(mode === 'drop' ? 'd.x.title.drop' : 'd.x.title.paste');
    xferSay('d.x.reading');
    let dest = null, res = null;
    try {
      const got = await SD.xfer.walk(snap);
      if (!got.files.length && !got.dirs.length) { xferSay('d.x.nothing'); return; }
      dest = mode === 'drop' ? await SD.json('GET', 'files/dest', undefined, {c})
        : await SD.json('POST', 'files/clip/stage', {c});
      if (c !== conn) return;
      if (mode === 'drop') SD.say($('d-xfertitle'), 'd.x.to', {dir: dest.dir});
      xferSay('d.x.sending');
      res = await SD.xfer.send({conn: c, dir: dest.dir, sep: dest.sep, files: got.files, dirs: got.dirs, list: $('d-xferlist')});
      if (res.refused) throw res.refused;
      if (c !== conn) return;
      const extra = (res.failed ? 1 : 0) + (got.truncated ? 2 : 0);
      if (mode === 'paste') {
        if (!res.tops.length) { xferSay('d.x.nonesent', null, true); return; }
        try { await SD.json('POST', 'files/clip/set', {c, paths: res.tops}); }
        catch (er) {
          if (c !== conn) return;
          xferSay('d.x.noclip', {msg: SD.errVar(er), dir: dest.dir}, true);
          xferButton('d.x.show', () => SD.openFiles && SD.openFiles(dest.dir));
          return;
        }
        xferSay(['d.x.pasted', 'd.x.pasted.some', 'd.x.pasted.trunc', 'd.x.pasted.some'][extra], {n: countOf(res.tops.length), failed: res.failed}, extra > 0);
      } else {
        xferSay(['d.x.dropped', 'd.x.dropped.some', 'd.x.dropped.trunc', 'd.x.dropped.some'][extra], {dir: dest.dir, failed: res.failed}, extra > 0);
        xferButton('d.x.show', () => SD.openFiles && SD.openFiles(dest.dir), true);
      }
    } catch (er) {
      if (c !== conn) return;
      if (sayRefusal((k, v) => xferSay(k, v, true), er)) { if (notAllowed(er)) offerFileAccess(c); }
      else if (er && er.code === 'no_file_clipboard') xferSay('d.x.noclipboard', {msg: er.message}, true);
      else xferSay('d.x.failed', {msg: SD.errVar(er)}, true);
    } finally {
      xf.busy = false;
    }
  }

  // Files copied on the host: a toolbar button that opens their list.
  // Nothing is downloaded until the user asks.
  let hostFiles = [];
  function hostFilesWanted(again) {
    const on = !document.hidden && !$('panel-desktop').hidden && !!hello;
    if (again) send({type: 'host_files', on: false});
    send({type: 'host_files', on});
  }
  document.addEventListener('visibilitychange', () => { if (ws) hostFilesWanted(); });
  function onHostFiles(m) {
    if (m.error) { hostFiles = []; } // the session has no file feature, or the host cannot tell
    else hostFiles = (m.files || []).slice(0, 1000);
    const b = $('d-hostfiles');
    b.hidden = !hostFiles.length;
    if (hostFiles.length) SD.say(b, 'd.hf.btn', {n: hostFiles.length});
    if (!hostFiles.length) closeHostFiles();
    else if (!$('d-hf').hidden) renderHostFiles();
  }
  function forgetHostFiles() { hostFiles = []; $('d-hostfiles').hidden = true; closeHostFiles(); }
  function closeHostFiles() { $('d-hf').hidden = true; $('d-hostfiles').setAttribute('aria-expanded', 'false'); }
  function renderHostFiles() {
    const ul = $('d-hflist');
    ul.textContent = '';
    for (const f of hostFiles) {
      const li = document.createElement('li'), name = document.createElement('span');
      name.className = 'hfname';
      name.textContent = (f.dir ? '\u{1F4C1} ' : '') + f.name;
      const size = document.createElement('span'); size.className = 'hint';
      size.textContent = f.dir ? '' : SD.fmtSize(f.size);
      const b = document.createElement('button'); b.type = 'button';
      if (f.dir) { SD.say(b, 'd.x.show'); b.addEventListener('click', () => SD.openFiles && SD.openFiles(f.path)); }
      else {
        SD.say(b, 'd.hf.download'); SD.sayAttr(b, 'aria-label', 'd.hf.aria', {name: f.name});
        b.addEventListener('click', () => downloadHost([f]));
      }
      li.append(name, size, b);
      ul.appendChild(li);
    }
    $('d-hfall').hidden = hostFiles.filter(f => !f.dir).length < 2;
  }
  // downloadHost downloads files one after the other, each with its own
  // single-use ticket (files/download, as the Files tab).
  async function downloadHost(files) {
    const c = conn;
    SD.say($('d-hferr'), null);
    for (const f of files) {
      if (f.dir) continue;
      try {
        const t = await SD.ticket('dl');
        if (c !== conn) return;
        const a = document.createElement('a');
        a.href = SD.url('files/download', {t, c, path: f.path}).toString();
        a.download = '';
        document.body.appendChild(a); a.click(); a.remove();
        await new Promise(r => setTimeout(r, 300)); // browsers drop downloads started together
      } catch (er) {
        if (!sayRefusal((k, v) => SD.say($('d-hferr'), k, v), er)) SD.say($('d-hferr'), 'd.x.failed', {msg: SD.errVar(er)});
        return;
      }
    }
  }
  $('d-hostfiles').addEventListener('click', () => {
    const p = $('d-hf'), open = p.hidden;
    if (open) { renderHostFiles(); SD.say($('d-hferr'), null); }
    p.hidden = !open;
    $('d-hostfiles').setAttribute('aria-expanded', String(open));
  });
  $('d-hfall').addEventListener('click', () => downloadHost(hostFiles));
  $('d-hfclose').addEventListener('click', () => { closeHostFiles(); canvas.focus(); });
  $('d-hfdismiss').addEventListener('click', () => { forgetHostFiles(); canvas.focus(); });

  SD.tabs.desktop = {
    show(c) {
      conn = c;
      // Another host (or session) than the picture is of: none of it
      // shows, its own connecting starts on an empty stage.
      if (c !== shownConn) { wipe(); shownConn = c; }
      $('d-viewonly').checked = viewOnly; $('d-viewonly').disabled = false; layout(); open();
      if (SD.chat) SD.chat.show(c);
      if (SD.print) SD.print.show(c);
    },
    // ended: the host session of c is over (app.js): the host ended it
    // (host_disconnected) or it could not be re-established. The tab says
    // so, with Reconnect, rather than waiting for a desktop.
    ended(c, err) {
      gen++; close(false); conn = c; shownConn = c; wipe();
      ended = true; gone = true;
      if (err && err.code === 'host_disconnected') msg('d.hostended', null, true);
      else msg('d.lost', {err: (err && err.message) || {k: 'd.closed'}}, true);
    },
    // restarting: the host's computer is restarting (app.js, from the
    // session's state; elapsed is the seconds since it was asked): no
    // picture, a message that counts until the session is back.
    restarting(c, elapsed) {
      gen++; close(false); conn = c; shownConn = c; wipe();
      ended = true; gone = false; lost = false;
      showRestarting(elapsed);
    },
    hide() {
      gen++; close(true); hello = null; hostInput = false; lost = false; lockButtons(); viewBar(); restartButton();
      if (SD.chat) SD.chat.hide();
      if (SD.print) SD.print.hide();
      au.wanted = false; audioButtons(); // another host: its sound only if asked for
      const ds = $('d-display'); ds.textContent = ''; ds.hidden = true;
      $('d-paused').hidden = true;
      forgetHostFiles(); $('d-xfer').hidden = true; $('d-drop').hidden = true;
      if (pseudoOn()) pseudoFs(false);
      // Another host: its own picture, not zoomed.
      if (shown) { shown.close(); shown = null; }
      shownRegion = null; base = null;
      view.z = 1; view.x = 0; view.y = 0;
    },
  };
})();
