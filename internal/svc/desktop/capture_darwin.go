package desktop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/ebitengine/purego"

	"github.com/readori/RemoHop/internal/inject"
)

// darwinCaptureInputArgs builds the avfoundation input arguments; capCursor
// is "1" to draw the pointer in the picture, "0" not to.
func darwinCaptureInputArgs(queueOpt bool, fps int, capCursor string, idx int) []string {
	args := []string{"-f", "avfoundation"}
	if queueOpt {
		// A short demuxer queue bounds how stale a captured frame can
		// get when the encoder momentarily falls behind. It is
		// conditional because ffmpeg 9.1+ rejects it as an input option.
		args = append(args, "-thread_queue_size", "2")
	}
	return append(args,
		// The screen's native format. ffmpeg's default (yuv420p) is not
		// offered by screen devices: it would log an error on every
		// start and fall back to a format of its own choosing.
		"-pixel_format", "bgr0",
		"-capture_cursor", capCursor,
		"-framerate", strconv.Itoa(fps),
		"-i", fmt.Sprintf("Capture screen %d:none", idx),
	)
}

// macOS capture uses AVFoundation's screen devices, named "Capture screen N"
// (0-based, in the order of CGGetActiveDisplayList). The host process needs
// the Screen Recording permission (System Settings > Privacy & Security);
// without it macOS still delivers frames, but they show only the desktop
// background and the menu bar, no windows. desktop_darwin_test.go runs the
// pipeline on a real desktop (opt-in).
func discoverCapture(display, fps int) (captureSpec, error) {
	if display == DisplayAll {
		return captureSpec{}, errors.New(allMonitorsMac)
	}
	idx := 0
	if display > 0 {
		idx = display - 1
	}
	ds, err := macDisplaysAwake()
	if err != nil {
		return captureSpec{}, err
	}
	if idx >= len(ds) {
		return captureSpec{}, fmt.Errorf("display %d does not exist (the host has %d)", display, len(ds))
	}
	// cursor is AVFoundation's capture_cursor: whether the picture shows
	// the mouse pointer. Without it the client draws the pointer from
	// what cursor_darwin.go reads.
	queueOpt := captureQueueOption()
	device := func(fps int, cursor bool) []string {
		capCursor := "0"
		if cursor {
			capCursor = "1"
		}
		return darwinCaptureInputArgs(queueOpt, fps, capCursor, idx)
	}
	spec := captureSpec{
		screen:   idx,
		width:    ds[idx].PixelWidth,
		height:   ds[idx].PixelHeight,
		input:    device(fps, true),
		noCursor: device(fps, false),
	}
	// macOS hands the screen to one AVFoundation capture at a time: a
	// second one, started while the first runs, never gets a frame. So the
	// sessions of this host share one capture (capture_hub.go).
	// REMOHOP_MAC_DIRECT_CAPTURE=1 gives every session its own device capture
	// instead, as a way out should the shared one misbehave on some Mac.
	// The shared capture leaves the pointer out only while no session
	// needs it in the picture (see capture_hub.go).
	if w, h := spec.width&^1, spec.height&^1; w > 0 && h > 0 && os.Getenv("REMOHOP_MAC_DIRECT_CAPTURE") != "1" {
		key := fmt.Sprintf("avfoundation:%d", idx)
		// As Matroska where this ffmpeg reads it (every ordinary build
		// does): the frames then carry the hub's timestamps, and with them
		// key frames on demand without the zmq filter, which the ffmpeg
		// RemoHop installs on macOS lacks (mkvpipe.go).
		mkv := false
		if ff, err := ffmpegPath(); err == nil {
			mkv = ffmpegHasDemuxer(ff, "matroska")
		}
		spec.input = hubInput(w, h, fps, mkv)
		spec.noCursor = spec.input
		spec.filter = yuvSource(hubColor)
		spec.inbandKeys = mkv
		// An AVFoundation capture sometimes starts and never delivers a
		// frame: seen when it starts right after the display was woken.
		// ScreenCaptureKit then takes over (on a macOS without it, a fresh AVFoundation
		// capture).
		id := ds[idx].ID
		producer := func(ffmpeg string) hubProducer {
			p := ffmpegProducer(ffmpeg, device, nil, w, h)
			alt := p
			if id != 0 && sckLoad() == nil {
				alt = sckProducer(id, w, h)
			}
			p.alt = &alt
			return p
		}
		spec.attach = func(fps int, cursor bool, kf *keyForcer) (*os.File, func(), func() (int64, error), error) {
			ffmpeg, err := ffmpegPath()
			if err != nil {
				return nil, nil, nil, err
			}
			if kf != nil && !kf.inband {
				kf = nil // a zmq forcer: its socket does the work
			}
			r, release, err := attachProducer(key, producer(ffmpeg), w, h, fps, cursor, hubOut{mkv: mkv, kf: kf})
			return r, release, nil, replacedError(err)
		}
		spec.frames = func(fps int, cursor bool) (*hubSub, func(), error) {
			ffmpeg, err := ffmpegPath()
			if err != nil {
				return nil, nil, err
			}
			sub, release, err := attachFrames(key, producer(ffmpeg), w, h, fps, cursor)
			return sub, release, replacedError(err)
		}
		spec.framesFrom = "avfoundation"
		// REMOHOP_MAC_CAPTURE=sck takes the picture with ScreenCaptureKit
		// instead of AVFoundation (sck_picture_darwin.go), into the same
		// hub output.
		if id != 0 && macSCKPicture() {
			key = fmt.Sprintf("screencapturekit:%d", idx)
			spec.attach = func(fps int, cursor bool, kf *keyForcer) (*os.File, func(), func() (int64, error), error) {
				if _, err := ffmpegPath(); err != nil {
					return nil, nil, nil, err
				}
				if kf != nil && !kf.inband {
					kf = nil
				}
				r, release, err := attachProducer(key, sckProducer(id, w, h), w, h, fps, cursor, hubOut{mkv: mkv, kf: kf})
				return r, release, nil, err
			}
			spec.frames = func(fps int, cursor bool) (*hubSub, func(), error) {
				return attachFrames(key, sckProducer(id, w, h), w, h, fps, cursor)
			}
			spec.framesFrom = "screencapturekit"
		}
		spec.cursorShown = func() bool { return hubShowsCursor(key) }
	}
	for _, d := range ds {
		// Positions in the pixels of each display's own scale.
		sx, sy := 1.0, 1.0
		if d.Width > 0 && d.Height > 0 {
			sx, sy = float64(d.PixelWidth)/d.Width, float64(d.PixelHeight)/d.Height
		}
		spec.displays = append(spec.displays, DisplayInfo{X: int(d.X * sx), Y: int(d.Y * sy), Width: d.PixelWidth, Height: d.PixelHeight})
	}
	switch granted, known := screenCaptureAccess(); {
	case !known:
		spec.warning = "macOS: the host needs the Screen Recording permission for remohop (or the terminal or agent it runs in)"
	case !granted:
		spec.warning = "macOS has not granted the host the Screen Recording permission, so the picture shows only the desktop " +
			"background, without windows: on the host open System Settings > Privacy & Security > Screen Recording, " +
			"enable remohop (or the terminal or agent it runs in) and restart remohop host"
	}
	return spec, nil
}

// ownProgram is this program's file as it was when the program started.
var ownProgram = statProgram()

func statProgram() os.FileInfo {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	fi, err := os.Stat(exe)
	if err != nil {
		return nil
	}
	return fi
}

// replacedError says why a capture failed (err) when this program's file
// was replaced while it ran, by hand or by Homebrew, say: macOS then no
// longer lets it record the screen, although CGPreflightScreenCaptureAccess
// goes on saying that it may, and a capture just delivers nothing.
func replacedError(err error) error {
	if err == nil || ownProgram == nil {
		return err
	}
	if now := statProgram(); now != nil && os.SameFile(ownProgram, now) {
		return err
	}
	return fmt.Errorf("RemoHop was replaced on this Mac while it was running (an update), and macOS does not let the old program record the screen: restart RemoHop there (%w)", err)
}

// macSCKPicture says whether the shared capture takes its picture with
// ScreenCaptureKit: when REMOHOP_MAC_CAPTURE asks for it, or on a Mac
// without ffmpeg that can share its screen without it.
func macSCKPicture() bool {
	if macCaptureSCK() {
		return true
	}
	_, noFF := ffmpegPath()
	return noFF != nil && noFFmpegScreen()
}

// macCaptureSCK says whether REMOHOP_MAC_CAPTURE asks for the
// ScreenCaptureKit picture and this Mac has it.
func macCaptureSCK() bool {
	return strings.EqualFold(os.Getenv("REMOHOP_MAC_CAPTURE"), "sck") && sckLoad() == nil
}

func init() {
	// The capture hub forces its frames to the size it was started with,
	// so after a display mode change the session would go on with the old
	// size, rescaled, and input aimed with the old geometry.
	screenChanged = func(spec captureSpec) bool {
		ds, err := inject.MacDisplays()
		if err != nil || spec.screen < 0 || spec.screen >= len(ds) {
			return false
		}
		d := ds[spec.screen]
		return d.PixelWidth > 0 && (d.PixelWidth != spec.width || d.PixelHeight != spec.height)
	}
}

var (
	screenAccessOnce sync.Once
	// cgPreflightScreenCapture is CGPreflightScreenCaptureAccess (macOS
	// 10.15+): whether this process may record the screen. It never prompts.
	cgPreflightScreenCapture func() bool
)

// screenCaptureAccess reports whether macOS lets this process (and the
// ffmpeg it starts) see the screen's windows; known is false when the
// system cannot say.
func screenCaptureAccess() (granted, known bool) {
	screenAccessOnce.Do(func() {
		lib, err := purego.Dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return
		}
		sym, err := purego.Dlsym(lib, "CGPreflightScreenCaptureAccess")
		if err != nil || sym == 0 {
			return
		}
		purego.RegisterFunc(&cgPreflightScreenCapture, sym)
	})
	if cgPreflightScreenCapture == nil {
		return false, false
	}
	return cgPreflightScreenCapture(), true
}

// newInjector needs the Accessibility permission (inject.Open fails with
// instructions without it). Pointer positions are mapped from the captured
// display's pixels to global points with that display's geometry.
func newInjector(spec captureSpec) (injector, error) {
	inj, err := inject.Open(context.Background(), nil)
	if err != nil {
		return nil, err
	}
	h := &hostInjector{inj: inj, spec: spec, geomFor: macGeometry}
	if h.geom = macGeometry(spec); h.geom == nil {
		inj.Close()
		return nil, fmt.Errorf("cannot find the geometry of display %d for input", spec.screen+1)
	}
	return h, nil
}

// macGeometry is the point geometry of the captured display, nil if it is
// gone.
func macGeometry(spec captureSpec) *inject.DisplayGeometry {
	ds, err := inject.MacDisplays()
	if err != nil || spec.screen < 0 || spec.screen >= len(ds) {
		return nil
	}
	return &ds[spec.screen]
}
