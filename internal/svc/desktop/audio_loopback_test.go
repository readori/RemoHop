package desktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer/peertest"
)

func TestParseWaveFormat(t *testing.T) {
	// The usual shared-mode mix format: 48 kHz stereo float, extensible.
	ext := pcmFormat{rate: 48000, channels: 2, bits: 32, valid: 32, float: true, mask: 3}.waveFormatExtensible()
	f, err := parseWaveFormat(ext)
	if err != nil || f != (pcmFormat{rate: 48000, channels: 2, bits: 32, valid: 32, float: true, mask: 3}) {
		t.Fatalf("extensible float: %+v %v", f, err)
	}
	// 24-bit samples in 32-bit containers, 5.1.
	in := pcmFormat{rate: 44100, channels: 6, bits: 32, valid: 24, mask: 0x3F}
	if f, err := parseWaveFormat(in.waveFormatExtensible()); err != nil || f != in {
		t.Fatalf("24 in 32: %+v %v", f, err)
	}
	// A plain WAVEFORMATEX with 16-bit PCM.
	plain := make([]byte, 18)
	binary.LittleEndian.PutUint16(plain[0:], waveFormatPCM)
	binary.LittleEndian.PutUint16(plain[2:], 2)
	binary.LittleEndian.PutUint32(plain[4:], 44100)
	binary.LittleEndian.PutUint16(plain[14:], 16)
	if f, err := parseWaveFormat(plain); err != nil || f.rate != 44100 || f.bits != 16 || f.float || f.frameBytes() != 4 {
		t.Fatalf("pcm16: %+v %v", f, err)
	}
	// Formats the converter cannot read are refused.
	bad := []pcmFormat{
		{rate: 48000, channels: 2, bits: 8, valid: 8},
		{rate: 48000, channels: 2, bits: 16, valid: 16, float: true},
		{rate: 48000, channels: 0, bits: 16, valid: 16},
		{rate: 100, channels: 2, bits: 16, valid: 16},
	}
	for _, b := range bad {
		if _, err := parseWaveFormat(b.waveFormatExtensible()); err == nil {
			t.Errorf("accepted %+v", b)
		}
	}
	odd := append([]byte{}, ext...)
	odd[24] = 9 // an unknown sub-format
	if _, err := parseWaveFormat(odd); err == nil {
		t.Error("accepted an unknown sub-format")
	}
	if _, err := parseWaveFormat(ext[:10]); err == nil {
		t.Error("accepted a short format")
	}
}

func TestDownmix(t *testing.T) {
	l, r := downmix(pcmFormat{channels: 6, mask: 0x3F}) // FL FR FC LFE BL BR
	wantL := []float32{1, 0, 0.70710677, 0, 0.70710677, 0}
	wantR := []float32{0, 1, 0.70710677, 0, 0, 0.70710677}
	for i := range wantL {
		if l[i] != wantL[i] || r[i] != wantR[i] {
			t.Fatalf("5.1: left %v right %v", l, r)
		}
	}
	if l, r := downmix(pcmFormat{channels: 1}); l[0] != 1 || r[0] != 1 {
		t.Fatalf("mono: %v %v", l, r)
	}
	// A mask that does not match the channel count: the usual layout.
	if l, r := downmix(pcmFormat{channels: 2, mask: 0x7}); l[0] != 1 || r[1] != 1 || l[1] != 0 {
		t.Fatalf("stereo with a wrong mask: %v %v", l, r)
	}
	// An unknown layout: first two channels.
	if l, r := downmix(pcmFormat{channels: 7}); l[0] != 1 || r[1] != 1 || l[2] != 0 || r[2] != 0 {
		t.Fatalf("7 channels: %v %v", l, r)
	}
}

// pcmBytes encodes frames of float samples (one slice per frame) in f.
func pcmBytes(f pcmFormat, frames [][]float64) []byte {
	var b []byte
	le := binary.LittleEndian
	for _, fr := range frames {
		for _, v := range fr {
			switch {
			case f.float && f.bits == 32:
				b = le.AppendUint32(b, math.Float32bits(float32(v)))
			case f.float:
				b = le.AppendUint64(b, math.Float64bits(v))
			case f.bits == 16:
				b = le.AppendUint16(b, uint16(int16(v*32767)))
			case f.bits == 24:
				x := uint32(int32(v * 8388607))
				b = append(b, byte(x), byte(x>>8), byte(x>>16))
			default:
				b = le.AppendUint32(b, uint32(int32(v*2147483647)))
			}
		}
	}
	return b
}

func TestPCMConverter(t *testing.T) {
	frames := [][]float64{{0.5, -0.5}, {0.25, 1}, {-1, 0}}
	for _, f := range []pcmFormat{
		{rate: 48000, channels: 2, bits: 16, valid: 16},
		{rate: 48000, channels: 2, bits: 24, valid: 24},
		{rate: 48000, channels: 2, bits: 32, valid: 32},
		{rate: 48000, channels: 2, bits: 32, valid: 32, float: true},
		{rate: 48000, channels: 2, bits: 64, valid: 64, float: true},
	} {
		got := newPCMConverter(f).convert(nil, pcmBytes(f, frames), 3)
		if len(got) != 6 {
			t.Fatalf("%v: %d samples", f, len(got))
		}
		for i, fr := range frames {
			for ch := 0; ch < 2; ch++ {
				if d := math.Abs(float64(got[i*2+ch]) - fr[ch]); d > 1e-4 {
					t.Fatalf("%v: frame %d channel %d: got %v want %v", f, i, ch, got[i*2+ch], fr[ch])
				}
			}
		}
	}
	// 5.1 float: centre into both sides, LFE left out, clipped at 1.
	f := pcmFormat{rate: 48000, channels: 6, bits: 32, valid: 32, float: true, mask: 0x3F}
	got := newPCMConverter(f).convert(nil, pcmBytes(f, [][]float64{{0.1, 0.2, 0.4, 0.9, 0, 0}, {1, 0, 1, 0, 1, 0}}), 2)
	if math.Abs(float64(got[0])-(0.1+0.4*0.70710677)) > 1e-5 || math.Abs(float64(got[1])-(0.2+0.4*0.70710677)) > 1e-5 || got[2] != 1 || got[3] < 0.7 {
		t.Fatalf("5.1 downmix: %v", got)
	}
	// Silence: nil data gives zeros of the right length.
	if got := newPCMConverter(f).convert(nil, nil, 4); len(got) != 8 || got[3] != 0 {
		t.Fatalf("silence: %v", got)
	}
	// Short data is not read past its end.
	if got := newPCMConverter(f).convert(nil, make([]byte, 30), 4); len(got) != 2 {
		t.Fatalf("short data: %d samples", len(got))
	}
}

// sine makes n stereo frames of a tone at rate, starting at frame start.
func sine(freq float64, rate, start, n int, amp float64) [][]float64 {
	out := make([][]float64, n)
	for i := range out {
		v := amp * math.Sin(2*math.Pi*freq*float64(start+i)/float64(rate))
		out[i] = []float64{v, v}
	}
	return out
}

// left takes the left channel of interleaved stereo.
func left(s []float32) []float32 {
	out := make([]float32, len(s)/2)
	for i := range out {
		out[i] = s[2*i]
	}
	return out
}

func TestResampler(t *testing.T) {
	f := pcmFormat{rate: 44100, channels: 2, bits: 16, valid: 16}
	c := newPCMConverter(f)
	var out []float32
	// One second in 10 ms packets.
	for p := 0; p < 100; p++ {
		out = c.convert(out, pcmBytes(f, sine(1000, 44100, p*441, 441, 0.5)), 441)
	}
	if n := len(out) / 2; n < 47990 || n > 48010 {
		t.Fatalf("44.1 kHz -> 48 kHz gave %d frames for a second", n)
	}
	tone, rms := toneLevel(left(out), 1000)
	if tone < 0.45 || tone < 0.95*rms*math.Sqrt2 {
		t.Fatalf("resampled tone: amplitude %.3f, rms %.3f", tone, rms)
	}
	// Down as well: 96 kHz.
	f = pcmFormat{rate: 96000, channels: 2, bits: 32, valid: 32, float: true}
	c = newPCMConverter(f)
	out = out[:0]
	for p := 0; p < 50; p++ {
		out = c.convert(out, pcmBytes(f, sine(1000, 96000, p*1920, 1920, 0.5)), 1920)
	}
	if n := len(out) / 2; n < 47990 || n > 48010 {
		t.Fatalf("96 kHz -> 48 kHz gave %d frames for a second", n)
	}
}

// frames converts a stereo sample count.
func stereoFrames(s []float32) int { return len(s) / 2 }

func TestLoopbackTimeline(t *testing.T) {
	ms := time.Millisecond
	var tl loopbackTimeline
	pkt := func(pos uint64, at time.Duration, n int) (loopbackPacket, []float32) {
		s := make([]float32, n*2)
		for i := range s {
			s[i] = 0.5
		}
		return loopbackPacket{frames: n, pos: pos, at: at}, s
	}
	base := 10 * time.Second
	// Contiguous packets go straight through, whatever their timestamps'
	// jitter.
	var out []float32
	for i := 0; i < 10; i++ {
		p, s := pkt(uint64(i*480), base+time.Duration(i)*10*ms+time.Duration(i%3)*ms, 480)
		out = tl.add(out, p, s)
	}
	if stereoFrames(out) != 4800 {
		t.Fatalf("contiguous: %d frames, want 4800", stereoFrames(out))
	}
	// Then nothing plays: fill writes silence up to loopbackLag before
	// the clock, at its pace.
	out = out[:0]
	now := base + 100*ms
	for i := 0; i < 50; i++ {
		now += 10 * ms
		out = tl.fill(out, now)
	}
	if got, want := stereoFrames(out), framesIn(now-loopbackLag-(base+100*ms)); got < want-1 || got > want+1 {
		t.Fatalf("silence: %d frames, want %d", got, want)
	}
	for _, v := range out {
		if v != 0 {
			t.Fatal("silence is not silent")
		}
	}
	// Sound starts again 30 ms after where the silence ends: the gap is
	// filled, then the packet follows.
	out = out[:0]
	p, s := pkt(99999, tl.end+30*ms, 480)
	out = tl.add(out, p, s)
	if stereoFrames(out) != framesIn(30*ms)+480 || out[0] != 0 || out[len(out)-1] != 0.5 {
		t.Fatalf("after a pause: %d frames", stereoFrames(out))
	}
	// A packet that overlaps silence already written loses that part.
	now = tl.end + loopbackLag + 50*ms
	out = tl.fill(out[:0], now)
	filled := stereoFrames(out)
	p, s = pkt(0, tl.end-20*ms, 1440)
	out = tl.add(out, p, s)
	if filled != framesIn(50*ms) || stereoFrames(out)-filled != 1440-framesIn(20*ms) {
		t.Fatalf("overlap: %d silence, then %d frames", filled, stereoFrames(out)-filled)
	}
	// A long stall (the writer was stuck) skips instead of writing seconds
	// of old silence.
	end := tl.end
	if out = tl.fill(out[:0], end+loopbackLag+5*time.Second); len(out) != 0 || tl.end != end+5*time.Second {
		t.Fatalf("stall: %d frames written, end moved %v", stereoFrames(out), tl.end-end)
	}
	// A packet with no timestamp is appended.
	p, s = pkt(5, 0, 100)
	if out = tl.add(out[:0], p, s); stereoFrames(out) != 100 {
		t.Fatalf("no timestamp: %d frames", stereoFrames(out))
	}
}

// fakeLoopback is a capture device on a fake clock: it delivers 10 ms
// packets of a tone while playing says so, and nothing otherwise, like
// WASAPI loopback.
type fakeLoopback struct {
	f       pcmFormat
	clock   *fakeClock
	next    time.Duration // capture time of the next packet
	pos     uint64
	playing func(time.Duration) bool
	failAt  time.Duration // read fails once the clock passes this
	swapAt  time.Duration // changed reports true once the clock passes this
	failErr error         // what read returns at failAt (default: invalidated)
	closed  bool
}

func (d *fakeLoopback) name() string      { return "fake" }
func (d *fakeLoopback) format() pcmFormat { return d.f }
func (d *fakeLoopback) changed() bool     { return d.swapAt != 0 && d.clock.t >= d.swapAt }
func (d *fakeLoopback) close()            { d.closed = true }

func (d *fakeLoopback) read(buf []loopbackPacket) ([]loopbackPacket, error) {
	if d.failAt != 0 && d.clock.t >= d.failAt {
		if d.failErr != nil {
			return buf, d.failErr
		}
		return buf, errors.New("device invalidated")
	}
	period := 10 * time.Millisecond
	n := d.f.rate / 100
	// Packets reach the reader 3 ms after their last frame was captured.
	for d.next+period+3*time.Millisecond <= d.clock.t {
		if d.playing(d.next) {
			frames := sine(440, d.f.rate, int(d.pos), n, 0.5)
			for i, fr := range frames {
				frames[i] = make([]float64, d.f.channels)
				copy(frames[i], fr)
			}
			buf = append(buf, loopbackPacket{data: pcmBytes(d.f, frames), frames: n, pos: d.pos, at: d.next})
		}
		d.pos += uint64(n)
		d.next += period
	}
	return buf, nil
}

type fakeClock struct {
	t   time.Duration
	end time.Duration
	// cancel ends the run when the clock reaches end.
	cancel context.CancelFunc
}

func (c *fakeClock) now() time.Duration { return c.t }
func (c *fakeClock) sleep(_ context.Context, d time.Duration) {
	c.t += d
	if c.t >= c.end {
		c.cancel()
	}
}

// runFake runs runLoopback on a fake clock for d and returns the samples
// written, decoded, with the left channel only.
func runFake(t *testing.T, d time.Duration, open func(*fakeClock) func() (loopbackDevice, error)) ([]float32, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &fakeClock{t: 100 * time.Second, cancel: cancel}
	c.end = c.t + d
	var w bytes.Buffer
	err := runLoopback(ctx, loopbackEnv{open: open(c), now: c.now, sleep: c.sleep}, &w)
	b := w.Bytes()
	s := make([]float32, len(b)/4)
	for i := range s {
		s[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return left(s), err
}

func TestRunLoopback(t *testing.T) {
	sec := time.Second
	f := pcmFormat{rate: 48000, channels: 2, bits: 32, valid: 32, float: true, mask: 3}

	// Sound for a second, a second of nothing (no packets at all), then
	// sound again: the output is continuous, at the clock's pace, with
	// silence in the middle.
	start := 100 * sec
	pcm, err := runFake(t, 3*sec, func(c *fakeClock) func() (loopbackDevice, error) {
		return func() (loopbackDevice, error) {
			return &fakeLoopback{f: f, clock: c, next: c.t, playing: func(at time.Duration) bool {
				return at-start < sec || at-start >= 2*sec
			}}, nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(pcm); n < 48000*29/10-200 || n > 48000*3 {
		t.Fatalf("3 s of capture wrote %d frames", n)
	}
	seg := func(from, to float64) []float32 { return pcm[int(from*48000):int(to*48000)] }
	if tone, _ := toneLevel(seg(0.1, 0.9), 440); tone < 0.45 {
		t.Fatalf("first second: tone %.3f", tone)
	}
	if _, rms := toneLevel(seg(1.05, 1.9), 440); rms != 0 {
		t.Fatalf("pause: rms %.3f", rms)
	}
	// The tone resumes where it belongs in time: 2 s after the start, so
	// sound and picture stay together.
	if tone, _ := toneLevel(seg(2.05, 2.8), 440); tone < 0.45 {
		t.Fatalf("after the pause: tone %.3f", tone)
	}
	for i := int(1.9 * 48000); i < len(pcm); i++ {
		if pcm[i] != 0 {
			if at := float64(i) / 48000; at < 1.99 || at > 2.01 {
				t.Fatalf("sound resumed at %.3f s of output, want 2 s", at)
			}
			break
		}
	}

	// A 44.1 kHz 16-bit 5.1 device: converted and resampled.
	f51 := pcmFormat{rate: 44100, channels: 6, bits: 16, valid: 16, mask: 0x3F}
	pcm, err = runFake(t, 2*sec, func(c *fakeClock) func() (loopbackDevice, error) {
		return func() (loopbackDevice, error) {
			return &fakeLoopback{f: f51, clock: c, next: c.t, playing: func(time.Duration) bool { return true }}, nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	// The fake plays the tone on front left and right only.
	if tone, rms := toneLevel(pcm[4800:len(pcm)-4800], 440); tone < 0.45 || tone < 0.95*rms*math.Sqrt2 {
		t.Fatalf("5.1 at 44.1 kHz: tone %.3f rms %.3f", tone, rms)
	}

	// The device goes away after a second and comes back on the second
	// try: silence meanwhile, then sound, and the stream never stops.
	opens := 0
	pcm, err = runFake(t, 4*sec, func(c *fakeClock) func() (loopbackDevice, error) {
		return func() (loopbackDevice, error) {
			opens++
			switch opens {
			case 1:
				return &fakeLoopback{f: f, clock: c, next: c.t, failAt: c.t + sec, playing: func(time.Duration) bool { return true }}, nil
			case 2:
				return nil, errors.New("no default output")
			}
			return &fakeLoopback{f: f, clock: c, next: c.t, playing: func(time.Duration) bool { return true }}, nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if opens != 3 {
		t.Fatalf("opened %d times, want 3", opens)
	}
	if n := len(pcm); n < 48000*39/10-200 || n > 48000*4 {
		t.Fatalf("4 s with a lost device wrote %d frames", n)
	}
	if tone, _ := toneLevel(pcm[len(pcm)-48000:], 440); tone < 0.45 {
		t.Fatalf("after re-opening: tone %.3f", tone)
	}

	// The default output changes: the device is closed and the new
	// default opened.
	var first *fakeLoopback
	opens = 0
	_, err = runFake(t, 3*sec, func(c *fakeClock) func() (loopbackDevice, error) {
		return func() (loopbackDevice, error) {
			opens++
			d := &fakeLoopback{f: f, clock: c, next: c.t, playing: func(time.Duration) bool { return true }}
			if opens == 1 {
				d.swapAt = c.t + 1500*time.Millisecond
				first = d
			}
			return d, nil
		}
	})
	if err != nil || opens != 2 || !first.closed {
		t.Fatalf("default output change: %d opens, closed %v, %v", opens, first.closed, err)
	}

	// The first open fails for good: the error comes back at once, so
	// that the next source can be tried.
	_, err = runFake(t, sec, func(c *fakeClock) func() (loopbackDevice, error) {
		return func() (loopbackDevice, error) { return nil, errors.New("no output device") }
	})
	if err == nil || err.Error() != "no output device" {
		t.Fatalf("failed open: %v", err)
	}

	// An application holds the device in exclusive mode at first: the
	// capture starts with silence and picks the device up once it is free.
	opens = 0
	pcm, err = runFake(t, 3*sec, func(c *fakeClock) func() (loopbackDevice, error) {
		return func() (loopbackDevice, error) {
			opens++
			if c.t < 101*sec {
				return nil, transientError{errors.New("device in use")}
			}
			return &fakeLoopback{f: f, clock: c, next: c.t, playing: func(time.Duration) bool { return true }}, nil
		}
	})
	if err != nil || opens < 3 {
		t.Fatalf("exclusive at first: %d opens, %v", opens, err)
	}
	if tone, _ := toneLevel(pcm[len(pcm)-48000:], 440); tone < 0.45 || pcm[0] != 0 {
		t.Fatalf("exclusive at first: tone %.3f later", tone)
	}
}

// A device that turns out unusable (the ScreenCaptureKit sound in a format
// nothing here reads) ends the feed with its reason, instead of being
// reopened in a loop; so does an open that says so.
func TestRunLoopbackUnusableDevice(t *testing.T) {
	bad := unusableDeviceError{errors.New("unexpected format")}
	opens := 0
	_, err := runFake(t, 5*time.Second, func(c *fakeClock) func() (loopbackDevice, error) {
		return func() (loopbackDevice, error) {
			opens++
			return &fakeLoopback{f: loopbackOut, clock: c, next: c.t, failAt: c.t + time.Second, failErr: bad,
				playing: func(time.Duration) bool { return true }}, nil
		}
	})
	if !errors.Is(err, bad) || opens != 1 {
		t.Fatalf("read: %v after %d opens", err, opens)
	}
	opens = 0
	_, err = runFake(t, 5*time.Second, func(c *fakeClock) func() (loopbackDevice, error) {
		return func() (loopbackDevice, error) {
			opens++
			if opens > 1 {
				return nil, bad
			}
			return &fakeLoopback{f: loopbackOut, clock: c, next: c.t, failAt: c.t + time.Second,
				playing: func(time.Duration) bool { return true }}, nil
		}
	})
	if !errors.Is(err, bad) || opens != 2 {
		t.Fatalf("reopen: %v after %d opens", err, opens)
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestRunLoopbackWriteError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &fakeClock{t: time.Second, end: 10 * time.Second, cancel: cancel}
	err := runLoopback(ctx, loopbackEnv{
		open: func() (loopbackDevice, error) {
			return &fakeLoopback{f: loopbackOut, clock: c, next: c.t, playing: func(time.Duration) bool { return true }}, nil
		},
		now: c.now, sleep: c.sleep,
	}, failWriter{})
	if !errors.Is(err, errFeedOutput) {
		t.Fatalf("write error: %v", err)
	}
}

// realLoopbackSource makes the host capture from runLoopback with the
// device open makes, on the real clock.
func realLoopbackSource(t *testing.T, open func(*fakeClock) func() (loopbackDevice, error)) {
	t.Helper()
	syntheticAudio(t) // skips without ffmpeg and libopus
	t0 := time.Now()
	since := func() time.Duration { return time.Since(t0) + time.Second }
	old := setAudioSources(func(context.Context, string) ([]audioSource, string) {
		return []audioSource{{desc: "fake loopback", args: loopbackInputArgs(), feed: func(ctx context.Context, w io.Writer) error {
			c := &fakeClock{}
			env := loopbackEnv{open: func() (loopbackDevice, error) {
				c.t = since()
				return open(c)()
			}, now: func() time.Duration { c.t = since(); return c.t }, sleep: sleepCtx}
			return runLoopback(ctx, env, w)
		}}}, ""
	})
	t.Cleanup(func() { setAudioSources(old) })
}

// The whole host pipeline with a loopback feed: the fake device plays a
// tone for a second, nothing for a second (no packets, as WASAPI does),
// then the tone again; the client receives an unbroken packet stream that
// decodes to tone, silence, tone.
func TestAudioSessionLoopbackFeed(t *testing.T) {
	var start time.Duration
	realLoopbackSource(t, func(c *fakeClock) func() (loopbackDevice, error) {
		return func() (loopbackDevice, error) {
			start = c.t
			f := pcmFormat{rate: 44100, channels: 2, bits: 32, valid: 32, float: true, mask: 3}
			return &fakeLoopback{f: f, clock: c, next: c.t, playing: func(at time.Duration) bool {
				d := at - start
				return d < time.Second || d >= 2*time.Second
			}}, nil
		}
	})
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a, err := OpenAudio(ctx, client, AudioOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if h := a.Hello(); h.Source != "fake loopback" {
		t.Fatalf("hello %+v", h)
	}
	var packets [][]byte
	var first, last AudioPacket
	for len(packets) < 150 {
		p, err := a.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(packets) == 0 {
			first = p
		} else if p.Seq != last.Seq+1 {
			t.Fatalf("sequence jumped from %d to %d", last.Seq, p.Seq)
		}
		packets = append(packets, p.Data)
		last = p
	}
	if span := last.Capture.Sub(first.Capture); span < 2800*time.Millisecond || span > 3200*time.Millisecond {
		t.Fatalf("capture times span %v for 3 s of audio", span)
	}
	pcm := decodePCM(t, oggOpus(packets, 20))
	// Find where the tone starts (the stream begins with a little silence).
	on := -1
	for i, v := range pcm {
		if math.Abs(float64(v)) > 0.1 {
			on = i
			break
		}
	}
	if on < 0 || on > 48000/2 {
		t.Fatalf("the tone starts at sample %d", on)
	}
	seg := func(from, to float64) []float32 { return pcm[on+int(from*48000) : on+int(to*48000)] }
	if tone, _ := toneLevel(seg(0.1, 0.9), 440); tone < 0.3 {
		t.Fatalf("first second: tone %.3f", tone)
	}
	if _, rms := toneLevel(seg(1.1, 1.9), 440); rms > 0.01 {
		t.Fatalf("pause: rms %.3f", rms)
	}
	if len(pcm) > on+int(2.6*48000) {
		if tone, _ := toneLevel(seg(2.1, 2.5), 440); tone < 0.3 {
			t.Fatalf("after the pause: tone %.3f", tone)
		}
	}
}

// A feed whose device cannot be opened fails the source with the device's
// reason, not ffmpeg's.
func TestAudioFeedFailure(t *testing.T) {
	realLoopbackSource(t, func(*fakeClock) func() (loopbackDevice, error) {
		return func() (loopbackDevice, error) { return nil, errors.New("no active audio output device") }
	})
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := OpenAudio(ctx, client, AudioOptions{})
	if err == nil || !strings.Contains(err.Error(), "no active audio output device") {
		t.Fatalf("feed failure: %v", err)
	}
}
