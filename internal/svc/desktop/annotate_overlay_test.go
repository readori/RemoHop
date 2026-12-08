package desktop

import (
	"bufio"
	"bytes"
	"fmt"
	"image"
	"image/color"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/readori/RemoHop/internal/inject"
)

// The parts of the Windows and macOS overlays that need no window system.

func TestAnnotMonitorParts(t *testing.T) {
	left := image.Rect(-1920, 0, 0, 1080)
	main := image.Rect(0, 0, 2560, 1440)
	above := image.Rect(0, -1080, 1920, 0)
	mons := []image.Rectangle{main, left, above}
	// A drawing across the left monitor and the main one.
	r := image.Rect(-100, 500, 300, 700)
	got := annotMonitorParts(r, mons)
	want := []image.Rectangle{image.Rect(0, 500, 300, 700), image.Rect(-100, 500, 0, 700), {}}
	if len(got) != len(want) {
		t.Fatalf("%d parts, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] && !(got[i].Empty() && want[i].Empty()) {
			t.Errorf("part %d is %v, want %v", i, got[i], want[i])
		}
	}
	// A drawing on none of the monitors is in no part.
	gap := image.Rect(1900, 1000, 2000, 1200)
	for i, p := range annotMonitorParts(gap, []image.Rectangle{left, above}) {
		if !p.Empty() {
			t.Errorf("part %d is %v, want empty", i, p)
		}
	}
	// No monitors known: the whole drawing, one window.
	if got := annotMonitorParts(r, nil); len(got) != 1 || got[0] != r {
		t.Errorf("without monitors: %v", got)
	}
}

func TestAnnotToBGRA(t *testing.T) {
	img := image.NewRGBA(image.Rect(10, 20, 14, 23))
	img.Set(11, 21, color.RGBA{200, 100, 50, 255})
	img.SetRGBA(13, 22, color.RGBA{60, 30, 0, 128}) // premultiplied, kept as is
	part := image.Rect(11, 21, 14, 23)              // 3x2, inside the picture
	dst := make([]byte, 3*2*4)
	annotToBGRA(dst, img, part)
	px := func(x, y int) [4]byte {
		i := ((y-part.Min.Y)*part.Dx() + x - part.Min.X) * 4
		return [4]byte(dst[i : i+4])
	}
	if got := px(11, 21); got != [4]byte{50, 100, 200, 255} {
		t.Errorf("pixel 11,21 is %v, want BGRA 50,100,200,255", got)
	}
	if got := px(13, 22); got != [4]byte{0, 30, 60, 128} {
		t.Errorf("pixel 13,22 is %v, want BGRA 0,30,60,128", got)
	}
	if got := px(12, 21); got != [4]byte{} {
		t.Errorf("pixel 12,21 is %v, want transparent", got)
	}
}

func TestMacOverlayFrame(t *testing.T) {
	// A Retina display left of the main one: 1440x900 points, 2880x1800
	// pixels.
	g := inject.DisplayGeometry{X: -1440, Y: 100, Width: 1440, Height: 900, PixelWidth: 2880, PixelHeight: 1800}
	f := macOverlayFrame(g, image.Rect(200, 400, 1000, 600))
	want := annotFrame{X: -1340, Y: 300, W: 400, H: 100, PW: 800, PH: 200}
	if f != want {
		t.Errorf("frame %+v, want %+v", f, want)
	}
	// Unknown pixel size: points are pixels.
	g = inject.DisplayGeometry{X: 0, Y: 0, Width: 1920, Height: 1080}
	if f := macOverlayFrame(g, image.Rect(10, 20, 30, 50)); f != (annotFrame{X: 10, Y: 20, W: 20, H: 30, PW: 20, PH: 30}) {
		t.Errorf("frame %+v", f)
	}
	// AppKit counts from the bottom of the main display: a 100-point
	// rectangle whose top is 300 points down a 900-point display has its
	// bottom 500 points up.
	if y := appKitY(900, 300, 100); y != 500 {
		t.Errorf("appKitY = %v, want 500", y)
	}
}

func TestAnnotShowWire(t *testing.T) {
	// A picture whose rows are wider than it (a sub-image) goes over
	// without the rest of the rows.
	big := image.NewRGBA(image.Rect(0, 0, 8, 6))
	for i := range big.Pix {
		big.Pix[i] = byte(i)
	}
	img := big.SubImage(image.Rect(2, 1, 5, 4)).(*image.RGBA)
	f := annotFrame{X: 1.5, Y: -20, W: 1.5, H: 1.5, PW: 3, PH: 3}
	var buf bytes.Buffer
	if err := writeAnnotShow(&buf, f, img); err != nil {
		t.Fatal(err)
	}
	buf.WriteString("quit\n")
	r := bufio.NewReader(&buf)
	cmd, got, pix, err := readAnnotCommand(r)
	if err != nil || cmd != "show" || got != f {
		t.Fatalf("read %q %+v %v, want show %+v", cmd, got, err, f)
	}
	if len(pix) != 3*3*4 {
		t.Fatalf("%d bytes of pixels, want %d", len(pix), 3*3*4)
	}
	for y := 0; y < 3; y++ {
		for x := 0; x < 3; x++ {
			i := big.PixOffset(2+x, 1+y)
			if !bytes.Equal(pix[(y*3+x)*4:(y*3+x)*4+4], big.Pix[i:i+4]) {
				t.Fatalf("pixel %d,%d differs", x, y)
			}
		}
	}
	if cmd, _, _, err := readAnnotCommand(r); cmd != "quit" || err != nil {
		t.Fatalf("next command %q, %v", cmd, err)
	}
	if _, _, _, err := readAnnotCommand(r); err != io.EOF {
		t.Fatalf("at the end: %v, want EOF", err)
	}

	if err := writeAnnotShow(io.Discard, annotFrame{PW: 2, PH: 3}, img); err == nil {
		t.Error("a frame of another size than the picture was sent")
	}
	for _, bad := range []string{
		"show 0 0 10 10 0 5\n",                // no pixels
		"show 0 0 10 10 20000 5\n",            // too wide
		"show 0 0 0 10 5 5\n",                 // no width in points
		"show 0 0 NaN 10 5 5\n",               // not a number
		"show 0 0 10 10 5\n",                  // short line
		"show 0 0 10 10 2 2\n" + "short data", // fewer pixels than said
	} {
		if _, _, _, err := readAnnotCommand(bufio.NewReader(strings.NewReader(bad))); err == nil {
			t.Errorf("%q was read", bad)
		}
	}
}

// The real-screen tests of the Windows and macOS overlays
// (annotate_windows_test.go, annotate_darwin_test.go) share these.

// annotE2E skips a test that draws on this machine's real screen unless
// REMOHOP_ANNOTATE_E2E=1 (or REMOHOP_DESKTOP_E2E=1) asks for it.
func annotE2E(t *testing.T) {
	t.Helper()
	if os.Getenv("REMOHOP_ANNOTATE_E2E") != "1" && os.Getenv("REMOHOP_DESKTOP_E2E") != "1" {
		t.Skip("set REMOHOP_ANNOTATE_E2E=1 to draw on this desktop")
	}
}

// annotWant is a colour expected at a point of the screen.
type annotWant struct {
	p    image.Point
	what string // "red" or "blue"
}

// annotColorIs reports whether the pixel is clearly red or clearly blue.
// A display's colour profile shifts pure colours, so exact values are not
// compared.
func annotColorIs(px [4]uint8, what string) bool {
	r, g, b := int(px[0]), int(px[1]), int(px[2])
	switch what {
	case "red":
		return r >= 140 && r-g >= 60 && r-b >= 60
	case "blue":
		return b >= 140 && b-r >= 60 && b-g >= 60
	}
	return false
}

// annotCheck is the first point of shot not of its expected colour, "" when
// every one is.
func annotCheck(shot *image.RGBA, wants []annotWant) string {
	for _, w := range wants {
		if !w.p.In(shot.Rect) {
			return fmt.Sprintf("pixel %v is outside the screenshot %v", w.p, shot.Rect)
		}
		i := shot.PixOffset(w.p.X, w.p.Y)
		px := [4]uint8(shot.Pix[i : i+4])
		if !annotColorIs(px, w.what) {
			return fmt.Sprintf("pixel %v is RGB %d,%d,%d, want %s", w.p, px[0], px[1], px[2], w.what)
		}
	}
	return ""
}

func TestAnnotCheck(t *testing.T) {
	shot := image.NewRGBA(image.Rect(10, 10, 14, 12))
	shot.SetRGBA(11, 10, color.RGBA{235, 40, 30, 255}) // red through a colour profile
	shot.SetRGBA(12, 11, color.RGBA{20, 30, 250, 255})
	shot.SetRGBA(13, 11, color.RGBA{200, 0, 200, 255}) // neither
	if bad := annotCheck(shot, []annotWant{{image.Pt(11, 10), "red"}, {image.Pt(12, 11), "blue"}}); bad != "" {
		t.Error(bad)
	}
	for _, w := range []annotWant{{image.Pt(11, 10), "blue"}, {image.Pt(13, 11), "red"}, {image.Pt(13, 11), "blue"},
		{image.Pt(10, 10), "red"}, {image.Pt(20, 10), "red"}} {
		if annotCheck(shot, []annotWant{w}) == "" {
			t.Errorf("%v passed", w)
		}
	}
}
