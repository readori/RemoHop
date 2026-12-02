package desktop

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/bits"
	"time"
)

// Loopback capture, the platform-independent part.
//
// On Windows the host records the default output itself, with WASAPI
// loopback (audio_wasapi_windows.go), and pipes raw sound into ffmpeg's
// standard input; ffmpeg then encodes Opus exactly as it does for the other
// sources. This file holds everything that does not need Windows, so that
// it is tested on every platform:
//
//   - pcmFormat and parseWaveFormat read the device's mix format (a
//     WAVEFORMATEX or WAVEFORMATEXTENSIBLE);
//   - pcmConverter turns what the device delivers (any channel count, 16,
//     24 or 32-bit integers or 32/64-bit floats, any rate) into what ffmpeg
//     is told to expect: 48 kHz stereo 32-bit float;
//   - loopbackTimeline keeps that stream continuous: loopback delivers no
//     packets at all while nothing plays, so it writes silence at the pace
//     of the clock, and places the first packet after a pause where it
//     belongs in time;
//   - runLoopback opens the device, re-opens it when it goes away (the
//     default output switched, headphones plugged in or out, an app took
//     the device in exclusive mode) and keeps writing silence meanwhile.

// pcmFormat describes interleaved PCM frames.
type pcmFormat struct {
	rate     int
	channels int
	// bits is the container size of one sample; valid is how many of
	// them carry the sample (24 in a 32-bit container, for example).
	bits  int
	valid int
	float bool
	// mask is the WAVEFORMATEXTENSIBLE channel mask, 0 when unknown.
	mask uint32
}

func (f pcmFormat) frameBytes() int { return f.channels * f.bits / 8 }

func (f pcmFormat) String() string {
	kind := "int"
	if f.float {
		kind = "float"
	}
	return fmt.Sprintf("%d Hz, %d channels, %d-bit %s", f.rate, f.channels, f.bits, kind)
}

// Wave format tags and the WAVEFORMATEXTENSIBLE sub-formats.
const (
	waveFormatPCM        = 1
	waveFormatIEEEFloat  = 3
	waveFormatExtensible = 0xFFFE
)

var (
	// KSDATAFORMAT_SUBTYPE_PCM and _IEEE_FLOAT, as they lie in memory:
	// {0000000X-0000-0010-8000-00aa00389b71}.
	subtypePCM   = [16]byte{1, 0, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71}
	subtypeFloat = [16]byte{3, 0, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71}
)

// parseWaveFormat reads a WAVEFORMATEX, or a WAVEFORMATEXTENSIBLE, from
// its bytes, and checks that the converter can read it.
func parseWaveFormat(b []byte) (pcmFormat, error) {
	if len(b) < 16 {
		return pcmFormat{}, errors.New("wave format too short")
	}
	le := binary.LittleEndian
	tag := le.Uint16(b[0:])
	f := pcmFormat{
		channels: int(le.Uint16(b[2:])),
		rate:     int(le.Uint32(b[4:])),
		bits:     int(le.Uint16(b[14:])),
	}
	f.valid = f.bits
	switch tag {
	case waveFormatPCM:
	case waveFormatIEEEFloat:
		f.float = true
	case waveFormatExtensible:
		if len(b) < 40 || le.Uint16(b[16:]) < 22 {
			return pcmFormat{}, errors.New("extensible wave format too short")
		}
		if v := int(le.Uint16(b[18:])); v > 0 && v <= f.bits {
			f.valid = v
		}
		f.mask = le.Uint32(b[20:])
		var sub [16]byte
		copy(sub[:], b[24:40])
		switch sub {
		case subtypePCM:
		case subtypeFloat:
			f.float = true
		default:
			return pcmFormat{}, fmt.Errorf("unsupported wave sub-format %x", sub)
		}
	default:
		return pcmFormat{}, fmt.Errorf("unsupported wave format tag %#x", tag)
	}
	if f.channels < 1 || f.channels > 32 {
		return pcmFormat{}, fmt.Errorf("unsupported channel count %d", f.channels)
	}
	if f.rate < 8000 || f.rate > 768000 {
		return pcmFormat{}, fmt.Errorf("unsupported sample rate %d", f.rate)
	}
	ok := false
	if f.float {
		ok = f.bits == 32 || f.bits == 64
	} else {
		ok = f.bits == 16 || f.bits == 24 || f.bits == 32
	}
	if !ok {
		return pcmFormat{}, fmt.Errorf("unsupported sample format: %s", f)
	}
	return f, nil
}

// waveFormatExtensible encodes f as a WAVEFORMATEXTENSIBLE, the form
// IAudioClient.Initialize takes.
func (f pcmFormat) waveFormatExtensible() []byte {
	b := make([]byte, 40)
	le := binary.LittleEndian
	le.PutUint16(b[0:], waveFormatExtensible)
	le.PutUint16(b[2:], uint16(f.channels))
	le.PutUint32(b[4:], uint32(f.rate))
	le.PutUint32(b[8:], uint32(f.rate*f.frameBytes()))
	le.PutUint16(b[12:], uint16(f.frameBytes()))
	le.PutUint16(b[14:], uint16(f.bits))
	le.PutUint16(b[16:], 22)
	le.PutUint16(b[18:], uint16(f.valid))
	le.PutUint32(b[20:], f.mask)
	sub := subtypePCM
	if f.float {
		sub = subtypeFloat
	}
	copy(b[24:], sub[:])
	return b
}

// loopbackOut is the format the loopback feed writes and ffmpeg reads.
var loopbackOut = pcmFormat{rate: audioSampleRate, channels: 2, bits: 32, valid: 32, float: true, mask: speakerFL | speakerFR}

// loopbackInputArgs are the ffmpeg input arguments for the loopback feed.
// Raw input needs no probing; without the probe limits ffmpeg would hold
// back the first 0.8 s of sound to look at it.
func loopbackInputArgs() []string {
	return []string{"-probesize", "32", "-analyzeduration", "0", "-f", "f32le", "-ar", fmt.Sprint(loopbackOut.rate), "-ac", fmt.Sprint(loopbackOut.channels), "-i", "pipe:0"}
}

// Speaker positions of the WAVEFORMATEXTENSIBLE channel mask.
const (
	speakerFL  = 0x1
	speakerFR  = 0x2
	speakerFC  = 0x4
	speakerLFE = 0x8
	speakerBL  = 0x10
	speakerBR  = 0x20
	speakerFLC = 0x40
	speakerFRC = 0x80
	speakerBC  = 0x100
	speakerSL  = 0x200
	speakerSR  = 0x400
)

// defaultMask is the usual layout of n channels when the format does not
// say.
func defaultMask(n int) uint32 {
	switch n {
	case 1:
		return speakerFC
	case 2:
		return speakerFL | speakerFR
	case 3:
		return speakerFL | speakerFR | speakerFC
	case 4:
		return speakerFL | speakerFR | speakerBL | speakerBR
	case 5:
		return speakerFL | speakerFR | speakerFC | speakerBL | speakerBR
	case 6:
		return speakerFL | speakerFR | speakerFC | speakerLFE | speakerBL | speakerBR
	case 8:
		return speakerFL | speakerFR | speakerFC | speakerLFE | speakerBL | speakerBR | speakerSL | speakerSR
	}
	return 0
}

// downmix returns, for each channel, its weight in the left and the right
// output channel: front left and right go straight through, centre and
// surround channels at -3 dB, the LFE channel is left out (as most stereo
// downmixes do).
func downmix(f pcmFormat) (left, right []float32) {
	left, right = make([]float32, f.channels), make([]float32, f.channels)
	if f.channels == 1 {
		left[0], right[0] = 1, 1
		return
	}
	const h = 0.70710677
	mask := f.mask
	if bits.OnesCount32(mask) != f.channels {
		mask = defaultMask(f.channels)
	}
	if mask == 0 {
		// An unknown layout: the first two channels are left and right.
		left[0], right[1] = 1, 1
		return
	}
	ch := 0
	for bit := uint32(1); bit != 0 && ch < f.channels; bit <<= 1 {
		if mask&bit == 0 {
			continue
		}
		switch bit {
		case speakerFL:
			left[ch] = 1
		case speakerFR:
			right[ch] = 1
		case speakerFC:
			left[ch], right[ch] = h, h
		case speakerBL, speakerSL, speakerFLC:
			left[ch] = h
		case speakerBR, speakerSR, speakerFRC:
			right[ch] = h
		case speakerBC:
			left[ch], right[ch] = 0.5, 0.5
		}
		ch++
	}
	return
}

// pcmConverter turns device frames into interleaved 48 kHz stereo float
// samples (loopbackOut).
type pcmConverter struct {
	in          pcmFormat
	left, right []float32
	rs          *linearResampler
	tmp         []float32
}

func newPCMConverter(in pcmFormat) *pcmConverter {
	c := &pcmConverter{in: in}
	c.left, c.right = downmix(in)
	if in.rate != loopbackOut.rate {
		c.rs = &linearResampler{ratio: float64(in.rate) / float64(loopbackOut.rate)}
	}
	return c
}

// reset forgets the resampler's history, after a gap in the input.
func (c *pcmConverter) reset() {
	if c.rs != nil {
		c.rs.reset()
	}
}

// sample reads channel value i of a frame.
func (c *pcmConverter) sample(b []byte) float32 {
	le := binary.LittleEndian
	switch {
	case c.in.float && c.in.bits == 32:
		return math.Float32frombits(le.Uint32(b))
	case c.in.float:
		return float32(math.Float64frombits(le.Uint64(b)))
	case c.in.bits == 16:
		return float32(int16(le.Uint16(b))) / (1 << 15)
	case c.in.bits == 24:
		v := int32(uint32(b[0])<<8 | uint32(b[1])<<16 | uint32(b[2])<<24)
		return float32(v) / (1 << 31)
	default:
		return float32(int32(le.Uint32(b))) / (1 << 31)
	}
}

// convert appends the converted samples of frames (n frames in the device
// format, or n frames of silence when data is nil) to out.
func (c *pcmConverter) convert(out []float32, data []byte, n int) []float32 {
	st := c.tmp[:0]
	fb, sb := c.in.frameBytes(), c.in.bits/8
	if data != nil && len(data) < n*fb {
		n = len(data) / fb
	}
	for i := 0; i < n; i++ {
		var l, r float32
		if data != nil {
			fr := data[i*fb : (i+1)*fb]
			for ch := 0; ch < c.in.channels; ch++ {
				if c.left[ch] == 0 && c.right[ch] == 0 {
					continue
				}
				v := c.sample(fr[ch*sb:])
				l += v * c.left[ch]
				r += v * c.right[ch]
			}
		}
		st = append(st, clampUnit(l), clampUnit(r))
	}
	c.tmp = st
	if c.rs == nil {
		return append(out, st...)
	}
	return c.rs.process(out, st)
}

func clampUnit(v float32) float32 {
	switch {
	case v > 1:
		return 1
	case v < -1:
		return -1
	case v != v: // NaN
		return 0
	}
	return v
}

// linearResampler changes the rate of interleaved stereo samples by linear
// interpolation. It is only used when Windows cannot convert to 48 kHz
// itself (see the WASAPI open), so a simple one is enough.
type linearResampler struct {
	ratio  float64 // input frames per output frame
	pos    float64 // of the next output frame, in input frames after prev
	prev   [2]float32
	primed bool
}

func (r *linearResampler) reset() { r.pos, r.primed = 0, false }

// process appends the resampled frames of in to out.
func (r *linearResampler) process(out, in []float32) []float32 {
	n := len(in) / 2
	if n == 0 {
		return out
	}
	if !r.primed {
		r.prev = [2]float32{in[0], in[1]}
		r.primed = true
	}
	// x(0) is prev, x(k) is in[k-1]: interpolate between x(i) and x(i+1).
	at := func(k, ch int) float32 {
		if k == 0 {
			return r.prev[ch]
		}
		return in[(k-1)*2+ch]
	}
	for r.pos < float64(n) {
		i := int(r.pos)
		t := float32(r.pos - float64(i))
		for ch := 0; ch < 2; ch++ {
			a, b := at(i, ch), at(i+1, ch)
			out = append(out, a+(b-a)*t)
		}
		r.pos += r.ratio
	}
	r.pos -= float64(n)
	r.prev = [2]float32{in[(n-1)*2], in[(n-1)*2+1]}
	return out
}

// loopbackPacket is one buffer as the capture device delivered it.
type loopbackPacket struct {
	// data holds frames frames in the device's format; nil means silence
	// (the device flagged the buffer as silent).
	data   []byte
	frames int
	// pos is the device position of the first frame, in frames.
	pos uint64
	// at is when the first frame was captured, on the timeline's clock;
	// zero when the device could not say.
	at time.Duration
	// discontinuity is set when the device lost data before this packet.
	discontinuity bool
}

// Timeline limits.
const (
	// loopbackLag is how far behind the clock silence is written. A
	// packet that turns up later than this after it was captured loses
	// its start, so it is generous; it costs no latency, because the
	// first packet after a pause is written as soon as it arrives.
	loopbackLag = 100 * time.Millisecond
	// loopbackMaxFill is the most silence written in one go; a longer
	// gap (the writer was stuck) is skipped instead, so that sound does
	// not arrive late behind a block of old silence.
	loopbackMaxFill = 500 * time.Millisecond
	// loopbackMaxShift bounds how far a packet's time may be from where
	// the stream stands before the timeline is reset instead of padded
	// or trimmed.
	loopbackMaxShift = time.Second
)

// loopbackTimeline lays the converted packets and the silence between them
// on one continuous stream, at loopbackOut.rate.
type loopbackTimeline struct {
	started bool
	// end is the clock time the next written frame belongs to.
	end time.Duration
	// next is the device position that continues the last packet.
	next    uint64
	hasNext bool
	// filled is set when silence was written since the last packet.
	filled bool
}

func framesIn(d time.Duration) int {
	return int(int64(d) * int64(loopbackOut.rate) / int64(time.Second))
}

func durationOf(frames int) time.Duration {
	return time.Duration(int64(frames) * int64(time.Second) / int64(loopbackOut.rate))
}

// add appends a converted packet (samples: interleaved stereo at
// loopbackOut.rate) to out. A packet that continues the previous one goes
// straight on; any other is placed by its capture time: the silence
// before it is written, or the part of it that overlaps what was already
// written (silence written while it was on its way) is dropped.
func (t *loopbackTimeline) add(out []float32, p loopbackPacket, samples []float32) []float32 {
	contiguous := t.hasNext && !t.filled && !p.discontinuity && p.pos == t.next
	t.next, t.hasNext, t.filled = p.pos+uint64(p.frames), true, false
	n := len(samples) / 2
	switch {
	case p.at == 0:
		// No time: just append.
	case !t.started:
		t.started = true
		t.end = p.at
	case !contiguous:
		gap := p.at - t.end
		switch {
		case gap > loopbackMaxShift || -gap > loopbackMaxShift:
			// Far off: start again from this packet.
		case gap > 0:
			out = appendSilence(out, framesIn(gap))
		case gap < 0:
			drop := min(framesIn(-gap), n)
			samples = samples[drop*2:]
		}
	}
	out = append(out, samples...)
	if p.at != 0 {
		t.end = p.at + durationOf(n)
	} else {
		t.end += durationOf(len(samples) / 2)
	}
	return out
}

// fill appends silence up to loopbackLag before now.
func (t *loopbackTimeline) fill(out []float32, now time.Duration) []float32 {
	if !t.started {
		// Nothing has been captured yet: the stream starts now, and
		// silence follows only once loopbackLag has passed.
		t.started, t.end = true, now
		return out
	}
	target := now - loopbackLag
	gap := target - t.end
	if gap <= 0 {
		return out
	}
	if gap > loopbackMaxFill {
		t.end = target
		t.filled = true
		return out
	}
	n := framesIn(gap)
	if n == 0 {
		return out
	}
	t.end += durationOf(n)
	t.filled = true
	return appendSilence(out, n)
}

func appendSilence(out []float32, frames int) []float32 {
	for i := 0; i < frames*2; i++ {
		out = append(out, 0)
	}
	return out
}

// loopbackDevice is an open capture of the machine's output.
type loopbackDevice interface {
	// name describes the device, for the log.
	name() string
	format() pcmFormat
	// read appends the packets captured since the last call (often none)
	// to buf. Their data stays valid until the next call. An error means
	// the device is gone: it is closed and opened again.
	read(buf []loopbackPacket) ([]loopbackPacket, error)
	// changed reports whether the default output is now another device.
	changed() bool
	close()
}

// loopbackEnv is what runLoopback needs from the platform.
type loopbackEnv struct {
	// open opens the default output's loopback.
	open func() (loopbackDevice, error)
	// now is the clock that packets' times are on.
	now func() time.Duration
	// sleep waits for the next poll, or until ctx ends.
	sleep func(ctx context.Context, d time.Duration)
}

const (
	loopbackPoll        = 5 * time.Millisecond
	loopbackCheckEvery  = time.Second
	loopbackRetryFirst  = 250 * time.Millisecond
	loopbackRetryLatest = 3 * time.Second
)

// transientError marks a device error that should pass by itself (an
// application holds the output in exclusive mode, the device is being
// reconfigured): the capture waits for it with silence instead of failing.
type transientError struct{ error }

func (e transientError) Unwrap() error { return e.error }

// unusableDeviceError marks a device that cannot be used and that opening
// again would not change (it delivers a format nothing here reads, say):
// the feed ends with it rather than reopening the device in a loop.
type unusableDeviceError struct{ error }

func (e unusableDeviceError) Unwrap() error { return e.error }

// runLoopback writes the machine's output to w as loopbackOut until ctx
// ends or writing fails. The first open must succeed or fail with a
// transientError, else it returns that error at once (so that another
// source can be tried); later the device is opened again whenever it goes
// away, with silence written meanwhile.
func runLoopback(ctx context.Context, env loopbackEnv, w io.Writer) error {
	dev, err := env.open()
	var conv *pcmConverter
	switch {
	case err == nil:
		slog.Debug("desktop: audio loopback open", "device", dev.name(), "format", dev.format().String())
		conv = newPCMConverter(dev.format())
	case errors.As(err, new(transientError)):
		slog.Info("desktop: cannot open the audio output yet, sending silence", "err", err)
	default:
		return err
	}
	defer func() {
		if dev != nil {
			dev.close()
		}
	}()
	var (
		tl        loopbackTimeline
		pkts      []loopbackPacket
		out       []float32
		samples   []float32
		buf       []byte
		retry     = loopbackRetryFirst
		retryAt   = env.now() + retry
		lastCheck = env.now()
		lastErr   string
	)
	if err != nil {
		lastErr = err.Error()
	}
	drop := func(why error) {
		slog.Info("desktop: audio output device lost, opening the default output again", "device", dev.name(), "why", why)
		dev.close()
		dev = nil
		retry, retryAt = loopbackRetryFirst, env.now()
	}
	for ctx.Err() == nil {
		now := env.now()
		if dev == nil && now >= retryAt {
			if d, err := env.open(); err == nil {
				dev, lastErr = d, ""
				conv = newPCMConverter(d.format())
				tl.hasNext = false
				lastCheck = now
				slog.Info("desktop: audio loopback open", "device", d.name(), "format", d.format().String())
			} else if errors.As(err, new(unusableDeviceError)) {
				return err
			} else {
				if err.Error() != lastErr {
					lastErr = err.Error()
					slog.Info("desktop: cannot open the audio output yet, sending silence", "err", err)
				}
				retryAt = now + retry
				retry = min(retry*2, loopbackRetryLatest)
			}
		}
		if dev != nil {
			var err error
			pkts, err = dev.read(pkts[:0])
			for _, p := range pkts {
				if p.discontinuity {
					conv.reset()
				}
				samples = conv.convert(samples[:0], p.data, p.frames)
				out = tl.add(out, p, samples)
			}
			switch {
			case errors.As(err, new(unusableDeviceError)):
				return err
			case err != nil:
				drop(err)
			case now-lastCheck >= loopbackCheckEvery:
				lastCheck = now
				if dev.changed() {
					drop(errors.New("the default output changed"))
				}
			}
		}
		out = tl.fill(out, env.now())
		if len(out) > 0 {
			buf = encodeF32(buf[:0], out)
			if _, err := w.Write(buf); err != nil {
				return fmt.Errorf("%w: %v", errFeedOutput, err)
			}
			out = out[:0]
		}
		env.sleep(ctx, loopbackPoll)
	}
	return nil
}

// errFeedOutput marks a feed that ended because its output (ffmpeg's
// standard input) was closed.
var errFeedOutput = errors.New("the audio encoder stopped reading")

// encodeF32 appends samples as little-endian 32-bit floats (f32le).
func encodeF32(b []byte, samples []float32) []byte {
	for _, v := range samples {
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(v))
	}
	return b
}

// sleepCtx is the default loopbackEnv.sleep.
func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
