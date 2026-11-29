package desktop

import (
	"math"
	"testing"
	"time"
)

// simSession is a host session on the local network driven on a fake
// clock: tick runs the session's periodic work (adapt) every 100 ms and
// starts a restart when it is due, as run does, counting them.
type simSession struct {
	h        *hostSession
	now      time.Time
	restarts []time.Time
}

func newSimSession(t0 time.Time, fps int) *simSession {
	h := &hostSession{opts: Options{FPS: fps, Scale: 1}, fps: fps, start: t0,
		spec: captureSpec{width: 1920, height: 1080}, fast: true, lan: true, lastRestart: t0}
	h.bitrate = h.targetBitrate()
	return &simSession{h: h, now: t0}
}

func (s *simSession) tick() {
	s.now = s.now.Add(100 * time.Millisecond)
	s.h.adapt(s.now)
	if !s.h.restartAt.IsZero() && !s.now.Before(s.h.restartAt) {
		s.restarts = append(s.restarts, s.now)
		s.h.lastRestart, s.h.restartAt, s.h.restartWhy = s.now, time.Time{}, nil
	}
}

// restartsIn counts the restarts in [from, to).
func (s *simSession) restartsIn(from, to time.Time) int {
	n := 0
	for _, r := range s.restarts {
		if !r.Before(from) && r.Before(to) {
			n++
		}
	}
	return n
}

// A viewer that decodes fewer frames than asked for (45 of 60 fps: a weak
// machine, or the host's own screen viewed on the host) reports that it is
// behind about a second after the frame rate goes above what it takes, and
// once a second while it stays there, as the web viewer does. The frame
// rate settles below what it takes, and probes past it become rare: before,
// the rate went 60, 40, 60, 40... every six seconds, each probe and each
// drop a restart (here 33 restarts in the first two minutes and 304 in the
// 18 after; 18 a minute in TestChurnReportXvfb).
func TestSlowViewerSettles(t *testing.T) {
	const capacity = 45
	t0 := time.Unix(10000, 0)
	s := newSimSession(t0, 60)
	h := s.h
	var over, lastBehind time.Time
	for s.now.Before(t0.Add(20 * time.Minute)) {
		s.tick()
		// The rate the viewer gets is the one of the last restart.
		if h.fps > capacity && h.restartAt.IsZero() {
			if over.IsZero() {
				over = s.now
			}
			if s.now.Sub(over) >= time.Second && s.now.Sub(lastBehind) >= time.Second {
				lastBehind = s.now
				h.onCongestion(s.now, false, "test: the viewer is behind")
			}
		} else {
			over = time.Time{}
		}
	}
	first := s.restartsIn(t0, t0.Add(2*time.Minute))
	rest := s.restartsIn(t0.Add(2*time.Minute), t0.Add(20*time.Minute))
	t.Logf("restarts: %d in the first two minutes, %d in the 18 after; final rate %d fps, bitrate %.1f Mbit/s (target %.1f)",
		first, rest, h.fps, float64(h.bitrate)/1e6, float64(h.targetBitrate())/1e6)
	if first > 10 {
		t.Errorf("%d restarts in the first two minutes", first)
	}
	if rest > 18 {
		t.Errorf("%d restarts in 18 minutes after the first two: more than one a minute", rest)
	}
	if h.fps > capacity || h.fps < capacity*3/4 {
		t.Errorf("settled at %d fps for a viewer that takes %d", h.fps, capacity)
	}
	if h.bitrate < h.targetBitrate() {
		t.Errorf("bitrate %d below the target %d: the viewer's lateness is not the link's", h.bitrate, h.targetBitrate())
	}
}

// A host whose capture and encoder keep up with 32 of the 60 frames a
// second asked for (fitRate). Before, the rate was probed back up two
// minutes after every fit, by 3/2 every five seconds on the local network,
// all the way to 60 before the pipeline's lag showed, and fitted again:
// about two restarts a minute for good (here 6 in the first four minutes
// and 35 in the 16 after; TestChurnReportXvfb with ffmpeg pinned to one
// core: 12 in 6 minutes). Now probes past what the pipeline sustained go
// a step at a time, and each that fails doubles the hold.
func TestSlowPipelineSettles(t *testing.T) {
	const capacity = 32.0
	t0 := time.Unix(10000, 0)
	s := newSimSession(t0, 60)
	h := s.h
	h.encWinStart = t0
	for s.now.Before(t0.Add(20 * time.Minute)) {
		// What the running encoder delivers over this tick, and how
		// late: frames queue in the pipeline when it is asked for more
		// than it does.
		rate := min(float64(h.fps), capacity)
		h.encWinFrames += int(rate/10 + 0.5)
		late := 30.0
		if float64(h.fps) > capacity {
			late = 150
		}
		h.encWinPipe += late
		h.encWinPipeN++
		h.fitRate(s.now)
		s.tick()
		if len(s.restarts) > 0 && s.restarts[len(s.restarts)-1] == s.now {
			h.encWinStart, h.encWinFrames, h.encWinPipe, h.encWinPipeN, h.slowSince = s.now, 0, 0, 0, time.Time{}
		}
	}
	first := s.restartsIn(t0, t0.Add(4*time.Minute))
	rest := s.restartsIn(t0.Add(4*time.Minute), t0.Add(20*time.Minute))
	t.Logf("restarts: %d in the first four minutes, %d in the 16 after; final rate %d fps", first, rest, h.fps)
	if first > 6 || rest > 8 {
		t.Errorf("%d restarts in the first four minutes, %d in the 16 after", first, rest)
	}
	if float64(h.fps) > capacity || float64(h.fps) < capacity*3/4 {
		t.Errorf("settled at %d fps for a pipeline that sustains %.0f", h.fps, capacity)
	}
}

// A probe past the frame rate that worked and that fails goes straight
// back to it (one restart), and the next probe past it waits twice as
// long; a probe past it that stands is the new ceiling, and the next step
// waits ceilHold.
func TestFPSProbeHold(t *testing.T) {
	t0 := time.Unix(10000, 0)
	h := &hostSession{opts: Options{FPS: 60}, fps: 40, start: t0.Add(-time.Hour)}
	h.noteFPSCeil(t0, 40, ceilHold)
	if up := h.fpsProbe(t0.Add(ceilHold / 2)); up != 40 {
		t.Fatalf("probe within the hold: %d fps", up)
	}
	at := t0.Add(ceilHold)
	up := h.fpsProbe(at)
	if up != 50 {
		t.Fatalf("probe past the ceiling: %d fps, want 50", up)
	}
	h.fps, h.fpsPast, h.fpsProbedAt = up, true, at
	// It fails: two congestion events.
	h.onCongestion(at.Add(time.Second), false, "test")
	h.onCongestion(at.Add(2*time.Second), false, "test")
	if h.fps != 40 || h.fpsCeil != 40 || h.fpsFails != 1 || h.fpsHold != 2*ceilHold {
		t.Fatalf("after a failed probe: %d fps, ceiling %d, %d fails, hold %v", h.fps, h.fpsCeil, h.fpsFails, h.fpsHold)
	}
	at = at.Add(2 * time.Second)
	if up := h.fpsProbe(at.Add(ceilHold)); up != 40 {
		t.Errorf("probed past again after %v: %d fps", ceilHold, up)
	}
	// After the doubled hold it probes again, and this time it holds.
	at = at.Add(2 * ceilHold)
	up = h.fpsProbe(at)
	if up != 50 {
		t.Fatalf("probe after the doubled hold: %d", up)
	}
	h.fps, h.fpsPast, h.fpsProbedAt = up, true, at
	if next := h.fpsProbe(at.Add(probeFailWindow / 2)); next != 50 {
		t.Errorf("stepped further (%d fps) before the last step had stood", next)
	}
	at = at.Add(probeFailWindow)
	h.settleProbe(at)
	if h.fpsFails != 0 || h.fpsCeil != 50 {
		t.Errorf("a probe that stood: %d fails, ceiling %d", h.fpsFails, h.fpsCeil)
	}
	if next := h.fpsProbe(at.Add(ceilHold / 2)); next != 50 {
		t.Errorf("stepped further (%d fps) within %v of the last step standing", next, ceilHold)
	}
	if next := h.fpsProbe(at.Add(ceilHold)); next != 60 {
		t.Errorf("next step %d fps, want 60", next)
	}
}

// The pipeline's own limit (fitRate) is remembered the same way: probing
// past it fails again (the pipeline falls behind once more), and every
// failure doubles the hold, from two minutes up to sixteen.
func TestFitCeilingBacksOff(t *testing.T) {
	t0 := time.Unix(10000, 0)
	h := &hostSession{opts: Options{FPS: 60}, fps: 40, start: t0.Add(-time.Hour)}
	h.noteFPSCeil(t0, 40, fitCeilingLife)
	at := t0
	var holds []time.Duration
	for range 5 {
		at = at.Add(h.fpsHold)
		up := h.fpsProbe(at)
		if up <= h.fpsCeil {
			t.Fatalf("no probe past %d after the hold of %v", h.fpsCeil, h.fpsHold)
		}
		h.fps, h.fpsPast, h.fpsProbedAt = up, true, at
		at = at.Add(6 * time.Second)
		h.fps = 40
		h.noteFPSCeil(at, 40, fitCeilingLife)
		holds = append(holds, h.fpsHold)
	}
	want := []time.Duration{2 * fitCeilingLife, 4 * fitCeilingLife, 8 * fitCeilingLife, 8 * fitCeilingLife, 8 * fitCeilingLife}
	for i := range want {
		if holds[i] != want[i] {
			t.Fatalf("holds %v, want %v", holds, want)
		}
	}
}

// The wait before probing back up doubles with every rate lowered within
// dropMemory beyond the first, up to eight times, and is back to the
// first once dropMemory passes without one.
func TestRecoverWaitBacksOff(t *testing.T) {
	t0 := time.Unix(10000, 0)
	for _, c := range []struct {
		lan  bool
		base time.Duration
	}{{true, lanRecoverAfter}, {false, recoverAfter}} {
		h := &hostSession{lan: c.lan}
		if w := h.recoverWait(t0); w != c.base {
			t.Errorf("lan %v: no drops, wait %v", c.lan, w)
		}
		var got []time.Duration
		for i := range 5 {
			h.noteDrop(t0.Add(time.Duration(i) * 10 * time.Second))
			got = append(got, h.recoverWait(t0.Add(time.Duration(i)*10*time.Second)))
		}
		want := []time.Duration{c.base, 2 * c.base, 4 * c.base, 8 * c.base, 8 * c.base}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("lan %v: waits %v, want %v", c.lan, got, want)
				break
			}
		}
		if w := h.recoverWait(t0.Add(40*time.Second + dropMemory)); w != c.base {
			t.Errorf("lan %v: wait %v after a quiet %v", c.lan, w, dropMemory)
		}
	}
}

// Acks that come back ever later are a queue on the path only if the path
// accounts for it: QUIC's own round trip grows, or the video waits on the
// host to go out. A viewer that is slow to decode (on the same machine:
// QUIC's round trip stays at a millisecond) lowers the frame rate when it
// repeats and keeps the bitrate; before, every event cut the bitrate by
// 30 %, down to its floor in a minute. Without QUIC's round trip (not a
// QUIC session) it is taken as the path, as before.
func TestLateAcksFromViewer(t *testing.T) {
	for _, c := range []struct {
		name string
		// net is QUIC's smoothed and smallest round trip, given how late
		// the acks come back; nil for a session that is not QUIC.
		net  func(excess time.Duration) (srtt, least time.Duration)
		link bool
	}{
		{"viewer", func(time.Duration) (time.Duration, time.Duration) { return time.Millisecond, time.Millisecond }, false},
		{"network", func(e time.Duration) (time.Duration, time.Duration) { return time.Millisecond + e, time.Millisecond }, true},
		{"unknown", nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t0 := time.Unix(10000, 0)
			s := newSimSession(t0, 60)
			h := s.h
			var excess time.Duration
			if c.net != nil {
				h.netRTT = func() (time.Duration, time.Duration) { return c.net(excess) }
			}
			// The viewer takes 45 frames a second: each ack comes when
			// the one before is decoded, and the backlog grows until the
			// host's window would drop frames and a key frame clear it
			// (here: when it reaches 400 ms).
			type sent struct {
				seq  uint32
				done time.Time
			}
			var queue []sent
			var seq uint32
			var done, next time.Time
			per := time.Second / 45
			next = t0
			for s.now.Before(t0.Add(time.Minute)) {
				end := s.now.Add(100 * time.Millisecond)
				for ; next.Before(end); next = next.Add(h.framePeriod()) {
					seq++
					h.seq = seq
					h.acks.onSend(seq, next)
					done = later(done, next).Add(per)
					if done.Sub(next) > 400*time.Millisecond {
						done = next.Add(per)
					}
					queue = append(queue, sent{seq, done})
				}
				for len(queue) > 0 && !queue[0].done.After(end) {
					h.acks.onAck(queue[0].seq, queue[0].done)
					h.acked = queue[0].seq
					queue = queue[1:]
				}
				excess = h.acks.srtt - h.acks.floor(end)
				s.tick()
			}
			// The target follows the frame rate.
			target := h.targetBitrate()
			lowered := h.bitrate < target*9/10
			t.Logf("%d restarts, %d fps, bitrate %.1f of %.1f Mbit/s", len(s.restarts), h.fps, float64(h.bitrate)/1e6, float64(target)/1e6)
			if lowered != c.link {
				t.Errorf("bitrate lowered %v, want %v (%d of %d)", lowered, c.link, h.bitrate, target)
			}
			if !c.link && h.fps >= 60 {
				t.Errorf("the frame rate stayed at %d for a viewer that takes 45", h.fps)
			}
		})
	}
}

// A climb back towards the bitrate that met congestion that would stop
// short of it by less than one more step goes all the way: one restart.
func TestProbeBitrateJumpsToNear(t *testing.T) {
	t0 := time.Unix(10000, 0)
	h := &hostSession{opts: Options{FPS: 60}, fps: 60, start: t0.Add(-time.Hour), lastDrop: t0}
	h.ceilBitrate, h.ceilAt = 10_000_000, t0
	h.bitrate = 7_000_000
	if next, ok := h.probeBitrate(t0.Add(lanRecoverAfter), 20_000_000); !ok || next != 9_000_000 {
		t.Errorf("from 70%% of the ceiling: %d, %v; want 9000000", next, ok)
	}
	h.bitrate = 5_000_000
	if next, ok := h.probeBitrate(t0.Add(lanRecoverAfter), 20_000_000); !ok || next != 6_250_000 {
		t.Errorf("from half the ceiling: %d, %v; want 6250000", next, ok)
	}
}

// The parity share in Stats is of the bytes: a screen of small changes
// whose one-shard frames get one parity shard each read 100 % when the
// share was averaged per frame, although nearly all the bytes were in the
// large frames with a tenth of parity.
func TestFECShareWeighted(t *testing.T) {
	s := &rtSender{send: func([]byte) error { return nil }, stopped: make(chan struct{}), loss: 0, maxShard: rtShardCeiling}
	s.rate.Store(1e10)
	s.period.Store(int64(time.Second / 60))
	for i := range 200 {
		n := 500
		if i%10 == 0 {
			n = 100 << 10
		}
		if err := s.sendFrame(rtFrame{seq: uint32(i + 1), payload: make([]byte, n)}); err != nil {
			t.Fatal(err)
		}
	}
	_, fec := s.stats()
	t.Logf("parity %.1f %% of the bytes", fec)
	if fec > 30 || math.IsNaN(fec) || fec < rtMinFEC*100 {
		t.Errorf("parity share %.1f %%", fec)
	}
}

// Video that waits on the host to go out (QUIC holds the stream's write,
// or frames queue in front of the datagrams) is the path: a link narrower
// than the bitrate with little buffering shows up there, not in QUIC's
// round trip.
func TestSendQueueIsThePath(t *testing.T) {
	now := time.Unix(10000, 0)
	h := &hostSession{netRTT: func() (time.Duration, time.Duration) { return time.Millisecond, time.Millisecond }}
	h.acks.srtt, h.acks.samples = 300*time.Millisecond, 20
	h.acks.mins[0], h.acks.minAt[0] = 20*time.Millisecond, now
	if !h.consumerLate(now) {
		t.Fatal("acks 280 ms late with nothing on the path: not the viewer")
	}
	h.writeBusyUS.Store(now.Add(-250 * time.Millisecond).UnixMicro())
	if h.consumerLate(now) {
		t.Error("a write held for 250 ms taken for the viewer")
	}
	h.writeBusyUS.Store(0)
	h.writeLagUS.Store(200_000)
	h.writeDoneUS.Store(now.Add(-100 * time.Millisecond).UnixMicro())
	if h.consumerLate(now) {
		t.Error("a frame that waited 200 ms to be written taken for the viewer")
	}
	h.writeDoneUS.Store(now.Add(-2 * time.Second).UnixMicro())
	if !h.consumerLate(now) {
		t.Error("a frame written two seconds ago still counts")
	}
	h.rtHost.rt = &rtSender{pending: []time.Time{now.Add(-200 * time.Millisecond)}}
	if h.consumerLate(now) {
		t.Error("frames queued 200 ms in front of the datagrams taken for the viewer")
	}
}
