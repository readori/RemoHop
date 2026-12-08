// talk_worklet.js: the AudioWorklet that hands the microphone's samples to
// talk.js where the browser has no MediaStreamTrackProcessor (Firefox,
// Safari). It collects the 128-sample blocks of the audio thread into
// blocks of 512 (about 10 ms) and posts them, mono.
'use strict';
class RemoHopTalk extends AudioWorkletProcessor {
  constructor() {
    super();
    this.buf = new Float32Array(512);
    this.n = 0;
  }
  process(inputs) {
    const ch = inputs[0] && inputs[0][0];
    if (!ch) return true;
    let i = 0;
    while (i < ch.length) {
      const k = Math.min(ch.length - i, this.buf.length - this.n);
      this.buf.set(ch.subarray(i, i + k), this.n);
      this.n += k; i += k;
      if (this.n === this.buf.length) {
        this.port.postMessage(this.buf, [this.buf.buffer]);
        this.buf = new Float32Array(512);
        this.n = 0;
      }
    }
    return true;
  }
}
registerProcessor('remohop-talk', RemoHopTalk);
