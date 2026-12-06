package desktop

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/inject"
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
	// The cover's debug lines (which events it drops, from which process)
	// come through slog.
	t.Setenv("REMOHOP_PRIVACY_COVER_DEBUG", "1")
	said := &coverLines{}
	prev := slog.Default()
	slog.SetDefault(slog.New(said))
	defer slog.SetDefault(prev)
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
	checkCoverInput(t, said)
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
	// Frames queued before the change still show the desktop; the cover
	// must come within 2 s.
	dark := -1
	for until := time.Now().Add(2 * time.Second); time.Now().Before(until); {
		y, ok := running.within(time.Until(until))
		if !ok {
			break
		}
		if y <= 40 {
			dark = y
			break
		}
	}
	if dark < 0 {
		t.Errorf("the running stream did not show the cover within 2 s of no longer leaving it out")
	} else {
		t.Logf("running stream, cover no longer left out: mean luma %d", dark)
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

// checkCoverInput: under the cover the pointer follows what this process
// (the cover's host) injects, and not what another process injects, which
// the cover's tap treats like the local mouse.
func checkCoverInput(t *testing.T, said *coverLines) {
	inj, err := inject.Open(context.Background(), nil)
	if err != nil {
		t.Errorf("open the injector: %v", err)
		return
	}
	defer inj.Close()
	x0, y0, _ := inj.PointerF()
	defer inj.MoveToF(x0, y0)
	near := func(x, y, wx, wy float64) bool { return math.Abs(x-wx) < 2 && math.Abs(y-wy) < 2 }
	inj.MoveToF(x0+30, y0+30)
	time.Sleep(200 * time.Millisecond)
	x1, y1, _ := inj.PointerF()
	if !near(x1, y1, x0+30, y0+30) {
		t.Errorf("the host's own move did not pass the cover: pointer at %.0f,%.0f, sent to %.0f,%.0f", x1, y1, x0+30, y0+30)
	} else {
		t.Logf("the host's move passed: pointer at %.0f,%.0f", x1, y1)
	}
	exe, _ := os.Executable()
	// F13 does nothing anywhere: a harmless key to see the tap pass the
	// host's keys and drop another process's.
	const f13 = 183
	inj.KeyEvdev(f13, true)
	inj.KeyEvdev(f13, false)
	cmd := exec.Command(exe, "-test.run", "^TestHelperInjectMove$")
	cmd.Env = append(os.Environ(), fmt.Sprintf("REMOHOP_TEST_INJECT_MOVE=%.0f,%.0f", x0+90, y0+90))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("the other process: %v %s", err, out)
		return
	}
	time.Sleep(200 * time.Millisecond)
	x2, y2, _ := inj.PointerF()
	if !near(x2, y2, x1, y1) {
		t.Errorf("another process moved the pointer under the cover: %.0f,%.0f -> %.0f,%.0f", x1, y1, x2, y2)
	} else {
		t.Logf("another process's move was held back: pointer still at %.0f,%.0f", x2, y2)
	}
	time.Sleep(100 * time.Millisecond)
	child := cmd.Process.Pid
	for _, want := range []string{
		fmt.Sprintf("pass type %d from pid %d", cgEventKeyDown, os.Getpid()),
		fmt.Sprintf("drop type %d from pid %d", cgEventKeyDown, child),
		fmt.Sprintf("drop type %d from pid %d", cgEventMouseMoved, child),
	} {
		if !said.has(want) {
			t.Errorf("the cover did not say %q", want)
		} else {
			t.Logf("the cover: %s", want)
		}
	}
}

// coverLines is a slog handler that keeps what the cover process says.
type coverLines struct {
	mu    sync.Mutex
	lines []string
}

func (h *coverLines) Enabled(context.Context, slog.Level) bool { return true }
func (h *coverLines) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *coverLines) WithGroup(string) slog.Handler            { return h }
func (h *coverLines) Handle(_ context.Context, r slog.Record) error {
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "says" {
			h.mu.Lock()
			h.lines = append(h.lines, a.Value.String())
			h.mu.Unlock()
		}
		return true
	})
	return nil
}

func (h *coverLines) has(s string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range h.lines {
		if strings.HasSuffix(l, s) {
			return true
		}
	}
	return false
}

// TestHelperInjectMove is the other process of checkCoverInput.
func TestHelperInjectMove(t *testing.T) {
	to := os.Getenv("REMOHOP_TEST_INJECT_MOVE")
	if to == "" {
		t.Skip("a helper of TestMacPrivacyCover")
	}
	xs, ys, _ := strings.Cut(to, ",")
	x, _ := strconv.ParseFloat(xs, 64)
	y, _ := strconv.ParseFloat(ys, 64)
	inj, err := inject.Open(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := inj.MoveToF(x, y); err != nil {
		t.Fatal(err)
	}
	inj.KeyEvdev(183, true) // F13
	inj.KeyEvdev(183, false)
}
