package desktop

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"
	"time"
)

func f32At(b []byte, i int) float32 {
	return math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
}

func TestSCKAudioQueuePlanarStereo(t *testing.T) {
	var q sckAudioQueue
	left := []float32{0.1, 0.2, 0.3}
	right := []float32{-0.1, -0.2, -0.3}
	q.push([][]float32{left, right}, false, time.Second)
	pkts, err := q.take(nil)
	if err != nil || len(pkts) != 1 {
		t.Fatalf("take: %d packets, %v", len(pkts), err)
	}
	p := pkts[0]
	if p.frames != 3 || len(p.data) != 3*8 || p.pos != 0 || p.discontinuity {
		t.Fatalf("packet %+v", p)
	}
	for i := 0; i < 3; i++ {
		if f32At(p.data, 2*i) != left[i] || f32At(p.data, 2*i+1) != right[i] {
			t.Fatalf("frame %d = %v %v", i, f32At(p.data, 2*i), f32At(p.data, 2*i+1))
		}
	}
	// The first frame was captured one buffer before the packet arrived.
	if want := time.Second - durationOf(3); p.at != want {
		t.Fatalf("at = %v, want %v", p.at, want)
	}
	// The copy does not alias SCK's memory.
	left[0] = 9
	if f32At(p.data, 0) == 9 {
		t.Fatal("the packet aliases the sample buffer")
	}
	if pkts, _ := q.take(nil); len(pkts) != 0 {
		t.Fatalf("the queue kept %d packets after take", len(pkts))
	}
}

func TestSCKAudioQueueInterleavedAndMono(t *testing.T) {
	var q sckAudioQueue
	q.push([][]float32{{0.5, -0.5, 0.25, -0.25}}, true, time.Second)
	q.push([][]float32{{0.7, 0.8}}, false, 2*time.Second)
	pkts, _ := q.take(nil)
	if len(pkts) != 2 {
		t.Fatalf("%d packets", len(pkts))
	}
	if a := pkts[0]; a.frames != 2 || f32At(a.data, 0) != 0.5 || f32At(a.data, 1) != -0.5 || f32At(a.data, 3) != -0.25 {
		t.Fatalf("interleaved packet %+v", a)
	}
	b := pkts[1]
	if b.frames != 2 || b.pos != 2 || f32At(b.data, 0) != 0.7 || f32At(b.data, 1) != 0.7 || f32At(b.data, 2) != 0.8 || f32At(b.data, 3) != 0.8 {
		t.Fatalf("mono packet %+v", b)
	}
	// Three planes, or nothing at all: ignored.
	q.push([][]float32{{1}, {1}, {1}}, false, 3*time.Second)
	q.push([][]float32{{}, {}}, false, 3*time.Second)
	if pkts, _ := q.take(nil); len(pkts) != 0 {
		t.Fatalf("%d packets from unusable buffers", len(pkts))
	}
}

func TestSCKAudioQueueCapsAStalledReader(t *testing.T) {
	var q sckAudioQueue
	buf := make([]float32, 960)
	// 3 s of 20 ms buffers, nobody reading.
	for i := 0; i < 150; i++ {
		q.push([][]float32{buf, buf}, false, time.Duration(i+1)*20*time.Millisecond)
	}
	pkts, _ := q.take(nil)
	frames := 0
	for _, p := range pkts {
		frames += p.frames
	}
	if frames > framesIn(sckAudioMaxQueue) || frames < framesIn(sckAudioMaxQueue)-960 {
		t.Fatalf("kept %d frames, want about %d", frames, framesIn(sckAudioMaxQueue))
	}
	if !pkts[0].discontinuity {
		t.Fatal("the first packet after the dropped ones is not marked")
	}
	if pkts[len(pkts)-1].pos != 149*960 {
		t.Fatalf("last packet at %d, want the newest", pkts[len(pkts)-1].pos)
	}
	// The next packet continues normally.
	q.push([][]float32{buf, buf}, false, 4*time.Second)
	if pkts, _ := q.take(nil); len(pkts) != 1 || pkts[0].discontinuity || pkts[0].pos != 150*960 {
		t.Fatalf("after the drop: %+v", pkts)
	}
}

func TestSCKAudioQueueError(t *testing.T) {
	var q sckAudioQueue
	q.push([][]float32{{0.1}, {0.1}}, false, time.Second)
	q.fail(errors.New("display gone"))
	q.fail(errors.New("second"))
	pkts, err := q.take(nil)
	if len(pkts) != 1 || err == nil || err.Error() != "display gone" {
		t.Fatalf("take: %d packets, %v", len(pkts), err)
	}
}

// The queue's packets through the loopback timeline: continuous packets
// are written back to back, a pause is filled with silence.
func TestSCKAudioThroughTheTimeline(t *testing.T) {
	var q sckAudioQueue
	var tl loopbackTimeline
	conv := newPCMConverter(sckAudioFormat)
	buf := make([]float32, 960)
	for i := range buf {
		buf[i] = 0.5
	}
	at := time.Second
	q.push([][]float32{buf, buf}, false, at)
	at += 20 * time.Millisecond
	q.push([][]float32{buf, buf}, false, at)
	pkts, _ := q.take(nil)
	var out, samples []float32
	for _, p := range pkts {
		samples = conv.convert(samples[:0], p.data, p.frames)
		out = tl.add(out, p, samples)
	}
	if len(out) != 2*960*2 {
		t.Fatalf("%d samples, want %d", len(out), 2*960*2)
	}
	for i, v := range out {
		if v != 0.5 {
			t.Fatalf("sample %d = %v", i, v)
		}
	}
	// A 200 ms pause: runLoopback fills silence up to loopbackLag behind
	// the clock while nothing comes, then the next packet goes where it
	// belongs in time.
	out = out[:0]
	at += 200 * time.Millisecond
	out = tl.fill(out, at-durationOf(960)+loopbackLag/2)
	q.push([][]float32{buf, buf}, false, at)
	pkts, _ = q.take(nil)
	for _, p := range pkts {
		samples = conv.convert(samples[:0], p.data, p.frames)
		out = tl.add(out, p, samples)
	}
	silence := len(out)/2 - 960
	if silence < framesIn(170*time.Millisecond) || silence > framesIn(190*time.Millisecond) {
		t.Fatalf("%d frames of silence before the packet after a 180 ms gap", silence)
	}
}
