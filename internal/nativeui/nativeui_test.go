package nativeui

import (
	"errors"
	"testing"
)

// Without internal/webview (this test binary, the remohop command) nothing
// is registered: the app must fall back to a browser.
func TestUnregistered(t *testing.T) {
	if _, err := Probe(); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Probe: %v", err)
	}
	called := false
	if err := Run(Config{}, func(App) { called = true }); !errors.Is(err, ErrUnavailable) || called {
		t.Fatalf("Run: %v (setup called: %v)", err, called)
	}
}

func TestSize(t *testing.T) {
	if w, h := (&Options{}).Size(); w != 960 || h != 680 {
		t.Fatalf("default size %dx%d", w, h)
	}
	if w, h := (&Options{Width: 420, Height: 56}).Size(); w != 420 || h != 56 {
		t.Fatalf("size %dx%d", w, h)
	}
}

func TestFitArea(t *testing.T) {
	for _, c := range []struct {
		w, h, minW, minH, aw, ah int
		want                     [4]int
	}{
		{1280, 800, 800, 600, 1920, 1040, [4]int{1280, 800, 800, 600}}, // fits
		{1280, 800, 800, 600, 1366, 728, [4]int{1256, 669, 800, 600}},  // a 1366x768 laptop
		{1280, 800, 800, 600, 1280, 680, [4]int{1177, 625, 800, 600}},  // 1280x720
		{1280, 800, 800, 600, 700, 500, [4]int{700, 500, 700, 500}},    // smaller than the minimum
		{1280, 800, 800, 600, 0, 0, [4]int{1280, 800, 800, 600}},       // unknown area
	} {
		w, h, mw, mh := FitArea(c.w, c.h, c.minW, c.minH, c.aw, c.ah)
		if got := [4]int{w, h, mw, mh}; got != c.want {
			t.Errorf("FitArea(%d,%d,%d,%d in %dx%d) = %v, want %v", c.w, c.h, c.minW, c.minH, c.aw, c.ah, got, c.want)
		}
	}
}

func TestPageZoom(t *testing.T) {
	o := Options{ScaleWidth: 1280, ScaleHeight: 800}
	for _, c := range []struct{ w, h, want float64 }{
		{1280, 800, 1},     // the size it is laid out for
		{1024, 640, 0.8},   // the smallest window
		{1600, 1000, 1.25}, // larger, same shape
		{1920, 1080, 1.35}, // wide: the height decides
		{1100, 1000, 0.85}, // tall: the width decides
		{1279, 800, 0.99},  // never less room than the layout needs
		{700, 500, 0.8},    // a screen smaller than the smallest window
		{5120, 2880, 2},    // a very large one
	} {
		z, ok := o.PageZoom(c.w, c.h)
		if !ok || z != c.want {
			t.Errorf("PageZoom(%v, %v) = %v, %v; want %v", c.w, c.h, z, ok, c.want)
		}
		if z > MinPageZoom && z < MaxPageZoom && (c.w/z < 1280 || c.h/z < 800) {
			t.Errorf("PageZoom(%v, %v) = %v leaves the page %vx%v", c.w, c.h, z, c.w/z, c.h/z)
		}
	}
	if _, ok := o.PageZoom(0, 0); ok {
		t.Error("a minimised window has a zoom")
	}
	if z, ok := (&Options{}).PageZoom(1600, 1000); ok || z != 1 {
		t.Errorf("a window without a scale size: %v, %v", z, ok)
	}
}

func TestBackgroundFor(t *testing.T) {
	o := Options{Background: "#f3f4f6", DarkBackground: "#0C0E12"}
	light, dark := [3]uint8{0xf3, 0xf4, 0xf6}, [3]uint8{0x0c, 0x0e, 0x12}
	for _, c := range []struct {
		theme      string
		systemDark bool
		want       [3]uint8
		wantDark   bool
	}{
		{"", false, light, false},
		{"", true, dark, true},
		{"light", true, light, false},
		{"dark", false, dark, true},
	} {
		o.Theme = c.theme
		rgb, d, ok := o.BackgroundFor(c.systemDark)
		if !ok || rgb != c.want || d != c.wantDark {
			t.Errorf("theme %q, system dark %v: %v %v %v", c.theme, c.systemDark, rgb, d, ok)
		}
	}
	if _, _, ok := (&Options{}).BackgroundFor(false); ok {
		t.Error("no colours: ok")
	}
	for _, bad := range []string{"", "f3f4f6", "#f3f4f", "#f3f4g6", "#f3f4f6a"} {
		if _, ok := ParseColor(bad); ok {
			t.Errorf("ParseColor(%q) ok", bad)
		}
	}
}

func TestOverlayOffset(t *testing.T) {
	for _, c := range []struct {
		in     string
		dx, dy int
	}{{"", 588, 524}, {"br", 588, 524}, {"bl", 12, 524}, {"tr", 588, 12}, {"tl", 12, 12}} {
		corner, ok := ParseCorner(c.in)
		if !ok {
			t.Fatalf("ParseCorner(%q) failed", c.in)
		}
		if dx, dy := OverlayOffset(corner, 1000, 600, 400, 64, 12); dx != c.dx || dy != c.dy {
			t.Errorf("%q: %d,%d, want %d,%d", c.in, dx, dy, c.dx, c.dy)
		}
		if c.in != "" && corner.String() != c.in {
			t.Errorf("%q reads back as %q", c.in, corner.String())
		}
	}
	if _, ok := ParseCorner("middle"); ok {
		t.Error("a corner that is none accepted")
	}
	// A tab (the banner folded): on the left or right edge itself, the
	// same distance from the top or bottom as the banner.
	for _, c := range []struct {
		in     Corner
		dx, dy int
	}{{BottomRight, 976, 524}, {BottomLeft, 0, 524}, {TopRight, 976, 12}, {TopLeft, 0, 12}} {
		if dx, dy := OverlayOffset(c.in, 1000, 600, 24, 64, 12); dx != c.dx || dy != c.dy {
			t.Errorf("tab at %q: %d,%d, want %d,%d", c.in, dx, dy, c.dx, c.dy)
		}
	}
	// Larger than the area: kept at its top-left edge, never off screen.
	if dx, dy := OverlayOffset(BottomRight, 300, 50, 412, 64, 12); dx != 0 || dy != 0 {
		t.Errorf("too large: %d,%d", dx, dy)
	}
}
