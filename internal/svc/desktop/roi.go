package desktop

import (
	"fmt"
	"log/slog"
	"math"
	"os"
	"strings"
	"time"
)

// Regions of the screen at full resolution (see "Regions" in protocol.go).
//
// The encoder's filter chain crops the screen to the region before it
// scales the picture to the stream's size:
//
//	crop@remohop_roi=w=W:h=H:x=X:y=Y:exact=1,null,scale=w=SW:h=SH
//
// The stream's size SW x SH is given as numbers rather than as the
// expressions of the whole picture (scaleFilter): the scale filter's input
// is now the crop. The null filter between the two is what makes scale
// notice when the crop's size changes: crop sets the size of the link it
// writes to as it takes a command, and scale, reading that link directly,
// would go on with a converter set up for the old size (with ffmpeg 6.1 it
// then delivers nothing more).
//
// A change of region takes effect in one of two ways:
//
//   - By command, where the filter chain runs on the CPU and the encoder
//     takes key frames on demand (keyforce.go) and makes every forced key
//     frame an IDR frame (roiByCommand): the crop's four options and
//     the key frame's timestamp switch go to the zmq filter in one batch,
//     which it applies before the same frame. That frame is the first of
//     the new region and a key frame; the host finds it by its timestamp's
//     parity (kfPTS) and sends the Hello with the new region in front of
//     it. Each such change counts as a generation for the viewer
//     (wireGen), so that frames that came as datagrams wait for their
//     region's Hello as they wait for a new encoder's. The first region of
//     an encoder that has no crop yet takes a restart.
//   - By restart, everywhere else: a new encoder with the crop in its
//     chain replaces the running one, made before break (startEncoder), and
//     its first frame, a key frame, follows its Hello.
//
// Where the crop runs:
//
//   - The CPU chains (x11grab, gdigrab, AVFoundation, the capture hub's
//     frames, and Desktop Duplication's frames downloaded with hwdownload),
//     whatever the encoder: the crop filter, before scale. VAAPI uploads
//     after scaling, so it is one of them.
//   - Desktop Duplication into Quick Sync (the GPU chain): vpp_qsv crops
//     (its cx, cy, cw and ch options) as it scales, on the GPU. Its options
//     take no commands, so every change takes a restart.
//   - Desktop Duplication into NVENC or AMF: their GPU chain hands the
//     captured textures to the encoder as they are and serves only a
//     picture that is not scaled. A scaled picture, and so a region, goes
//     through the CPU chain, as it did before regions.
//
// The phone apps' provided screen (provided.go) has one encoder for every
// viewer and offers no regions. An encoder with a region that delivers
// nothing makes the session go back to the whole screen for good (stall.go),
// and REMOHOP_DESKTOP_ROI=0 on the host turns regions off.
const roiEnv = "REMOHOP_DESKTOP_ROI"

const (
	// roiFilterName names the crop instance region commands go to.
	roiFilterName = "crop@remohop_roi"
	// roiGap spaces out changes of region: each costs a key frame.
	roiGap = 500 * time.Millisecond
)

func roiDisabled() bool { return os.Getenv(roiEnv) == "0" }

// roiHost is a session's state for regions, owned by run's goroutine.
type roiHost struct {
	// roiOff: the session offers no regions (switched off on the host,
	// or an encoder with a region delivered nothing).
	roiOff bool
	// roiCmdOff: a change by command failed; changes take restarts.
	roiCmdOff bool
	// roiWant is the region the viewer asked for last, fitted (zero:
	// the whole screen). roiTarget is the region the encoders are to show:
	// it follows roiWant at most every roiGap, and new encoders start with
	// it.
	roiWant, roiTarget Region
	// roiLast is when roiTarget last changed, roiAt when a change that
	// waits for roiGap is due (zero if none).
	roiLast, roiAt time.Time
	// roiArgs is the region of the encoder whose arguments are being
	// built.
	roiArgs Region
	// roiBumps counts the changes made by command (see wireGen).
	roiBumps int
}

// wireGen is the generation the viewer sees (Hello.Generation and the
// datagrams' header): encoder starts and changes of region by command.
func (h *hostSession) wireGen() int { return h.gen + h.roiBumps }

// roiOffered reports whether the session takes the roi control
// (Hello.ROI): it needs the captured area's size.
func (h *hostSession) roiOffered() bool {
	return !h.roiOff && h.spec.width > 0 && h.spec.height > 0
}

// streamSize is the size the screen is scaled to (as scaleFilter scales
// it).
func (h *hostSession) streamSize() (w, hh int) {
	k := h.scaleFactor()
	return int(float64(h.spec.width)*k/2) * 2, int(float64(h.spec.height)*k/2) * 2
}

// roiFilters crops to r and scales the crop to the stream's size (see the
// top of this file).
func (h *hostSession) roiFilters(r Region) string {
	sw, sh := h.streamSize()
	return fmt.Sprintf("%s=w=%d:h=%d:x=%d:y=%d:exact=1,null,scale=w=%d:h=%d:flags=bilinear", roiFilterName, r.W, r.H, r.X, r.Y, sw, sh) +
		h.cpuColor().scaleOpts()
}

// fitRegion turns the region a viewer asked for (x, y, w, h in screen
// pixels, on a screen of sw x sh scaled to a stream of ow x oh) into the
// one the host crops to: grown about its centre to the stream's aspect
// ratio, so that the picture is never stretched, and to at least the
// stream's size, so that it is never scaled up; inside the screen; and in
// even numbers, which 4:2:0 video needs. The zero Region (the whole
// screen) is the answer to w 0, to anything that is not a number, to a
// stream that is not scaled down, and to a region as large as the screen.
func fitRegion(x, y, w, h float64, sw, sh, ow, oh int) Region {
	for _, v := range []float64{x, y, w, h} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return Region{}
		}
	}
	if w <= 0 || h <= 0 || ow <= 0 || oh <= 0 || ow >= sw || oh >= sh {
		return Region{}
	}
	a := float64(ow) / float64(oh)
	cx, cy := x+w/2, y+h/2
	// The width follows the height where the height asks for more than
	// rounding to even numbers explains, so that a fitted region fits to
	// itself.
	if h*a > w+2*a+2 {
		w = h * a
	}
	w = max(w, float64(ow))
	if w >= float64(sw) || w/a >= float64(sh) {
		return Region{}
	}
	r := Region{W: int(math.Round(w/2)) * 2}
	r.H = int(math.Round(float64(r.W)/a/2)) * 2
	if r.W >= sw || r.H >= sh {
		return Region{}
	}
	place := func(c float64, size, screen int) int {
		v := int(math.Round(math.Max(math.Min(c-float64(size)/2, float64(screen-size)), 0)))
		return v &^ 1
	}
	r.X, r.Y = place(cx, r.W, sw), place(cy, r.H, sh)
	return r
}

// onROI handles the viewer's roi control.
func (h *hostSession) onROI(now time.Time, c Control) {
	if !h.roiOffered() {
		return
	}
	sw, sh := h.streamSize()
	h.roiWant = fitRegion(c.X, c.Y, c.W, c.H, h.spec.width, h.spec.height, sw, sh)
	h.applyROI(now)
}

// applyROI makes the region last asked for the encoders' if roiGap allows,
// or arranges for it when it does (roiAt).
func (h *hostSession) applyROI(now time.Time) {
	h.roiAt = time.Time{}
	if h.roiWant == h.roiTarget {
		return
	}
	if due := h.roiLast.Add(roiGap); now.Before(due) {
		h.roiAt = due
		return
	}
	h.roiLast, h.roiTarget = now, h.roiWant
	if h.roiCommand(now) {
		return
	}
	h.noteWhy("the viewer zoomed: another region of the screen")
	h.scheduleRestartGap(now, now, roiGap)
}

// roiByCommand reports whether e's region may change by command. A
// change takes effect on the next frame whether or not the encoder makes
// it a key frame, so encoders that may not (SVT-AV1, which ignores forced
// key frames in some versions; AMF and Media Foundation, which may code an
// I frame that is not an IDR frame; see keyforce.go) get restarts.
func roiByCommand(e *encoder) bool {
	return e.name != "libsvtav1" && !strings.HasSuffix(e.name, "_amf") && e.name != "h264_mf"
}

// roiCommand changes the running encoder's region by command, if it can
// take one (see the top of this file).
func (h *hostSession) roiCommand(now time.Time) bool {
	p := h.proc
	if p == nil || !p.roiCmd || h.roiCmdOff || h.next != nil || !h.restartAt.IsZero() || p.bitrate != h.bitrate || !h.canForce() {
		return false
	}
	if h.forceAsked.IsZero() {
		h.forceAsked = now
	}
	h.forcedKeys++
	h.forceSeq = p.kf.requestRegion(h.roiTarget)
	return true
}

// roiKeyFrame runs for each key frame of an encoder that takes region
// commands: the first one of a region the crop filter took starts it.
func (h *hostSession) roiKeyFrame(f *encFrame) {
	p := h.proc
	a := p.kf.roiDone.Load()
	if a == nil || a.seq <= p.roiSeen {
		return
	}
	if odd := (f.ptsUS/1000)%2 != 0; odd != a.odd {
		return // a key frame from before the change
	}
	p.roiSeen = a.seq
	if a.r != p.region {
		p.region = a.r
		h.roiBumps++
	}
}

// roiReset makes the session show the whole screen again: the screen or
// the stream changed size, so the region asked for no longer fits (the
// viewer asks again after the next Hello).
func (h *hostSession) roiReset(why string) {
	if h.roiWant.whole() && h.roiTarget.whole() {
		return
	}
	slog.Debug("desktop: back to the whole screen", "why", why)
	h.roiWant, h.roiTarget, h.roiAt = Region{}, Region{}, time.Time{}
}

// regionText describes r for logs.
func regionText(r Region) string {
	if r.whole() {
		return "the whole screen"
	}
	return fmt.Sprintf("%dx%d at %d,%d", r.W, r.H, r.X, r.Y)
}

// roiFailed turns regions off for the rest of the session after an
// encoder with one failed.
func (h *hostSession) roiFailed(err error) {
	slog.Info("desktop: an encoder with a region of the screen failed; showing the whole screen from now on", "err", err)
	h.roiOff = true
	h.roiReset("regions failed")
}
