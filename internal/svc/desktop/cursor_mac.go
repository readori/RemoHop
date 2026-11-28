package desktop

import (
	"math"

	"github.com/readori/RemoHop/internal/inject"
)

// The arithmetic of the macOS pointer reader (cursor_darwin.go), apart so
// that it is tested on every platform. macOS gives the pointer's position
// in global points and its image in points too; the client needs both in
// the pixels of the captured display, which on a Retina display has two
// (or another number of) pixels per point.

// macScale is the display's pixels per point, horizontally and vertically
// (1 when its size in points is unknown).
func macScale(g inject.DisplayGeometry) (sx, sy float64) {
	if g.Width <= 0 || g.Height <= 0 || g.PixelWidth <= 0 || g.PixelHeight <= 0 {
		return 1, 1
	}
	return float64(g.PixelWidth) / g.Width, float64(g.PixelHeight) / g.Height
}

// macPointToPixel maps global point (x, y) to the pixel of display g that
// contains it, counted from g's top-left: the inverse of
// DisplayGeometry.PixelToPoint. A point on another display maps outside g,
// at g's scale.
func macPointToPixel(g inject.DisplayGeometry, x, y float64) (px, py int) {
	sx, sy := macScale(g)
	return int(math.Floor((x - g.X) * sx)), int(math.Floor((y - g.Y) * sy))
}

// macCursorSize is the size in pixels at which a pointer image of w x h
// points, with its hotspot at (hx, hy) points from the top-left, is drawn
// on a display of scale (sx, sy): the size the pointer has on that
// display, made smaller where needed (keeping its proportions) to fit
// maxCursorSide. ok is false for an empty image.
func macCursorSize(w, h, hx, hy, sx, sy float64) (pw, ph, phx, phy int, ok bool) {
	if !(w > 0 && h > 0 && sx > 0 && sy > 0) || math.IsInf(w*sx, 0) || math.IsInf(h*sy, 0) {
		return 0, 0, 0, 0, false
	}
	fw, fh := w*sx, h*sy
	if m := max(fw, fh); m > maxCursorSide {
		k := maxCursorSide / m
		fw, fh, sx, sy = fw*k, fh*k, sx*k, sy*k
	}
	pw, ph = max(int(math.Round(fw)), 1), max(int(math.Round(fh)), 1)
	phx = min(max(int(math.Floor(hx*sx)), 0), pw-1)
	phy = min(max(int(math.Floor(hy*sy)), 0), ph-1)
	return pw, ph, phx, phy, true
}

// unpremultiplyRGBA turns premultiplied RGBA pixels (what a CoreGraphics
// bitmap context holds) into straight-alpha RGBA, in place.
func unpremultiplyRGBA(pix []byte) {
	for i := 0; i+3 < len(pix); i += 4 {
		a := uint32(pix[i+3])
		if a == 0 || a == 0xff {
			continue
		}
		for c := i; c < i+3; c++ {
			pix[c] = byte(min((uint32(pix[c])*255+a/2)/a, 255))
		}
	}
}
