package desktop

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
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

func TestCoverHostQuiet(t *testing.T) {
	now := time.Now()
	if coverHostQuiet(0, now) {
		t.Error("quiet before the host said anything")
	}
	if coverHostQuiet(now.Add(-coverQuiet+time.Second).UnixNano(), now) {
		t.Error("quiet within coverQuiet")
	}
	if !coverHostQuiet(now.Add(-coverQuiet-time.Second).UnixNano(), now) {
		t.Error("not quiet after coverQuiet")
	}
}

// lineCount counts the lines written to it.
type lineCount struct {
	mu sync.Mutex
	n  int
}

func (l *lineCount) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.n += strings.Count(string(p), "\n")
	return len(p), nil
}

func (l *lineCount) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.n
}

// The heartbeat goes on while the watchdogs run and stops when they stop.
func TestMacCoverHeartbeat(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 5 s")
	}
	defer privacyBeat.Store(0)
	var w lineCount
	quit := make(chan struct{})
	beats := make(chan struct{})
	go func() {
		for {
			select {
			case <-beats:
				return
			case <-time.After(500 * time.Millisecond):
				privacyBeat.Store(time.Now().UnixNano())
			}
		}
	}()
	done := make(chan struct{})
	go func() { macCoverHeartbeat(&w, time.Now(), quit); close(done) }()
	time.Sleep(2500 * time.Millisecond)
	if n := w.count(); n < 2 {
		t.Fatalf("%d alive lines in 2.5 s while the watchdog runs", n)
	}
	close(beats) // the host hangs
	time.Sleep(2500 * time.Millisecond)
	n := w.count()
	time.Sleep(1500 * time.Millisecond)
	if m := w.count(); m != n {
		t.Errorf("still alive (%d lines, then %d) with the watchdog stuck", n, m)
	}
	close(quit)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("the heartbeat did not stop")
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
	stopBeat := beatWatchdog()
	defer stopBeat()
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

// beatWatchdog stands in for the privacy watchdog the hub runs while the
// cover is up, which keeps the cover's heartbeat going.
func beatWatchdog() (stop func()) {
	quit := make(chan struct{})
	go func() {
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for {
			privacyBeat.Store(time.Now().UnixNano())
			select {
			case <-quit:
				return
			case <-t.C:
			}
		}
	}()
	return func() { close(quit); privacyBeat.Store(0) }
}

// TestMacPrivacyCoverHostHangs: with no watchdog running (a host that
// hangs) the cover takes itself down within macCoverBeatAge+coverQuiet
// (REMOHOP_TEST_PRIVACY_COVER=1: the screen is covered for 8 s).
func TestMacPrivacyCoverHostHangs(t *testing.T) {
	if os.Getenv("REMOHOP_TEST_PRIVACY_COVER") != "1" {
		t.Skip("REMOHOP_TEST_PRIVACY_COVER=1 puts a real cover on the screen")
	}
	privacyBeat.Store(0)
	ended := make(chan string, 1)
	t0 := time.Now()
	down, err := startMacCover(func(code string) { ended <- code })
	if err != nil {
		t.Fatal(err)
	}
	defer down()
	limit := macCoverBeatAge + coverQuiet + 2*time.Second
	select {
	case code := <-ended:
		t.Logf("the cover ended itself after %v: %q", time.Since(t0).Round(100*time.Millisecond), code)
		if code != PrivacyEndedCover {
			t.Errorf("ended %q, want %q", code, PrivacyEndedCover)
		}
	case <-time.After(limit):
		t.Fatalf("the cover is still up %v after the host stopped looking after it", limit)
	}
}

// TestMacPrivacyCoverExe starts the cover from another build of RemoHop
// (REMOHOP_TEST_COVER_EXE: the app bundle's executable or the CLI), the way
// that program's host would, and checks the cover process stays out of
// sight: no Dock icon, no focus taken, no other process started. Then the
// host is killed and the cover must go with it. Needs
// REMOHOP_TEST_PRIVACY_COVER=1 too.
func TestMacPrivacyCoverExe(t *testing.T) {
	exe := os.Getenv("REMOHOP_TEST_COVER_EXE")
	if os.Getenv("REMOHOP_TEST_PRIVACY_COVER") != "1" || exe == "" {
		t.Skip("REMOHOP_TEST_PRIVACY_COVER=1 and REMOHOP_TEST_COVER_EXE")
	}
	front := lsFront(t)
	before := procsOf(exe)
	self, _ := os.Executable()
	host := exec.Command(self, "-test.run", "^TestHelperCoverHost$")
	host.Env = append(os.Environ(), "REMOHOP_TEST_COVER_HOST=1")
	out, err := host.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	host.Stderr = os.Stderr
	if err := host.Start(); err != nil {
		t.Fatal(err)
	}
	defer host.Process.Kill()
	var pid int
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		if p, ok := strings.CutPrefix(sc.Text(), "cover pid "); ok {
			pid, _ = strconv.Atoi(p)
			break
		}
		if strings.HasPrefix(sc.Text(), "cover failed") {
			t.Fatal(sc.Text())
		}
	}
	if pid == 0 {
		t.Fatal("the host did not put the cover up")
	}
	t.Logf("cover up: process %d", pid)
	time.Sleep(time.Second)
	if typ := lsType(t, pid); typ != "BackgroundOnly" {
		t.Errorf("the cover's application type is %q, want BackgroundOnly (no Dock icon, never active)", typ)
	} else {
		t.Logf("the cover's application type: %s", typ)
	}
	if f := lsFront(t); f != front {
		t.Errorf("the front application changed: process %d -> %d", front, f)
	} else {
		t.Logf("the front application is still process %d", f)
	}
	if kids := procsChildrenOf(pid); kids != "" {
		t.Errorf("the cover started processes: %s", kids)
	}
	if n := len(procsOf(exe)) - len(before); n != 1 {
		t.Errorf("%d new processes of %s, want 1 (the cover)", n, exe)
	}
	host.Process.Kill()
	host.Wait()
	t0 := time.Now()
	for syscall.Kill(pid, 0) == nil {
		if time.Since(t0) > 2*time.Second {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("the cover outlived its host by 2 s")
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("the host was killed; the cover was gone %v later", time.Since(t0).Round(10*time.Millisecond))
}

// TestHelperCoverHost is the host of TestMacPrivacyCoverExe: it puts the
// cover up from REMOHOP_TEST_COVER_EXE and waits to be killed.
func TestHelperCoverHost(t *testing.T) {
	if os.Getenv("REMOHOP_TEST_COVER_HOST") != "1" {
		t.Skip("a helper of TestMacPrivacyCoverExe")
	}
	exe := os.Getenv("REMOHOP_TEST_COVER_EXE")
	macCoverExe = func() (string, error) { return exe, nil }
	defer beatWatchdog()()
	if _, err := startMacCover(func(string) {}); err != nil {
		fmt.Println("cover failed:", err)
		return
	}
	// The cover is the only child.
	fmt.Printf("cover pid %s\n", strings.TrimSpace(procsChildrenOf(os.Getpid())))
	time.Sleep(30 * time.Second)
}

// lsFront is the process of the front application.
func lsFront(t *testing.T) int {
	out, err := exec.Command("lsappinfo", "front").Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := lsInfo(t, strings.TrimSpace(string(out)))
	return pid
}

// lsType is the LaunchServices application type of process pid
// (Foreground, UIElement, BackgroundOnly), "" if it has none.
func lsType(t *testing.T, pid int) string {
	out, err := exec.Command("lsappinfo", "find", fmt.Sprintf("pid=%d", pid)).Output()
	if err != nil {
		t.Fatal(err)
	}
	asn := strings.TrimSpace(string(out))
	if asn == "" {
		return ""
	}
	_, typ := lsInfo(t, asn)
	return typ
}

var (
	lsPID  = regexp.MustCompile(`pid = (\d+)`)
	lsKind = regexp.MustCompile(`type="([^"]*)"`)
)

// lsInfo is the process and application type of the application asn.
func lsInfo(t *testing.T, asn string) (pid int, typ string) {
	out, err := exec.Command("lsappinfo", "info", asn).Output()
	if err != nil {
		t.Fatal(err)
	}
	if m := lsPID.FindSubmatch(out); m != nil {
		pid, _ = strconv.Atoi(string(m[1]))
	}
	if m := lsKind.FindSubmatch(out); m != nil {
		typ = string(m[1])
	}
	return pid, typ
}

func procsOf(exe string) []string {
	out, _ := exec.Command("pgrep", "-f", "^"+exe).Output()
	return strings.Fields(string(out))
}

func procsChildrenOf(pid int) string {
	out, _ := exec.Command("pgrep", "-P", strconv.Itoa(pid)).Output()
	return strings.TrimSpace(string(out))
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

// TestMacPrivacyThroughSession switches the real cover on and off through
// a session's "privacy" control, the way a viewer does: the session's
// watchdog keeps the cover's heartbeat going while the viewer pings, well
// past the cover's own quiet time, and once the pings stop the watchdog
// takes the cover down (REMOHOP_TEST_PRIVACY_COVER=1: about 20 s of cover).
func TestMacPrivacyThroughSession(t *testing.T) {
	if os.Getenv("REMOHOP_TEST_PRIVACY_COVER") != "1" {
		t.Skip("REMOHOP_TEST_PRIVACY_COVER=1 puts a real cover on the screen")
	}
	t.Setenv("REMOHOP_MAC_CAPTURE", "sck")
	if _, why := privacyPlatform(); why != "" {
		t.Fatal(why)
	}
	h, _, client := inputSession(t)
	h.privacyLost = make(chan struct{}, 1)
	cover := func() string { return procsChildrenOf(os.Getpid()) }
	roundTrip(t, h, client, Control{Type: ctlPrivacy, On: true, ID: 1})
	if !privacy.holds(h) || cover() == "" {
		t.Fatal("privacy on did not put the cover up")
	}
	pid := cover()
	t.Logf("cover up: process %s", pid)
	// The viewer pings (pingLoop: every 2 s) for longer than
	// macCoverBeatAge+coverQuiet.
	for end := time.Now().Add(macCoverBeatAge + coverQuiet + 3*time.Second); time.Now().Before(end); {
		roundTrip(t, h, client, Control{Type: ctlPing, T: 1})
		time.Sleep(time.Second)
	}
	if cover() != pid || !privacy.holds(h) {
		t.Fatal("the cover went away while the viewer kept pinging")
	}
	t.Log("the cover stayed while the viewer pinged")
	// The viewer goes quiet: the watchdog ends privacy mode.
	t0 := time.Now()
	select {
	case <-h.privacyLost:
		t.Logf("the watchdog ended privacy mode %v after the last ping", time.Since(t0).Round(100*time.Millisecond))
	case <-time.After(privacyQuiet + 3*time.Second):
		t.Fatal("the cover stayed up after the viewer went quiet")
	}
	for end := time.Now().Add(4 * time.Second); cover() != ""; {
		if time.Now().After(end) {
			t.Fatal("the cover process outlived privacy mode")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// And on and off again, by the control.
	roundTrip(t, h, client, Control{Type: ctlPrivacy, On: true, ID: 2})
	if cover() == "" {
		t.Fatal("privacy could not be switched on again")
	}
	roundTrip(t, h, client, Control{Type: ctlPrivacy, ID: 3})
	for end := time.Now().Add(4 * time.Second); cover() != ""; {
		if time.Now().After(end) {
			t.Fatal("privacy off left the cover process")
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Log("on and off by the control")
}

// TestMacPrivacyCoverLock locks the screen under the cover the way the
// viewer's lock control does (REMOHOP_TEST_PRIVACY_COVER_LOCK=1: someone
// has to unlock the Mac afterwards). The cover must take itself down and
// say "locked" within about 250 ms of the session locking.
func TestMacPrivacyCoverLock(t *testing.T) {
	if os.Getenv("REMOHOP_TEST_PRIVACY_COVER_LOCK") != "1" {
		t.Skip("REMOHOP_TEST_PRIVACY_COVER_LOCK=1 locks the screen")
	}
	defer beatWatchdog()()
	ended := make(chan string, 1)
	down, err := startMacCover(func(code string) { ended <- code })
	if err != nil {
		t.Fatal(err)
	}
	defer down()
	time.Sleep(time.Second)
	if err := lockScreen(context.Background(), captureSpec{}); err != nil {
		t.Fatal(err)
	}
	var lockedAt time.Time
	for end := time.Now().Add(10 * time.Second); ; {
		if locked, _ := macSessionLocked(); locked {
			lockedAt = time.Now()
			break
		}
		if time.Now().After(end) {
			t.Fatal("the session did not lock within 10 s of the displays sleeping (is a password required at once?)")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case code := <-ended:
		d := time.Since(lockedAt)
		t.Logf("the cover ended %v after the session locked: %q", d.Round(10*time.Millisecond), code)
		if code != PrivacyEndedLocked {
			t.Errorf("ended %q, want %q", code, PrivacyEndedLocked)
		}
		if d > time.Second {
			t.Errorf("the cover took %v to go after the lock", d)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the cover stayed up 3 s after the session locked")
	}
}
