// Package nativeui is the interface of the desktop app's native windows:
// the types internal/desktop programs against, and the registration
// through which internal/webview provides them. Only the desktop app's
// binary (cmd/remohop-quick) links internal/webview; in any other binary
// (the static remohop command line tool) nothing is registered, Probe
// reports ErrUnavailable and the app falls back to a browser window.
package nativeui

import (
	"errors"
	"fmt"
	"math"
)

// ErrUnavailable means this system has no usable native web view: no
// WebView2 runtime on Windows, no WebKitGTK library on Linux, an unknown
// platform. Callers fall back to a browser window.
var ErrUnavailable = errors.New("webview: no native web view on this system")

// Config configures Run.
type Config struct {
	// AppID names the program to the windowing system: the Linux
	// application name that .desktop files match (WM_CLASS) and the
	// AppIndicator ID.
	AppID string
	// DataDir is where the web engine keeps its profile (cache, local
	// storage). WebView2 needs one it can write; the others ignore it.
	DataDir string
	// IconPNG is the tray icon on Linux and macOS (macOS draws it as a
	// template image: only its alpha channel counts).
	IconPNG []byte
	// TemplatePNG, if set, is the macOS tray icon instead of IconPNG.
	TemplatePNG []byte
	// OnReopen runs when the user asks for the program again while it
	// runs without a visible window (macOS: a click on its Dock icon).
	OnReopen func()
	// OnQuitRequest, if set, runs when the system asks the program to
	// quit (macOS: Quit in the menu or the Dock) instead of quitting; the
	// program calls App.Quit when it is ready.
	OnQuitRequest func()
}

// App is the running native application.
type App interface {
	// NewWindow opens a window showing o.URL.
	NewWindow(o Options) (Window, error)
	// Dispatch runs fn on the UI thread. It may be called from any
	// goroutine, and returns at once.
	Dispatch(fn func())
	// SetTray shows (or with nil removes) the tray icon. It fails where
	// the system has no tray (a Linux desktop without AppIndicator
	// support): callers must then not hide their last window.
	SetTray(t *Tray) error
	// Quit ends Run.
	Quit()
}

// Notifier is an App that can also show a notification from its tray
// icon (a balloon or toast on Windows, a notification from the
// Notification Center on macOS or the desktop's notification service on
// Linux), for when its window may not be
// seen: hidden in the tray, or behind other windows because the system
// does not let a background program come to the front.
type Notifier interface {
	Notify(title, text string)
}

// Options configure a window.
type Options struct {
	Title  string
	URL    string
	Width  int // logical pixels; 0 means 960
	Height int // 0 means 680
	// MinWidth and MinHeight bound resizing (0: no bound).
	MinWidth, MinHeight int
	// ScaleWidth and ScaleHeight are the size the page is laid out for (0:
	// the page is not scaled). In a larger or smaller window the whole page
	// is drawn larger or smaller with it, see PageZoom.
	ScaleWidth, ScaleHeight int
	// OnClose runs when the user asks to close the window. Returning false
	// keeps it open (the caller may hide it instead); true closes it.
	// Nil closes it.
	OnClose func() bool
	// Hidden creates the window without showing it.
	Hidden bool
	// Overlay makes a small undecorated window that stays above the
	// others and out of the task bar, in the bottom-right corner of the
	// work area (where notifications appear, clear of the app's own
	// window and tab bar): the "this computer is being controlled" banner.
	Overlay bool
	// Corner is the work area's corner an Overlay window starts in
	// (zero: bottom right).
	Corner Corner
	// Background and DarkBackground are the page's own background
	// colours ("#rrggbb") in light and dark mode. The window shows the one
	// that applies until the page has drawn, instead of the web engine's
	// white. Empty: the engine's default.
	Background, DarkBackground string
	// Theme picks between them: "light", "dark", or "" for the system's
	// setting.
	Theme string
}

// BackgroundFor returns the colour the window should show before its page
// has drawn, given whether the system is in dark mode, and whether that
// colour is the dark one (for a dark title bar). ok is false when no valid
// colour applies.
func (o *Options) BackgroundFor(systemDark bool) (rgb [3]uint8, dark, ok bool) {
	dark = o.Theme == "dark" || (o.Theme != "light" && systemDark)
	c := o.Background
	if dark {
		c = o.DarkBackground
	}
	rgb, ok = ParseColor(c)
	if !ok {
		return rgb, false, false
	}
	return rgb, dark, true
}

// ParseColor reads "#rrggbb".
func ParseColor(s string) (rgb [3]uint8, ok bool) {
	if len(s) != 7 || s[0] != '#' {
		return rgb, false
	}
	for i := range rgb {
		hi, lo := hexVal(s[1+2*i]), hexVal(s[2+2*i])
		if hi < 0 || lo < 0 {
			return [3]uint8{}, false
		}
		rgb[i] = uint8(hi<<4 | lo)
	}
	return rgb, true
}

func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

// Window is a native window with a web view.
type Window interface {
	Navigate(url string)
	SetTitle(title string)
	// Show shows the window and brings it to the front.
	Show()
	Hide()
	// Close closes the window for good.
	Close()
}

// Corner is a corner of the work area, where an Overlay window sits.
type Corner string

// The corners. The zero value is the bottom right, where notifications
// appear.
const (
	BottomRight Corner = ""
	BottomLeft  Corner = "bl"
	TopRight    Corner = "tr"
	TopLeft     Corner = "tl"
)

// ParseCorner reads "br", "bl", "tr" or "tl" ("" is "br").
func ParseCorner(s string) (Corner, bool) {
	switch s {
	case "", "br":
		return BottomRight, true
	case "bl", "tr", "tl":
		return Corner(s), true
	}
	return BottomRight, false
}

// String is the corner as ParseCorner reads it.
func (c Corner) String() string {
	if c == BottomRight {
		return "br"
	}
	return string(c)
}

// OverlayTabWidth is the widest Overlay window, in logical pixels, that
// counts as a tab on the screen's edge (see OverlayOffset).
const OverlayTabWidth = 28

// OverlayOffset is where an Overlay window of width x height goes in an
// area of aw x ah (the work area), from the area's top-left corner, in the
// same units, margin away from the area's edges. A window larger than the
// area is kept at its top-left edge.
//
// A window no wider than OverlayTabWidth is a tab: it sits on the area's
// left or right edge itself, with no margin on that side.
func OverlayOffset(c Corner, aw, ah, width, height, margin int) (dx, dy int) {
	side := margin
	if width <= OverlayTabWidth {
		side = 0
	}
	dx, dy = aw-width-side, ah-height-margin
	if c == BottomLeft || c == TopLeft {
		dx = side
	}
	if c == TopRight || c == TopLeft {
		dy = margin
	}
	return max(dx, 0), max(dy, 0)
}

// Placer is implemented by the windows of a system that can move an
// Overlay window: Place puts it, resized to width x height logical pixels,
// in corner c of the work area it starts in. Called on the UI thread; on a
// window that is not an Overlay it does nothing.
type Placer interface {
	Place(c Corner, width, height int)
}

// Tray is a status-area icon with a menu.
type Tray struct {
	Tooltip string
	// OnActivate runs on a click on the icon itself, where the platform
	// tells a click from opening the menu (Windows; on macOS and Linux
	// the menu opens).
	OnActivate func()
	Menu       []MenuItem
}

// MenuItem is a tray menu entry; a zero Label is a separator.
type MenuItem struct {
	Label    string
	Disabled bool
	OnClick  func()
}

// Info describes the native web view of this system.
type Info struct {
	// Engine is "WebView2", "WKWebView" or "WebKitGTK".
	Engine string
	// Version is the engine's version where the system says.
	Version string
}

var (
	probeFn func() (Info, error)
	runFn   func(Config, func(App)) error
)

// Register installs the native implementation (internal/webview does, from
// init).
func Register(probe func() (Info, error), run func(Config, func(App)) error) {
	probeFn, runFn = probe, run
}

// Probe reports whether Run can show native windows here, without
// creating any. ErrUnavailable (possibly wrapped) means it cannot.
func Probe() (Info, error) {
	if probeFn == nil {
		return Info{}, fmt.Errorf("%w (this program has no native windows)", ErrUnavailable)
	}
	return probeFn()
}

// Run starts the native application, calls setup on the UI thread and runs
// the event loop until App.Quit. It must be called from the main goroutine.
// If the system has no native web view it returns an error wrapping
// ErrUnavailable without calling setup.
func Run(cfg Config, setup func(App)) error {
	if runFn == nil {
		return fmt.Errorf("%w (this program has no native windows)", ErrUnavailable)
	}
	return runFn(cfg, setup)
}

// The zooms PageZoom keeps to. Below MinPageZoom small text can no longer
// be read; above MaxPageZoom a page on a very large screen only wastes it.
const (
	MinPageZoom = 0.8
	MaxPageZoom = 2.0
)

// PageZoom is the zoom at which the page fills a window whose content is
// w x h logical pixels as it fills one of ScaleWidth x ScaleHeight: the
// smaller of the two ratios, so that the page never has less room, in its
// own pixels, than it is laid out for, and its layout stays the same at
// every size. It is in whole percents, so that dragging a window's edge does
// not lay the page out anew for every pixel. ok is false for a window whose
// page is not scaled, or that has no size (minimised).
func (o *Options) PageZoom(w, h float64) (zoom float64, ok bool) {
	if o.ScaleWidth <= 0 || o.ScaleHeight <= 0 || w <= 0 || h <= 0 {
		return 1, false
	}
	z := min(w/float64(o.ScaleWidth), h/float64(o.ScaleHeight))
	// The small addition is for ratios that floating point puts just below
	// a whole percent.
	z = math.Floor(z*100+1e-6) / 100
	return min(max(z, MinPageZoom), MaxPageZoom), true
}

// Size is the window size o asks for, with defaults.
func (o *Options) Size() (w, h int) {
	w, h = o.Width, o.Height
	if w <= 0 {
		w = 960
	}
	if h <= 0 {
		h = 680
	}
	return w, h
}

// FitArea shrinks a window's size, and its minimum size, to fit a work
// area of areaW x areaH (the screen minus task bar, Dock or panels, in the
// same units). A window takes at most 92% of the area, so its edges stay
// clear of them; the minimum never exceeds the area. A zero area (unknown)
// leaves everything as it is. The overlay banner does not use it: it has
// its own fixed size.
func FitArea(w, h, minW, minH, areaW, areaH int) (int, int, int, int) {
	if areaW <= 0 || areaH <= 0 {
		return w, h, minW, minH
	}
	maxW, maxH := areaW*92/100, areaH*92/100
	w, h = min(w, maxW), min(h, maxH)
	minW, minH = min(minW, areaW), min(minH, areaH)
	return max(w, minW), max(h, minH), minW, minH
}
