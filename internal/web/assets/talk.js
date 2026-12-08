// talk.js: the microphone for Talk in the Desktop tab (desktop.js;
// docs/design/talk.md). It opens the microphone with echo cancellation and
// noise suppression, encodes it to Opus with WebCodecs' AudioEncoder (20 ms
// packets) and hands each packet over as a binary message: 'T' and the
// packet. The sound reaches the encoder through MediaStreamTrackProcessor
// where the browser has it (Chromium, Edge, WebView2), else through an
// AudioWorklet (talk_worklet.js). A browser without AudioEncoder for Opus
// cannot talk; unsupported() says why, and the page says so.
'use strict';
(function () {
  const base = document.currentScript ? document.currentScript.src : location.href;
  const workletURL = new URL('talk_worklet.js', base).href;
  const encoderConfig = (sampleRate, channels) => ({codec: 'opus', sampleRate, numberOfChannels: channels, bitrate: 32000,
    opus: {frameDuration: 20000, application: 'voip', signal: 'voice', complexity: 5}});

  // unsupported: '' when this page can talk, else why not: 'insecure' (no
  // microphone: a page that is not https or localhost), 'noencoder' (no
  // Opus encoder, or no way to read the microphone's samples).
  async function unsupported() {
    if (!window.isSecureContext || !navigator.mediaDevices || !navigator.mediaDevices.getUserMedia) return 'insecure';
    if (typeof AudioEncoder === 'undefined' || typeof AudioData === 'undefined') return 'noencoder';
    if (typeof MediaStreamTrackProcessor === 'undefined' && !(window.AudioContext && window.AudioWorkletNode)) return 'noencoder';
    try {
      const s = await AudioEncoder.isConfigSupported(encoderConfig(48000, 1));
      if (!s.supported) return 'noencoder';
    } catch (e) { return 'noencoder'; }
    return '';
  }

  // start opens the microphone and encodes it: each packet goes to
  // onPacket (a Uint8Array starting with 'T'), a failure to onFail. It
  // resolves once the first sound came, with {sampleRate, channels, stop};
  // stop() ends everything and stops the microphone's tracks (the
  // browser's recording indicator goes off).
  async function start(onPacket, onFail) {
    const stream = await navigator.mediaDevices.getUserMedia({audio: {echoCancellation: true, noiseSuppression: true, autoGainControl: true, channelCount: 1}});
    const track = stream.getAudioTracks()[0];
    let enc = null, closed = false, cleanup = null, firstDone = null;
    const first = new Promise((res, rej) => { firstDone = {res, rej}; });
    const fail = e => { if (closed) return; stop(); if (firstDone) { firstDone.rej(e); firstDone = null; } else onFail(e); };
    function stop() {
      if (closed) return;
      closed = true;
      for (const t of stream.getTracks()) t.stop();
      try { if (enc && enc.state !== 'closed') enc.close(); } catch (e) { /* closed */ }
      if (cleanup) try { cleanup(); } catch (e) { /* gone */ }
    }
    function encode(data) {
      if (closed) { data.close(); return; }
      try {
        if (!enc) {
          enc = new AudioEncoder({
            output: chunk => {
              if (closed) return;
              const b = new Uint8Array(1 + chunk.byteLength);
              b[0] = 84; // 'T'
              chunk.copyTo(b.subarray(1));
              onPacket(b);
            },
            error: e => fail(e),
          });
          enc.configure(encoderConfig(data.sampleRate, data.numberOfChannels));
          if (firstDone) { firstDone.res({sampleRate: data.sampleRate, channels: data.numberOfChannels, stop}); firstDone = null; }
        }
        enc.encode(data);
      } catch (e) {
        fail(e);
      } finally {
        data.close();
      }
    }
    track.addEventListener('ended', () => fail(new Error('the microphone went away')));
    if (typeof MediaStreamTrackProcessor !== 'undefined') {
      const reader = new MediaStreamTrackProcessor({track}).readable.getReader();
      cleanup = () => reader.cancel().catch(() => {});
      (async () => {
        for (;;) {
          let r;
          try { r = await reader.read(); } catch (e) { fail(e); return; }
          if (r.done) return;
          encode(r.value);
        }
      })();
    } else {
      const ctx = new AudioContext({latencyHint: 'interactive'});
      cleanup = () => ctx.close();
      try {
        await ctx.audioWorklet.addModule(workletURL);
        const src = ctx.createMediaStreamSource(stream);
        const node = new AudioWorkletNode(ctx, 'remohop-talk', {numberOfInputs: 1, numberOfOutputs: 0, channelCount: 1, channelCountMode: 'explicit'});
        let ts = 0;
        node.port.onmessage = ev => {
          const f = ev.data;
          encode(new AudioData({format: 'f32-planar', sampleRate: ctx.sampleRate, numberOfFrames: f.length, numberOfChannels: 1, timestamp: ts, data: f}));
          ts += Math.round(f.length * 1e6 / ctx.sampleRate);
        };
        src.connect(node);
        if (ctx.state === 'suspended') await ctx.resume();
      } catch (e) {
        stop();
        throw e;
      }
    }
    const timer = setTimeout(() => fail(new Error('no sound from the microphone')), 5000);
    try { return await first; } finally { clearTimeout(timer); }
  }

  window.RemoHopTalk = {unsupported, start};
})();
