package desktop

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/readori/RemoHop/internal/x11disp"
)

// captureSpec says what ffmpeg captures and where input should land.
type captureSpec struct {
	// input are the ffmpeg arguments selecting the capture device,
	// ending with -i.
	input []string
	// noCursor, when set, is input with the mouse pointer left out of
	// the picture, for a client that draws the pointer itself (see
	// cursor.go). It is nil where the capture cannot leave it out.
	noCursor []string
	// filter is a filter chain to run before scaling ("" for none), e.g.
	// downloading GPU frames.
	filter string
	// x, y, width, height is the captured area in host screen pixels
	// (width 0 if unknown). Input coordinates map onto it.
	x, y, width, height int
	// x11 is the X display on Linux, with the credentials to reach it.
	x11 *x11disp.Display
	// env is the environment ffmpeg runs in (nil inherits ours); on Linux
	// it carries DISPLAY and XAUTHORITY for x11grab.
	env     []string
	warning string
	// displays are the host's monitors, when known.
	displays []DisplayInfo
	// all is set when the captured area is the whole virtual desktop, every
	// monitor in one picture.
	all bool
	// screen is, on macOS, the captured display's index in
	// CGGetActiveDisplayList (AVFoundation's "Capture screen N"), which
	// input needs to find the display's geometry in points.
	screen int
	// attach, when set, replaces capturing from a device: the session's
	// ffmpeg reads the screen from the returned pipe (input then describes
	// that stream), fed by a capture shared with other sessions; see
	// capture_hub.go. The caller closes its copy of the pipe once ffmpeg
	// runs and calls release when that ffmpeg is done. cursor is false
	// when the session reads noCursor: the pointer is wanted out of the
	// picture. fed, when not nil, reports how many frames the capture has
	// put into the pipe and the error the capture itself ended with (nil
	// while it runs, or when the session ended it): an encoder that
	// delivered nothing although frames went in failed on its own.
	// kf, when not nil, is an in-band forcer (inbandKeys): the frames'
	// timestamps carry its key frames.
	attach func(fps int, cursor bool, kf *keyForcer) (stdin *os.File, release func(), fed func() (int64, error), err error)
	// inbandKeys: attach writes its frames with timestamps of its own
	// (the capture hub's Matroska stream, mkvpipe.go), so the encoder gets
	// key frames on demand through them, with an in-band forcer, where
	// ffmpeg has no zmq filter.
	inbandKeys bool
	// frames, when set, subscribes an in-process encoder to the same
	// shared capture as attach (macOS: the VideoToolbox encoder,
	// vt_session_darwin.go): it takes NV12 frames of the capture's size
	// from the subscription until it calls release.
	frames func(fps int, cursor bool) (sub *hubSub, release func(), err error)
	// framesFrom names what frames captures ("avfoundation",
	// "screencapturekit") for logs: input then describes the pipe the hub
	// hands an ffmpeg encoder, which in-process encoders never see.
	framesFrom string
	// launch, when set, starts the encoder instead of this process: the
	// Windows service starts it in the console session, where the screen
	// can be duplicated (capture_session_windows.go). It returns the
	// process and its output; what ffmpeg writes to its error output goes
	// to stderr. attach is then nil.
	launch func(ffmpeg string, args []string, stderr io.Writer) (encChild, io.Reader, error)
	// better, when set, reports whether a better capture than this one is
	// available now (the session then restarts, and discovers it): the
	// Windows service's helper capture, taken while the secure desktop
	// was shown, once the user's desktop is back (Desktop Duplication in
	// the console session, capture_session_windows.go). Asked every
	// betterCheckEvery.
	better func() bool
	// cursorShown, when set, reports whether the picture shows the
	// pointer although the session asked for none: a capture shared with
	// a session that needs it there. The pointer reader then reports it
	// hidden, so that the client does not draw a second one.
	cursorShown func() bool
	// gpu, when set, returns a filter chain that feeds enc straight from
	// the capture device's GPU frames, replacing filter, the scaling and
	// the encoder's pixel format conversion, and whether that works on
	// this machine (Windows Desktop Duplication into a GPU encoder). w and
	// h are the output size when the picture is scaled (0 otherwise), and
	// crop the region of the screen to scale to it (zero: the whole
	// screen; see roi.go); a chain that cannot scale or crop says no.
	gpu func(enc *encoder, w, h int, crop Region) (chain string, ok bool)
	// gpuFailed records that an encoder fed by the gpu chain failed in a
	// session, so that the next start uses the default chain.
	gpuFailed func(enc *encoder)
	// backend names the capture for logs and messages ("ddagrab",
	// "gdigrab"); "" means captureName works it out from input.
	backend string
	// fallback, when set, is another way to capture the same screen that
	// works in more places (Windows: GDI instead of Desktop Duplication),
	// for a session whose encoders get no picture from this one (see
	// stall.go). primaryFailed records that this capture delivered
	// nothing where the fallback worked, so that the next sessions start
	// with the fallback.
	fallback      func() (captureSpec, error)
	primaryFailed func()
	// wayland, on a Wayland desktop recorded through Mutter, names the
	// capture whose remote desktop session input goes through
	// (wayland_input_linux.go).
	wayland string
	// stats, when set, reports the capture's own timings (HostStats).
	stats func() (captureStats, bool)
}

// captureStats is what a capture that times itself reports (see the Cap
// fields of HostStats).
type captureStats struct {
	fps, changedFPS, grabMS, pipeMS float64
	dropped                         int
}

// waylandCaptureName is captureSpec.backend for the capture through
// Mutter's screen cast on a Wayland desktop (wayland_linux.go).
const waylandCaptureName = "pipewire"

// injector delivers input events on the host.
type injector interface {
	inject(ev InputEvent) error
	// typeText types text as if on the keyboard, any Unicode. It stops
	// early, without an error, once stop reports true.
	typeText(text string, stop func() bool) error
	// retarget aims pointer coordinates at a newly selected capture area.
	retarget(spec captureSpec)
	// close releases everything still held down and frees resources.
	close()
}

func clamp01(v float64) float64 {
	if !(v >= 0) { // also catches NaN
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// wheelSteps turns fractional notches into whole clicks, keeping the
// remainder so slow trackpad scrolling still adds up.
type wheelAcc struct{ x, y float64 }

func (w *wheelAcc) steps(dx, dy float64) (sx, sy int) {
	if dx != dx || dy != dy { // NaN
		return 0, 0
	}
	w.x += max(min(dx, 50), -50)
	w.y += max(min(dy, 50), -50)
	sx, sy = int(w.x), int(w.y)
	w.x -= float64(sx)
	w.y -= float64(sy)
	return sx, sy
}

// moveAcc turns fractional relative movement (a browser reports it in
// CSS pixels, which need not be whole) into whole pixels, keeping the
// remainder so that slow movement still adds up.
type moveAcc struct{ x, y float64 }

func (m *moveAcc) steps(dx, dy float64) (sx, sy int) {
	if dx != dx || dy != dy { // NaN
		return 0, 0
	}
	m.x += max(min(dx, maxMoveBy), -maxMoveBy)
	m.y += max(min(dy, maxMoveBy), -maxMoveBy)
	sx, sy = int(m.x), int(m.y)
	m.x -= float64(sx)
	m.y -= float64(sy)
	return sx, sy
}

// scaleGPUChain makes a GPU chain (captureSpec.gpu) scale to w x h (w 0:
// not scaled), from the region crop of the screen (zero: all of it), if it
// can: only Quick Sync's video processor scales and crops there; NVENC and
// AMF take the captured textures as they are.
func scaleGPUChain(chain string, w, h int, crop Region) (string, bool) {
	if w <= 0 && crop.whole() {
		return chain, true
	}
	if !strings.Contains(chain, "vpp_qsv=") || w <= 0 {
		return "", false
	}
	opts := fmt.Sprintf("vpp_qsv=w=%d:h=%d:", w, h)
	if !crop.whole() {
		// The video processor crops its input, then scales.
		opts += fmt.Sprintf("cx=%d:cy=%d:cw=%d:ch=%d:", crop.X, crop.Y, crop.W, crop.H)
	}
	return strings.Replace(chain, "vpp_qsv=", opts, 1), true
}

// discoverCaptureFor is discoverCapture for a client that asked for the
// capture in Options.Capture, on a host that offers the choice (choice:
// captureChoice when the session started).
// Tests replace it.
var discoverCaptureFor = func(display, fps int, capture string, choice bool) (captureSpec, error) {
	if choice && capture == CaptureCompatible {
		return discoverCompatCapture(display, fps)
	}
	return discoverCapture(display, fps)
}
