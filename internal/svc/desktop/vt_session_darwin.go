package desktop

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// A session's encoder as VideoToolbox in this process
// (docs/design/macos-videotoolbox.md), the default since it was measured;
// REMOHOP_MAC_ENCODER=ffmpeg goes back to ffmpeg's VideoToolbox encoders.
//
// It reads the capture hub's frames directly (no pipe, no ffmpeg) and
// plays the part of today's ffmpeg towards the rest of the session: an
// encProc whose frames arrive on h.frames and whose end arrives on
// h.exits, with the same generation, so that make before break, the stall
// watchdog and the fallback to the next encoder (h264_videotoolbox through
// ffmpeg) are unchanged. Its forcer is an in-band one, as for the hub's
// Matroska stream: the frames' timestamps carry the parity the session
// matches key frames and regions by. What ffmpeg on a Mac could not do, the
// feeder does on the next frame: a key frame (ForceKeyFrame), a frame rate
// (frames are passed or not, as rate.go's filter does) and a region (the
// crop of the transfer into the encoder).

// macEncoderEnv chooses the Mac's encoder: VideoToolbox in this process
// by default, "ffmpeg" for VideoToolbox through ffmpeg as before.
const macEncoderEnv = "REMOHOP_MAC_ENCODER"

// vtByDefault: the VideoToolbox encoders are offered unless
// REMOHOP_MAC_ENCODER says otherwise. The unit tests turn it off (their
// fake ffmpeg listings stand for the whole choice); "vt" turns it on.
var vtByDefault = true

var vtListedOnce = sync.OnceValue(func() bool {
	switch env := strings.ToLower(os.Getenv(macEncoderEnv)); {
	case env == "ffmpeg", os.Getenv("REMOHOP_MAC_DIRECT_CAPTURE") == "1":
		return false
	case env != "vt" && !vtByDefault:
		return false
	}
	if err := vtLoad(); err != nil {
		slog.Info("desktop: VideoToolbox cannot be loaded in the host; encoding through ffmpeg", "err", err)
		return false
	}
	return true
})

// vtListed says whether the VideoToolbox encoders are offered: not turned
// off, loaded, and with the shared capture they read from. A Mac without
// a hardware encoder fails their probe, and the session takes the next
// encoder.
func vtListed() bool { return vtListedOnce() }

// noFFmpegScreen says whether this Mac can share its screen without
// ffmpeg: VideoToolbox in this process, fed by ScreenCaptureKit (the
// default AVFoundation capture runs in ffmpeg). Whether a VT encoder
// actually works is its probe's to say, as with ffmpeg.
func noFFmpegScreen() bool { return vtListed() && sckLoad() == nil }

// vtTestEncode is the probe of a VT encoder: a few frames at 640x360,
// which must come back with a configuration record and a key frame.
func vtTestEncode(hevc, tenBit bool) error {
	const w, h = 640, 360
	got := make(chan vtOut, 16)
	e, err := newVTEncoder(vtConfig{hevc: hevc, tenBit: tenBit, srcW: w, srcH: h, w: w, h: h, fps: 30,
		bitrate: 1_000_000, burstBytes: 1_000_000 / 8, burstSecs: 1, gop: 60}, func(o vtOut) bool {
		select {
		case got <- o:
			return true
		default:
			return false
		}
	})
	if err != nil {
		return err
	}
	defer e.close()
	frame := make([]byte, w*h*3/2)
	for i := range frame {
		frame[i] = byte(16 + i%200)
	}
	now := time.Now().UnixMicro()
	for i := 0; i < 3; i++ {
		if err := e.encode(frame, int64(i), now+int64(i)*33_333, i == 0); err != nil {
			return err
		}
	}
	var cfg, key bool
	timeout := time.After(3 * time.Second)
	for !(cfg && key) {
		select {
		case o := <-got:
			switch {
			case o.config && hevc:
				info, err := parseHVCC(o.data)
				if err != nil {
					return fmt.Errorf("VideoToolbox: hvcC: %v", err)
				}
				if tenBit && info.BitDepth != 10 {
					return fmt.Errorf("VideoToolbox: a %d-bit stream, not 10-bit", info.BitDepth)
				}
				cfg = true
			case o.config:
				if _, err := parseAVCC(o.data); err != nil {
					return fmt.Errorf("VideoToolbox: avcC: %v", err)
				}
				cfg = true
			case o.key:
				key = true
			}
		case <-timeout:
			if err := e.failed(); err != nil {
				return err
			}
			return errors.New("VideoToolbox delivered no frame within 3 s")
		}
	}
	return nil
}

// vtRun is one running VT encoder of a session: it is the encProc's child
// (Kill, Wait, Pid), and its frames come out on out, which is closed when
// it ends; err then says why.
type vtRun struct {
	enc     *vtEncoder
	sub     *hubSub
	release func()
	kf      *keyForcer
	gen     int
	fps     int

	out    chan encFrame
	outMu  sync.Mutex
	outEnd bool
	stop   chan struct{}
	done   chan struct{}
	once   sync.Once
	fed    atomic.Int64
	// overflow: a coded frame found out full and was dropped; the next
	// frame is a key frame, so the viewer's decoder recovers. waitKey:
	// until that key frame, the frames that refer to the lost one are
	// dropped too (put runs on VT's one output thread).
	overflow atomic.Bool
	waitKey  bool

	errMu   sync.Mutex
	failure error
	// capEnded: the failure is the capture's.
	capEnded bool

	// Owned by the feeder.
	srcW, srcH int
	rate       float64 // frames a second passed (0: every frame)
	due        time.Time
	rateSent   int64
	roiSent    int64
	odd        bool
	last       int64 // the last timestamp, in milliseconds
	seq        int64
}

// vtOutDepth is how many coded frames may wait for the session.
const vtOutDepth = 64

func (r *vtRun) Kill() { r.halt() }
func (r *vtRun) Wait() error {
	<-r.done
	return nil
}
func (r *vtRun) Pid() int { return 0 }

// halt ends the run at once: out and done are closed and the capture is
// let go, whatever VT is doing; the feeder stops and closes the VT session
// on its own (a hung hardware encoder keeps only that goroutine). Safe to
// call more than once and from anywhere.
func (r *vtRun) halt() {
	r.once.Do(func() {
		close(r.stop)
		r.release()
		r.outMu.Lock()
		r.outEnd = true
		close(r.out)
		r.outMu.Unlock()
		close(r.done)
	})
}

func (r *vtRun) fail(err error) {
	r.errMu.Lock()
	if r.failure == nil {
		r.failure = err
	}
	r.errMu.Unlock()
	r.halt()
}

func (r *vtRun) err() error {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	return r.failure
}

// fedFrames is captureSpec's fed for this run: frames given to VT.
func (r *vtRun) fedFrames() (int64, error) { return r.fed.Load(), nil }

// ownFailure says the run ended because VT failed, not the capture: the
// session then moves to the next encoder even before a frame went in.
func (r *vtRun) ownFailure() bool {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	return r.failure != nil && !r.capEnded
}

// put hands a coded frame on, on VT's thread; it never blocks. A frame
// that finds out full is lost, and the next one is a key frame.
func (r *vtRun) put(o vtOut) bool {
	if o.dropped {
		// VT never coded it, so the stream stays decodable; but a key
		// frame asked for (with a region, perhaps) must still come.
		if o.force {
			r.overflow.Store(true)
		}
		return true
	}
	f := encFrame{gen: r.gen, config: o.config, data: o.data, ptsUS: o.ptsUS, encAt: o.encAt}
	r.outMu.Lock()
	defer r.outMu.Unlock()
	if r.outEnd {
		return true
	}
	if !o.config {
		if o.key {
			r.waitKey = false
		} else if r.waitKey {
			return true // refers to a lost frame
		}
	}
	select {
	case r.out <- f:
		return true
	default:
		r.overflow.Store(true)
		if !o.config {
			r.waitKey = true
		}
		return false
	}
}

// startVTRun makes the VT session and starts its feeder. A session that
// cannot be made gives a run that has already failed: the encoder then
// ends having delivered nothing, and the session moves to the next
// encoder (stall.go).
func startVTRun(cfg vtConfig, sub *hubSub, release func(), kf *keyForcer, gen int, region Region, rate0 float64) *vtRun {
	r := &vtRun{sub: sub, release: release, kf: kf, gen: gen, fps: cfg.fps, srcW: cfg.srcW, srcH: cfg.srcH, rate: rate0,
		out: make(chan encFrame, vtOutDepth), stop: make(chan struct{}), done: make(chan struct{})}
	var enc *vtEncoder
	err := error(nil)
	if vtFailForTest.Load() {
		err = errors.New("VideoToolbox: no session (a test said so)")
	} else {
		enc, err = newVTEncoder(cfg, r.put)
	}
	if err == nil && !region.whole() {
		err = enc.setCrop(vtRect{x: region.X, y: region.Y, w: region.W, h: region.H})
	}
	if err != nil {
		if enc != nil {
			enc.close()
		}
		r.failure = err
		r.halt()
		return r
	}
	r.enc = enc
	if rate0 > 0 && rate0 < float64(cfg.fps) {
		enc.setFPS(int(rate0 + 0.5))
	}
	go r.feed()
	return r
}

// finish ends the run once the feeder is done, and closes the VT session
// (its frames in flight are completed; out may be closed by then).
func (r *vtRun) finish() {
	r.halt()
	r.enc.close()
}

func (r *vtRun) feed() {
	defer r.finish()
	for {
		var it hubItem
		select {
		case <-r.stop:
			return
		case <-r.sub.done:
			select {
			case <-r.stop:
				return // stopped: halt let the capture go
			default:
			}
			r.errMu.Lock()
			r.capEnded = r.failure == nil
			r.errMu.Unlock()
			r.fail(errors.New("the screen capture ended"))
			return
		case it = <-r.sub.latest:
		}
		now := time.Now()
		if !r.pass(now) {
			it.f.release()
			continue
		}
		r.fed.Add(1)
		err := r.encodeItem(it, now)
		it.f.release()
		if err == nil {
			err = r.enc.failed()
		}
		if err != nil {
			r.fail(err)
			return
		}
	}
}

// pass applies the newest frame rate asked for and says whether the frame
// that came at now goes to the encoder, as the frame rate's filter would
// (rate.go): rate frames a second out of the capture's, evenly.
func (r *vtRun) pass(now time.Time) bool {
	if k := r.kf; k != nil {
		if rq := k.rateWant.Load(); rq != nil && rq.seq > r.rateSent {
			r.rateSent, r.rate, r.due = rq.seq, rq.fps, time.Time{}
			fps := r.fps
			if r.rate > 0 && r.rate < float64(r.fps) {
				fps = int(r.rate + 0.5)
			}
			r.enc.setFPS(fps)
			k.rateDone.Store(rq.seq)
		}
	}
	if r.rate <= 0 || r.rate >= float64(r.fps) {
		return true
	}
	period := time.Duration(float64(time.Second) / r.rate)
	capPeriod := time.Second / time.Duration(max(r.fps, 1))
	if r.due.IsZero() || now.Sub(r.due) > period {
		r.due = now
	}
	if now.Before(r.due.Add(-capPeriod / 4)) {
		return false
	}
	r.due = r.due.Add(period)
	return true
}

// encodeItem gives one frame to VT: a key frame when one was asked for
// (the timestamps' parity flips, as in the hub's Matroska stream), with a
// new region if one waits.
func (r *vtRun) encodeItem(it hubItem, now time.Time) error {
	force := r.overflow.Swap(false)
	odd := r.odd
	if k := r.kf; k != nil {
		odd = k.frameParity(now)
		if odd != r.odd {
			force = true
			if rr := k.roiWant.Load(); rr != nil && rr.seq > r.roiSent {
				c := vtRect{x: rr.r.X, y: rr.r.Y, w: rr.r.W, h: rr.r.H}
				if err := r.enc.setCrop(c); err != nil {
					return err
				}
				r.roiSent = rr.seq
				k.roiDone.Store(&roiApplied{seq: rr.seq, r: rr.r, odd: odd})
			}
		}
	}
	r.odd = odd
	r.last = mkvStamp(it.at, r.last, odd)
	r.seq++
	return r.enc.encode(it.f.data, r.seq, r.last*1000, force)
}

// newVTKeyForcer is the forcer of a VT encoder: in band, with the frame
// rate in place.
func newVTKeyForcer() *keyForcer {
	k := newInbandKeyForcer()
	k.direct = true
	return k
}

// startVT starts the session's encoder as VideoToolbox in this process.
func (h *hostSession) startVT(overlap bool) error {
	h.kfArgs = nil
	_, spec, err := h.ffmpegArgs() // the capture, and the choices argsFor makes
	if err != nil {
		return err
	}
	if spec.frames == nil {
		// No shared capture to read from (the screen's size is unknown):
		// the same encoder through ffmpeg, which captures itself.
		ff := lookupEncoder("h264_videotoolbox")
		if h.enc.codec == codecHEVC {
			ff = lookupEncoder("hevc_videotoolbox")
		}
		slog.Info("desktop: no shared capture for VideoToolbox in the host; encoding through ffmpeg", "encoder", ff.name)
		h.excluded = append(h.excluded, h.enc.name)
		h.enc = ff
		return h.startEncoder()
	}
	if spec.x != h.spec.x || spec.y != h.spec.y || spec.width != h.spec.width || spec.height != h.spec.height || spec.backend != h.spec.backend {
		h.setSpec(spec)
	}
	var kf *keyForcer
	if !h.kfOff {
		kf = newVTKeyForcer()
	}
	bitrate, rate, rateOK := h.bitrate, h.fps, false
	// The feeder drops the frames itself, so no test is needed; a chain
	// that an encoder failed with (stall.go) stays off all the same.
	capName := spec.framesFrom
	if capName == "" {
		capName = captureName(spec)
	}
	ok, known := rateProbed(h.rateChainOf(capName, false))
	if kf != nil && !h.rateOff && (ok || !known) {
		rateOK, kf.withRate = true, true
		if bitrate, rate = h.startRates(true); rate < h.fps {
			kf.rate0 = float64(rate)
		}
	}
	sub, release, err := spec.frames(h.fps, !h.cursorArgs)
	if err != nil {
		if kf != nil {
			kf.close()
		}
		return err
	}
	sw, sh := h.streamSize()
	cfg := vtConfig{hevc: h.enc.codec == codecHEVC, tenBit: h.tenBitArgs, srcW: spec.width &^ 1, srcH: spec.height &^ 1, w: sw, h: sh,
		fps: h.fps, bitrate: bitrate, burstBytes: bitrate / 8, burstSecs: 1, gop: h.gopFrames(kf != nil)}
	h.lastGen++
	gen := h.lastGen
	if kf != nil {
		kf.start()
	}
	rate0 := 0.0
	if kf != nil {
		rate0 = kf.rate0
	}
	run := startVTRun(cfg, sub, release, kf, gen, h.roiArgs, rate0)
	p := &encProc{gen: gen, cmd: run, vt: run, done: make(chan struct{}), stderr: &tailBuffer{max: 1 << 10}, bitrate: bitrate, fps: h.fps,
		rate: rate, rateOK: rateOK, release: func() {}, fed: run.fedFrames, shared: true, kf: kf, noCursor: h.cursorArgs}
	p.region = h.roiArgs
	p.roiCmd = kf != nil
	p.cfg = encConfig{enc: h.enc, fps: h.fps, bitrate: h.bitrate, kf: kf != nil, noCursor: h.cursorArgs,
		tenBit: h.tenBitArgs, altCapture: h.altCapture, backend: capName, roi: !p.region.whole(), rate: rateOK}
	args := []string{"videotoolbox", vtCodecName(cfg.hevc), fmt.Sprintf("%dx%d->%dx%d", cfg.srcW, cfg.srcH, sw, sh),
		fmt.Sprintf("%d fps", cfg.fps), fmt.Sprintf("%d bit/s", cfg.bitrate), fmt.Sprintf("gop %d", cfg.gop)}
	if cfg.tenBit {
		args = append(args, "10-bit")
	}
	h.launched(p, overlap, args, nil)
	return nil
}
