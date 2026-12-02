package desktop

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer/peertest"
)

// TestMacMeasure is the measurement of docs/design/macos-videotoolbox.md,
// step 4, on this Mac: frame rate, pipeline and encode times, and the CPU
// of the host and its ffmpeg children, per frame rate. Opt-in
// (REMOHOP_MAC_MEASURE=1); run it once as it is and once with
// REMOHOP_MAC_ENCODER=ffmpeg, with REMOHOP_MAC_CAPTURE=sck or not.
func TestMacMeasure(t *testing.T) {
	if os.Getenv("REMOHOP_MAC_MEASURE") != "1" {
		t.Skip("set REMOHOP_MAC_MEASURE=1 to measure the encoders on this Mac")
	}
	macDesktopE2E(t)
	startMacPattern(t)
	client, _ := peertest.Pair(t)
	secs := func() float64 {
		var self, kids syscall.Rusage
		syscall.Getrusage(syscall.RUSAGE_SELF, &self)
		syscall.Getrusage(syscall.RUSAGE_CHILDREN, &kids)
		tv := func(v syscall.Timeval) float64 { return float64(v.Sec) + float64(v.Usec)/1e6 }
		return tv(self.Utime) + tv(self.Stime) + tv(kids.Utime) + tv(kids.Stime)
	}
	const run = 15 * time.Second
	for _, fps := range []int{30, 60} {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		cpu0 := secs()
		sess, err := Open(ctx, client, Options{FPS: fps})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		h := sess.Hello()
		var frames, stats int
		var pipe, capt, enc, sent float64
		restarts := 0
		start := time.Now()
		for time.Since(start) < run {
			ev, err := sess.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if ev.Frame != nil {
				frames++
			}
			if s := ev.Stats; s != nil && time.Since(start) > 2*time.Second {
				stats++
				pipe += s.PipelineMS
				capt += s.CaptureMS
				enc += s.EncodeMS
				sent += s.FPS
				restarts = s.Restarts
			}
		}
		el := time.Since(start)
		sess.Close()
		cancel()
		time.Sleep(hubLinger + 2*time.Second) // the capture's ffmpeg ends and is reaped
		cpu := secs() - cpu0
		n := float64(max(stats, 1))
		t.Logf("RESULT measure %s %s %dx%d @%d: %.1f fps received, %.1f sent; pipeline %.1f ms, capture %.1f ms, encode %.1f ms; CPU %.0f%% of a core; restarts %d",
			h.Encoder, os.Getenv("REMOHOP_MAC_CAPTURE"), h.Width, h.Height, fps, float64(frames)/el.Seconds(), sent/n, pipe/n, capt/n, enc/n,
			100*cpu/(el+hubLinger+2*time.Second).Seconds(), restarts)
	}
}

// TestMacVTSoak streams for REMOHOP_MAC_SOAK (a duration) with what a
// session does to its encoder: regions, key frames, frame rates, a second
// viewer that comes and goes. The host must not fail, restart for a region
// or a key frame, or grow.
func TestMacVTSoak(t *testing.T) {
	d, err := time.ParseDuration(os.Getenv("REMOHOP_MAC_SOAK"))
	if err != nil || d <= 0 {
		t.Skip("set REMOHOP_MAC_SOAK=20m to soak the VideoToolbox encoder on this Mac")
	}
	macDesktopE2E(t)
	win := startMacPattern(t)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), d+2*time.Minute)
	defer cancel()
	sess, err := Open(ctx, client, Options{FPS: 60, Scale: 0.5})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	t.Logf("soak with %s for %v", sess.Hello().Encoder, d)
	rss := func() int64 {
		out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
		if err != nil {
			return -1
		}
		n, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		return n
	}
	var frames, keys, hellos int
	var last HostStats
	start := time.Now()
	rss0 := int64(0)
	nextRegion, nextKey, nextCfg, nextPeer := start, start.Add(time.Second), start.Add(20*time.Second), start.Add(30*time.Second)
	zoom, fast := false, true
	var peer *Session
	for time.Since(start) < d {
		now := time.Now()
		if rss0 == 0 && now.Sub(start) > time.Minute {
			rss0 = rss()
		}
		if now.After(nextRegion) {
			zoom = !zoom
			if zoom {
				cx := (float64(win.x) + float64(win.w)/2) * win.scale
				cy := (float64(win.y) + float64(win.h)/2) * win.scale
				sess.SetRegion(cx-100, cy-100, 200, 200)
			} else {
				sess.SetRegion(0, 0, 0, 0)
			}
			nextRegion = now.Add(2 * time.Second)
		}
		if now.After(nextKey) {
			sess.RequestKeyframe()
			nextKey = now.Add(3 * time.Second)
		}
		if now.After(nextCfg) {
			fast = !fast
			fps := 30
			if fast {
				fps = 60
			}
			sess.Configure(Config{FPS: fps})
			nextCfg = now.Add(20 * time.Second)
		}
		if now.After(nextPeer) {
			if peer == nil {
				pctx, pc := context.WithTimeout(ctx, time.Minute)
				p, err := Open(pctx, client, Options{FPS: 30})
				pc()
				if err != nil {
					t.Fatalf("second viewer: %v", err)
				}
				peer = p
				go func() {
					for {
						if _, err := p.Next(ctx); err != nil {
							return
						}
					}
				}()
			} else {
				peer.Close()
				peer = nil
			}
			nextPeer = now.Add(30 * time.Second)
		}
		ev, err := sess.Next(ctx)
		if err != nil {
			t.Fatalf("after %v, %d frames: %v", time.Since(start).Round(time.Second), frames, err)
		}
		switch {
		case ev.Frame != nil:
			frames++
			if ev.Frame.Key {
				keys++
			}
		case ev.Hello != nil:
			hellos++
		case ev.Stats != nil:
			last = *ev.Stats
		}
	}
	if peer != nil {
		peer.Close()
	}
	el := time.Since(start)
	rss1 := rss()
	t.Logf("RESULT soak %v: %d frames (%.1f fps), %d key frames, %d hellos; restarts %d %v; rss %d KB after a minute, %d KB at the end",
		el.Round(time.Second), frames, float64(frames)/el.Seconds(), keys, hellos, last.Restarts, last.RestartCounts, rss0, rss1)
	if rss0 > 0 && rss1 > rss0*3/2+50_000 {
		t.Errorf("the host grew from %d KB to %d KB", rss0, rss1)
	}
	for why, n := range last.RestartCounts {
		if strings.Contains(why, "region") || strings.Contains(why, "key frame") {
			t.Errorf("%d restarts for %q", n, why)
		}
	}
}
