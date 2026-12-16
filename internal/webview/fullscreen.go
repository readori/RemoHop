package webview

// Full screen for an element of the page (the remote desktop viewer's Full
// screen button, or F11 there): on Windows the window around the web view
// becomes a borderless window over the whole monitor it is on, taskbar
// included, and goes back to its old style, size and place when the page
// leaves full screen (fullscreen_windows.go). The arithmetic is here, away
// from the system calls, so that its tests run on every platform.

// Window styles (winuser.h).
const (
	wsOverlappedWindow = 0x00CF0000 // caption, system menu, sizing border, minimise and maximise boxes
	wsPopup            = 0x80000000

	wsExDlgModalFrame = 0x00000001
	wsExWindowEdge    = 0x00000100
	wsExClientEdge    = 0x00000200
	wsExStaticEdge    = 0x00020000
)

// screenRect is a RECT: a rectangle on the screen, in physical pixels.
type screenRect struct{ Left, Top, Right, Bottom int32 }

// bounds gives the rectangle as SetWindowPos takes it: where its top left
// corner is, and its width and height. A monitor left of or above the
// primary one has negative coordinates.
func (r screenRect) bounds() (x, y, w, h int32) {
	return r.Left, r.Top, r.Right - r.Left, r.Bottom - r.Top
}

// fullScreenStyles gives a window's styles for full screen: no title bar,
// border or sizing frame (a popup window), and no edges, so that its client
// area, the web view, is the whole window. Everything else (visible,
// disabled, clipping) stays as it was.
func fullScreenStyles(style, ex uint32) (uint32, uint32) {
	return style&^wsOverlappedWindow | wsPopup,
		ex &^ (wsExDlgModalFrame | wsExWindowEdge | wsExClientEdge | wsExStaticEdge)
}

// fullScreenChange says what a window does when its page reports full
// screen on or off: go into full screen (enter), come back from it
// (leave), or nothing, when it already is where the page asks. A banner
// (an overlay window) never goes full screen.
func fullScreenChange(isOn, wantOn, overlay bool) (enter, leave bool) {
	if overlay || isOn == wantOn {
		return false, false
	}
	return wantOn, !wantOn
}
