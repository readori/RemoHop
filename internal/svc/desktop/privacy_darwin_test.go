package desktop

import (
	"io"
	"os"
	"testing"
	"time"
)

func TestCoverDrops(t *testing.T) {
	const host = 4321
	for _, c := range []struct {
		typ  uint32
		pid  int64
		drop bool
	}{
		{cgEventKeyDown, 0, true},
		{cgEventKeyDown, host, false},
		{cgEventKeyDown, 99, true}, // another program's input
		{cgEventKeyUp, 0, false},
		{cgEventFlagsChanged, 0, false},
		{cgEventMouseMoved, 0, true},
		{cgEventMouseMoved, host, false},
		{cgEventLeftMouseDown, 0, true},
		{cgEventLeftMouseUp, 0, false},
		{cgEventRightMouseDown, 0, true},
		{cgEventRightMouseUp, 0, false},
		{cgEventOtherMouseDown, 0, true},
		{cgEventOtherMouseUp, 0, false},
		{cgEventLeftMouseDragged, 0, true},
		{cgEventScrollWheel, 0, true},
		{cgEventScrollWheel, host, false},
	} {
		if got := coverDrops(c.typ, c.pid, host); got != c.drop {
			t.Errorf("coverDrops(%d, %d) = %v, want %v", c.typ, c.pid, got, c.drop)
		}
	}
	m := coverEventMask()
	for _, typ := range []uint{cgEventKeyUp, cgEventFlagsChanged, cgEventLeftMouseUp, cgEventRightMouseUp, cgEventOtherMouseUp} {
		if m&(1<<typ) != 0 {
			t.Errorf("the tap sees type %d, which always passes", typ)
		}
	}
}

func TestPlatformPrivacyNeedsSCK(t *testing.T) {
	t.Setenv("REMOHOP_MAC_DIRECT_CAPTURE", "1")
	if start, why := platformPrivacy(); start != nil || why == "" {
		t.Fatalf("with the AVFoundation capture: start %v, why %q", start != nil, why)
	}
}

// lumaStream is a running capture whose frames' mean luma arrive on c.
type lumaStream struct {
	src hubSource
	c   chan int
}

func startLuma(t *testing.T, id uint32, w, h int) *lumaStream {
	t.Helper()
	src, err := sckProducer(id, w, h).start(10, false)
	if err != nil {
		t.Fatal(err)
	}
	ls := &lumaStream{src: src, c: make(chan int, 64)}
	go func() {
		defer close(ls.c)
		frame := make([]byte, w*h*3/2)
		for {
			if _, err := io.ReadFull(src, frame); err != nil {
				return
			}
			sum := 0
			for _, v := range frame[:w*h] {
				sum += int(v)
			}
			select {
			case ls.c <- sum / (w * h):
			default:
			}
		}
	}()
	return ls
}

func (ls *lumaStream) stop() { ls.src.stop() }

// within returns the mean luma of the next frame within d, or false.
func (ls *lumaStream) within(d time.Duration) (int, bool) {
	select {
	case y, ok := <-ls.c:
		return y, ok
	case <-time.After(d):
		return 0, false
	}
}

// TestMacPrivacyCover puts the real cover up for a few seconds
// (REMOHOP_TEST_PRIVACY_COVER=1: it covers the screen and holds back the
// local keyboard and mouse meanwhile; needs Screen Recording and
// Accessibility). The capture must see the desktop through it, both a
// stream that was running when it went up and one started under it, and a
// stream that does not leave its process out must see it black, which
// shows the cover is really on the screen.
func TestMacPrivacyCover(t *testing.T) {
	if os.Getenv("REMOHOP_TEST_PRIVACY_COVER") != "1" {
		t.Skip("REMOHOP_TEST_PRIVACY_COVER=1 puts a real cover on the screen")
	}
	d := mainDisplay(t)
	w, h := 320, 180
	start := func() *lumaStream { return startLuma(t, d.ID, w, h) }
	// first is the first frame of a new stream (SCK always sends one).
	first := func() int {
		s := start()
		defer s.stop()
		y, ok := s.within(5 * time.Second)
		if !ok {
			t.Fatal("a new stream sent no frame in 5 s")
		}
		return y
	}
	before := first()
	t.Logf("mean luma before: %d", before)
	if before < 30 {
		t.Skipf("the screen is too dark (mean luma %d) to tell the cover from it", before)
	}
	running := start()
	defer running.stop()
	// Drain what it queued; SCK then sends a frame only when the picture
	// changes.
	for drain := time.Now(); time.Since(drain) < 2*time.Second; {
		if _, ok := running.within(400 * time.Millisecond); !ok {
			break
		}
	}
	ended := make(chan string, 1)
	t0 := time.Now()
	down, err := startMacCover(func(code string) { ended <- code })
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("cover up in %v", time.Since(t0).Round(time.Millisecond))
	defer down()
	for range 3 {
		y, ok := running.within(700 * time.Millisecond)
		if !ok {
			t.Log("running stream: no new frame (nothing changed in its picture)")
			break
		}
		t.Logf("running stream under the cover: mean luma %d", y)
		if y < before/2 {
			t.Errorf("the running stream shows the cover (mean luma %d, %d before)", y, before)
		}
	}
	under := first()
	t.Logf("new stream under the cover: mean luma %d", under)
	if under < before/2 {
		t.Errorf("a stream started under the cover shows it (mean luma %d, %d before)", under, before)
	}
	// Without the exclusion the cover must show, black.
	sckMu.Lock()
	pid := sckExcluded
	sckMu.Unlock()
	if err := sckSetExcluded(0); err != nil {
		t.Fatal(err)
	}
	if y, ok := running.within(2 * time.Second); ok {
		t.Logf("running stream, cover no longer left out: mean luma %d", y)
		if y > 40 {
			t.Errorf("the running stream does not show the cover once it is not left out (mean luma %d)", y)
		}
	} else {
		t.Errorf("the running stream sent no frame after its filter changed to show the cover")
	}
	if y := first(); y > 40 {
		t.Errorf("the cover is not on the screen: a stream that does not leave it out has mean luma %d", y)
	} else {
		t.Logf("new stream, cover not left out: mean luma %d", y)
	}
	if err := sckSetExcluded(pid); err != nil {
		t.Fatal(err)
	}
	t1 := time.Now()
	down()
	t.Logf("cover down in %v", time.Since(t1).Round(time.Millisecond))
	select {
	case code := <-ended:
		t.Errorf("the cover reported it ended on its own (%q) when taken down", code)
	case <-time.After(300 * time.Millisecond):
	}
	sckMu.Lock()
	left := sckExcluded
	sckMu.Unlock()
	if left != 0 {
		t.Errorf("the capture still leaves out process %d", left)
	}
	if y := first(); y < before/2 {
		t.Errorf("after the cover came down the screen looks dark (mean luma %d)", y)
	}
}
