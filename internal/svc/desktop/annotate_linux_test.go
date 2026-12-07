package desktop

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/shape"
	"github.com/jezek/xgb/xproto"

	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/x11disp"
)

// rootPixel reads the screen at x, y as 0xRRGGBB: what x11grab captures.
func rootPixel(t *testing.T, c *xgb.Conn, x, y int) uint32 {
	t.Helper()
	root := xproto.Setup(c).DefaultScreen(c).Root
	img, err := xproto.GetImage(c, xproto.ImageFormatZPixmap, xproto.Drawable(root), int16(x), int16(y), 1, 1, 0xffffffff).Reply()
	if err != nil {
		t.Fatal(err)
	}
	d := img.Data
	return uint32(d[2])<<16 | uint32(d[1])<<8 | uint32(d[0])
}

// overlayWindow finds the drawing's window among the root's children, or 0.
func overlayWindow(t *testing.T, c *xgb.Conn) xproto.Window {
	t.Helper()
	root := xproto.Setup(c).DefaultScreen(c).Root
	tree, err := xproto.QueryTree(c, root).Reply()
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range tree.Children {
		p, err := xproto.GetProperty(c, false, w, xproto.AtomWmName, xproto.AtomString, 0, 64).Reply()
		if err == nil && string(p.Value) == "RemoHop drawing" {
			return w
		}
	}
	return 0
}

// The drawing on an X11 screen, end to end: a viewer draws through its
// session, the host's overlay shows the strokes on the screen, the capture
// (and so the viewer's video) has them, a click on them reaches the window
// under them, and they go with clear and with the session.
func TestAnnotateXvfb(t *testing.T) {
	x := startXvfb(t, 320, 240)
	if err := x11disp.EnableShape(x); err != nil {
		t.Skipf("no SHAPE: %v", err)
	}
	// A blue window that takes clicks, under where the strokes go.
	scr := xproto.Setup(x).DefaultScreen(x)
	under, _ := xproto.NewWindowId(x)
	xproto.CreateWindow(x, 0, under, scr.Root, 0, 0, 320, 240, 0, xproto.WindowClassInputOutput, 0,
		xproto.CwBackPixel|xproto.CwEventMask, []uint32{0x0000ff, xproto.EventMaskButtonPress | xproto.EventMaskStructureNotify})
	xproto.MapWindow(x, under)
	pressed, mapped := make(chan xproto.ButtonPressEvent, 4), make(chan struct{})
	go func() {
		for {
			e, err := x.WaitForEvent()
			if e == nil && err == nil {
				return
			}
			switch e := e.(type) {
			case xproto.MapNotifyEvent:
				close(mapped)
			case xproto.ButtonPressEvent:
				pressed <- e
			}
		}
	}()
	<-mapped

	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sess, err := Open(ctx, client, Options{FPS: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	h := sess.Hello()
	if !h.Annotate {
		t.Fatalf("drawing not offered: %q", h.Unsupported[ControlAnnotate])
	}
	rec, err := NewRecorder(filepath.Join(t.TempDir(), "a.mp4"), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.SetStream(h); err != nil {
		t.Fatal(err)
	}
	// A red line across the middle in two pieces, and a yellow highlight
	// down the left.
	pen := Annotation{Op: AnnotStroke, ID: 1, Tool: AnnotPen, Color: "#ff0000", Width: 8, Pts: [][2]float64{{0.1, 0.5}, {0.5, 0.5}}}
	if err := sess.Annotate(ctx, pen); err != nil {
		t.Fatal(err)
	}
	pen.Pts, pen.Final = [][2]float64{{0.9, 0.5}}, true
	if err := sess.Annotate(ctx, pen); err != nil {
		t.Fatal(err)
	}
	hl := Annotation{Op: AnnotStroke, ID: 2, Tool: AnnotHighlight, Color: "#ffff00", Width: 20, Pts: [][2]float64{{0.125, 0.1}, {0.125, 0.4}}, Final: true}
	if err := sess.Annotate(ctx, hl); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return rootPixel(t, x, 250, 120) == 0xff0000 && rootPixel(t, x, 40, 60) == 0xffff00 }, "the strokes on the screen")
	shown := time.Now()
	if p := rootPixel(t, x, 160, 60); p != 0x0000ff {
		t.Errorf("beside the strokes: %06x", p)
	}

	// The window takes no input: its input region is empty, its bounding
	// shape (no compositing manager here) the strokes.
	win := overlayWindow(t, x)
	if win == 0 {
		t.Fatal("no overlay window")
	}
	in, err := shape.GetRectangles(x, win, shape.SkInput).Reply()
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Rectangles) != 0 {
		t.Errorf("input region %v, want none", in.Rectangles)
	}
	if b, err := shape.GetRectangles(x, win, shape.SkBounding).Reply(); err != nil || len(b.Rectangles) == 0 {
		t.Errorf("bounding shape %v, %v", b, err)
	}
	// A click on the red line reaches the window under it.
	for _, ev := range []InputEvent{{Kind: InputMove, X: 0.5, Y: 0.5}, {Kind: InputButton, Button: 0, Down: true, X: 0.5, Y: 0.5}, {Kind: InputButton, Button: 0, X: 0.5, Y: 0.5}} {
		if err := sess.SendInput(ev); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case e := <-pressed:
		if e.Event != under {
			t.Errorf("the click went to window %d, want %d", e.Event, under)
		}
	case <-time.After(5 * time.Second):
		t.Error("the click on the drawing did not reach the window under it")
	}

	// The video has the strokes: record until a frame captured well after
	// they showed.
	for {
		f, hello := nextFrame(t, ctx, sess)
		if hello != nil {
			t.Fatalf("unexpected hello %dx%d", hello.Width, hello.Height)
		}
		if err := rec.WriteFrame(f); err != nil {
			t.Fatal(err)
		}
		if f.Capture.After(shown.Add(500 * time.Millisecond)) {
			break
		}
	}
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	w, _, rgb := decodeLast(t, rec.Files()[0])
	near(t, rgb, w, 250, 120, [3]int{255, 0, 0}, "red line in the video")
	near(t, rgb, w, 40, 60, [3]int{255, 255, 0}, "highlight in the video")
	near(t, rgb, w, 160, 60, [3]int{0, 0, 255}, "beside the strokes in the video")

	// Clear takes the drawing off the screen; so does the session's end.
	if err := sess.Annotate(ctx, Annotation{Op: AnnotClear}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return rootPixel(t, x, 250, 120) == 0x0000ff }, "the drawing to clear")
	pen.ID, pen.Pts = 3, [][2]float64{{0.1, 0.9}, {0.9, 0.9}}
	if err := sess.Annotate(ctx, pen); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return rootPixel(t, x, 160, 216) == 0xff0000 }, "a new stroke")
	sess.Close()
	waitUntil(t, func() bool { return overlayWindow(t, x) == 0 && rootPixel(t, x, 160, 216) == 0x0000ff }, "the drawing to go with the session")
}

// Under a compositing manager the overlay has an ARGB visual and holds
// the drawing with its alpha: opaque strokes opaque, a highlight at 40 %,
// the rest transparent, so the screen shows through.
func TestAnnotateARGBXvfb(t *testing.T) {
	x := startXvfb(t, 320, 240)
	if err := x11disp.EnableShape(x); err != nil {
		t.Skipf("no SHAPE: %v", err)
	}
	// Stand in for a compositing manager: own its selection.
	name := "_NET_WM_CM_S0"
	atom, err := xproto.InternAtom(x, false, uint16(len(name)), name).Reply()
	if err != nil {
		t.Fatal(err)
	}
	scr := xproto.Setup(x).DefaultScreen(x)
	if argbVisual(scr) == 0 {
		t.Skip("this X server has no 32-bit visual")
	}
	owner, _ := xproto.NewWindowId(x)
	xproto.CreateWindow(x, 0, owner, scr.Root, 0, 0, 1, 1, 0, xproto.WindowClassInputOnly, 0, 0, nil)
	if err := xproto.SetSelectionOwnerChecked(x, owner, atom.Atom, xproto.TimeCurrentTime).Check(); err != nil {
		t.Fatal(err)
	}
	spec, err := discoverCapture(0, 10)
	if err != nil {
		t.Fatal(err)
	}
	ov, err := openX11Overlay(spec)
	if err != nil {
		t.Fatal(err)
	}
	defer ov.close()
	o := ov.(*x11Overlay)
	if !o.argb || o.depth != 32 {
		t.Fatalf("argb %v, depth %d under a compositing manager", o.argb, o.depth)
	}
	img := renderAnnot([]annotView{{area: specArea(spec), strokes: []annotStroke{
		{tool: AnnotPen, color: rgba(255, 0, 0), width: 8, pts: [][2]float64{{0.1, 0.5}, {0.9, 0.5}}},
		{tool: AnnotHighlight, color: rgba(255, 255, 0), width: 20, pts: [][2]float64{{0.125, 0.1}, {0.125, 0.4}}},
	}}})
	if err := o.show(img); err != nil {
		t.Fatal(err)
	}
	// The window's own pixels (BGRA), at screen x, y.
	px := func(sx, sy int) [4]byte {
		r, err := xproto.GetImage(x, xproto.ImageFormatZPixmap, xproto.Drawable(o.win),
			int16(sx-img.Rect.Min.X), int16(sy-img.Rect.Min.Y), 1, 1, 0xffffffff).Reply()
		if err != nil {
			t.Fatal(err)
		}
		return [4]byte{r.Data[0], r.Data[1], r.Data[2], r.Data[3]}
	}
	for _, c := range []struct {
		x, y int
		want [4]byte
	}{
		{250, 120, [4]byte{0, 0, 255, 255}}, // red, opaque
		{40, 60, [4]byte{0, 102, 102, 102}}, // yellow at 40 %, premultiplied
		{160, 60, [4]byte{0, 0, 0, 0}},      // nothing
	} {
		if got := px(c.x, c.y); got != c.want {
			t.Errorf("window pixel at (%d,%d) = %v, want %v", c.x, c.y, got, c.want)
		}
	}
	in, err := shape.GetRectangles(x, o.win, shape.SkInput).Reply()
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Rectangles) != 0 {
		t.Errorf("input region %v, want none", in.Rectangles)
	}
}
