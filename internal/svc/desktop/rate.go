package desktop

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"os"
	"strconv"
	"sync"
	"time"
)

// The frame rate in place.
//
// ffmpeg cannot change a running encoder's bitrate or frame rate, so every
// step of the rate adaptation (host.go: onCongestion, adapt) was an encoder
// restart: a new process, a new capture and a key frame, on a path that
// had just shown it was congested. A restart's key frame often brought the
// next congestion, and the next restart: in the weak-network benchmark
// (TestWeakNetReportXvfb) a 2 Mbit/s link took three to five restarts in
// 40 s and a probe back up cost two each time.
//
// What ffmpeg can do is drop frames in front of the encoder on command.
// The encoder's filter chain, behind the filters for key frames on demand
// (keyforce.go), has
//
//	shuffleframes@remohop_fps=mapping=-1:enable=<expression>
//
// shuffleframes with the mapping -1 drops every frame, and like every
// filter with timeline support it does nothing at all, and passes every
// frame, while its enable expression is zero. That expression
// can be replaced through the zmq socket ("enable" is a command every such
// filter takes), and it may keep state between frames (st and ld): the one
// used here passes a frame when the next one is due at the frame rate
// asked for, and drops the others. So one command changes the frame rate
// from the next frame on, to any rate up to the capture's, with no
// restart, no key frame and no new Hello.
//
// The bitrate follows the frame rate. The encoders are told their frame
// rate and bitrate when they start and budget bits per frame from the two;
// they do not look at the timestamps (ffmpeg's libx264 wrapper switches
// x264's use of them off). Fewer frames at the same bits per frame is a
// lower bitrate. Measured with libx264 and libx265 at 3 Mbit/s and 60 fps
// on a moving 720p picture: 3.05 Mbit/s with every frame, 1.56 at 30 fps,
// 2.22 at 45 fps, and 3.0 again with every frame, each from the frame
// after the command. (An encoder that goes by the timestamps would keep
// its bitrate and spend it on fewer, better frames; the session then
// lowers its bitrate with a restart, as before.)
//
// So the session's two rates, the frame rate the viewer and the pipeline
// take (h.fps) and the bitrate the path takes (h.bitrate), are served by
// the running encoder where they can be (inPlace): it passes as many
// frames a second as both allow at the bits per frame it was started
// with. Less bitrate is fewer frames of the same sharpness, from one frame
// to the next. A restart is left for when that would take the frame rate
// below inPlaceMin of what the viewer asked for (then the bits per frame
// come down instead), for more bits per frame (when the bitrate has grown
// inPlaceOver past what the encoder gives at the full frame rate or,
// where the bitrate follows the path, has stayed at the most it gives:
// pathctl.go), and for everything else that needs one. An encoder started
// while the bitrate is below its target starts inPlaceMid of the way: with
// more bits per frame than the bitrate allows at the full frame rate, and
// so with room in place both ways.
//
// rateInPlaceEnv set to 0 on the host, an ffmpeg without key frames on
// demand, or a filter chain in which this is not known to work
// (rateprobe.go) keep the restarts, and the encoder's filters as they were
// before there was this one.
const rateInPlaceEnv = "REMOHOP_RATE_IN_PLACE"

const (
	// rateFilterName names the filter instance the commands go to. It is
	// shuffleframes, not framestep: framestep divides the frame rate it
	// passes on by its step, so that the encoder was told it ran at next
	// to 0 fps (Quick Sync's H.264 encoder refused to run, its HEVC
	// encoder ignored forced key frames, and libx264 budgeted bits by
	// the buffer alone); shuffleframes leaves the frame rate as it is.
	rateFilterName = "shuffleframes@remohop_fps"
	// inPlaceMin: the running encoder is slowed down to this share of the
	// frame rate the viewer asked for at most; below it the bits per
	// frame are lowered with a restart.
	inPlaceMin = 0.5
	// inPlaceMid: an encoder started below the target bitrate runs at
	// this share of the session's frame rate, with bits per frame to
	// match, so that the bitrate can go up by a third and down by a third
	// without another restart.
	inPlaceMid = 0.75
	// inPlaceOver: a bitrate this far above what the running encoder gives
	// at the session's frame rate takes a restart, for more bits per
	// frame.
	inPlaceOver = 1.2
)

// rateInPlaceOff reports whether the host's owner turned the frame rate in
// place off.
func rateInPlaceOff() bool { return os.Getenv(rateInPlaceEnv) == "0" }

// rateExpr is the filter's enable expression for fps frames a second (0:
// every frame). It is evaluated for every frame, more than once by some
// versions of ffmpeg, with t the frame's time in seconds: zero passes the
// frame. Variable 0 holds when the next frame is due and variable 1 the
// time of the last frame passed, so that a second evaluation for the same
// frame gives the same answer. A frame passes when it is due (or 2 ms
// short of it: capture times jitter), and the next is due a frame period
// after this one was, or now if that is already past: the rate holds on
// average, whatever rate the frames come at (45 fps from a capture at 60
// is three frames in four), and nothing is made up for after a pause. A
// frame without a time passes.
// rateFilter is the filter that drops frames, starting at fps (0: every
// frame).
func rateFilter(fps float64) string {
	return rateFilterName + "=mapping=-1:enable=" + filterEscape(rateExpr(fps))
}

func rateExpr(fps float64) string {
	if fps <= 0 {
		return "0"
	}
	period := strconv.FormatFloat(1/fps, 'f', 6, 64)
	return "if(isnan(t)+eq(t,ld(1)),0,if(gte(t+0.002,ld(0)),0*st(1,t)*st(0,max(ld(0)+" + period + ",t)),1))"
}

// rateReq is a frame rate asked of the encoder's filters (0: every frame);
// seq counts them.
type rateReq struct {
	seq int64
	fps float64
}

// setRate asks the encoder's filters to pass fps frames a second (0: every
// frame) from the next frame on, and returns the request's number (see
// rateDone). A newer rate replaces one that has not been sent.
func (k *keyForcer) setRate(fps float64) int64 {
	n := k.rateN.Add(1)
	k.rateWant.Store(&rateReq{seq: n, fps: fps})
	select {
	case k.rateCh <- struct{}{}:
	default:
	}
	return n
}

// canRate reports whether the running encoder takes frame rates by
// command: it was started with the filter for them (in a chain where that
// is known to work, rateprobe.go) and its command socket is connected.
// Filters that refuse a command after all take the chain off the list.
func (h *hostSession) canRate() bool {
	if h.rateOff || h.proc == nil || !h.proc.rateOK || !h.canForce() {
		return false
	}
	if h.proc.kf.rateBroken.Load() {
		rateProbeSet(h.rateChainOf(h.proc.cfg.backend, h.proc.gpu), errors.New("the filter refused a command in a session"), "")
		return false
	}
	return true
}

// rateOffLogged: the owner's switch was logged.
var rateOffLogged sync.Once

// checkRate runs periodically: an encoder whose filters refused the frame
// rate it was last told still passes the one before, so the session's
// rates take a restart after all.
func (h *hostSession) checkRate(now time.Time) {
	p := h.proc
	if p == nil || p.kf == nil || !p.kf.rateBroken.Load() || p.refused {
		return
	}
	p.refused = true
	h.canRate() // takes the chain off the list
	h.restartFor(now, "the encoder's filters refused a frame rate")
}

// curFPS is the frame rate the running encoder is asked for now: the
// session's, or less where the bitrate holds it down in place.
func (h *hostSession) curFPS() int {
	if h.proc != nil && h.proc.rate > 0 {
		return min(h.fps, h.proc.rate)
	}
	return h.fps
}

// encoderFPS is the highest frame rate the running encoder may come to
// pass without a restart: the one it was started for.
func (h *hostSession) encoderFPS() int {
	if h.proc != nil {
		return max(h.fps, h.proc.fps)
	}
	return h.fps
}

// inPlace is the frame rate at which the running encoder gives the session
// its frame rate and bitrate, and whether it can (see the top of this
// file); if not, that takes a restart, and rate is what the running
// encoder may be held to until then (0: as it is).
func (h *hostSession) inPlace() (rate int, ok bool) {
	p := h.proc
	if p == nil {
		return 0, false
	}
	if !h.canRate() {
		// As it was started, or not at all.
		if p.fps == h.fps && p.bitrate == h.bitrate && p.rate == p.fps {
			return p.rate, true
		}
		return 0, false
	}
	if h.fps > p.fps {
		return 0, false
	}
	perFrame := float64(p.bitrate) / float64(p.fps)
	rate = h.fps
	if byBitrate := float64(h.bitrate) / perFrame; byBitrate < float64(rate) {
		rate = int(math.Round(byBitrate))
	}
	if rate < h.leastInPlace() {
		return max(rate, min(h.fps, minAdaptFPS)), false
	}
	// A bitrate the viewer chose is a limit, not a target: fewer frames
	// of the same sharpness stay below it. And where the bitrate follows
	// the path in place, more bits per frame come when it has stayed at
	// the top (pathctl.go).
	if h.opts.Bitrate == 0 && !h.pathControlled() && float64(h.bitrate) > inPlaceOver*perFrame*float64(h.fps) {
		return 0, false
	}
	// Fewer frames while a queue on the path drains (pathctl.go).
	switch h.path.level {
	case pathDrip:
		rate = max(min(rate, minAdaptFPS), int(math.Round(float64(rate)*pathDrain)))
	case pathPause:
		rate = min(rate, minAdaptFPS)
	}
	return rate, true
}

// leastInPlace is the lowest frame rate the bitrate may hold the running
// encoder down to: inPlaceMin of the frame rate the viewer asked for, or
// the session's own where that is lower already.
func (h *hostSession) leastInPlace() int {
	return min(h.fps, max(minAdaptFPS, int(math.Ceil(float64(h.opts.FPS)*inPlaceMin))))
}

// served reports whether the running encoder gives the session its frame
// rate and bitrate as it runs now.
func (h *hostSession) served() bool {
	rate, ok := h.inPlace()
	return ok && rate == h.proc.rate
}

// setRate has the running encoder pass rate frames a second from the next
// frame on.
func (h *hostSession) setRate(now time.Time, rate int, why string) {
	p := h.proc
	if rate == p.rate {
		return
	}
	fps := float64(rate)
	if rate >= p.fps {
		fps = 0
	}
	p.kf.setRate(fps)
	// Every decrease of the bitrate is in the log; the climb back, in many
	// small steps, and frames held back for a moment only when asked for.
	level := slog.LevelDebug
	if logged := h.rateLogged; rate < p.rate && h.bitrate != logged && (logged != 0 || h.bitrate != p.bitrate) {
		level = slog.LevelInfo
	}
	h.rateLogged = h.bitrate
	slog.Log(context.Background(), level, "desktop: frame rate changed in place", "gen", p.gen, "from", p.rate, "to", rate, "encoder_fps", p.fps,
		"bitrate", h.bitrate, "encoder_bitrate", p.bitrate, "reason", why, "changes_before", h.rateChanges,
		"ack_ms", h.acks.srtt.Milliseconds(), "ack_floor_ms", h.acks.floor(now).Milliseconds())
	p.rate = rate
	h.rateChanges++
	h.rateWhy = why
	// The pipeline's throughput is judged against the new rate (fitRate).
	h.encWinStart, h.encWinFrames, h.encWinPipe, h.encWinPipeN, h.slowSince = now, 0, 0, 0, time.Time{}
}

// rateChanged applies a frame rate or bitrate the adaptation changed: in
// place where the running encoder can serve it, else with a restart.
func (h *hostSession) rateChanged(now time.Time, why string) {
	if rate, ok := h.inPlace(); ok && h.next == nil && (h.restartAt.IsZero() || h.rateOnly) {
		h.setRate(now, rate, why)
		if h.rateOnly {
			// The restart that waited was for a rate too.
			h.restartAt, h.rateOnly, h.restartWhy = time.Time{}, false, nil
		}
		return
	}
	only := h.restartAt.IsZero() || h.rateOnly
	if rate, _ := h.inPlace(); rate > 0 && rate < h.proc.rate && h.next == nil {
		// Until the encoder with fewer bits per frame takes over, this one
		// codes as few frames as the bitrate allows.
		h.setRate(now, rate, why)
	}
	h.restartFor(now, why)
	h.rateOnly = only
}

// startRates are the bitrate and frame rate to start an encoder with and
// the frame rate it is to pass from its first frame on (rate: the frame
// rate itself for every frame), for the session's rates now; inPlace says
// whether the encoder will take frame rates by command. Without that, and
// at or above the target bitrate, they are the session's own. Below the
// target, the encoder gets more bits per frame than the bitrate allows at
// the full frame rate and passes inPlaceMid of the frames (see the top of
// this file).
func (h *hostSession) startRates(inPlace bool) (bitrate int64, rate int) {
	if !inPlace || h.opts.Bitrate != 0 || h.bitrate >= h.targetBitrate() {
		return h.bitrate, h.fps
	}
	rate = max(h.leastInPlace(), int(math.Round(float64(h.fps)*inPlaceMid)))
	if rate >= h.fps {
		return h.bitrate, h.fps
	}
	bitrate = min(h.targetBitrate(), int64(float64(h.bitrate)*float64(h.fps)/float64(rate)))
	// Where the target capped the bits per frame, more frames fit.
	rate = min(h.fps, int(math.Round(float64(h.bitrate)*float64(h.fps)/float64(bitrate))))
	return bitrate, rate
}
