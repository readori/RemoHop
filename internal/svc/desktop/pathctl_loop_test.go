package desktop

import (
	"strings"
	"testing"
	"time"
)

// runPath runs the path's control on h for d, on a clean path that
// carries everything sent, starting each restart it asks for as
// startEncoder would (the new encoder's rates from startRates), and
// returns the reasons of the restarts made.
func runPath(h *hostSession, now *time.Time, d time.Duration) []string {
	var whys []string
	for end := now.Add(d); now.Before(end); *now = now.Add(adaptTick) {
		// What the encoder sends at the bitrate, all of it acknowledged.
		n := h.bitrate / 8 / int64(time.Second/adaptTick)
		h.sentTotal += n
		h.ackedTotal += n
		h.pathStep(*now)
		if !h.restartAt.IsZero() && !now.Before(h.restartAt) {
			whys = append(whys, h.takeWhy())
			b, r := h.startRates(true)
			h.proc.bitrate, h.proc.fps, h.proc.rate = b, h.fps, r
			h.restartAt, h.rateOnly, h.lastRestart = time.Time{}, false, *now
		}
	}
	return whys
}

func pathSession(t *testing.T, fps int) (*hostSession, *time.Time) {
	t.Helper()
	h := rateSession(t)
	now := time.Unix(1000, 0)
	h.netRTT = func() (time.Duration, time.Duration) { return 2 * time.Millisecond, time.Millisecond }
	h.fps = fps
	h.bitrate = h.targetBitrate() * 6 / 10
	h.proc.bitrate, h.proc.fps, h.proc.rate = h.bitrate, fps, fps
	h.lastRestart = now
	return h, &now
}

// Seen on a LAN: a session whose frame rate had come down to 18 fps (the
// pipeline fell behind) restarted its encoder every 10 s for "more bits
// per frame", each time with the same frame rate and bitrate. Below half
// the frame rate the viewer asked for no frames may be held back, so a
// new encoder gets no more bits per frame than the running one: the
// control must not restart for nothing.
func TestPathTopNoRestartForNothing(t *testing.T) {
	h, now := pathSession(t, 18) // the viewer asked for 60: 30 is the least in place
	if b, r := h.startRates(true); b != h.proc.bitrate || r != h.proc.rate {
		t.Fatalf("a new encoder would run at %d bit/s, %d fps: not the case this test is for", b, r)
	}
	bitrate := h.bitrate
	if whys := runPath(h, now, 2*time.Minute); len(whys) != 0 {
		t.Fatalf("%d restarts in 2 minutes with nothing to change: %q", len(whys), whys)
	}
	if h.bitrate != bitrate {
		t.Fatalf("bitrate %d, was %d", h.bitrate, bitrate)
	}
}

// Where a new encoder does get more bits per frame, the control still
// restarts for them, once, and the bitrate climbs in place after.
func TestPathTopRestartGivesMore(t *testing.T) {
	h, now := pathSession(t, 60)
	before := h.proc.bitrate
	whys := runPath(h, now, time.Minute)
	n := 0
	for _, w := range whys {
		if strings.Contains(w, "more bits per frame") {
			n++
		}
	}
	if n == 0 || h.proc.bitrate <= before {
		t.Fatalf("restarts %q; encoder bitrate %d, was %d", whys, h.proc.bitrate, before)
	}
}

// The frame rate comes back up after congestion (adapt's fpsProbe), once
// recoverWait has passed since the last drop and the last restart. The
// loop of "more bits per frame" restarts every pathTopGap (10 s) kept the
// last restart younger than that wait (15 s off the local network) and
// so held the frame rate down for good.
func TestFPSRecoversOnCleanPath(t *testing.T) {
	h, now := pathSession(t, 18)
	h.lastDrop = *now
	for end := now.Add(2 * time.Minute); now.Before(end); *now = now.Add(adaptTick) {
		n := h.bitrate / 8 / int64(time.Second/adaptTick)
		h.sentTotal += n
		h.ackedTotal += n
		h.seq++
		h.acked = h.seq
		h.adapt(*now)
		if !h.restartAt.IsZero() && !now.Before(h.restartAt) {
			b, r := h.startRates(true)
			h.proc.bitrate, h.proc.fps, h.proc.rate = b, h.fps, r
			h.restartAt, h.rateOnly, h.lastRestart = time.Time{}, false, *now
			h.takeWhy()
		}
	}
	if h.fps <= 18 {
		t.Fatalf("frame rate still %d after 2 minutes of a clean path", h.fps)
	}
	t.Logf("frame rate %d after 2 minutes", h.fps)
}
