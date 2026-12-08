package desktop

import (
	"context"
	"fmt"
	"image"
	"image/draw"
	_ "image/png" // screencapture's and ffmpeg's pictures
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/inject"
)

// TestMacAnnotPlatform: every macOS host offers drawing.
func TestMacAnnotPlatform(t *testing.T) {
	if open, why := platformAnnot(); open == nil || why != "" {
		t.Fatalf("platformAnnot: open %v, why %q", open != nil, why)
	}
}

// macTargetSource is the test's target window: borderless, solid blue,
// above other applications' windows (but under the drawing), on the main
// display at 120,140 points, 480x320. It prints where it is (as
// macPatternSource does) and every mouse press it receives.
const macTargetSource = `import AppKit

setvbuf(stdout, nil, _IOLBF, 0)

final class Target: NSView {
    override var isFlipped: Bool { true }
    override func acceptsFirstMouse(for event: NSEvent?) -> Bool { true }
    override func draw(_ dirty: NSRect) {
        NSColor(srgbRed: 0, green: 0, blue: 1, alpha: 1).setFill()
        bounds.fill()
    }
    override func mouseDown(with e: NSEvent) {
        let p = convert(e.locationInWindow, from: nil)
        print("DOWN \(e.buttonNumber) \(Int(p.x.rounded(.down))) \(Int(p.y.rounded(.down))) \(e.clickCount)")
    }
}

let app = NSApplication.shared
app.setActivationPolicy(.accessory)
guard let screen = NSScreen.screens.first else {
    print("FAIL no screen")
    exit(1)
}
let f = screen.frame
let x: CGFloat = 120, y: CGFloat = 140, w: CGFloat = 480, h: CGFloat = 320
let win = NSWindow(contentRect: NSRect(x: f.minX + x, y: f.maxY - y - h, width: w, height: h),
                   styleMask: [.borderless], backing: .buffered, defer: false)
win.level = .screenSaver
win.isOpaque = true
win.hasShadow = false
win.collectionBehavior = [.canJoinAllSpaces, .stationary]
win.contentView = Target(frame: NSRect(x: 0, y: 0, width: w, height: h))
win.orderFrontRegardless()
DispatchQueue.main.asyncAfter(deadline: .now() + 0.7) {
    print("READY \(Int(x)) \(Int(y)) \(Int(w)) \(Int(h)) \(screen.backingScaleFactor) \(Int(f.width)) \(Int(f.height)) \(win.isVisible)")
}
app.run()
`

// macScreenshot is the main display as screencapture takes it, scaled to
// the display's pixels (d) if it is not already.
func macScreenshot(t *testing.T, d inject.DisplayGeometry) *image.RGBA {
	t.Helper()
	file := filepath.Join(t.TempDir(), "shot.png")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "screencapture", "-x", "-t", "png", "-D", "1", file).CombinedOutput(); err != nil {
		t.Fatalf("screencapture (does this process have the Screen Recording permission?): %v: %s", err, strings.TrimSpace(string(out)))
	}
	return macDecode(t, file, d)
}

// macDecode reads a PNG of display d into its pixels.
func macDecode(t *testing.T, file string, d inject.DisplayGeometry) *image.RGBA {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	pic, _, err := image.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	b := pic.Bounds()
	out := image.NewRGBA(image.Rect(0, 0, d.PixelWidth, d.PixelHeight))
	if b.Dx() == d.PixelWidth && b.Dy() == d.PixelHeight {
		draw.Draw(out, out.Rect, pic, b.Min, draw.Src)
		return out
	}
	// Another scale: nearest pixel.
	for y := 0; y < d.PixelHeight; y++ {
		for x := 0; x < d.PixelWidth; x++ {
			out.Set(x, y, pic.At(b.Min.X+x*b.Dx()/d.PixelWidth, b.Min.Y+y*b.Dy()/d.PixelHeight))
		}
	}
	return out
}

// macWaitScreen takes screenshots until wants hold, for up to 8 s.
func macWaitScreen(t *testing.T, d inject.DisplayGeometry, wants []annotWant, when string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		bad := annotCheck(macScreenshot(t, d), wants)
		if bad == "" {
			t.Logf("RESULT %s: the screenshot shows what it should", when)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %s", when, bad)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestMacAnnotOverlayE2E draws on this Mac's screen (opt-in, see
// annotE2E; needs the Screen Recording permission for the screenshots,
// Accessibility for the click, and Xcode's swiftc for the test window):
// the overlay process shows a known picture over a blue test window, a
// screenshot finds it there and nowhere else, see-through where the
// picture is transparent; a click at it reaches the test window; the
// overlay never becomes the front application; it is gone once closed.
// ScreenCaptureKit (where this Mac has it) and, with ffmpeg, AVFoundation
// must see it too. Then the same through the drawing hub.
func TestMacAnnotOverlayE2E(t *testing.T) {
	annotE2E(t)
	ds, err := macDisplaysAwake()
	if err != nil || len(ds) == 0 {
		t.Fatalf("displays: %v %v", ds, err)
	}
	d := ds[0]
	if !d.Main {
		t.Fatalf("the first display %+v is not the main one", d)
	}
	// What discoverCapture makes of display 1: its pixels, counted from
	// its top-left.
	spec := captureSpec{screen: 0, width: d.PixelWidth, height: d.PixelHeight}
	area := specArea(spec)
	granted, known := screenCaptureAccess()
	t.Logf("main display %+v; Screen Recording granted %v (known %v)", d, granted, known)
	win := startMacWindow(t, macTargetSource)
	sx, sy := float64(d.PixelWidth)/d.Width, float64(d.PixelHeight)/d.Height
	// px is the display pixel at x, y points from the display's
	// top-left.
	px := func(x, y float64) image.Point {
		return image.Pt(int(math.Floor(x*sx)), int(math.Floor(y*sy)))
	}
	tx, ty := float64(win.x), float64(win.y)
	macWaitScreen(t, d, []annotWant{{px(tx+50, ty+50), "blue"}}, "the test window")

	// A red rectangle 200x100 points, 100 points into the test window,
	// its right quarter transparent.
	drawn := image.Rectangle{px(tx+100, ty+80), px(tx+300, ty+180)}
	hole := px(tx+250, 0).X
	img := image.NewRGBA(drawn)
	for y := drawn.Min.Y; y < drawn.Max.Y; y++ {
		for x := drawn.Min.X; x < hole; x++ {
			i := img.PixOffset(x, y)
			img.Pix[i], img.Pix[i+3] = 255, 255
		}
	}
	redPt := image.Pt(int(tx+175), int(ty+130)) // points
	red := px(float64(redPt.X), float64(redPt.Y))
	wants := []annotWant{
		{red, "red"},
		{px(tx+104, ty+84), "red"},
		{px(tx+246, ty+176), "red"},
		{px(tx+275, ty+130), "blue"}, // the transparent part
		{px(tx+95, ty+130), "blue"},  // left of it
		{px(tx+175, ty+185), "blue"}, // under it
		{px(tx+20, ty+20), "blue"},   // far from it
		{px(tx+460, ty+130), "blue"},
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
	pid := ov.(*macOverlay).child.cmd.Process.Pid
	macWaitScreen(t, d, wants, "the drawing is on the screen")

	// Clicks go through to the window under the drawing.
	inj, err := inject.Open(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	inj.MoveTo(int(d.X)+redPt.X, int(d.Y)+redPt.Y)
	time.Sleep(150 * time.Millisecond)
	inj.Button(inject.Left, true)
	inj.Button(inject.Left, false)
	inj.MoveTo(int(d.X)+5, int(d.Y)+int(d.Height)-5)
	inj.Close()
	deadline := time.After(3 * time.Second)
	for clicked := false; !clicked; {
		select {
		case ev := <-win.events:
			var b, x, y, n int
			if _, err := fmt.Sscanf(ev, "DOWN %d %d %d %d", &b, &x, &y, &n); err != nil {
				continue
			}
			want := redPt.Sub(image.Pt(win.x, win.y))
			if dx, dy := x-want.X, y-want.Y; dx*dx+dy*dy > 8 {
				t.Errorf("the test window was clicked at %d,%d, want %v", x, y, want)
			} else {
				t.Logf("RESULT a click on the drawing reached the window under it")
			}
			clicked = true
		case <-deadline:
			t.Errorf("a click on the drawing did not reach the window under it")
			clicked = true
		}
	}
	if front := lsFront(t); front == pid {
		t.Errorf("the overlay process (pid %d) is the front application", front)
	}

	macSCKCapture(t, d, wants)
	macAVFCapture(t, d, wants)

	ov.close()
	gone := []annotWant{{red, "blue"}, {px(tx+104, ty+84), "blue"}}
	macWaitScreen(t, d, gone, "the drawing is gone after close")
	if err := exec.Command("kill", "-0", fmt.Sprint(pid)).Run(); err == nil {
		t.Errorf("the overlay process %d still runs after close", pid)
	}

	// The same through the hub, as a viewer draws.
	holder := new(int)
	t.Cleanup(func() { annot.release(holder) })
	frac := func(p image.Point) [2]float64 {
		return [2]float64{float64(p.X-area.Min.X) / float64(area.Dx()), float64(p.Y-area.Min.Y) / float64(area.Dy())}
	}
	from, to := px(tx+150, ty+130), px(tx+330, ty+130)
	mid := image.Pt((from.X+to.X)/2, from.Y)
	stroke := func(id uint32) {
		t.Helper()
		if err := annot.apply(holder, area, spec, Annotation{Op: AnnotStroke, ID: id, Tool: AnnotPen, Color: "#ff0000",
			Width: 30 * sx, Pts: [][2]float64{frac(from), frac(to)}, Final: true}); err != nil {
			t.Fatal(err)
		}
	}
	stroke(1)
	macWaitScreen(t, d, []annotWant{{mid, "red"}, {from, "red"}, {px(tx+240, ty+90), "blue"}, {px(tx+20, ty+20), "blue"}},
		"a stroke through the hub is on the screen")
	if err := annot.apply(holder, area, spec, Annotation{Op: AnnotClear}); err != nil {
		t.Fatal(err)
	}
	macWaitScreen(t, d, []annotWant{{mid, "blue"}, {from, "blue"}}, "the stroke is gone after clear")
	stroke(2)
	macWaitScreen(t, d, []annotWant{{mid, "red"}}, "a second stroke is on the screen")
	annot.release(holder) // the session ended
	macWaitScreen(t, d, []annotWant{{mid, "blue"}}, "the stroke is gone after the session ended")
}

// macSCKCapture takes a frame of display d with the host's
// ScreenCaptureKit capture (what REMOHOP_MAC_CAPTURE=sck and privacy mode
// use) and checks wants on it, from its NV12 colours. Where it cannot run
// it says so.
func macSCKCapture(t *testing.T, d inject.DisplayGeometry, wants []annotWant) {
	t.Helper()
	if err := sckLoad(); err != nil {
		t.Logf("RESULT ScreenCaptureKit was not checked: %v", err)
		return
	}
	w, h := d.PixelWidth&^1, d.PixelHeight&^1
	src, err := sckProducer(d.ID, w, h).start(10, false)
	if err != nil {
		t.Logf("RESULT ScreenCaptureKit was not checked: it does not start here: %v", err)
		return
	}
	defer src.stop()
	frame := make([]byte, w*h*3/2)
	// The latest of a few frames: the first can be older than the
	// drawing.
	for i := 0; i < 5; i++ {
		got := make(chan error, 1)
		go func() { _, err := io.ReadFull(src, frame); got <- err }()
		select {
		case err := <-got:
			if err != nil {
				t.Errorf("ScreenCaptureKit: %v (%s)", err, src.errorText())
				return
			}
		case <-time.After(5 * time.Second):
			t.Errorf("ScreenCaptureKit: no frame in 5 s")
			return
		}
	}
	// Red has more Cr than Cb, blue more Cb than Cr, whatever the
	// matrix and range.
	for _, want := range wants {
		x, y := min(want.p.X, w-1), min(want.p.Y, h-1)
		uv := w*h + (y/2)*w + (x/2)*2
		cb, cr := int(frame[uv]), int(frame[uv+1])
		ok := want.what == "red" && cr-cb >= 60 || want.what == "blue" && cb-cr >= 60
		if !ok {
			t.Errorf("ScreenCaptureKit: pixel %v has Y %d Cb %d Cr %d, want %s", want.p, frame[y*w+x], cb, cr, want.what)
			return
		}
	}
	t.Logf("RESULT ScreenCaptureKit's capture shows the drawing")
}

// macAVFCapture takes a frame of display d with AVFoundation through
// ffmpeg, as the host's default capture does, and checks wants on it.
// Without ffmpeg it says so.
func macAVFCapture(t *testing.T, d inject.DisplayGeometry, wants []annotWant) {
	t.Helper()
	ffmpeg, err := ffmpegPath()
	if err != nil {
		t.Logf("RESULT AVFoundation was not checked: no ffmpeg (%v)", err)
		return
	}
	out := filepath.Join(t.TempDir(), "frame.png")
	args := append([]string{"-hide_banner", "-nostdin", "-loglevel", "error"}, darwinCaptureInputArgs(false, 30, "0", 0)...)
	args = append(args, "-frames:v", "15", "-update", "1", "-y", out)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if b, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		t.Errorf("AVFoundation: %v: %s", err, strings.TrimSpace(string(b)))
		return
	}
	if bad := annotCheck(macDecode(t, out, d), wants); bad != "" {
		t.Errorf("AVFoundation: %s", bad)
		return
	}
	t.Logf("RESULT AVFoundation's capture shows the drawing")
}
