package webview

import "testing"

func TestFullScreenStyles(t *testing.T) {
	const (
		wsVisible      = 0x10000000
		wsClipChildren = 0x02000000
		wsExAppWindow  = 0x00040000
	)
	for _, c := range []struct {
		name              string
		style, ex         uint32
		wantStyle, wantEx uint32
	}{
		// What NewWindow makes: an overlapped window, shown.
		{"app window", wsOverlappedWindow | wsVisible, 0, wsPopup | wsVisible, 0},
		// Other styles stay; the frame's edges go.
		{"edges", wsOverlappedWindow | wsVisible | wsClipChildren, wsExWindowEdge | wsExClientEdge | wsExAppWindow,
			wsPopup | wsVisible | wsClipChildren, wsExAppWindow},
		{"all edges", wsOverlappedWindow, wsExDlgModalFrame | wsExWindowEdge | wsExClientEdge | wsExStaticEdge, wsPopup, 0},
		// Already a popup: unchanged.
		{"popup", wsPopup | wsVisible, 0, wsPopup | wsVisible, 0},
	} {
		s, e := fullScreenStyles(c.style, c.ex)
		if s != c.wantStyle || e != c.wantEx {
			t.Errorf("%s: fullScreenStyles(%#x, %#x) = %#x, %#x; want %#x, %#x", c.name, c.style, c.ex, s, e, c.wantStyle, c.wantEx)
		}
	}
}

func TestScreenRectBounds(t *testing.T) {
	for _, c := range []struct {
		name       string
		r          screenRect
		x, y, w, h int32
	}{
		{"primary", screenRect{0, 0, 1920, 1080}, 0, 0, 1920, 1080},
		// A second monitor left of the primary one, its top higher.
		{"left of primary", screenRect{-2560, -360, 0, 1080}, -2560, -360, 2560, 1440},
		{"right of primary", screenRect{1920, 0, 3840, 1200}, 1920, 0, 1920, 1200},
	} {
		x, y, w, h := c.r.bounds()
		if x != c.x || y != c.y || w != c.w || h != c.h {
			t.Errorf("%s: bounds() = %d, %d, %d, %d; want %d, %d, %d, %d", c.name, x, y, w, h, c.x, c.y, c.w, c.h)
		}
	}
}

func TestFullScreenChange(t *testing.T) {
	for _, c := range []struct {
		isOn, wantOn, overlay bool
		enter, leave          bool
	}{
		{false, true, false, true, false},
		{true, false, false, false, true},
		// Told again what it already is (WebView2 repeats itself after a
		// navigation, say): nothing, so the saved place is not lost.
		{true, true, false, false, false},
		{false, false, false, false, false},
		// A banner never goes full screen.
		{false, true, true, false, false},
	} {
		enter, leave := fullScreenChange(c.isOn, c.wantOn, c.overlay)
		if enter != c.enter || leave != c.leave {
			t.Errorf("fullScreenChange(%v, %v, %v) = %v, %v; want %v, %v", c.isOn, c.wantOn, c.overlay, enter, leave, c.enter, c.leave)
		}
	}
}
