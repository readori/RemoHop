package desktop

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jezek/xgb"

	"github.com/readori/RemoHop/internal/peer/peertest"
)

// roiBlock is the side of the blocks of the region tests' pattern.
const roiBlock = 16

// roiColor is the colour of the pattern's block bx, by: neighbouring
// blocks differ a lot in every channel, so a picture shifted or scaled
// by even one block does not match.
func roiColor(bx, by int) [3]int {
	return [3]int{(bx*37 + by*11) % 224, (by*53 + bx*7) % 224, ((bx+by)*29 + 64) % 224}
}

// paintBlocks fills the screen with the pattern.
func paintBlocks(t *testing.T, x *xgb.Conn, w, h int) {
	t.Helper()
	var rs []rect
	for by := 0; by*roiBlock < h; by++ {
		for bx := 0; bx*roiBlock < w; bx++ {
			c := roiColor(bx, by)
			rs = append(rs, rect{bx * roiBlock, by * roiBlock, roiBlock, roiBlock, uint32(c[0]<<16 | c[1]<<8 | c[2])})
		}
	}
	paint(t, x, rs...)
}

// matchesRegion reports the share of sample points of a decoded picture
// (fw x fh, packed RGB) that show the pattern as region r of a screen of
// sw x sh (r zero: all of it) shows it.
func matchesRegion(rgb []byte, fw, fh int, r Region, sw, sh int) float64 {
	if r.whole() {
		r = Region{W: sw, H: sh}
	}
	n, ok := 0, 0
	for v := 3; v < fh; v += 7 {
		for u := 3; u < fw; u += 7 {
			sx := float64(r.X) + (float64(u)+0.5)*float64(r.W)/float64(fw)
			sy := float64(r.Y) + (float64(v)+0.5)*float64(r.H)/float64(fh)
			// Away from the blocks' edges, which scaling blends.
			edge := 3.0 * float64(r.W) / float64(fw)
			if fx, fy := sx-float64(int(sx)/roiBlock*roiBlock), sy-float64(int(sy)/roiBlock*roiBlock); fx < edge || fy < edge || fx > roiBlock-edge || fy > roiBlock-edge {
				continue
			}
			want := roiColor(int(sx)/roiBlock, int(sy)/roiBlock)
			pr, pg, pb := pixel(rgb, fw, u, v)
			n++
			if abs(pr-want[0]) <= 24 && abs(pg-want[1]) <= 24 && abs(pb-want[2]) <= 24 {
				ok++
			}
		}
	}
	if n == 0 {
		return 0
	}
	return float64(ok) / float64(n)
}

// roiEvents collects a session's Hellos and frames.
type roiEvents struct {
	mu     sync.Mutex
	hellos []Hello
	// after[i] are the frames that followed hellos[i].
	after [][]*Frame
	at    []time.Time // when each Hello arrived
	stats []HostStats
}

func (e *roiEvents) collect(ctx context.Context, s *Session) {
	e.hellos, e.after, e.at = []Hello{s.Hello()}, [][]*Frame{nil}, []time.Time{time.Now()}
	go func() {
		for {
			ev, err := s.Next(ctx)
			if err != nil {
				return
			}
			e.mu.Lock()
			switch {
			case ev.Hello != nil:
				e.hellos = append(e.hellos, *ev.Hello)
				e.after = append(e.after, nil)
				e.at = append(e.at, time.Now())
			case ev.Frame != nil:
				e.after[len(e.after)-1] = append(e.after[len(e.after)-1], ev.Frame)
			case ev.Stats != nil:
				e.stats = append(e.stats, *ev.Stats)
			}
			e.mu.Unlock()
		}
	}()
}

// waitRegion waits for a Hello with region r that has a frame after it,
// and returns its index.
func (e *roiEvents) waitRegion(t *testing.T, from int, r Region, d time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		for i := from; i < len(e.hellos); i++ {
			if regionOf(e.hellos[i]) == r && len(e.after[i]) > 0 {
				e.mu.Unlock()
				return i
			}
		}
		e.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var got []string
	for _, h := range e.hellos[from:] {
		got = append(got, regionText(regionOf(h)))
	}
	t.Fatalf("no Hello with region %s and a frame after it within %v; Hellos since: %q", regionText(r), d, got)
	return 0
}

func regionOf(h Hello) Region {
	if h.Region == nil {
		return Region{}
	}
	return *h.Region
}

func (e *roiEvents) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.hellos)
}

// decodeFirst records the first frame after Hello i (which must be a key
// frame) and decodes it.
func (e *roiEvents) decodeFirst(t *testing.T, i int) (w, h int, rgb []byte, key bool) {
	t.Helper()
	e.mu.Lock()
	hello, f := e.hellos[i], e.after[i][0]
	e.mu.Unlock()
	path := filepath.Join(t.TempDir(), "f.mp4")
	rec, err := NewRecorder(path, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.SetStream(hello); err != nil {
		t.Fatal(err)
	}
	if err := rec.WriteFrame(f); err != nil {
		t.Fatal(err)
	}
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	if !f.Key {
		return 0, 0, nil, false
	}
	w, h, rgb = decodeLast(t, path)
	return w, h, rgb, true
}

// TestROIXvfb runs regions through whole sessions: a viewer that asks for
// a region gets a Hello saying so and then a key frame that shows it, at
// the stream's size; asking for the whole screen again brings it back;
// requests in quick succession are applied at most twice a second, the
// last one winning. Once with changes made by command (the crop filter
// through the key frame socket) and once with restarts.
func TestROIXvfb(t *testing.T) {
	for _, mode := range []string{"command", "restart"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "restart" {
				t.Setenv(forceKeyEnv, "0")
			}
			testROI(t, mode)
		})
	}
}

func testROI(t *testing.T, mode string) {
	const sw, sh = 1280, 720
	x := startXvfb(t, sw, sh)
	paintBlocks(t, x, sw, sh)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sess, err := Open(ctx, client, Options{FPS: 30, MaxHeight: 360, Codec: codecH264, Bitrate: 8_000_000})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	h := sess.Hello()
	if !h.ROI || h.Region != nil || h.Width != 640 || h.Height != 360 {
		t.Fatalf("hello: roi %v region %v size %dx%d", h.ROI, h.Region, h.Width, h.Height)
	}
	var ev roiEvents
	ev.collect(ctx, sess)
	time.Sleep(300 * time.Millisecond)

	// A region smaller than the stream: grown to the stream's size.
	asked := time.Now()
	if err := sess.SetRegion(400, 200, 320, 180); err != nil {
		t.Fatal(err)
	}
	want := Region{X: 240, Y: 110, W: 640, H: 360}
	i := ev.waitRegion(t, 1, want, 10*time.Second)
	t.Logf("%s: region after %v", mode, ev.at[i].Sub(asked).Round(time.Millisecond))
	fw, fh, rgb, key := ev.decodeFirst(t, i)
	if !key || fw != 640 || fh != 360 {
		t.Fatalf("first frame of the region: key %v, %dx%d", key, fw, fh)
	}
	if m := matchesRegion(rgb, fw, fh, want, sw, sh); m < 0.9 {
		t.Errorf("the region's first frame matches the region at %.0f%% of the points (whole screen: %.0f%%)", m*100, matchesRegion(rgb, fw, fh, Region{}, sw, sh)*100)
	}
	// Another region, larger than the stream.
	time.Sleep(600 * time.Millisecond)
	if err := sess.SetRegion(100, 300, 900, 300); err != nil {
		t.Fatal(err)
	}
	want = fitRegion(100, 300, 900, 300, sw, sh, 640, 360)
	if want != (Region{X: 100, Y: 196, W: 900, H: 506}) {
		t.Fatalf("fitted %+v", want)
	}
	asked = time.Now()
	i = ev.waitRegion(t, i+1, want, 10*time.Second)
	t.Logf("%s: second region after %v", mode, ev.at[i].Sub(asked).Round(time.Millisecond))
	fw, fh, rgb, key = ev.decodeFirst(t, i)
	if m := matchesRegion(rgb, fw, fh, want, sw, sh); !key || m < 0.9 {
		t.Errorf("second region: key %v, matches at %.0f%%", key, m*100)
	}

	// The whole screen again.
	time.Sleep(600 * time.Millisecond)
	if err := sess.SetRegion(0, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	i = ev.waitRegion(t, i+1, Region{}, 10*time.Second)
	fw, fh, rgb, key = ev.decodeFirst(t, i)
	if m := matchesRegion(rgb, fw, fh, Region{}, sw, sh); !key || m < 0.9 {
		t.Errorf("whole screen again: key %v, matches at %.0f%%", key, m*100)
	}
	if mode == "command" {
		time.Sleep(1100 * time.Millisecond) // a stats report
		if r := ev.lastStats().Restarts; r != 1 {
			t.Errorf("%d restarts, want 1 (for the first region): the next changes are made by command", r)
		}
	}

	// Six requests 40 ms apart: at most two changes a second, the last
	// request winning.
	time.Sleep(600 * time.Millisecond)
	from := ev.count()
	start := time.Now()
	var last Region
	for k := range 6 {
		x0 := float64(100 + 60*k)
		sess.SetRegion(x0, 100, 640, 360)
		last = fitRegion(x0, 100, 640, 360, sw, sh, 640, 360)
		time.Sleep(40 * time.Millisecond)
	}
	j := ev.waitRegion(t, from, last, 10*time.Second)
	took := ev.at[j].Sub(start)
	changes := j - from + 1
	t.Logf("%s: six requests in %v gave %d changes, the last after %v", mode, 240*time.Millisecond, changes, took.Round(time.Millisecond))
	if changes > 2 {
		t.Errorf("%d changes of region for six requests within a quarter of a second, want at most 2", changes)
	}
	fw, fh, rgb, key = ev.decodeFirst(t, j)
	if m := matchesRegion(rgb, fw, fh, last, sw, sh); !key || m < 0.9 {
		t.Errorf("last of the quick requests: key %v, matches at %.0f%%", key, m*100)
	}
}

func (e *roiEvents) lastStats() HostStats {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.stats) == 0 {
		return HostStats{}
	}
	return e.stats[len(e.stats)-1]
}

// TestROIFramesXvfb checks every frame of a session whose region changes
// a dozen times: each frame shows the region its Hello names, and the
// first frame after each Hello is a key frame. Changes by command depend on
// the crop filter taking its four options and the key frame's command
// before the same frame, and on the host finding that frame; a frame that
// shows another region than its Hello's would be drawn in the wrong place.
func TestROIFramesXvfb(t *testing.T) {
	for _, mode := range []string{"command", "restart"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "restart" {
				t.Setenv(forceKeyEnv, "0")
			}
			testROIFrames(t, mode)
		})
	}
}

func testROIFrames(t *testing.T, mode string) {
	const sw, sh = 1280, 720
	x := startXvfb(t, sw, sh)
	paintBlocks(t, x, sw, sh)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	sess, err := Open(ctx, client, Options{FPS: 30, MaxHeight: 360, Codec: codecH264, Bitrate: 8_000_000})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	var ev roiEvents
	ev.collect(ctx, sess)
	regions := []Region{{}}
	for k := range 12 {
		var r Region
		if k%4 != 3 {
			r = fitRegion(float64(37*k%600), float64(53*k%300), float64(640+40*(k%3)), 360, sw, sh, 640, 360)
		}
		sess.SetRegion(float64(r.X), float64(r.Y), float64(r.W), float64(r.H))
		regions = append(regions, r)
		time.Sleep(600 * time.Millisecond)
	}
	time.Sleep(time.Second)
	cancel()
	ev.mu.Lock()
	defer ev.mu.Unlock()
	seen, frames, bad := map[Region]bool{}, 0, 0
	for i, hello := range ev.hellos {
		fs := ev.after[i]
		if len(fs) == 0 {
			continue
		}
		r := regionOf(hello)
		seen[r] = true
		if !fs[0].Key {
			t.Errorf("Hello %d (%s): the first frame after it is not a key frame", i, regionText(r))
			continue
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "seg.mp4")
		rec, err := NewRecorder(path, true)
		if err != nil {
			t.Fatal(err)
		}
		rec.SetStream(hello)
		for _, f := range fs {
			rec.WriteFrame(f)
		}
		if err := rec.Close(); err != nil {
			t.Fatal(err)
		}
		pics := decodeAll(t, path, hello.Width, hello.Height)
		if len(pics) != len(fs) {
			t.Errorf("Hello %d: %d frames decoded of %d", i, len(pics), len(fs))
		}
		for j, rgb := range pics {
			frames++
			if m := matchesRegion(rgb, hello.Width, hello.Height, r, sw, sh); m < 0.9 {
				bad++
				if bad <= 5 {
					t.Errorf("Hello %d (%s), frame %d of %d (key %v): matches its region at %.0f%% of the points", i, regionText(r), j, len(fs), fs[j].Key, m*100)
				}
			}
		}
	}
	for _, r := range regions {
		if !seen[r] {
			t.Errorf("region %s asked for never came", regionText(r))
		}
	}
	t.Logf("%s: %d Hellos, %d frames checked, %d wrong; video %s", mode, len(ev.hellos), frames, bad, ev.hellos[0].Transport)
}

// decodeAll decodes every frame of a recording to packed RGB.
func decodeAll(t *testing.T, path string, w, h int) [][]byte {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-i", path, "-f", "rawvideo", "-pix_fmt", "rgb24", "-").Output()
	if err != nil {
		t.Fatalf("decoding %s: %v", path, err)
	}
	var pics [][]byte
	for n := w * h * 3; len(out) >= n; out = out[n:] {
		pics = append(pics, out[:n])
	}
	return pics
}

// TestROISharpnessReportXvfb measures what a region is for: a 4K screen of
// text sent as a "Max 1080p" stream, viewed zoomed in 4x about its middle
// (a view of 960x540 screen pixels). Before, the viewer shows that part of
// the whole picture, 480x270 stream pixels, each drawn as 2x2 screen
// pixels (as the page draws them, sharp; and smoothed); after, the part of
// the region it asked for (the view grown by a quarter on each side, which
// the host grows to the stream's size: screen pixels one for one). Each is
// scored (PSNR and SSIM over RGB) against the screen itself: the first
// frame of the region (its key frame) and the last after two seconds
// still. It prints numbers, it does not assert targets.
//
//	REMOHOP_ROI_REPORT=/tmp/roi go test ./internal/svc/desktop -run TestROISharpnessReportXvfb -v -count=1
func TestROISharpnessReportXvfb(t *testing.T) {
	dir := os.Getenv("REMOHOP_ROI_REPORT")
	if dir == "" {
		t.Skip("set REMOHOP_ROI_REPORT to a directory to measure regions")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const sw, sh = 3840, 2160
	view := Region{X: 1440, Y: 810, W: 960, H: 540}
	x := startXvfb(t, sw, sh)
	scr := newTextScreen(t, x, sw, sh)
	scr.show(0)
	time.Sleep(200 * time.Millisecond)
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ref := filepath.Join(dir, "screen-view.png")
	run(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-f", "x11grab", "-video_size", fmt.Sprintf("%dx%d", sw, sh),
		"-i", os.Getenv("DISPLAY"), "-frames:v", "1", "-vf", fmt.Sprintf("crop=%d:%d:%d:%d", view.W, view.H, view.X, view.Y), ref)

	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	sess, err := Open(ctx, client, Options{FPS: 30, MaxHeight: 1080, Codec: codecH264})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	h := sess.Hello()
	var ev roiEvents
	ev.collect(ctx, sess)
	time.Sleep(2500 * time.Millisecond)
	whole := ev.segment(t, dir, "whole", 0, -1)

	ask := Region{X: view.X - view.W/4, Y: view.Y - view.H/4, W: view.W * 3 / 2, H: view.H * 3 / 2}
	asked := time.Now()
	sess.SetRegion(float64(ask.X), float64(ask.Y), float64(ask.W), float64(ask.H))
	want := fitRegion(float64(ask.X), float64(ask.Y), float64(ask.W), float64(ask.H), sw, sh, h.Width, h.Height)
	i := ev.waitRegion(t, 1, want, 15*time.Second)
	took := ev.at[i].Sub(asked)
	time.Sleep(2500 * time.Millisecond)
	first := ev.segment(t, dir, "region-first", i, 1)
	last := ev.segment(t, dir, "region-last", i, -1)

	// The view in the whole picture's pixels, and in the region's.
	k := float64(h.Width) / sw
	inWhole := fmt.Sprintf("crop=%d:%d:%d:%d", int(float64(view.W)*k), int(float64(view.H)*k), int(float64(view.X)*k), int(float64(view.Y)*k))
	rk := float64(h.Width) / float64(want.W)
	inRegion := fmt.Sprintf("crop=%d:%d:%d:%d", int(float64(view.W)*rk), int(float64(view.H)*rk), int(float64(view.X-want.X)*rk), int(float64(view.Y-want.Y)*rk))
	measure := func(pic, chain, flags string) (psnr, ssim float64) {
		out, err := exec.Command(ffmpeg, "-hide_banner", "-i", pic, "-i", ref, "-lavfi",
			fmt.Sprintf("[0]%s,scale=%d:%d:flags=%s,format=rgb24[a];[1]format=rgb24[b];[a]split[a1][a2];[b]split[b1][b2];[a1][b1]psnr;[a2][b2]ssim",
				chain, view.W, view.H, flags), "-f", "null", "-").CombinedOutput()
		if err != nil {
			t.Fatalf("scoring %s: %v\n%s", pic, err, out)
		}
		if m := regexp.MustCompile(`PSNR .*average:([\d.]+|inf)`).FindSubmatch(out); m != nil {
			fmt.Sscan(string(m[1]), &psnr)
		}
		if m := regexp.MustCompile(`SSIM .*All:([\d.]+)`).FindSubmatch(out); m != nil {
			fmt.Sscan(string(m[1]), &ssim)
		}
		return psnr, ssim
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%dx%d screen as a %dx%d %s stream, zoomed 4x to %s; region asked %s, given %s after %v\n",
		sw, sh, h.Width, h.Height, h.Encoder, regionText(view), regionText(ask), regionText(want), took.Round(time.Millisecond))
	p, s := measure(whole, inWhole, "neighbor")
	fmt.Fprintf(&b, "  before (whole picture, drawn sharp): PSNR %.2f dB, SSIM %.4f\n", p, s)
	p, s = measure(whole, inWhole, "bilinear")
	fmt.Fprintf(&b, "  before (whole picture, smoothed):    PSNR %.2f dB, SSIM %.4f\n", p, s)
	p, s = measure(first, inRegion, "neighbor")
	fmt.Fprintf(&b, "  after, the region's key frame:       PSNR %.2f dB, SSIM %.4f\n", p, s)
	p, s = measure(last, inRegion, "neighbor")
	fmt.Fprintf(&b, "  after, the region 2.5 s later:       PSNR %.2f dB, SSIM %.4f", p, s)
	t.Log("\n" + b.String())
}

// segment records the frames after Hello i (n of them; -1: all) and
// decodes the last one to a PNG in dir.
func (e *roiEvents) segment(t *testing.T, dir, name string, i, n int) string {
	t.Helper()
	e.mu.Lock()
	hello, fs := e.hellos[i], e.after[i]
	e.mu.Unlock()
	if n >= 0 && n < len(fs) {
		fs = fs[:n]
	}
	mp4 := filepath.Join(dir, name+".mp4")
	rec, err := NewRecorder(mp4, true)
	if err != nil {
		t.Fatal(err)
	}
	rec.SetStream(hello)
	for _, f := range fs {
		rec.WriteFrame(f)
	}
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	png := filepath.Join(dir, name+".png")
	run(t, "ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-i", mp4, "-update", "1", "-frames:v", "100000", png)
	return png
}
