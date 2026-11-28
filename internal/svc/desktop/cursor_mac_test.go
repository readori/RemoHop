package desktop

import (
	"testing"

	"github.com/readori/RemoHop/internal/inject"
)

// The macOS pointer's position lands on the captured display's pixels: its
// origin, its scale (two pixels per point on Retina), and outside it when
// the pointer is on another display.
func TestMacPointToPixel(t *testing.T) {
	retina := inject.DisplayGeometry{X: 0, Y: 0, Width: 1512, Height: 982, PixelWidth: 3024, PixelHeight: 1964, Main: true}
	// A 1x display to the left of the main one and a little higher.
	left := inject.DisplayGeometry{X: -1920, Y: -200, Width: 1920, Height: 1080, PixelWidth: 1920, PixelHeight: 1080}
	// A display without its point size: taken as 1x.
	unknown := inject.DisplayGeometry{X: 100, Y: 50, PixelWidth: 800, PixelHeight: 600}
	for _, c := range []struct {
		g      inject.DisplayGeometry
		x, y   float64
		px, py int
	}{
		{retina, 0, 0, 0, 0},
		{retina, 10.25, 20.75, 20, 41},
		{retina, 1511.9, 981.9, 3023, 1963},
		{retina, -5, 3, -10, 6}, // on the display to the left
		{left, -1920, -200, 0, 0},
		{left, -0.5, 879.5, 1919, 1079},
		{left, 10, 10, 1930, 210}, // on the main display
		{unknown, 150.5, 60, 50, 10},
	} {
		px, py := macPointToPixel(c.g, c.x, c.y)
		if px != c.px || py != c.py {
			t.Errorf("point (%v, %v) on %+v: pixel (%d, %d), want (%d, %d)", c.x, c.y, c.g, px, py, c.px, c.py)
		}
		if c.g.Width > 0 && px >= 0 && py >= 0 && px < c.g.PixelWidth && py < c.g.PixelHeight {
			// And back: the pixel's centre is the point, to within a pixel.
			bx, by := c.g.PixelToPoint(px, py)
			sx, sy := macScale(c.g)
			if d := (bx - c.x) * sx; d < -1 || d > 1 {
				t.Errorf("pixel %d maps back to x %v, not near %v", px, bx, c.x)
			}
			if d := (by - c.y) * sy; d < -1 || d > 1 {
				t.Errorf("pixel %d maps back to y %v, not near %v", py, by, c.y)
			}
		}
	}
}

// A pointer image in points is sized for the display's pixels, its hotspot
// with it, and shrunk to fit what a client accepts.
func TestMacCursorSize(t *testing.T) {
	for _, c := range []struct {
		name                 string
		w, h, hx, hy, sx, sy float64
		pw, ph, phx, phy     int
		ok                   bool
	}{
		{"arrow at 1x", 17, 23, 4, 4, 1, 1, 17, 23, 4, 4, true},
		{"arrow on Retina", 17, 23, 4, 4, 2, 2, 34, 46, 8, 8, true},
		{"I-beam on Retina, fractional hotspot", 9, 18, 4.5, 9, 2, 2, 18, 36, 9, 18, true},
		{"hotspot on the far edge", 16, 16, 16, 16, 2, 2, 32, 32, 31, 31, true},
		{"hotspot outside", 16, 16, -3, 40, 1, 1, 16, 16, 0, 15, true},
		{"too large", 200, 100, 100, 50, 2, 2, 256, 128, 128, 64, true},
		{"scaled mode, 1.5x", 32, 32, 10, 10, 1.5, 1.5, 48, 48, 15, 15, true},
		{"empty", 0, 16, 0, 0, 2, 2, 0, 0, 0, 0, false},
		{"no scale", 16, 16, 0, 0, 0, 0, 0, 0, 0, 0, false},
	} {
		pw, ph, phx, phy, ok := macCursorSize(c.w, c.h, c.hx, c.hy, c.sx, c.sy)
		if ok != c.ok || ok && (pw != c.pw || ph != c.ph || phx != c.phx || phy != c.phy) {
			t.Errorf("%s: %dx%d hotspot (%d, %d) ok %v, want %dx%d (%d, %d) %v", c.name, pw, ph, phx, phy, ok, c.pw, c.ph, c.phx, c.phy, c.ok)
		}
	}
}

// CoreGraphics' premultiplied pixels become the straight alpha a PNG
// holds.
func TestUnpremultiplyRGBA(t *testing.T) {
	pix := []byte{
		0, 0, 0, 0, // transparent
		10, 20, 30, 255, // opaque: unchanged
		64, 32, 0, 128, // half transparent
		1, 1, 1, 1, // nearly transparent white
		200, 0, 0, 100, // over-bright: clamped
	}
	unpremultiplyRGBA(pix)
	want := []byte{
		0, 0, 0, 0,
		10, 20, 30, 255,
		128, 64, 0, 128,
		255, 255, 255, 1,
		255, 0, 0, 100,
	}
	for i := range want {
		if pix[i] != want[i] {
			t.Fatalf("got %v, want %v", pix, want)
		}
	}
}
