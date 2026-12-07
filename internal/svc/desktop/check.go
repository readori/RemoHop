package desktop

import (
	"errors"
	"fmt"

	"github.com/readori/RemoHop/internal/ffmpeg"
)

// FindFFmpeg is the ffmpeg screen sharing would use and where it comes from
// (ffmpeg.Find), or an error that says how to install it on this system.
func FindFFmpeg() (ffmpeg.Found, error) {
	f, err := ffmpeg.Find()
	if err != nil {
		return f, errors.New(ffmpegMissing + ": screen sharing needs ffmpeg with an H.264 or AV1 encoder. " + installHint())
	}
	return f, nil
}

// CheckScreen looks for the screen a desktop session would capture, as a
// probe does, without capturing: what it found (for example "1920x1080, 2
// monitors"), a warning about it, or why there is none (no X display, no
// permission, ...).
func CheckScreen() (found, warning string, err error) {
	if quietScreen != nil {
		if found, warning, ok, err := quietScreen(); ok {
			return found, warning, err
		}
	}
	spec, err := discoverCapture(0, 30)
	if err != nil {
		return "", "", err
	}
	found = fmt.Sprintf("%dx%d", spec.width, spec.height)
	if spec.width == 0 {
		found = "found"
	}
	if n := len(spec.displays); n > 1 {
		found += fmt.Sprintf(", %d monitors", n)
	}
	if spec.x11 != nil {
		found += " on X display " + spec.x11.Name
	}
	if spec.backend == waylandCaptureName {
		found += " through GNOME's screen cast (Wayland)"
	}
	return found, spec.warning, nil
}

// quietScreen, when set, answers CheckScreen without discovering the
// capture, for a capture whose discovery would ask someone at the host
// (the Wayland desktop portal shows a dialog); ok is false for any other.
var quietScreen func() (found, warning string, ok bool, err error)

// WaylandState says how a Linux host reaches a Wayland desktop
// (docs/design/wayland-host.md).
type WaylandState struct {
	// Setting is REMOHOP_WAYLAND: "mutter", "portal", "auto", or "" for
	// the X11 capture.
	Setting string
	// Wayland says the desktop runs Wayland.
	Wayland bool
	// Backend is what sessions use: "mutter", "portal", or "" for X11
	// (on Wayland, XWayland's windows only).
	Backend string
	// PortalToken says the desktop portal's restore token is stored, so
	// sessions may start without the portal's dialog.
	PortalToken bool
}

// waylandState, when set, reports Wayland.
var waylandState func() WaylandState

// Wayland reports how this host reaches a Wayland desktop: the zero value
// on systems without Wayland.
func Wayland() WaylandState {
	if waylandState == nil {
		return WaylandState{}
	}
	return waylandState()
}
