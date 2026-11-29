package desktop

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/peer/peertest"
)

// TestSharpnessReportXvfb measures how sharp text arrives in whole
// sessions over loopback QUIC, per kind of path the host may take the
// session's path to be. The screen shows still text for 3 s, scrolls it
// for 2 s and stands still again for 4 s. Every received frame is decoded
// and scored (luma PSNR and SSIM) against the still screen it shows,
// converted to YUV the way the host converts it, so the score is what the
// encoder lost and nothing else. It prints numbers, it does not assert
// targets.
//
//	REMOHOP_SHARP_REPORT=/tmp/sharp [REMOHOP_PERF_SIZES=1920x1080] [REMOHOP_PERF_FPS=60] \
//	    go test ./internal/svc/desktop -run TestSharpnessReportXvfb -v -count=1
func TestSharpnessReportXvfb(t *testing.T) {
	dir := os.Getenv("REMOHOP_SHARP_REPORT")
	if dir == "" {
		t.Skip("set REMOHOP_SHARP_REPORT to a directory to measure text sharpness")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	fps := 60
	if v := os.Getenv("REMOHOP_PERF_FPS"); v != "" {
		fmt.Sscan(v, &fps)
	}
	sizes := perfSizes()
	if os.Getenv("REMOHOP_PERF_SIZES") == "" {
		sizes = sizes[:1]
	}
	for _, size := range sizes {
		w, h := size[0], size[1]
		t.Run(fmt.Sprintf("%dx%d", w, h), func(t *testing.T) {
			x := startXvfb(t, w, h)
			scr := newTextScreen(t, x, w, h)
			ffmpeg, err := exec.LookPath("ffmpeg")
			if err != nil {
				t.Skip("ffmpeg not installed")
			}
			color := lookupEncoder("libx264").cpuColor(w*h, fps)
			ref := func(name string, off int) string {
				scr.show(off)
				time.Sleep(100 * time.Millisecond)
				out := filepath.Join(dir, fmt.Sprintf("ref-%dx%d-%s.nut", w, h, name))
				chain := fmt.Sprintf("scale=w=%d:h=%d:flags=bilinear%s,format=yuv420p", w, h, color.scaleOpts())
				run(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-f", "x11grab", "-video_size", fmt.Sprintf("%dx%d", w, h),
					"-i", os.Getenv("DISPLAY"), "-frames:v", "1", "-vf", chain, "-c:v", "ffv1", out)
				return out
			}
			refStill, refAfter := ref("still", 0), ref("after", h/2)
			for _, kind := range sharpLinks() {
				setSharpLink(t, kind)
				scr.show(0)
				time.Sleep(200 * time.Millisecond)
				r := sharpSession(t, dir, kind, fps, w, h, scr)
				r.score(t, ffmpeg, refStill, refAfter)
				t.Logf("%dx%d %s", w, h, r)
			}
		})
	}
}

// textScreen draws text into a pixmap twice the screen's height and shows
// a window of it on the root.
type textScreen struct {
	x       *xgb.Conn
	pix     xproto.Pixmap
	gc      xproto.Gcontext
	root    xproto.Window
	w, h    int
	shownMu sync.Mutex
}

func newTextScreen(t *testing.T, x *xgb.Conn, w, h int) *textScreen {
	t.Helper()
	scr := xproto.Setup(x).DefaultScreen(x)
	s := &textScreen{x: x, root: scr.Root, w: w, h: h}
	var err error
	if s.pix, err = xproto.NewPixmapId(x); err != nil {
		t.Fatal(err)
	}
	xproto.CreatePixmap(x, scr.RootDepth, s.pix, xproto.Drawable(s.root), uint16(w), uint16(2*h))
	if s.gc, err = xproto.NewGcontextId(x); err != nil {
		t.Fatal(err)
	}
	font, err := xproto.NewFontId(x)
	if err != nil {
		t.Fatal(err)
	}
	if err := xproto.OpenFontChecked(x, font, uint16(len("fixed")), "fixed").Check(); err != nil {
		t.Skipf("X font: %v", err)
	}
	xproto.CreateGC(x, s.gc, xproto.Drawable(s.pix), xproto.GcForeground|xproto.GcBackground|xproto.GcFont, []uint32{0xd4d4d4, 0x1e1f22, uint32(font)})
	xproto.ChangeGC(x, s.gc, xproto.GcForeground, []uint32{0x1e1f22})
	xproto.PolyFillRectangle(x, xproto.Drawable(s.pix), s.gc, []xproto.Rectangle{{Width: uint16(w), Height: uint16(2 * h)}})
	src, err := os.ReadFile("host.go")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(src), "\n")
	colors := []uint32{0xd4d4d4, 0x9cdcfe, 0xce9178, 0xb5cea8}
	n := 0
	for col := 0; col*480 < w; col++ {
		for y := 13; y < 2*h; y += 14 {
			l := strings.ReplaceAll(lines[n%len(lines)], "\t", "    ")
			n++
			if len(l) > 78 {
				l = l[:78]
			}
			if l == "" {
				continue
			}
			xproto.ChangeGC(x, s.gc, xproto.GcForeground, []uint32{colors[(n/7)%len(colors)]})
			xproto.ImageText8(x, byte(len(l)), xproto.Drawable(s.pix), s.gc, int16(col*480+6), int16(y), l)
		}
	}
	return s
}

func (s *textScreen) show(off int) {
	s.shownMu.Lock()
	defer s.shownMu.Unlock()
	xproto.CopyArea(s.x, xproto.Drawable(s.pix), xproto.Drawable(s.root), s.gc, 0, int16(off), 0, 0, uint16(s.w), uint16(s.h))
	s.x.Sync()
}

// sharpRun is one measured session.
type sharpRun struct {
	kind, encoder string
	files         []string
	// captures are the capture times of the recorded frames, in order;
	// keys which of them are key frames, sizes their sizes in bytes.
	captures []time.Time
	keys     []bool
	sizes    []int
	// scrollAt and stillAt are when the scroll began and ended.
	start, scrollAt, stillAt time.Time
	targets                  []int64 // the host's bitrate targets, from its stats
	psnr, ssim               []float64
}

// sharpSession runs the still-scroll-still sequence through one session.
func sharpSession(t *testing.T, dir, kind string, fps, w, h int, scr *textScreen) *sharpRun {
	t.Helper()
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	sess, err := Open(ctx, client, Options{FPS: fps, Codec: codecH264})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	path := filepath.Join(dir, fmt.Sprintf("%dx%d-%s.mp4", w, h, kind))
	rec, err := NewRecorder(path, true)
	if err != nil {
		t.Fatal(err)
	}
	r := &sharpRun{kind: kind, encoder: sess.Hello().Encoder}
	if err := rec.SetStream(sess.Hello()); err != nil {
		t.Fatal(err)
	}
	waitKey := true
	var mu sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			ev, err := sess.Next(ctx)
			if err != nil {
				return
			}
			mu.Lock()
			switch {
			case ev.Hello != nil:
				rec.SetStream(*ev.Hello)
				waitKey = true
			case ev.Stats != nil:
				r.targets = append(r.targets, ev.Stats.Bitrate)
			case ev.Frame != nil:
				f := ev.Frame
				if waitKey && !f.Key {
					break
				}
				waitKey = false
				if r.start.IsZero() {
					r.start = time.Now()
				}
				rec.WriteFrame(f)
				r.captures = append(r.captures, sess.HostToLocal(f.Capture))
				r.keys = append(r.keys, f.Key)
				r.sizes = append(r.sizes, len(f.Data))
			}
			mu.Unlock()
		}
	}()
	for {
		mu.Lock()
		started := !r.start.IsZero()
		mu.Unlock()
		if started {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(3 * time.Second)
	mu.Lock()
	r.scrollAt = time.Now()
	mu.Unlock()
	for off := 0; off < h/2; off += max(1, h/2/120) { // half a screen in 2 s
		scr.show(off)
		time.Sleep(time.Second / 60)
	}
	scr.show(h / 2)
	mu.Lock()
	r.stillAt = time.Now()
	mu.Unlock()
	time.Sleep(4 * time.Second)
	cancel()
	<-done
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	r.files = rec.Files()
	return r
}

// score decodes the recording and scores every frame against the still
// screen it should show.
func (r *sharpRun) score(t *testing.T, ffmpeg, refStill, refAfter string) {
	t.Helper()
	var ps, ss []float64
	for _, ref := range []string{refStill, refAfter} {
		var p, s []float64
		for _, f := range r.files {
			out := f + "." + filepath.Base(ref)
			run(t, ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-i", f, "-i", ref,
				"-lavfi", fmt.Sprintf("[0][1]ssim=stats_file=%s.ssim;[0][1]psnr=stats_file=%s.psnr", out, out), "-f", "null", "-")
			p = append(p, readStats(t, out+".psnr", psnrRE)...)
			s = append(s, readStats(t, out+".ssim", ssimRE)...)
		}
		if ref == refStill {
			ps, ss = p, s
			continue
		}
		// After the scroll the frames show the other still screen.
		for i := range p {
			if i < len(r.captures) && !r.captures[i].Before(r.stillAt) {
				ps[i], ss[i] = p[i], s[i]
			}
		}
	}
	r.psnr, r.ssim = ps, ss
}

func readStats(t *testing.T, path string, re interface {
	FindStringSubmatch(string) []string
}) []float64 {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []float64
	for _, l := range strings.Split(string(b), "\n") {
		if m := re.FindStringSubmatch(l); m != nil {
			var v float64
			if _, err := fmt.Sscan(m[1], &v); err != nil {
				v = 99 // inf: identical
			}
			out = append(out, v)
		}
	}
	return out
}

// at is the score of the last frame captured at most d after from.
func (r *sharpRun) at(from time.Time, d time.Duration) (psnr, ssim float64) {
	for i, c := range r.captures {
		if i >= len(r.psnr) {
			break
		}
		if c.After(from.Add(d)) {
			break
		}
		psnr, ssim = r.psnr[i], r.ssim[i]
	}
	return
}

// rate is the video bitrate between from and to, in Mbit/s.
func (r *sharpRun) rate(from, to time.Time) float64 {
	n := 0
	for i, c := range r.captures {
		if !c.Before(from) && c.Before(to) {
			n += r.sizes[i]
		}
	}
	return float64(n) * 8 / to.Sub(from).Seconds() / 1e6
}

func (r *sharpRun) String() string {
	var b strings.Builder
	keys := 0
	for _, k := range r.keys {
		if k {
			keys++
		}
	}
	var target int64
	if len(r.targets) > 0 {
		target = r.targets[len(r.targets)-1]
	}
	fmt.Fprintf(&b, "%-5s %s, target %.1f Mbit/s, %d frames, %d key frames\n", r.kind, r.encoder, float64(target)/1e6, len(r.captures), keys)
	end := r.stillAt.Add(4 * time.Second)
	fmt.Fprintf(&b, "  video Mbit/s: still %.2f, scrolling %.2f, after %.2f\n", r.rate(r.start, r.scrollAt), r.rate(r.scrollAt, r.stillAt), r.rate(r.stillAt, end))
	b.WriteString("  PSNR dB (SSIM) from start:")
	for _, d := range []time.Duration{0, 100 * time.Millisecond, 500 * time.Millisecond, time.Second, 2900 * time.Millisecond} {
		p, s := r.at(r.start, d)
		fmt.Fprintf(&b, " %v %.1f (%.4f)", d, p, s)
	}
	b.WriteString("\n  PSNR dB (SSIM) after the scroll stopped:")
	for _, d := range []time.Duration{50 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 3900 * time.Millisecond} {
		p, s := r.at(r.stillAt, d)
		fmt.Fprintf(&b, " %v %.1f (%.4f)", d, p, s)
	}
	fmt.Fprintf(&b, "\n  worst PSNR dB once still for 0.5 s: %.1f", r.worst())
	return b.String()
}

// worst is the lowest PSNR of the frames captured once the screen had been
// still for half a second (key frames that soften a still screen show up
// here).
func (r *sharpRun) worst() float64 {
	w := 99.0
	for i, c := range r.captures {
		if i >= len(r.psnr) {
			break
		}
		if c.After(r.start.Add(500*time.Millisecond)) && c.Before(r.scrollAt) || c.After(r.stillAt.Add(500*time.Millisecond)) {
			w = min(w, r.psnr[i])
		}
	}
	return w
}

// sharpLinks are the kinds of path the report measures.
func sharpLinks() []string {
	if v := os.Getenv("REMOHOP_SHARP_LINKS"); v != "" {
		return strings.Split(v, ",")
	}
	return []string{"wan", "fast", "lan"}
}

// setSharpLink makes the host take the session's path to be kind.
func setSharpLink(t *testing.T, kind string) {
	old := pathSpeedOf
	t.Cleanup(func() { pathSpeedOf = old })
	speed := map[string]pathSpeed{"wan": pathWAN, "fast": pathFast, "lan": pathLAN}[kind]
	pathSpeedOf = func(*peer.Conn) pathSpeed { return speed }
}
