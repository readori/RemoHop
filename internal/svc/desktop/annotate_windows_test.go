package desktop

import (
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/png" // ffmpeg's frame
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/readori/RemoHop/internal/dpiaware"
	"github.com/readori/RemoHop/internal/inject"
	"github.com/readori/RemoHop/internal/wintest"
)

// TestWinUIThread: calls run on the thread, one at a time, in order; stop
// runs the cleanup there; a call after stop says the thread is gone.
func TestWinUIThread(t *testing.T) {
	var setupTID, cleanupTID uint32
	ui, err := startUIThread(func() (func(), error) {
		setupTID = windows.GetCurrentThreadId()
		return func() { cleanupTID = windows.GetCurrentThreadId() }, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var order []int
	for i := range 20 {
		if err := ui.call(5*time.Second, func() error {
			if tid := windows.GetCurrentThreadId(); tid != setupTID {
				return fmt.Errorf("call %d ran on thread %d, not %d", i, tid, setupTID)
			}
			order = append(order, i)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i, v := range order {
		if v != i {
			t.Fatalf("calls ran in the order %v", order)
		}
	}
	want := errors.New("from the thread")
	if err := ui.call(5*time.Second, func() error { return want }); err != want {
		t.Fatalf("call returned %v, want %v", err, want)
	}
	if !ui.stop(5 * time.Second) {
		t.Fatal("the thread did not stop")
	}
	if cleanupTID != setupTID {
		t.Fatalf("cleanup ran on thread %d, setup on %d", cleanupTID, setupTID)
	}
	if err := ui.call(time.Second, func() error { return nil }); err == nil {
		t.Fatal("a call after stop succeeded")
	}
	if !ui.stop(time.Second) {
		t.Fatal("a second stop did not return at once")
	}

	if _, err := startUIThread(func() (func(), error) { return nil, want }); err != want {
		t.Fatalf("a failed setup: %v", err)
	}
}

// TestWinAnnotPlatform: a host in the user's session offers drawing.
func TestWinAnnotPlatform(t *testing.T) {
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil || session == 0 {
		t.Skipf("session %d (%v): a service", session, err)
	}
	if open, why := platformAnnot(); open == nil || why != "" {
		t.Fatalf("platformAnnot: open %v, why %q", open != nil, why)
	}
}

var (
	wtBitBlt              = gdi32.NewProc("BitBlt")
	wtCreateSolidBrush    = gdi32.NewProc("CreateSolidBrush")
	wtWindowFromPoint     = user32.NewProc("WindowFromPoint")
	wtGetAncestor         = user32.NewProc("GetAncestor")
	wtGetForegroundWindow = user32.NewProc("GetForegroundWindow")
	wtGetWindowLongPtrW   = user32.NewProc("GetWindowLongPtrW")
	wtIsWindow            = user32.NewProc("IsWindow")
)

const (
	wtWmLButtonDown = 0x0201
	wtWsVisible     = 0x10000000
	wtGwlExStyle    = ^uintptr(19) // -20
	wtGaRoot        = 2
)

// The test's target window: a blue topmost window that reports where it
// is clicked (in screen pixels). One at a time.
var (
	wtClass  = &winClass{name: "RemoHopTestTarget", proc: wtWndProc, brush: -1}
	wtBrush  uintptr
	wtOrigin image.Point
	wtClicks chan image.Point
)

func wtWndProc(hwnd, msg, wp, lp uintptr) uintptr {
	switch msg {
	case pvWmEraseBkgnd:
		return 1
	case pvWmPaint:
		var ps pvPaint
		hdc, _, _ := pvBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		if hdc != 0 {
			pvFillRect.Call(hdc, uintptr(unsafe.Pointer(&ps.Paint)), wtBrush)
			pvEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		}
		return 0
	case wtWmLButtonDown:
		p := image.Pt(int(int16(lp&0xffff)), int(int16(lp>>16&0xffff))).Add(wtOrigin)
		select {
		case wtClicks <- p:
		default:
		}
		return 0
	}
	r, _, _ := pvDefWindowProcW.Call(hwnd, msg, wp, lp)
	return r
}

// startWinTarget shows the target window at r until the test ends.
func startWinTarget(t *testing.T, r image.Rectangle) uintptr {
	t.Helper()
	if wtBrush == 0 {
		wtBrush, _, _ = wtCreateSolidBrush.Call(0x00FF0000) // COLORREF 0x00BBGGRR: blue
	}
	wtOrigin, wtClicks = r.Min, make(chan image.Point, 16)
	var hwnd uintptr
	ui, err := startUIThread(func() (func(), error) {
		class, err := wtClass.register()
		if err != nil {
			return nil, err
		}
		title, _ := windows.UTF16PtrFromString("RemoHop test target")
		var e error
		hwnd, _, e = pvCreateWindowExW.Call(pvWsExTopmost|pvWsExToolWindow, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(title)),
			pvWsPopup|wtWsVisible, uintptr(r.Min.X), uintptr(r.Min.Y), uintptr(r.Dx()), uintptr(r.Dy()), 0, 0, uintptr(moduleHandle()), 0)
		if hwnd == 0 {
			return nil, fmt.Errorf("CreateWindowExW: %v", e)
		}
		pvSetWindowPos.Call(hwnd, pvHwndTopmost, 0, 0, 0, 0, pvSwpNoMove|pvSwpNoSize|pvSwpShowWindow)
		return func() { pvDestroyWindow.Call(hwnd) }, nil
	})
	if err != nil {
		t.Fatalf("the target window: %v", err)
	}
	t.Cleanup(func() { ui.stop(5 * time.Second) })
	time.Sleep(500 * time.Millisecond) // let it paint
	// Something else on the desktop (a first-run dialog, a notification)
	// could sit above it; then neither clicks nor screenshots reach it.
	c := image.Pt((r.Min.X+r.Max.X)/2, (r.Min.Y+r.Max.Y)/2)
	if at := wtWindowAt(c); at != hwnd {
		t.Skipf("RESULT RUNNER LIMIT: another window (%#x) covers the target window at %v\n%s", at, c, wintest.Describe())
	}
	return hwnd
}

// wtWindowAt is the top-level window that a click at p would reach.
func wtWindowAt(p image.Point) uintptr {
	h, _, _ := wtWindowFromPoint.Call(uintptr(uint64(uint32(int32(p.X))) | uint64(uint32(int32(p.Y)))<<32))
	if h == 0 {
		return 0
	}
	root, _, _ := wtGetAncestor.Call(h, wtGaRoot)
	return root
}

// wtGrab takes r of the screen with GDI, layered windows included
// (CAPTUREBLT), as gdigrab and the screenshot service do.
func wtGrab(r image.Rectangle) (*image.RGBA, error) {
	w, h := r.Dx(), r.Dy()
	screen, _, _ := pvGetDC.Call(0)
	if screen == 0 {
		return nil, errors.New("GetDC failed")
	}
	defer pvReleaseDC.Call(0, screen)
	mem, _, _ := pvCreateCompatibleDC.Call(screen)
	if mem == 0 {
		return nil, errors.New("CreateCompatibleDC failed")
	}
	defer pvDeleteDC.Call(mem)
	bi := pvBitmapInfo{Width: int32(w), Height: -int32(h), Planes: 1, BitCount: 32, Size: pvBitmapHeaderSize}
	var bits unsafe.Pointer
	bmp, _, err := pvCreateDIBSection.Call(screen, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if bmp == 0 || bits == nil {
		return nil, fmt.Errorf("CreateDIBSection: %v", err)
	}
	defer pvDeleteObject.Call(bmp)
	old, _, _ := pvSelectObject.Call(mem, bmp)
	defer pvSelectObject.Call(mem, old)
	const srcCopy, captureBlt = 0x00CC0020, 0x40000000
	if r, _, err := wtBitBlt.Call(mem, 0, 0, uintptr(w), uintptr(h), screen, uintptr(r.Min.X), uintptr(r.Min.Y), srcCopy|captureBlt); r == 0 {
		return nil, fmt.Errorf("BitBlt: %v", err)
	}
	pvGdiFlush.Call()
	img := image.NewRGBA(r)
	src := unsafe.Slice((*byte)(bits), w*h*4)
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = src[i+2], src[i+1], src[i], 255
	}
	return img, nil
}

// wtWaitScreen takes screenshots of r until wants hold, for up to 5 s.
func wtWaitScreen(t *testing.T, r image.Rectangle, wants []annotWant, when string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		shot, err := wtGrab(r)
		if err != nil {
			t.Fatalf("%s: screenshot: %v", when, err)
		}
		bad := annotCheck(shot, wants)
		if bad == "" {
			t.Logf("RESULT %s: the screenshot shows what it should", when)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %s", when, bad)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// overlayWindows lists the overlay's windows that are up.
func overlayWindows(t *testing.T, ov annotOverlay) []uintptr {
	t.Helper()
	o, ok := ov.(*winOverlay)
	if !ok {
		t.Fatalf("the overlay is a %T", ov)
	}
	var hs []uintptr
	if err := o.ui.call(5*time.Second, func() error {
		for _, l := range o.wins {
			if l != nil && l.shown {
				hs = append(hs, l.hwnd)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return hs
}

// TestWinAnnotOverlayE2E draws on this Windows desktop (opt-in, see
// annotE2E): the overlay shows a known picture over a blue test window, a
// GDI screenshot finds it there and nowhere else, see-through where the
// picture is transparent; a click at it reaches the test window; the
// overlay takes no focus; it is gone once closed. Then the same through
// the drawing hub, with a stroke as a viewer sends it. With ffmpeg
// (REMOHOP_FFMPEG or PATH), the host's own capture must show the drawing
// too.
func TestWinAnnotOverlayE2E(t *testing.T) {
	annotE2E(t)
	t.Logf("desktop: %s", wintest.Describe())
	spec, err := discoverCapture(0, 30)
	if err != nil {
		t.Fatal(err)
	}
	area := specArea(spec)
	t.Logf("capture %s of %v; monitors %+v; DPI awareness %q", spec.backend, area, spec.displays, dpiaware.Enable())
	if area.Dx() < 800 || area.Dy() < 600 {
		t.Fatalf("the captured area %v is too small for the test", area)
	}
	wintest.SetCursorPos(area.Max.X-5, area.Max.Y-5)
	target := image.Rect(100, 100, 700, 500).Add(area.Min)
	hwnd := startWinTarget(t, target)
	wtWaitScreen(t, target, []annotWant{{target.Min.Add(image.Pt(50, 50)), "blue"}}, "the test window")

	// A red rectangle, its right quarter transparent.
	draw := image.Rect(200, 150, 400, 250).Add(target.Min)
	img := image.NewRGBA(draw)
	hole := draw.Max.X - 50
	for y := draw.Min.Y; y < draw.Max.Y; y++ {
		for x := draw.Min.X; x < hole; x++ {
			i := img.PixOffset(x, y)
			img.Pix[i], img.Pix[i+3] = 255, 255
		}
	}
	red := image.Pt((draw.Min.X+hole)/2, (draw.Min.Y+draw.Max.Y)/2)
	wants := []annotWant{
		{red, "red"},
		{draw.Min.Add(image.Pt(3, 3)), "red"},
		{image.Pt(hole-3, draw.Max.Y-3), "red"},
		{image.Pt(hole+25, red.Y), "blue"},         // the transparent part
		{image.Pt(draw.Min.X-5, red.Y), "blue"},    // left of it
		{image.Pt(red.X, draw.Max.Y+5), "blue"},    // under it
		{target.Min.Add(image.Pt(20, 20)), "blue"}, // far from it
		{image.Pt(target.Max.X-20, red.Y), "blue"},
	}
	open, why := platformAnnot()
	if open == nil {
		t.Fatalf("drawing is not available: %s", why)
	}
	ov, err := open(spec)
	if err != nil {
		t.Fatal(err)
	}
	defer ov.close()
	if err := ov.show(img); err != nil {
		t.Fatal(err)
	}
	wins := overlayWindows(t, ov)
	if len(wins) != 1 {
		t.Fatalf("%d drawing windows are up, want 1", len(wins))
	}
	const wantEx = pvWsExTopmost | pvWsExTransparent | pvWsExToolWindow | pvWsExLayered | pvWsExNoActivate
	if ex, _, _ := wtGetWindowLongPtrW.Call(wins[0], wtGwlExStyle); ex&wantEx != wantEx {
		t.Errorf("extended style %#x, want %#x in it", ex, wantEx)
	}
	wtWaitScreen(t, target, wants, "the drawing is on the screen")

	// Clicks go through to the window under the drawing.
	if at := wtWindowAt(red); at != hwnd {
		t.Errorf("the window at the drawing is %#x, not the test window %#x (the drawing is %#x)", at, hwnd, wins[0])
	}
	inj, err := inject.Open(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := inj.MoveTo(red.X, red.Y); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	inj.Button(inject.Left, true)
	inj.Button(inject.Left, false)
	inj.Close()
	select {
	case p := <-wtClicks:
		if d := p.Sub(red); d.X*d.X+d.Y*d.Y > 4 {
			t.Errorf("the test window was clicked at %v, want %v", p, red)
		} else {
			t.Logf("RESULT a click on the drawing reached the window under it")
		}
	case <-time.After(3 * time.Second):
		t.Errorf("a click on the drawing did not reach the window under it")
	}
	wintest.SetCursorPos(area.Max.X-5, area.Max.Y-5)
	fg, _, _ := wtGetForegroundWindow.Call()
	for _, w := range wins {
		if fg == w {
			t.Errorf("the drawing window %#x is in the foreground", w)
		}
	}

	winHostCapture(t, spec, wants)

	ov.close()
	for _, w := range wins {
		if r, _, _ := wtIsWindow.Call(w); r != 0 {
			t.Errorf("the drawing window %#x is still there after close", w)
		}
	}
	gone := []annotWant{{red, "blue"}, {draw.Min.Add(image.Pt(3, 3)), "blue"}}
	wtWaitScreen(t, target, gone, "the drawing is gone after close")

	// The same through the hub, as a viewer draws: a thick stroke across
	// the middle of the test window, then the session's layer cleared.
	holder := new(int)
	t.Cleanup(func() { annot.release(holder) })
	frac := func(p image.Point) [2]float64 {
		return [2]float64{float64(p.X-area.Min.X) / float64(area.Dx()), float64(p.Y-area.Min.Y) / float64(area.Dy())}
	}
	from, to := image.Pt(target.Min.X+150, red.Y), image.Pt(target.Max.X-150, red.Y)
	if err := annot.apply(holder, area, spec, Annotation{Op: AnnotStroke, ID: 1, Tool: AnnotPen, Color: "#ff0000", Width: 30,
		Pts: [][2]float64{frac(from), frac(to)}, Final: true}); err != nil {
		t.Fatal(err)
	}
	mid := image.Pt((from.X+to.X)/2, red.Y)
	wtWaitScreen(t, target, []annotWant{{mid, "red"}, {from, "red"}, {image.Pt(mid.X, red.Y-40), "blue"}, {target.Min.Add(image.Pt(20, 20)), "blue"}},
		"a stroke through the hub is on the screen")
	if err := annot.apply(holder, area, spec, Annotation{Op: AnnotClear}); err != nil {
		t.Fatal(err)
	}
	wtWaitScreen(t, target, []annotWant{{mid, "blue"}, {from, "blue"}}, "the stroke is gone after clear")
	if err := annot.apply(holder, area, spec, Annotation{Op: AnnotStroke, ID: 2, Tool: AnnotPen, Color: "#ff0000", Width: 30,
		Pts: [][2]float64{frac(from), frac(to)}, Final: true}); err != nil {
		t.Fatal(err)
	}
	wtWaitScreen(t, target, []annotWant{{mid, "red"}}, "a second stroke is on the screen")
	annot.release(holder) // the session ended
	wtWaitScreen(t, target, []annotWant{{mid, "blue"}}, "the stroke is gone after the session ended")
}

// winHostCapture takes a frame with the host's own capture of spec (the
// ffmpeg arguments a session uses, pointer left out) and checks wants on
// it. Without ffmpeg it only says so.
func winHostCapture(t *testing.T, spec captureSpec, wants []annotWant) {
	t.Helper()
	ffmpeg, err := ffmpegPath()
	if err != nil {
		t.Logf("RESULT the host's capture (%s) was not checked: no ffmpeg (%v)", spec.backend, err)
		return
	}
	in := spec.noCursor
	if in == nil {
		in = spec.input
	}
	out := filepath.Join(t.TempDir(), "frame.png")
	vf := "format=rgb24"
	if spec.filter != "" {
		vf = spec.filter + "," + vf
	}
	args := append([]string{"-hide_banner", "-nostdin", "-loglevel", "error"}, in...)
	args = append(args, "-vf", vf, "-frames:v", "15", "-update", "1", "-y", out)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if b, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		t.Errorf("the host's capture (%s): %v: %s", spec.backend, err, strings.TrimSpace(string(b)))
		return
	}
	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	pic, _, err := image.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	shot := image.NewRGBA(pic.Bounds().Add(specArea(spec).Min))
	for y := shot.Rect.Min.Y; y < shot.Rect.Max.Y; y++ {
		for x := shot.Rect.Min.X; x < shot.Rect.Max.X; x++ {
			shot.Set(x, y, pic.At(x-shot.Rect.Min.X, y-shot.Rect.Min.Y))
		}
	}
	if bad := annotCheck(shot, wants); bad != "" {
		t.Errorf("the host's capture (%s): %s", spec.backend, bad)
		return
	}
	t.Logf("RESULT the host's capture (%s) shows the drawing", spec.backend)
}
