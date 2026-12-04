package desktop

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

// Encoder failure accounting (see docs/design/encoder-failures.md).
//
// An encoder that delivered frames and then exits is a failure. Two rules
// read the list of recent failures:
//
//   - fast: more than fastFailLimit failures within fastFailWindow end the
//     session, as they always have (the encoder cannot run here at all);
//   - a Quick Sync key frame that did not fit the encoder's buffer doubles
//     that buffer for the next encoder (boostQSV), up to qsvBoostMax;
//   - slow: slowFailLimit failures within slowFailWindow, however spaced,
//     move the session off the hardware encoder to a software one, and back
//     to the hardware one after hwRetryFirst (doubling each time it fails
//     again, up to hwRetryMax).
//
// The slow rule is for a steady trickle: right after Windows starts, Quick
// Sync failed every ~10 s for minutes, which the fast rule never caught,
// and every failure paused the picture.
const (
	fastFailWindow = 30 * time.Second
	fastFailLimit  = 3
	slowFailWindow = 3 * time.Minute
	slowFailLimit  = 4
	hwRetryFirst   = 5 * time.Minute
	hwRetryMax     = 40 * time.Minute
	// captureChangeLimit is how many exits for a change of the captured
	// screen within fastFailWindow are restarts, not failures: a display
	// that settles changes a few times, one that keeps changing is broken.
	captureChangeLimit = 3
)

type encFailure struct {
	at  time.Time
	gpu bool
}

// hwFallback is the session's move off a hardware encoder that kept
// failing (onEncoderExit's slow rule).
type hwFallback struct {
	// from is the hardware encoder given up, to the one used instead
	// (nil: there was none, and the session stays on from).
	from, to *encoder
	// held are the encoders excluded for the move (h.excluded), given
	// back on retry.
	held []string
	// warn is the warning the move put in h.encWarn.
	warn string
	// retryAt is when from is tried again (zero: not planned), backoff
	// how long the last wait was.
	retryAt time.Time
	backoff time.Duration
}

// countFailure adds a failure at now to h.failures, dropping those older
// than slowFailWindow, and returns how many there are within
// fastFailWindow and within slowFailWindow (this one included), and how
// many earlier ones within slowFailWindow were on the GPU chain.
func (h *hostSession) countFailure(now time.Time, gpu bool) (fast, slow, gpuBefore int) {
	recent := h.failures[:0]
	for _, f := range h.failures {
		if now.Sub(f.at) >= slowFailWindow {
			continue
		}
		recent = append(recent, f)
		if f.gpu {
			gpuBefore++
		}
		if now.Sub(f.at) < fastFailWindow {
			fast++
		}
	}
	h.failures = append(recent, encFailure{at: now, gpu: gpu})
	return fast + 1, len(h.failures), gpuBefore
}

// captureChangedExit reports whether err, an encoder's error output, says
// the capture stopped because the screen it captures changed: ddagrab
// ends with "Output parameters changed!" when the desktop's size or pixel
// format is not the one it started with (a mode change, or the display
// driver settling after boot). The next encoder captures the screen as it
// is now (startEncoder discovers it anew), so that is no failure.
func captureChangedExit(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Output parameters changed")
}

// onCaptureChanged restarts the session for an encoder that exited
// because the captured screen changed, unless that happened more than
// captureChangeLimit times within fastFailWindow (it is then counted as a
// failure: handled reports false).
func (h *hostSession) onCaptureChanged(now time.Time, e encExit) (handled bool) {
	recent := h.captureChanges[:0]
	for _, t := range h.captureChanges {
		if now.Sub(t) < fastFailWindow {
			recent = append(recent, t)
		}
	}
	h.captureChanges = append(recent, now)
	if len(h.captureChanges) > captureChangeLimit {
		return false
	}
	slog.Info("desktop: the captured screen changed under the encoder; capturing it anew",
		"frames", e.frames, "gpu_chain", e.gpu, "err", e.err)
	h.restartFor(now, "the captured screen changed")
	return true
}

// softwareFallback moves the session from its hardware encoder, which
// failed slow times within slowFailWindow, to the best software encoder,
// and plans a return to the hardware one (checkHWRetry). It reports
// whether it did: not with an encoder the viewer chose, nor without a
// software encoder that works.
func (h *hostSession) softwareFallback(now time.Time, slow int, why error) bool {
	if h.opts.Encoder != "" || h.enc == nil || !h.enc.hw || (h.hwFall != nil && h.hwFall.to == nil) {
		return false
	}
	var held []string
	for _, e := range encoders {
		if e.hw && !slices.Contains(h.excluded, e.name) {
			held = append(held, e.name)
		}
	}
	h.excluded = append(h.excluded, held...)
	req := h.request()
	req.forced = ""
	next, err := selectEncoderFn(h, req)
	if err != nil || next.hw {
		h.excluded = slices.DeleteFunc(h.excluded, func(n string) bool { return slices.Contains(held, n) })
		slog.Info("desktop: the hardware encoder keeps failing, and there is no software encoder to use instead",
			"encoder", h.enc.name, "failures", slow, "window", slowFailWindow, "err", why, "select_err", err)
		h.hwFall = &hwFallback{from: h.enc} // not looked for again in this session
		return false
	}
	backoff := hwRetryFirst
	if h.hwFall != nil && h.hwFall.backoff > 0 && h.hwFall.from == h.enc {
		backoff = min(2*h.hwFall.backoff, hwRetryMax)
	}
	failed := h.enc
	warn := fmt.Sprintf("%s kept failing (%d times in %v), so the host uses %s for now", failed.name, slow, slowFailWindow, next.name)
	slog.Info("desktop: the hardware encoder keeps failing; using a software encoder for now",
		"failed", failed.name, "failures", slow, "window", slowFailWindow, "next", next.name, "retry_in", backoff, "err", why)
	h.hwFall = &hwFallback{from: failed, to: next, held: held, warn: warn, retryAt: now.Add(backoff), backoff: backoff}
	h.switchEncoder(next, warn)
	h.failures = nil
	return true
}

// checkHWRetry goes back to the hardware encoder that softwareFallback
// left once its wait is over, if the session still uses the software
// encoder it moved to and no restart is under way.
func (h *hostSession) checkHWRetry(now time.Time) {
	f := h.hwFall
	if f == nil || f.retryAt.IsZero() || now.Before(f.retryAt) || !h.restartAt.IsZero() || h.next != nil {
		return
	}
	f.retryAt = time.Time{}
	h.excluded = slices.DeleteFunc(h.excluded, func(n string) bool { return slices.Contains(f.held, n) })
	f.held = nil
	if h.enc != f.to {
		return // the session moved on since (another codec, say)
	}
	slog.Info("desktop: trying the hardware encoder again", "encoder", f.from.name, "after", f.backoff)
	if h.encWarn == f.warn {
		h.encWarn = ""
	}
	h.switchEncoder(f.from, h.encWarn)
	// The GPU chain gets another chance too: what failed may have been
	// the start-up condition that made the encoder fail.
	h.noGPU = false
	h.failures = nil
	h.restartFor(now, "trying the hardware encoder again")
}

// switchEncoder makes e the session's encoder, with warn as its warning,
// for the next restart.
func (h *hostSession) switchEncoder(e *encoder, warn string) {
	h.enc = e
	h.encWarn = warn
	if h.opts.Bitrate == 0 {
		h.bitrate = h.targetBitrate()
	}
	if h.ctx != nil {
		h.updateTenBit(h.ctx)
	}
}

// exitClock is the time onEncoderExit counts failures at; a variable for
// tests.
var exitClock = time.Now

// qsvBoostMax is the most qsvBoost grows to: 4 bits a pixel, a third of
// the frame uncompressed in NV12.
const qsvBoostMax = 8

// qsvOverflowExit reports whether err, an exit of a Quick Sync encoder,
// is the failure of a coded frame that did not fit the bitstream buffer
// ffmpeg gives the encoder, which is its rate-control buffer (qsvVBV).
// libavcodec/qsvenc.c does not check the result of
// MFXVideoCORE_SyncOperation: the frame comes back empty and ffmpeg
// reports "Invalid FrameType:0.", then "Error encoding a frame: Invalid
// data found when processing input". The error text kept before exitText
// held only the second, which is taken as the same failure.
func qsvOverflowExit(enc *encoder, err error) bool {
	if enc == nil || !strings.HasSuffix(enc.name, "_qsv") || err == nil {
		return false
	}
	t := err.Error()
	return strings.Contains(t, "Invalid FrameType") ||
		strings.Contains(t, "Error encoding a frame: Invalid data found when processing input")
}

// boostQSV doubles the Quick Sync buffer for the next encoder after e, a
// frame that did not fit it, and reports whether it could.
func (h *hostSession) boostQSV(e encExit) bool {
	if !qsvOverflowExit(h.enc, e.err) || h.qsvBoost >= qsvBoostMax {
		return false
	}
	h.qsvBoost = min(max(2*h.qsvBoost, 2), qsvBoostMax)
	slog.Info("desktop: a coded frame did not fit Quick Sync's buffer; restarting the encoder with a larger one",
		"encoder", h.enc.name, "frames", e.frames, "buffer_times", h.qsvBoost, "gpu_chain", e.gpu, "err", e.err)
	return true
}

// selectEncoderFn picks an encoder for h; a variable for tests.
var selectEncoderFn = func(h *hostSession, req encRequest) (*encoder, error) {
	return selectEncoder(h.ctx, h.ffmpeg, req)
}
