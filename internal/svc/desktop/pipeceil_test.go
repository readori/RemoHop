package desktop

import (
	"math"
	"strings"
	"testing"
	"time"
)

// pipelineSim runs a session for d whose capture and encoder can deliver
// at most capFPS frames a second, on a path that takes everything: frames
// asked for beyond that queue in the pipeline and come out ever later,
// which fitRate notices; adapt probes the frame rate back up. It returns
// the reasons of the restarts made.
func pipelineSim(h *hostSession, now *time.Time, d time.Duration, capOf func(time.Duration) float64) []string {
	var whys []string
	t0 := *now
	var backlog, carry float64
	for end := now.Add(d); now.Before(end); *now = now.Add(adaptTick) {
		dt := adaptTick.Seconds()
		capFPS := capOf(now.Sub(t0))
		in := float64(h.curFPS()) * dt
		out := min(in+backlog, capFPS*dt)
		backlog = max(0, backlog+in-out)
		carry += out
		n := int(carry)
		carry -= float64(n)
		late := backlog / capFPS * 1000 // ms behind the source
		h.encWinFrames += n
		h.encWinPipe += late * float64(n)
		h.encWinPipeN += n
		h.seq += uint32(n)
		h.acked = h.seq
		h.fitRate(*now)
		h.adapt(*now)
		if !h.restartAt.IsZero() && !now.Before(h.restartAt) {
			whys = append(whys, now.Sub(t0).Round(time.Second).String()+" "+h.takeWhy())
			b, r := h.startRates(true)
			h.proc.bitrate, h.proc.fps, h.proc.rate = b, h.fps, r
			h.restartAt, h.rateOnly, h.lastRestart = time.Time{}, false, *now
			h.encWinStart, h.encWinFrames, h.encWinPipe, h.encWinPipeN, h.slowSince = *now, 0, 0, 0, time.Time{}
			backlog = 0
		}
	}
	return whys
}

// A host whose own pipeline delivers about 34 fps (seen: an i3-1215U
// capturing 1080p with Desktop Duplication) while the viewer asks for 60:
// fitRate lowers the frame rate when the pipeline falls behind, which
// takes from a few to sixty seconds to show at a rate just past what it
// delivers. Probes back up past that rate must not come every two to four
// minutes for as long as the session lasts: each is a restart, a key frame
// and a pause, and each ends the same way.
func TestPipelineCeilingBacksOff(t *testing.T) {
	h := rateSession(t)
	h.lan = true
	now := time.Unix(1000, 0)
	h.start, h.lastRestart, h.encWinStart = now, now, now
	// What the pipeline delivers moves with what is on the screen: 30 to
	// 38 fps over a minute and a half, so that a rate past its low end
	// shows only some tens of seconds later.
	capOf := func(t time.Duration) float64 { return 34 + 4*math.Sin(2*math.Pi*t.Seconds()/90) }
	whys := pipelineSim(h, &now, time.Hour, capOf)
	behind := 0
	for _, w := range whys {
		t.Log(w)
		if strings.Contains(w, "the pipeline falls behind") {
			behind++
		}
	}
	// Before: 18 in the hour, one every three minutes or so after a probe
	// past the pipeline. Now the hold doubles: 2, 4, 8, 16 minutes.
	if behind > 6 {
		t.Errorf("the pipeline fell behind %d times in an hour after probes past it", behind)
	}
	if h.fps > 38 || h.fps < 20 {
		t.Errorf("frame rate %d at the end, want about what the pipeline delivers", h.fps)
	}
}
