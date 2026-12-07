package desktop

import (
	"image"
	"math"
)

// The drawing's rasterizer: thick polylines with round caps and joins, an
// arrow head for arrows, highlights see-through. Each stroke is first
// drawn as a coverage mask (antialiased by the distance of each pixel's
// centre to the line) and then laid over the picture in its colour, so a
// highlight that crosses itself is no darker where it does.

// annotHighlightAlpha is how opaque a highlight is.
const annotHighlightAlpha = 0.4

// renderAnnot draws views into a picture of the part of the screen their
// strokes cover (screen pixels, premultiplied RGBA), or returns nil when
// nothing is drawn.
func renderAnnot(views []annotView) *image.RGBA {
	var bounds image.Rectangle
	for _, v := range views {
		for i := range v.strokes {
			bounds = bounds.Union(strokeBounds(v.area, &v.strokes[i]))
		}
	}
	if bounds.Empty() {
		return nil
	}
	img := image.NewRGBA(bounds)
	for _, v := range views {
		for i := range v.strokes {
			drawStroke(img, v.area, &v.strokes[i])
		}
	}
	return img
}

// pt is a point in screen pixels (continuous: pixel x covers x..x+1).
type pt struct{ x, y float64 }

func (p pt) sub(q pt) pt        { return pt{p.x - q.x, p.y - q.y} }
func (p pt) add(q pt) pt        { return pt{p.x + q.x, p.y + q.y} }
func (p pt) mul(k float64) pt   { return pt{p.x * k, p.y * k} }
func (p pt) dot(q pt) float64   { return p.x*q.x + p.y*q.y }
func (p pt) cross(q pt) float64 { return p.x*q.y - p.y*q.x }
func (p pt) len() float64       { return math.Hypot(p.x, p.y) }
func (p pt) dist(q pt) float64  { return p.sub(q).len() }

// toScreen is the point f (fractions of area) in screen pixels.
func toScreen(area image.Rectangle, f [2]float64) pt {
	return pt{float64(area.Min.X) + f[0]*float64(area.Dx()), float64(area.Min.Y) + f[1]*float64(area.Dy())}
}

// arrowHead is the length of an arrow's head for a line of width w.
func arrowHead(w float64) float64 { return 3*w + 10 }

// strokeBounds is the part of the screen s may colour: its points, grown
// by its width (and arrow head), within area.
func strokeBounds(area image.Rectangle, s *annotStroke) image.Rectangle {
	if len(s.pts) == 0 {
		return image.Rectangle{}
	}
	lo, hi := toScreen(area, s.pts[0]), toScreen(area, s.pts[0])
	for _, f := range s.pts[1:] {
		p := toScreen(area, f)
		lo.x, lo.y = min(lo.x, p.x), min(lo.y, p.y)
		hi.x, hi.y = max(hi.x, p.x), max(hi.y, p.y)
	}
	grow := s.width/2 + 2
	if s.tool == AnnotArrow {
		grow += arrowHead(s.width)
	}
	r := image.Rect(int(math.Floor(lo.x-grow)), int(math.Floor(lo.y-grow)), int(math.Ceil(hi.x+grow)), int(math.Ceil(hi.y+grow)))
	return r.Intersect(area)
}

// drawStroke lays s, whose points are fractions of area, over img.
func drawStroke(img *image.RGBA, area image.Rectangle, s *annotStroke) {
	box := strokeBounds(area, s).Intersect(img.Rect)
	if box.Empty() {
		return
	}
	pts := make([]pt, len(s.pts))
	for i, f := range s.pts {
		pts[i] = toScreen(area, f)
	}
	m := newMask(box)
	r := s.width / 2
	if s.tool == AnnotArrow {
		if tip, base, side, ok := arrowShape(pts, s.width); ok {
			// The shaft ends inside the head, so that its round end
			// does not show past the head's point.
			shaft := append(pts[:len(pts)-1:len(pts)-1], base.add(tip.sub(base).mul(0.4)))
			m.polyline(shaft, r)
			m.triangle(tip, base.add(side), base.sub(side))
		} else {
			m.polyline(pts, r)
		}
	} else {
		m.polyline(pts, r)
	}
	alpha := 1.0
	if s.tool == AnnotHighlight {
		alpha = annotHighlightAlpha
	}
	m.paint(img, s.color.R, s.color.G, s.color.B, alpha)
}

// arrowShape is an arrow's head for the polyline pts: its tip (the last
// point), the middle of its base, and the vector from there to one of its
// corners. The head points along the line over its own length, not along
// the last tiny step of a shaky hand. ok is false for a line too short to
// have a direction.
func arrowShape(pts []pt, w float64) (tip, base, side pt, ok bool) {
	tip = pts[len(pts)-1]
	head := arrowHead(w)
	from := pts[0]
	for i := len(pts) - 2; i >= 0; i-- {
		from = pts[i]
		if tip.dist(from) >= head {
			break
		}
	}
	d := tip.sub(from)
	n := d.len()
	if n < 1 {
		return pt{}, pt{}, pt{}, false
	}
	d = d.mul(1 / n)
	base = tip.sub(d.mul(head))
	side = pt{-d.y, d.x}.mul(head * 0.55)
	return tip, base, side, true
}

// mask is how much of each pixel of a box a stroke covers, 0..1.
type mask struct {
	box image.Rectangle
	c   []float32
}

func newMask(box image.Rectangle) *mask {
	return &mask{box: box, c: make([]float32, box.Dx()*box.Dy())}
}

// set raises the coverage at x, y to v.
func (m *mask) set(x, y int, v float64) {
	if v <= 0 {
		return
	}
	i := (y-m.box.Min.Y)*m.box.Dx() + x - m.box.Min.X
	if f := float32(min(v, 1)); f > m.c[i] {
		m.c[i] = f
	}
}

// span is the pixels of the box that a shape between lo and hi (grown by
// a pixel for the antialiasing) can touch.
func (m *mask) span(lo, hi pt) image.Rectangle {
	return image.Rect(int(math.Floor(lo.x-1)), int(math.Floor(lo.y-1)), int(math.Ceil(hi.x+1)), int(math.Ceil(hi.y+1))).Intersect(m.box)
}

// polyline covers the line through pts, r wide on each side, with round
// ends and joins (one point is a dot).
func (m *mask) polyline(pts []pt, r float64) {
	if len(pts) == 1 {
		m.segment(pts[0], pts[0], r)
	}
	for i := 1; i < len(pts); i++ {
		m.segment(pts[i-1], pts[i], r)
	}
}

// segment covers the capsule around a..b.
func (m *mask) segment(a, b pt, r float64) {
	b2 := m.span(pt{min(a.x, b.x) - r, min(a.y, b.y) - r}, pt{max(a.x, b.x) + r, max(a.y, b.y) + r})
	ab := b.sub(a)
	l2 := ab.dot(ab)
	for y := b2.Min.Y; y < b2.Max.Y; y++ {
		for x := b2.Min.X; x < b2.Max.X; x++ {
			p := pt{float64(x) + 0.5, float64(y) + 0.5}
			t := 0.0
			if l2 > 0 {
				t = min(max(p.sub(a).dot(ab)/l2, 0), 1)
			}
			d := p.dist(a.add(ab.mul(t)))
			m.set(x, y, r+0.5-d)
		}
	}
}

// triangle covers the triangle a, b, c.
func (m *mask) triangle(a, b, c pt) {
	if b.sub(a).cross(c.sub(a)) < 0 {
		b, c = c, b
	}
	edges := [3][2]pt{{a, b}, {b, c}, {c, a}}
	box := m.span(pt{min(a.x, b.x, c.x), min(a.y, b.y, c.y)}, pt{max(a.x, b.x, c.x), max(a.y, b.y, c.y)})
	for y := box.Min.Y; y < box.Max.Y; y++ {
		for x := box.Min.X; x < box.Max.X; x++ {
			p := pt{float64(x) + 0.5, float64(y) + 0.5}
			// The distance inside the nearest edge (negative outside).
			in := math.Inf(1)
			for _, e := range edges {
				d := e[1].sub(e[0])
				n := d.len()
				if n == 0 {
					continue
				}
				in = min(in, d.cross(p.sub(e[0]))/n)
			}
			m.set(x, y, in+0.5)
		}
	}
}

// paint lays the colour r, g, b over img where the mask covers, alpha
// times as opaque as the coverage.
func (m *mask) paint(img *image.RGBA, r, g, b uint8, alpha float64) {
	w := m.box.Dx()
	for y := m.box.Min.Y; y < m.box.Max.Y; y++ {
		for x := m.box.Min.X; x < m.box.Max.X; x++ {
			cov := m.c[(y-m.box.Min.Y)*w+x-m.box.Min.X]
			if cov == 0 {
				continue
			}
			a := float64(cov) * alpha
			i := img.PixOffset(x, y)
			px := img.Pix[i : i+4 : i+4]
			// Premultiplied "over".
			px[0] = uint8(float64(r)*a + float64(px[0])*(1-a) + 0.5)
			px[1] = uint8(float64(g)*a + float64(px[1])*(1-a) + 0.5)
			px[2] = uint8(float64(b)*a + float64(px[2])*(1-a) + 0.5)
			px[3] = uint8(255*a + float64(px[3])*(1-a) + 0.5)
		}
	}
}
