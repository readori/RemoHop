package desktop

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer/peertest"
)

// slowViewer stands in for a viewer whose decoder takes fewer frames a
// second than the host sends (a weak machine, or the host's own screen
// viewed on the host, where both share the CPU and GPU). It decodes one
// frame at a time, each taking per, and acks a frame once it is decoded.
// With behind set it does what the web viewer does when its decoder
// queues up: it skips to the next key frame and tells the host, at most
// once a second; without, its decoder hides the queue (as hardware
// decoders that take frames in at once do) and only its acks come late.
type slowViewer struct {
	sess   *Session
	per    time.Duration
	behind bool

	mu          sync.Mutex
	busyUntil   time.Time
	finishes    []time.Time
	waitKey     bool
	queuedSince time.Time
	lastBehind  time.Time
	deferred    bool
	behinds     int
}

func (v *slowViewer) onFrame(f *Frame) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := f.Received
	q := v.finishes[:0]
	for _, t := range v.finishes {
		if t.After(now) {
			q = append(q, t)
		}
	}
	v.finishes = q
	seq := f.Seq
	ack := func(at time.Time) { time.AfterFunc(time.Until(at), func() { v.sess.Ack(seq) }) }
	if v.waitKey && !f.Key {
		ack(later(now, v.busyUntil)) // skipped: acked once the queue drains
		return
	}
	if n := len(q); n <= 2 {
		v.queuedSince = time.Time{}
	} else if v.queuedSince.IsZero() {
		v.queuedSince = now
	}
	if v.behind && !f.Key && (len(q) > 6 || !v.queuedSince.IsZero() && now.Sub(v.queuedSince) > 100*time.Millisecond) {
		v.waitKey, v.queuedSince = true, time.Time{}
		v.reportBehind(now)
		ack(later(now, v.busyUntil))
		return
	}
	v.waitKey = false
	v.busyUntil = later(now, v.busyUntil).Add(v.per)
	v.finishes = append(v.finishes, v.busyUntil)
	ack(v.busyUntil)
}

// reportBehind tells the host, at most once a second; one due sooner goes
// when the second is up if the viewer still waits for a key frame then.
func (v *slowViewer) reportBehind(now time.Time) {
	if now.Sub(v.lastBehind) >= time.Second {
		v.lastBehind = now
		v.behinds++
		go v.sess.ReportBehind()
		return
	}
	if v.deferred {
		return
	}
	v.deferred = true
	time.AfterFunc(time.Until(v.lastBehind.Add(time.Second)), func() {
		v.mu.Lock()
		defer v.mu.Unlock()
		v.deferred = false
		if v.waitKey {
			v.lastBehind = time.Now()
			v.behinds++
			go v.sess.ReportBehind()
		}
	})
}

// slowViewerSession runs a session at fps on an animated Xvfb of w x h
// over loopback, taken for the local network (its bitrate tier), for d, with a viewer
// that decodes decodeFPS frames a second, and returns the last host stats.
// onStats sees every host stats report.
func slowViewerSession(t *testing.T, w, h, fps, decodeFPS int, behind bool, d time.Duration, onStats func(time.Duration, HostStats)) HostStats {
	t.Helper()
	// Loopback is classified from QUIC's first few packets; under the race
	// detector a slow first round trip or one early loss took it for the
	// fast path, whose lower target the test then read as the viewer's
	// lateness taken for the link's. The local network is what is tested.
	setSharpLink(t, "lan")
	x := startXvfb(t, w, h)
	animate(t, x, w, h)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), d+30*time.Second)
	defer cancel()
	sess, err := Open(ctx, client, Options{FPS: fps, ManualAck: true, Encoder: os.Getenv("REMOHOP_CHURN_ENCODER")})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	v := &slowViewer{sess: sess, per: time.Second / time.Duration(decodeFPS), behind: behind}
	start := time.Now()
	var st HostStats
	for time.Since(start) < d {
		ev, err := sess.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case ev.Frame != nil:
			v.onFrame(ev.Frame)
		case ev.Stats != nil:
			st = *ev.Stats
			if onStats != nil {
				onStats(time.Since(start), st)
			}
		}
	}
	return st
}

// A viewer on the local network whose decoder takes 45 of 60 frames a
// second, and whose acks therefore come back ever later while QUIC's own
// round trip stays at a fraction of a millisecond. The host lowers the
// frame rate to what the viewer takes and keeps the bitrate the local
// network's tier gives that rate. Before, every late-ack event was taken
// for a narrow link and cut the bitrate by 30 %: 0.5-1.7 Mbit/s after 30
// s here (the floor), with a restart every three seconds as the frame rate
// went 60, 40, 60...
//
// The path is set to the local network's: a loopback session is classed
// by the few round trips of its handshake, which on a loaded machine (CI
// running other packages) can take more than lanRTT, and the fast path's
// lower target then failed the check below although the bitrate was never
// cut.
func TestSlowViewerChurnXvfb(t *testing.T) {
	const w, h, fps = 640, 360, 60
	setSharpLink(t, "lan")
	var whys []string
	st := slowViewerSession(t, w, h, fps, 45, false, 25*time.Second, func(_ time.Duration, st HostStats) {
		if n := len(whys); st.RestartWhy != "" && (n == 0 || whys[n-1] != st.RestartWhy) {
			whys = append(whys, st.RestartWhy)
		}
	})
	t.Logf("host %+v", st)
	for _, w := range whys {
		t.Logf("restart: %s", w)
		if strings.Contains(w, "a lower bitrate") {
			t.Errorf("the bitrate was lowered: %s", w)
		}
	}
	// The local network's target at 30 fps; the floor is a fifth of it.
	if least := autoBitrate(w*h, 30, pathLAN); st.Bitrate < least {
		t.Errorf("bitrate %d, below the local network's target at 30 fps (%d): the viewer's lateness was taken for the link's", st.Bitrate, least)
	}
	if st.Restarts > 8 {
		t.Errorf("%d restarts in 25 s", st.Restarts)
	}
	if st.Restarts > 0 && st.RestartWhy == "" {
		t.Error("no reason for the last restart in the stats")
	}
	n := 0
	for _, c := range st.RestartCounts {
		n += c
	}
	if n != st.Restarts {
		t.Errorf("restart counts %v add up to %d, want %d", st.RestartCounts, n, st.Restarts)
	}
	if st.FramesTotal == 0 || st.Capture == "" {
		t.Errorf("frames_total %d, capture %q", st.FramesTotal, st.Capture)
	}
}

// REMOHOP_CHURN_REPORT=1 runs a slow viewer for longer and prints the
// restarts and why, per minute: a 1280x720 Xvfb at 60 fps, a viewer that
// decodes 45, for 4 minutes, once with the web viewer's "behind" reports
// and once with late acks alone. REMOHOP_CHURN_SECONDS, _FPS,
// _DECODE_FPS, _WIDTH and _HEIGHT change the run (a viewer that decodes
// 1000 fps keeps up, for a host that is slow itself: REMOHOP_FFMPEG
// pointing at a wrapper that pins ffmpeg to one core, say).
//
//	REMOHOP_CHURN_REPORT=1 go test ./internal/svc/desktop -run TestChurnReportXvfb -v -count=1 -timeout 30m
func TestChurnReportXvfb(t *testing.T) {
	if os.Getenv("REMOHOP_CHURN_REPORT") == "" {
		t.Skip("set REMOHOP_CHURN_REPORT=1 to print restart churn numbers")
	}
	env := func(name string, def int) int {
		if n, err := strconv.Atoi(os.Getenv("REMOHOP_CHURN_" + name)); err == nil && n > 0 {
			return n
		}
		return def
	}
	secs, fps, dec := env("SECONDS", 240), env("FPS", 60), env("DECODE_FPS", 45)
	w, h := env("WIDTH", 1280), env("HEIGHT", 720)
	for _, behind := range []bool{true, false} {
		t.Run(map[bool]string{true: "behind", false: "late-acks"}[behind], func(t *testing.T) {
			last := 0
			st := slowViewerSession(t, w, h, fps, dec, behind, time.Duration(secs)*time.Second, func(at time.Duration, st HostStats) {
				if st.Restarts != last {
					last = st.Restarts
					t.Logf("%6.1fs restart %d: %s", at.Seconds(), st.Restarts, st.RestartWhy)
				}
			})
			t.Logf("RESULT %s: %d restarts in %d s (%.1f a minute); at the end %.0f fps sent, bitrate %.1f Mbit/s, ack %.0f ms",
				t.Name(), st.Restarts, secs, float64(st.Restarts)*60/float64(secs), st.FPS, float64(st.Bitrate)/1e6, st.AckMS)
		})
	}
}
