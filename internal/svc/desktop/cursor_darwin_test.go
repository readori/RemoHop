package desktop

import (
	"context"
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

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
