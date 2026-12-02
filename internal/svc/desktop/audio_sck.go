package desktop

import (
	"encoding/binary"
	"math"
	"sync"
	"time"
)

// The platform-independent part of the macOS system sound capture with
// ScreenCaptureKit (audio_sck_darwin.go), tested on every OS.
//
// SCK calls the host on its own dispatch thread with sample buffers of
// 48 kHz, 2-channel, 32-bit float sound, normally non-interleaved (one
// buffer per channel). sckAudioQueue turns each into a loopbackPacket of
// interleaved frames (loopbackOut) and holds them until runLoopback's next
// poll, so the rest is the loopback machinery that Windows uses: silence
// while nothing arrives, re-opening when the capture stops, ffmpeg encoding
// Opus.

// sckAudioMaxQueue is the most sound held for a reader that stopped
// polling; older packets are dropped and the next one is marked as a
// discontinuity.
const sckAudioMaxQueue = time.Second

// sckAudioQueue is the hand-over between SCK's thread and the feed.
type sckAudioQueue struct {
	mu      sync.Mutex
	pkts    []loopbackPacket
	queued  int // frames in pkts
	pos     uint64
	dropped bool
	err     error
}

// push queues one buffer: planes holds one slice per channel (planar) or
// a single slice of interleaved stereo frames. at is when it arrived, on
// the feed's clock.
func (q *sckAudioQueue) push(planes [][]float32, interleaved bool, at time.Duration) {
	var data []byte
	frames := 0
	switch {
	case interleaved && len(planes) == 1:
		frames = len(planes[0]) / 2
		data = appendF32LE(make([]byte, 0, frames*8), planes[0][:frames*2])
	case !interleaved && len(planes) == 2:
		frames = min(len(planes[0]), len(planes[1]))
		data = interleaveStereo(make([]byte, 0, frames*8), planes[0][:frames], planes[1][:frames])
	case !interleaved && len(planes) == 1:
		// Mono: the same sound on both sides.
		frames = len(planes[0])
		data = interleaveStereo(make([]byte, 0, frames*8), planes[0], planes[0])
	default:
		return
	}
	if frames == 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	p := loopbackPacket{data: data, frames: frames, pos: q.pos, discontinuity: q.dropped}
	// The packet's first frame was captured one buffer before it arrived.
	if d := durationOf(frames); at > d {
		p.at = at - d
	}
	q.pos += uint64(frames)
	q.dropped = false
	q.pkts = append(q.pkts, p)
	q.queued += frames
	for q.queued > framesIn(sckAudioMaxQueue) && len(q.pkts) > 1 {
		q.queued -= q.pkts[0].frames
		q.pkts = q.pkts[1:]
		q.pkts[0].discontinuity = true
	}
}

// fail records why the capture stopped; the next take returns it.
func (q *sckAudioQueue) fail(err error) {
	q.mu.Lock()
	if q.err == nil {
		q.err = err
	}
	q.mu.Unlock()
}

// take appends the queued packets to buf and empties the queue.
func (q *sckAudioQueue) take(buf []loopbackPacket) ([]loopbackPacket, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	buf = append(buf, q.pkts...)
	clear(q.pkts)
	q.pkts = q.pkts[:0]
	q.queued = 0
	return buf, q.err
}

// interleaveStereo appends left and right as interleaved f32le frames.
func interleaveStereo(b []byte, left, right []float32) []byte {
	for i := range left {
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(left[i]))
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(right[i]))
	}
	return b
}

func appendF32LE(b []byte, s []float32) []byte {
	for _, v := range s {
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(v))
	}
	return b
}

// sckAudioFormat is what the queue's packets hold (loopbackOut).
var sckAudioFormat = pcmFormat{rate: audioSampleRate, channels: 2, bits: 32, valid: 32, float: true, mask: speakerFL | speakerFR}
