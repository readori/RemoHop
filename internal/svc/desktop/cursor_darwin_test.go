package desktop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/inject"
)

// TestMacPointer reads this Mac's pointer as a session would (opt-in, see
// macDesktopE2E): it moves the pointer to a known pixel of the main
// display, checks that the reader finds it there, and that the pointer's
// image can be sent.
func TestMacPointer(t *testing.T) {
	macDesktopE2E(t)
	spec, err := discoverCapture(0, 30)
	if err != nil {
		t.Fatal(err)
	}
	src, err := newMacCursor(spec)
	if err != nil {
		t.Fatal(err)
	}
	defer src.close()
	inj, err := inject.Open(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer inj.Close()
	g := macGeometry(spec)
	if g == nil {
		t.Fatal("no geometry for the captured display")
	}
	const px, py = 101, 61
	if err := inj.MoveToF(g.PixelToPoint(px, py)); err != nil {
		t.Fatal(err)
	}
	var r cursorReading
	for end := time.Now().Add(2 * time.Second); ; time.Sleep(cursorEvery) {
		if r, err = src.read(); err != nil {
			t.Fatal(err)
		}
		if abs(r.x-px) <= 1 && abs(r.y-py) <= 1 || time.Now().After(end) {
			break
		}
	}
	t.Logf("RESULT pointer moved to pixel (%d, %d) of a %dx%d display (%vx%v points), read at (%d, %d), visible %v",
		px, py, g.PixelWidth, g.PixelHeight, g.Width, g.Height, r.x, r.y, r.visible)
	if abs(r.x-px) > 1 || abs(r.y-py) > 1 {
		t.Errorf("pointer read at (%d, %d), moved to (%d, %d)", r.x, r.y, px, py)
	}
	img, err := src.image()
	if err != nil {
		t.Fatal(err)
	}
	s, err := encodeCursor(img)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("RESULT pointer image %dx%d, hotspot (%d, %d), %d bytes of PNG; cursor seed available: %v",
		s.Width, s.Height, s.HotX, s.HotY, len(s.PNG), macCursorSeed != nil)
}

// TestMacPointerImages compares the window server's image of the pointer,
// which the desktop app's background service sends, with NSCursor's. It
// only reads the pointer. REMOHOP_SHOTS=/dir keeps both images.
func TestMacPointerImages(t *testing.T) {
	if os.Getenv("REMOHOP_DESKTOP_E2E") != "1" {
		t.Skip("set REMOHOP_DESKTOP_E2E=1 to read this Mac's pointer")
	}
	if err := loadMacCursor(); err != nil {
		t.Fatal(err)
	}
	for _, scale := range []float64{1, 2} {
		ws, ok, err := readWindowServerCursor(scale, scale)
		if err != nil || !ok {
			t.Fatalf("the window server: %v, %v", ok, err)
		}
		ns, ok, err := readMacCursorImage(scale, scale)
		if err != nil || !ok {
			t.Fatalf("NSCursor: %v, %v", ok, err)
		}
		if dir := os.Getenv("REMOHOP_SHOTS"); dir != "" {
			for name, img := range map[string]cursorImage{"ws": ws, "ns": ns} {
				s, err := encodeCursor(img)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("pointer-%s-%vx.png", name, scale)), s.PNG, 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		t.Logf("RESULT at %vx: window server %dx%d, hot spot (%d, %d); NSCursor %dx%d, hot spot (%d, %d)",
			scale, ws.w, ws.h, ws.hx, ws.hy, ns.w, ns.h, ns.hx, ns.hy)
		// The two may have margins of different width: compare around the
		// hot spot, colours over grey.
		var n, sum int
		for y := -min(ws.hy, ns.hy); y < min(ws.h-ws.hy, ns.h-ns.hy); y++ {
			for x := -min(ws.hx, ns.hx); x < min(ws.w-ws.hx, ns.w-ns.hx); x++ {
				a := ws.pix[((ws.hy+y)*ws.w+ws.hx+x)*4:]
				b := ns.pix[((ns.hy+y)*ns.w+ns.hx+x)*4:]
				for c := range 3 {
					over := func(p []byte) int { return (int(p[c])*int(p[3]) + 128*(255-int(p[3]))) / 255 }
					sum += abs(over(a) - over(b))
					n++
				}
			}
		}
		if n == 0 {
			t.Fatal("the images do not overlap")
		}
		diff := float64(sum) / float64(n)
		t.Logf("RESULT at %vx: %.1f of 255 apart on average over %d values", scale, diff, n)
		if diff > 25 {
			t.Errorf("at %vx the images differ by %.1f of 255 on average", scale, diff)
		}
	}
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
