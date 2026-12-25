package desktop

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// Encoders that deliver nothing.
//
// An encoder can start and then never deliver a frame: a capture that
// waits for a picture that does not come (Desktop Duplication can wait
// for the screen to change before its first frame, and gets none from a
// display that is off), a second capture of a screen that one capture
// holds, a GPU encoder that hangs at a size its probe did not try. The
// session used to end when that happened to the encoder that was to show
// the picture ("ffmpeg delivered no video within 15s"), and a replacement
// started for a key frame left the viewer looking at a still picture for
// those fifteen seconds first.
//
// Now the session moves to something else to try, each thing once, and
// tells the viewer (Hello.Warning) and the log (at INFO, with ffmpeg's
// arguments and the end of its error output) what it did:
//
//  1. A replacement that delivers nothing while the running encoder
//     streams is given up after restartStall, while the running one goes
//     on (it is asked for the key frame the viewer may be waiting for,
//     where it can be: see keyWhileReplacing); the next restart stops the
//     running encoder first (noOverlap).
//  2. An encoder that delivers nothing as the session's only one goes
//     back to the last configuration that delivered (encoder, rate,
//     bitrate, capture, GPU chain, pointer, key frames on demand), if it
//     ran with another one; once for each configuration that delivered.
//  3. Then, one at a time: the CPU path instead of the GPU chain, the
//     capture's fallback (Windows: GDI instead of Desktop Duplication),
//     no key frames on demand, the pointer drawn into the video, the next
//     encoder. A capture or encoder that fails at once with an error
//     tries key frames and the encoder before the capture; one that
//     hangs, the capture first.
//  4. With nothing left, an encoder that hung is started once more as it
//     was (maxStallRetries).
//
// Only then does the session end, with a message that names what was
// tried. A capture that fails at once while Windows shows the secure
// desktop, or a few times for no reason the platform names, is waited for
// first (pause in host.go), as before.

const (
	// restartFrameTimeout is how long an encoder started after the session
	// has shown a picture may take to deliver its first frame. The first
	// encoder of a session gets firstFrameTimeout, as it may wait for
	// a GPU or a capture to set up for the first time.
	restartFrameTimeout = 8 * time.Second
	// nextKeyWait is how long a viewer waiting for a key frame waits for a
	// replacement encoder before the running one is asked for it.
	nextKeyWait = time.Second
	// maxStallRetries is how many times an encoder that hung is started
	// again with the same configuration once nothing else is left to try.
	maxStallRetries = 1
)

// atomicDuration is a time.Duration that tests can change while sessions
// of earlier tests are still ending.
type atomicDuration struct{ n atomic.Int64 }

func (d *atomicDuration) get() time.Duration { return time.Duration(d.n.Load()) }

// set changes d and returns what it was.
func (d *atomicDuration) set(v time.Duration) time.Duration {
	return time.Duration(d.n.Swap(int64(v)))
}

// firstStall and restartStall are firstFrameTimeout and
// restartFrameTimeout; tests shorten them.
var firstStall, restartStall atomicDuration

func init() {
	firstStall.set(firstFrameTimeout)
	restartStall.set(restartFrameTimeout)
}

// encConfig is what shaped one encoder: what the session goes back to when
// a later one delivers nothing.
type encConfig struct {
	enc     *encoder
	fps     int
	bitrate int64
	gpu     bool // fed by the capture's GPU chain
	kf      bool // with the filters for key frames on demand
	// noCursor: the pointer is left out of the picture (cursor.go).
	noCursor bool
	tenBit   bool
	// altCapture: the capture's fallback (captureSpec.fallback), backend
	// the capture's name.
	altCapture bool
	backend    string
	// roi: the encoder showed a region of the screen (roi.go).
	roi bool
	// rate: with the filter for frame rates in place (rate.go).
	rate bool
}

func (c encConfig) same(d encConfig) bool {
	return c.enc == d.enc && c.fps == d.fps && c.bitrate == d.bitrate && c.gpu == d.gpu && c.kf == d.kf &&
		c.noCursor == d.noCursor && c.tenBit == d.tenBit && c.altCapture == d.altCapture && c.roi == d.roi
}

// String describes c for messages: "libx264, ddagrab, 30 fps, 15 Mbit/s".
func (c encConfig) String() string {
	name := "?"
	if c.enc != nil {
		name = c.enc.name
	}
	parts := []string{name}
	if c.backend != "" {
		parts = append(parts, c.backend)
	}
	if c.gpu {
		parts = append(parts, "GPU chain")
	}
	parts = append(parts, fmt.Sprintf("%d fps", c.fps), fmt.Sprintf("%.1f Mbit/s", float64(c.bitrate)/1e6))
	if c.noCursor {
		parts = append(parts, "pointer drawn by the viewer")
	}
	if c.tenBit {
		parts = append(parts, "10-bit")
	}
	if c.roi {
		parts = append(parts, "a region of the screen")
	}
	return strings.Join(parts, ", ")
}

// captureName names a capture for logs: its backend, else the ffmpeg input
// format its arguments select (for lavfi, the source filter).
func captureName(spec captureSpec) string {
	if spec.backend != "" {
		return spec.backend
	}
	for i := 0; i+1 < len(spec.input); i++ {
		if spec.input[i] != "-f" {
			continue
		}
		f := spec.input[i+1]
		if f == "lavfi" {
			for j := i + 2; j+1 < len(spec.input); j++ {
				if spec.input[j] == "-i" {
					src, _, _ := strings.Cut(spec.input[j+1], "=")
					return src
				}
			}
		}
		return f
	}
	return ""
}

// pointerText says where the pointer is, for logs.
func pointerText(noCursor bool) string {
	if noCursor {
		return "drawn by the viewer"
	}
	return "in the video"
}

// restartFor asks for a restart (scheduleRestart) and records why, for the
// log line of the encoder that starts.
func (h *hostSession) restartFor(now time.Time, why string) {
	h.noteWhy(why)
	h.scheduleRestart(now)
}

// restartAtFor is scheduleRestartAt with a reason, as restartFor.
func (h *hostSession) restartAtFor(now, at time.Time, why string) {
	h.noteWhy(why)
	h.scheduleRestartAt(now, at)
}

func (h *hostSession) noteWhy(why string) {
	if why != "" && !slices.Contains(h.restartWhy, why) {
		h.restartWhy = append(h.restartWhy, why)
	}
}

// takeWhy returns and forgets why the encoder about to start is started.
func (h *hostSession) takeWhy() string {
	why := strings.Join(h.restartWhy, "; ")
	h.restartWhy = nil
	if why == "" {
		if h.lastGen <= 1 {
			return "the session starts"
		}
		return "unspecified"
	}
	return why
}

// altSpec is spec's fallback capture, for a session that moved to it.
func (h *hostSession) altSpec(spec captureSpec) captureSpec {
	if spec.fallback == nil {
		return spec // another monitor, say, whose capture has none
	}
	alt, err := spec.fallback()
	if err != nil {
		slog.Info("desktop: the fallback capture is not available", "err", err)
		return spec
	}
	if alt.displays == nil {
		alt.displays, alt.all = spec.displays, spec.all
	}
	return alt
}

// noteGood records that the running encoder delivers: its configuration is
// the one to go back to (encConfig).
func (h *hostSession) noteGood() {
	p := h.proc
	if p == nil || p.good {
		return
	}
	p.good = true
	c := p.cfg
	h.good, h.goodTried = &c, false
	if h.captureSuspect && c.altCapture {
		// The fallback capture works where the first choice delivered
		// nothing: later sessions start with it.
		h.captureSuspect = false
		if h.primaryFailed != nil {
			h.primaryFailed()
		}
	}
}

// keyWhileReplacing is requestKeyframe while a replacement encoder starts:
// the replacement begins with a key frame, but one that is slow to deliver
// would leave a viewer that waits for a key frame looking at a still
// picture all that time. After nextKeyWait the running encoder is asked for
// one, where it can be.
func (h *hostSession) keyWhileReplacing(now time.Time) {
	if h.next == nil || now.Sub(h.next.started) < nextKeyWait || !h.canForce() || !h.forceAsked.IsZero() {
		return
	}
	h.forced(now, h.proc.kf.request())
}

// onNextExit handles the replacement encoder ending before it took over:
// it failed, or delivered nothing within restartStall. The running one goes
// on; the replacement is tried again with the old one stopped first, in
// case the two could not run side by side (two captures of one screen, two
// sessions of one GPU encoder). Should the running one have ended
// meanwhile, the replacement was all the session had: onEncoderExit
// decides.
func (h *hostSession) onNextExit(e encExit) error {
	h.next, h.nextCfg = nil, nil
	if h.proc == nil {
		return h.onEncoderExit(e)
	}
	if e.cfg.roi && !h.roiOff {
		// A region the capture or the GPU chain could not crop to: the
		// whole screen from now on, while the running encoder goes on.
		h.roiFailed(e.err)
		h.restartFor(time.Now(), "the replacement encoder with a region failed: the whole screen")
		return nil
	}
	slog.Info("desktop: the replacement encoder failed while the old one ran; restarting without overlap", "gen", e.gen, "stalled", e.stalled, "err", e.err)
	h.noOverlap = true
	if e.stalled {
		h.addTried("a restart with the running encoder stopped first")
		h.stallWarn = fmt.Sprintf("a new encoder (%s) delivered no video within %v, so the host restarts it with the old one stopped first", e.cfg, e.after)
	}
	h.restartFor(time.Now(), "the replacement encoder failed while the old one ran")
	return nil
}

func (h *hostSession) addTried(what string) {
	if !slices.Contains(h.tried, what) {
		h.tried = append(h.tried, what)
	}
}

// onNothing handles the session's encoder ending without delivering a
// frame. done is false when the exit is to be counted as an ordinary
// failure (see onEncoderExit); otherwise err ends the session if not nil.
func (h *hostSession) onNothing(now time.Time, e encExit) (done bool, err error) {
	if secure := secureDesktop(); secure != "" {
		// The screen cannot be captured right now, though it could be:
		// Windows shows the secure desktop (a UAC prompt, the lock or
		// sign-in screen, Ctrl+Alt+Del), where Desktop Duplication and
		// GDI see nothing until it closes. That is no reason to end the
		// session, nor to give up on the GPU chain.
		return true, h.pause(now, secure, e.err)
	}
	if h.delivered && !e.stalled && h.pauseTries < maxBlindRetries {
		// The same, for a reason the platform cannot name: a capture that
		// fails at once is tried again a few times.
		return true, h.pause(now, "", e.err)
	}
	if h.recoverNothing(now, e) {
		return true, nil
	}
	if h.delivered && e.stalled && h.pauseTries < maxStallRetries {
		return true, h.pause(now, "", e.err)
	}
	// What failed may have been the shared capture the encoder read: that
	// one reports its own failures when the next encoder attaches.
	if e.shared && len(h.failures) == 0 {
		return false, nil
	}
	return true, h.nothingErr(e)
}

// nothingErr is the error that ends a session whose encoders deliver
// nothing, naming what was tried.
func (h *hostSession) nothingErr(e encExit) error {
	if len(h.tried) == 0 {
		return fmt.Errorf("screen capture/encoding failed: %v", e.err)
	}
	return fmt.Errorf("screen capture/encoding failed: %v (also tried, without a picture: %s)", e.err, strings.Join(h.tried, "; "))
}

// recoverNothing moves the session to the next thing to try after its
// encoder delivered nothing (see the top of this file), and reports
// whether there was one.
func (h *hostSession) recoverNothing(now time.Time, e encExit) bool {
	c := e.cfg
	try := func(what string, warn bool) bool {
		h.addTried(what)
		if warn {
			// (The encoder and capture fallbacks have warnings of their
			// own.)
			h.stallWarn = "an encoder delivered no video, so the host switched to " + what
		}
		slog.Info("desktop: encoder delivered no video; trying something else", "next", what, "stalled", e.stalled, "err", e.err)
		h.noOverlap = true
		h.restartFor(now, "encoder delivered no video: trying "+what)
		return true
	}
	restore := func() bool {
		g := h.good
		if g == nil || h.goodTried || c.enc == nil || g.same(c) {
			return false
		}
		// Once for each configuration that delivered: should it hang
		// now, something else is needed.
		h.goodTried = true
		h.restoreConfig(now, *g, c)
		return try("the last settings that worked ("+g.String()+")", true)
	}
	gpu := func() bool {
		if !e.gpu {
			return false
		}
		// The GPU chain passed its test run but not a session: fall back
		// to the default chain for this session. Later sessions are only
		// kept off it once the default chain has worked (gpuSuspect): a
		// capture failing on both says nothing against the GPU.
		h.noGPU, h.gpuSuspect = true, true
		return try("the CPU path instead of the GPU chain", true)
	}
	capture := func() bool {
		if h.altCapture || h.spec.fallback == nil {
			return false
		}
		alt, err := h.spec.fallback()
		if err != nil {
			slog.Info("desktop: no fallback capture", "err", err)
			return false
		}
		h.altCapture, h.captureSuspect, h.primaryFailed = true, true, h.spec.primaryFailed
		return try(fmt.Sprintf("%s capture instead of %s", captureName(alt), captureName(h.spec)), false)
	}
	rate := func() bool {
		if !c.rate {
			return false
		}
		// The chain passed its test (rateprobe.go) but not this start:
		// off the list, and the same encoder without the filter.
		rateProbeSet(h.rateChainOf(c.backend, c.gpu), errors.New("an encoder with the filter delivered no video"), "")
		return try("the encoder without the frame rate in place", false)
	}
	kf := func() bool {
		if !e.kf || h.kfOff {
			return false
		}
		h.kfOff = true
		return try("the encoder without key frames on demand", true)
	}
	cursor := func() bool {
		if !c.noCursor || h.cursorBroken {
			return false
		}
		h.cursorBroken = true
		return try("the pointer drawn into the video", true)
	}
	encoder := func() bool {
		// A GPU encoder that initialises (the probe runs at 320x240) may
		// still refuse the real size (H.264 hardware encoders stop at
		// about 4096 pixels): try the next encoder. Not for a shared
		// capture, whose failure says nothing about the encoder.
		failed := h.enc.name
		if e.shared {
			return false
		}
		// If its test run would fail now too, what the host knows about
		// it is out of date, and later sessions need not try it.
		retestEncoder(h.ffmpeg, failed)
		if e.stalled && e.fed > 0 && h.enc.hw {
			// Fed and silent: the GPU encoder hangs here (as QSV can in
			// a Windows service's session 0), and its siblings on the
			// same GPU API likely do too; each try costs the viewer
			// firstFrameTimeout.
			h.excluded = append(h.excluded, apiSiblings(failed)...)
		}
		if !h.fallbackEncoder(e.err) {
			return false
		}
		return try(h.enc.name+" instead of "+failed, false)
	}
	roi := func() bool {
		if !c.roi || h.roiOff {
			return false
		}
		h.roiFailed(e.err)
		return try("the whole screen instead of a region of it", true)
	}
	// The filter for frame rates in place is the newest part of a command
	// line and the first to go: before key frames on demand.
	steps := []func() bool{rate, roi, restore, gpu, kf, encoder, capture, cursor}
	switch {
	case e.own:
		// The encoder failed by itself before it took a frame: another
		// encoder before anything else is changed.
		steps = []func() bool{encoder, rate, roi, restore, gpu, kf, capture, cursor}
	case e.stalled && e.fed > 0:
		// Frames went in and nothing came out: the encoder.
		steps = []func() bool{rate, roi, restore, gpu, encoder, kf, cursor}
	case e.stalled:
		// Nothing came out and nothing was said: most likely the capture.
		steps = []func() bool{rate, roi, restore, gpu, capture, kf, cursor, encoder}
	}
	for _, step := range steps {
		if step() {
			return true
		}
	}
	return false
}

// restoreConfig makes g, the configuration of the last encoder that
// delivered, the session's again after an encoder with configuration bad
// delivered nothing.
func (h *hostSession) restoreConfig(now time.Time, g, bad encConfig) {
	if g.enc != h.enc {
		h.enc = g.enc
		h.updateTenBit(h.ctx)
	}
	h.fps, h.bitrate = g.fps, g.bitrate
	if g.fps < bad.fps {
		// adapt would probe the rate that failed again soon.
		h.noteFPSCeil(now, g.fps, fitCeilingLife)
	}
	if bad.gpu && !g.gpu {
		h.noGPU = true
	}
	if bad.kf && !g.kf {
		h.kfOff = true
	}
	if bad.noCursor && !g.noCursor {
		h.cursorBroken = true
	}
	if bad.tenBit && !g.tenBit {
		h.tenBitOff, h.tenBitOK = true, false
	}
	if bad.roi && !g.roi && !h.roiOff {
		h.roiFailed(errors.New("an encoder with a region delivered nothing"))
	}
	h.altCapture = g.altCapture
}

// apiSiblings is the other encoders on the same GPU API as name
// (h264_qsv and av1_qsv for hevc_qsv); none for a software encoder.
func apiSiblings(name string) []string {
	i := strings.LastIndexByte(name, '_')
	if i < 0 {
		return nil
	}
	api := name[i:]
	var out []string
	for _, e := range encoders {
		if e.hw && e.name != name && strings.HasSuffix(e.name, api) {
			out = append(out, e.name)
		}
	}
	return out
}
