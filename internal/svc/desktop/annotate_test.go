package desktop

import (
	"errors"
	"image"
	"image/color"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAnnotationCheck(t *testing.T) {
	ok := func() Annotation {
		return Annotation{Op: AnnotStroke, ID: 1, Tool: AnnotPen, Color: "#Ff0080", Width: 4, Pts: [][2]float64{{0, 0}, {1, 1}, {0.5, 0.25}}}
	}
	if a := ok(); a.check() != nil {
		t.Fatalf("a good stroke: %v", a.check())
	}
	many := make([][2]float64, AnnotMaxChunk+1)
	for _, c := range []struct {
		what string
		edit func(*Annotation)
	}{
		{"unknown op", func(a *Annotation) { a.Op = "erase" }},
		{"unknown tool", func(a *Annotation) { a.Tool = "spray" }},
		{"no tool", func(a *Annotation) { a.Tool = "" }},
		{"no id", func(a *Annotation) { a.ID = 0 }},
		{"NaN point", func(a *Annotation) { a.Pts[1][0] = math.NaN() }},
		{"infinite point", func(a *Annotation) { a.Pts[1][1] = math.Inf(1) }},
		{"point past the edge", func(a *Annotation) { a.Pts[0][0] = 1.0001 }},
		{"negative point", func(a *Annotation) { a.Pts[2][1] = -0.01 }},
		{"too many points", func(a *Annotation) { a.Pts = many }},
		{"no points, not final", func(a *Annotation) { a.Pts = nil }},
		{"NaN width", func(a *Annotation) { a.Width = math.NaN() }},
		{"short colour", func(a *Annotation) { a.Color = "#f00" }},
		{"colour name", func(a *Annotation) { a.Color = "red" }},
		{"not hex", func(a *Annotation) { a.Color = "#gg0000" }},
		{"long colour", func(a *Annotation) { a.Color = "#ff00000" }},
		{"no hash", func(a *Annotation) { a.Color = "ff00000" }},
		{"sign", func(a *Annotation) { a.Color = "#+f0000" }},
		{"clear with points", func(a *Annotation) { a.Op = AnnotClear }},
	} {
		a := ok()
		c.edit(&a)
		if err := a.check(); err == nil {
			t.Errorf("%s: accepted", c.what)
		}
	}
	for _, c := range []struct{ in, want float64 }{{0, 1}, {-5, 1}, {12.5, 12.5}, {1e9, annotMaxWidth}} {
		a := ok()
		a.Width = c.in
		if err := a.check(); err != nil || a.Width != c.want {
			t.Errorf("width %v: %v, %v (want %v)", c.in, a.Width, err, c.want)
		}
	}
	final := Annotation{Op: AnnotStroke, ID: 2, Tool: AnnotArrow, Color: "#000000", Final: true}
	if err := final.check(); err != nil {
		t.Errorf("a last piece without points: %v", err)
	}
	for _, op := range []string{AnnotClear, AnnotUndo} {
		if a := (Annotation{Op: op}); a.check() != nil {
			t.Errorf("%s: %v", op, a.check())
		}
	}
	if c, err := parseAnnotColor("#1a2B3c"); err != nil || c.R != 0x1a || c.G != 0x2b || c.B != 0x3c || c.A != 255 {
		t.Errorf("colour: %v %v", c, err)
	}
}

// at is img's pixel at x, y as premultiplied RGBA (zero outside it).
func at(img *image.RGBA, x, y int) [4]uint8 {
	if !(image.Point{x, y}).In(img.Rect) {
		return [4]uint8{}
	}
	i := img.PixOffset(x, y)
	return [4]uint8{img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3]}
}

func strokeView(area image.Rectangle, s ...annotStroke) []annotView {
	return []annotView{{area: area, strokes: s}}
}

func TestRenderPen(t *testing.T) {
	area := image.Rect(0, 0, 100, 100)
	red := annotStroke{tool: AnnotPen, color: rgba(255, 0, 0), width: 5, pts: [][2]float64{{0.1, 0.5}, {0.9, 0.5}}}
	img := renderAnnot(strokeView(area, red))
	if img == nil {
		t.Fatal("nothing drawn")
	}
	if !img.Rect.In(area) {
		t.Errorf("drawn at %v, outside the area %v", img.Rect, area)
	}
	for _, c := range []struct {
		x, y int
		want [4]uint8
	}{
		{50, 50, [4]uint8{255, 0, 0, 255}}, // on the line
		{50, 48, [4]uint8{255, 0, 0, 255}}, // within its width
		{8, 50, [4]uint8{255, 0, 0, 255}},  // the round end, past the last point
		{50, 40, [4]uint8{}},               // beside it
		{4, 50, [4]uint8{}},                // past the round end
		{50, 53, [4]uint8{}},               // just past the width
	} {
		if got := at(img, c.x, c.y); got != c.want {
			t.Errorf("pixel (%d,%d) = %v, want %v", c.x, c.y, got, c.want)
		}
	}
	// The edge is antialiased: between nothing and all.
	if a := at(img, 50, 52)[3]; a == 0 || a == 255 {
		t.Errorf("edge pixel alpha %d", a)
	}
	// One point is a dot.
	dot := annotStroke{tool: AnnotPen, color: rgba(0, 0, 255), width: 10, pts: [][2]float64{{0.5, 0.5}}}
	img = renderAnnot(strokeView(area, dot))
	if got := at(img, 52, 52); got != [4]uint8{0, 0, 255, 255} {
		t.Errorf("dot: %v", got)
	}
	// An area away from the screen's corner: the points are fractions of it.
	off := image.Rect(1000, 500, 1200, 600)
	img = renderAnnot(strokeView(off, red))
	if got := at(img, 1100, 550); got != [4]uint8{255, 0, 0, 255} {
		t.Errorf("offset area: %v at the middle, picture %v", got, img.Rect)
	}
	if !img.Rect.In(off) {
		t.Errorf("drawn at %v, outside the area %v", img.Rect, off)
	}
	// Nothing at all.
	if img := renderAnnot(nil); img != nil {
		t.Errorf("empty drawing: %v", img.Rect)
	}
}

func TestRenderArrowHead(t *testing.T) {
	area := image.Rect(0, 0, 200, 200)
	line := [][2]float64{{0.1, 0.5}, {0.9, 0.5}} // (20,100) to (180,100)
	arrow := annotStroke{tool: AnnotArrow, color: rgba(0, 128, 0), width: 4, pts: line}
	pen := annotStroke{tool: AnnotPen, color: rgba(0, 128, 0), width: 4, pts: line}
	a, p := renderAnnot(strokeView(area, arrow)), renderAnnot(strokeView(area, pen))
	// The head (22 pixels long, 24 wide at its base by 158) covers a
	// point beside the shaft near its end on both sides; a pen does not.
	for _, y := range []int{94, 105} {
		if got := at(a, 165, y); got[3] != 255 {
			t.Errorf("arrow head at (165,%d): %v", y, got)
		}
		if got := at(p, 165, y); got[3] != 0 {
			t.Errorf("pen at (165,%d): %v", y, got)
		}
	}
	// Narrower towards the tip, nothing beyond it, the shaft as before.
	if got := at(a, 178, 94); got[3] != 0 {
		t.Errorf("beside the tip: %v", got)
	}
	if got := at(a, 184, 100); got[3] != 0 {
		t.Errorf("past the tip: %v", got)
	}
	if got := at(a, 60, 100); got != [4]uint8{0, 128, 0, 255} {
		t.Errorf("shaft: %v", got)
	}
	// The head follows the line over its length, not a last tiny jitter.
	shaky := annotStroke{tool: AnnotArrow, color: rgba(0, 0, 0), width: 4, pts: [][2]float64{{0.1, 0.5}, {0.9, 0.5}, {0.9, 0.501}}}
	if got := at(renderAnnot(strokeView(area, shaky)), 165, 94); got[3] != 255 {
		t.Errorf("shaky end: the head turned away: %v", got)
	}
	// Too short to point anywhere: a dot.
	still := annotStroke{tool: AnnotArrow, color: rgba(0, 0, 0), width: 4, pts: [][2]float64{{0.5, 0.5}}}
	if img := renderAnnot(strokeView(area, still)); at(img, 100, 100)[3] != 255 || at(img, 100, 90)[3] != 0 {
		t.Error("an arrow of one point")
	}
}

func TestRenderHighlight(t *testing.T) {
	area := image.Rect(0, 0, 100, 100)
	// Back over itself: no darker where it crosses.
	hl := annotStroke{tool: AnnotHighlight, color: rgba(255, 255, 0), width: 12, pts: [][2]float64{{0.1, 0.5}, {0.9, 0.5}, {0.1, 0.5}}}
	img := renderAnnot(strokeView(area, hl))
	want := [4]uint8{102, 102, 0, 102} // 40 %, premultiplied
	for _, x := range []int{20, 50, 85} {
		if got := at(img, x, 50); got != want {
			t.Errorf("highlight at (%d,50) = %v, want %v", x, got, want)
		}
	}
	// A pen stroke over it is opaque; a second highlight over it adds up.
	pen := annotStroke{tool: AnnotPen, color: rgba(0, 0, 255), width: 4, pts: [][2]float64{{0.5, 0.2}, {0.5, 0.8}}}
	hl2 := annotStroke{tool: AnnotHighlight, color: rgba(255, 255, 0), width: 12, pts: [][2]float64{{0.3, 0.2}, {0.3, 0.8}}}
	img = renderAnnot(strokeView(area, hl, pen, hl2))
	if got := at(img, 50, 50); got != [4]uint8{0, 0, 255, 255} {
		t.Errorf("pen over highlight: %v", got)
	}
	if got := at(img, 30, 50); got[3] != 163 { // 1 - 0.6 * 0.6
		t.Errorf("highlight over highlight: %v", got)
	}
}

func rgba(r, g, b uint8) color.RGBA { return color.RGBA{r, g, b, 255} }

// fakeOverlay stands in for the platform's overlay.
type fakeOverlay struct {
	mu     sync.Mutex
	opens  int
	closes int
	last   *image.RGBA
	shows  int
	fail   error // open fails with this
}

func (f *fakeOverlay) platform() (annotOpen, string) { return f.open, "" }

func (f *fakeOverlay) open(captureSpec) (annotOverlay, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return nil, f.fail
	}
	f.opens++
	return f, nil
}

func (f *fakeOverlay) show(img *image.RGBA) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.last, f.shows = img, f.shows+1
	return nil
}

func (f *fakeOverlay) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes++
	f.last = nil
}

// isOpen reports whether the overlay is on the screen.
func (f *fakeOverlay) isOpen() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opens > f.closes
}

// pixel is the shown picture's pixel at x, y.
func (f *fakeOverlay) pixel(x, y int) [4]uint8 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.last == nil {
		return [4]uint8{}
	}
	return at(f.last, x, y)
}

// useFakeOverlay makes drawing available with a fake overlay for the test.
func useFakeOverlay(t *testing.T) *fakeOverlay {
	t.Helper()
	f := &fakeOverlay{}
	// Under the hub's lock, where it reads them.
	annot.mu.Lock()
	old, oldGap := annotPlatform, annotRedrawGap
	annotPlatform, annotRedrawGap = f.platform, time.Millisecond
	annot.mu.Unlock()
	t.Cleanup(func() {
		// Let the draw loop finish before the platform goes back.
		waitUntil(t, func() bool { annot.mu.Lock(); defer annot.mu.Unlock(); return !annot.drawing }, "draw loop")
		annot.mu.Lock()
		annotPlatform, annotRedrawGap = old, oldGap
		annot.mu.Unlock()
	})
	return f
}

func waitUntil(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func stroke(id uint32, final bool, pts ...[2]float64) Annotation {
	return Annotation{Op: AnnotStroke, ID: id, Tool: AnnotPen, Color: "#ff0000", Width: 4, Pts: pts, Final: final}
}

// Each session draws on its own layer: it undoes and clears only its own
// strokes, an id is its own, and its layer goes when it ends.
func TestAnnotHubLayers(t *testing.T) {
	f := useFakeOverlay(t)
	area := image.Rect(0, 0, 100, 100)
	a, b := new(int), new(int)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(annot.apply(a, area, captureSpec{}, stroke(1, false, [2]float64{0.1, 0.1})))
	must(annot.apply(a, area, captureSpec{}, stroke(1, true, [2]float64{0.2, 0.1})))
	must(annot.apply(a, area, captureSpec{}, stroke(2, true, [2]float64{0.5, 0.5})))
	must(annot.apply(b, area, captureSpec{}, stroke(1, true, [2]float64{0.9, 0.9})))
	if na, nb := annot.strokes(a), annot.strokes(b); na != 2 || nb != 1 {
		t.Fatalf("strokes %d and %d, want 2 and 1", na, nb)
	}
	waitUntil(t, func() bool { return f.pixel(90, 90)[3] == 255 && f.pixel(50, 50)[3] == 255 }, "both layers shown")
	// A complete stroke takes no more points.
	if err := annot.apply(a, area, captureSpec{}, stroke(2, false, [2]float64{0.6, 0.6})); err == nil {
		t.Error("a complete stroke grew")
	}
	// Undo takes a's last stroke, not b's.
	must(annot.apply(a, area, captureSpec{}, Annotation{Op: AnnotUndo}))
	if na, nb := annot.strokes(a), annot.strokes(b); na != 1 || nb != 1 {
		t.Fatalf("after undo: %d and %d", na, nb)
	}
	waitUntil(t, func() bool { return f.pixel(50, 50)[3] == 0 }, "undone stroke gone")
	// Clear takes all of a's, none of b's.
	must(annot.apply(a, area, captureSpec{}, Annotation{Op: AnnotClear}))
	if na, nb := annot.strokes(a), annot.strokes(b); na != 0 || nb != 1 {
		t.Fatalf("after clear: %d and %d", na, nb)
	}
	// Undo and clear with nothing drawn do nothing.
	must(annot.apply(a, area, captureSpec{}, Annotation{Op: AnnotUndo}))
	must(annot.apply(a, area, captureSpec{}, Annotation{Op: AnnotClear}))
	// b ends: its layer goes, and with nothing left the overlay closes.
	annot.release(b)
	if annot.strokes(b) != 0 {
		t.Fatal("b's strokes outlived it")
	}
	waitUntil(t, func() bool { return !f.isOpen() }, "the overlay to close")
}

// A session's captured area changing (another monitor, a new resolution)
// clears every layer: the points no longer fit the screen.
func TestAnnotHubAreaChange(t *testing.T) {
	useFakeOverlay(t)
	a, b := new(int), new(int)
	one, two := image.Rect(0, 0, 100, 100), image.Rect(100, 0, 200, 100)
	annot.apply(a, one, captureSpec{}, stroke(1, true, [2]float64{0.5, 0.5}))
	annot.apply(b, two, captureSpec{}, stroke(1, true, [2]float64{0.5, 0.5}))
	annot.setArea(a, one) // unchanged
	if annot.strokes(a) != 1 || annot.strokes(b) != 1 {
		t.Fatal("cleared for no change")
	}
	annot.setArea(a, two)
	if annot.strokes(a) != 0 || annot.strokes(b) != 0 {
		t.Fatal("not cleared when the area changed")
	}
	// A stroke that comes with another area clears too.
	annot.apply(b, two, captureSpec{}, stroke(2, true, [2]float64{0.5, 0.5}))
	annot.apply(a, one, captureSpec{}, stroke(2, true, [2]float64{0.5, 0.5}))
	annot.apply(a, two, captureSpec{}, stroke(3, true, [2]float64{0.5, 0.5}))
	if annot.strokes(a) != 1 || annot.strokes(b) != 0 {
		t.Fatalf("after a stroke on another area: %d and %d", annot.strokes(a), annot.strokes(b))
	}
	annot.release(a)
}

// A session cannot make the host hold strokes or points without bound.
func TestAnnotHubLimits(t *testing.T) {
	useFakeOverlay(t)
	h := new(int)
	defer annot.release(h)
	area := image.Rect(0, 0, 100, 100)
	for i := range annotMaxStrokes {
		if err := annot.apply(h, area, captureSpec{}, stroke(uint32(i+1), true, [2]float64{0.5, 0.5})); err != nil {
			t.Fatalf("stroke %d: %v", i+1, err)
		}
	}
	err := annot.apply(h, area, captureSpec{}, stroke(annotMaxStrokes+1, true, [2]float64{0.5, 0.5}))
	if err == nil || !strings.Contains(err.Error(), "strokes") {
		t.Fatalf("one stroke too many: %v", err)
	}
	// Undo makes room again.
	annot.apply(h, area, captureSpec{}, Annotation{Op: AnnotUndo})
	if err := annot.apply(h, area, captureSpec{}, stroke(annotMaxStrokes+1, true, [2]float64{0.5, 0.5})); err != nil {
		t.Fatalf("after undo: %v", err)
	}
	annot.apply(h, area, captureSpec{}, Annotation{Op: AnnotClear})
	// Points: pieces of one stroke up to the limit, then no more.
	chunk := make([][2]float64, AnnotMaxChunk)
	n := 0
	for ; n+AnnotMaxChunk <= annotMaxPoints; n += AnnotMaxChunk {
		if err := annot.apply(h, area, captureSpec{}, stroke(1, false, chunk...)); err != nil {
			t.Fatalf("after %d points: %v", n, err)
		}
	}
	err = annot.apply(h, area, captureSpec{}, stroke(1, false, chunk...))
	if err == nil || !strings.Contains(err.Error(), "points") {
		t.Fatalf("points past the limit: %v", err)
	}
}

// When the overlay cannot be shown, the next answered control says why,
// once.
func TestAnnotHubOverlayFails(t *testing.T) {
	f := useFakeOverlay(t)
	f.fail = errors.New("no window for you")
	h := new(int)
	defer annot.release(h)
	area := image.Rect(0, 0, 100, 100)
	if err := annot.apply(h, area, captureSpec{}, stroke(1, true, [2]float64{0.5, 0.5})); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { annot.mu.Lock(); defer annot.mu.Unlock(); return !annot.drawing }, "draw loop")
	// A piece that is not answered keeps the error for one that is.
	if err := annot.apply(h, area, captureSpec{}, stroke(2, false, [2]float64{0.5, 0.5})); err != nil {
		t.Fatalf("unanswered piece: %v", err)
	}
	waitUntil(t, func() bool { annot.mu.Lock(); defer annot.mu.Unlock(); return !annot.drawing }, "draw loop")
	err := annot.apply(h, area, captureSpec{}, stroke(2, true))
	if err == nil || !strings.Contains(err.Error(), "no window for you") {
		t.Fatalf("got %v", err)
	}
	f.mu.Lock()
	f.fail = nil
	f.mu.Unlock()
	if err := annot.apply(h, area, captureSpec{}, Annotation{Op: AnnotUndo}); err != nil {
		t.Fatalf("said twice: %v", err)
	}
}

// The "annotate" control needs input, like every host control, and draws
// nothing once the session's teardown has cleared its layer.
func TestAnnotateNeedsInput(t *testing.T) {
	useFakeOverlay(t)
	h, _, client := inputSession(t)
	h.injMu.Lock()
	h.ctlSpec = captureSpec{width: 100, height: 100}
	h.injMu.Unlock()
	defer annot.release(h)
	s := stroke(1, true, [2]float64{0.5, 0.5})
	roundTrip(t, h, client, Control{Type: ctlAnnotate, Ann: &s})
	if annot.strokes(h) != 1 {
		t.Fatal("the stroke was not drawn")
	}
	if err := h.hostControl(Control{Type: ctlAnnotate}); err == nil {
		t.Error("an annotate control without an annotation")
	}
	bad := stroke(2, true, [2]float64{math.NaN(), 0})
	if err := h.hostControl(Control{Type: ctlAnnotate, Ann: &bad}); err == nil {
		t.Error("a NaN point was drawn")
	}
	// The owner switches input off: the drawing goes, and no more.
	h.setHostInput(false)
	if annot.strokes(h) != 0 {
		t.Fatal("the drawing outlived input")
	}
	s.ID = 3
	if err := h.hostControl(Control{Type: ctlAnnotate, Ann: &s}); err == nil || !strings.Contains(err.Error(), "input is off") {
		t.Fatalf("without input: %v", err)
	}
	// After teardown, nothing.
	h.injMu.Lock()
	h.inErr = ""
	h.annotEnded = true
	annot.release(h)
	h.injMu.Unlock()
	if err := h.hostControl(Control{Type: ctlAnnotate, Ann: &s}); err == nil {
		t.Fatal("drawn after teardown")
	}
	if annot.strokes(h) != 0 {
		t.Fatal("a stroke after teardown")
	}
	if u := unsupportedControls("view only")[ControlAnnotate]; !strings.Contains(u, "input is off") {
		t.Errorf("unsupported without input: %q", u)
	}
}
