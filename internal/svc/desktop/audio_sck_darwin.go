package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ebitengine/purego/objc"
)

// The system sound of a Mac through ScreenCaptureKit (macOS 13 or later):
// a stream of its own, 2x2 pixels at 1 fps whose frames are dropped, with
// capturesAudio and without the host's own sound. It is a loopbackDevice,
// so runLoopback does the rest (audio_sck.go).

// sckAudioDevice is one running sound stream.
type sckAudioDevice struct {
	q      sckAudioQueue
	now    func() time.Duration
	stream *sckStream
	mu     sync.Mutex
	// warned is set once a buffer in an unexpected format was dropped.
	warned bool
}

func (d *sckAudioDevice) name() string      { return "ScreenCaptureKit system sound" }
func (d *sckAudioDevice) format() pcmFormat { return sckAudioFormat }
func (d *sckAudioDevice) changed() bool     { return false } // SCK follows the output itself
func (d *sckAudioDevice) read(buf []loopbackPacket) ([]loopbackPacket, error) {
	return d.q.take(buf)
}

func (d *sckAudioDevice) close() {
	d.mu.Lock()
	s := d.stream
	d.stream = nil
	d.mu.Unlock()
	if s != nil {
		s.stop()
	}
}

func (d *sckAudioDevice) stopped(err error) { d.q.fail(err) }

// sample runs on SCK's audio queue: the planes are copied out and the
// retained block buffer is released before it returns.
func (d *sckAudioDevice) sample(sbuf uintptr, typ int) {
	if typ != sckOutputAudio {
		return
	}
	at := d.now()
	fd := sckCMSampleBufferGetFormatDesc(sbuf)
	if fd == 0 {
		return
	}
	asbd := sckCMAudioFormatDescriptionGetASBD(fd)
	if asbd == nil || asbd.FormatID != kAudioFormatLinearPCM || asbd.FormatFlags&kAudioFormatFlagIsFloat == 0 ||
		asbd.FormatFlags&kAudioFormatFlagIsBigEndian != 0 || asbd.BitsPerChannel != 32 || int(asbd.SampleRate) != audioSampleRate ||
		asbd.ChannelsPerFrame < 1 || asbd.ChannelsPerFrame > 2 {
		d.unexpected(asbd)
		return
	}
	var abl sckBufferList
	var block uintptr
	if st := sckCMSampleBufferGetAudioBufferList(sbuf, nil, &abl, unsafe.Sizeof(abl), 0, 0, sckAssure16ByteAlignment, &block); st != 0 {
		return
	}
	if block != 0 {
		defer sckCFRelease(block)
	}
	interleaved := asbd.FormatFlags&kAudioFormatFlagIsNonInterleav == 0
	var planes [][]float32
	for i := 0; i < int(abl.N) && i < len(abl.Buf); i++ {
		b := abl.Buf[i]
		if b.Data == nil || b.Size < 4 {
			continue
		}
		planes = append(planes, unsafe.Slice(b.Data, b.Size/4))
	}
	if !interleaved && len(planes) != int(asbd.ChannelsPerFrame) {
		// A plane missing: a stereo buffer would pass for mono.
		return
	}
	if interleaved && asbd.ChannelsPerFrame == 1 && len(planes) == 1 {
		// Interleaved mono is the same as one plane.
		interleaved = false
	}
	d.q.push(planes, interleaved, at)
}

func (d *sckAudioDevice) unexpected(a *sckASBD) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.warned {
		return
	}
	d.warned = true
	err := errors.New("ScreenCaptureKit sent sound without a format")
	if a != nil {
		err = fmt.Errorf("ScreenCaptureKit sent sound in an unexpected format: %.0f Hz, %d channels, %d bits, flags %#x",
			a.SampleRate, a.ChannelsPerFrame, a.BitsPerChannel, a.FormatFlags)
	}
	// Reopening would get the same again, round and round: this host
	// takes its sound from the loopback devices from now on, and this
	// session's sound ends with the reason.
	sckAudioUnusable.Store(&err)
	d.q.fail(unusableDeviceError{err})
}

// sckAudioUnusable is why the ScreenCaptureKit sound cannot be used on
// this host, once that is known.
var sckAudioUnusable atomic.Pointer[error]

var sckClockStart = time.Now()

// sckClock is the feed's clock: monotonic time since the process started.
func sckClock() time.Duration { return time.Since(sckClockStart) }

func openSCKAudio() (loopbackDevice, error) {
	if err := sckAudioUnusable.Load(); err != nil {
		return nil, unusableDeviceError{*err}
	}
	d := &sckAudioDevice{now: sckClock}
	s, err := sckStart(sckStreamConfig{width: 2, height: 2, fps: 1, audio: true}, d)
	if err != nil {
		return nil, err
	}
	d.stream = s
	return d, nil
}

// sckAudioFeed is the audioSource feed of the ScreenCaptureKit sound.
func sckAudioFeed(ctx context.Context, out io.Writer) error {
	return runLoopback(ctx, loopbackEnv{open: openSCKAudio, now: sckClock, sleep: sleepCtx}, out)
}

// sckAudioAvailable says whether this Mac can capture its sound with
// ScreenCaptureKit, or why not.
func sckAudioAvailable() error {
	if err := sckLoad(); err != nil {
		return err
	}
	if err := sckAudioUnusable.Load(); err != nil {
		return *err
	}
	// The sound came with macOS 13; SCK itself with 12.3.
	conf := objc.ID(objc.GetClass("SCStreamConfiguration"))
	if !objc.Send[bool](conf, objc.RegisterName("instancesRespondToSelector:"), objc.RegisterName("setCapturesAudio:")) {
		return errors.New("this macOS cannot capture the system sound with ScreenCaptureKit (macOS 13 or later)")
	}
	return nil
}
