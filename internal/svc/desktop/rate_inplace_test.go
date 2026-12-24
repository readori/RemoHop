package desktop

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestRateInPlaceFFmpeg runs a real encoder with the session's filters and
// changes its frame rate by command: the frames that come out follow from
// one second to the next, with no key frame, and the bitrate follows the
// frame rate (the reason the session can lower its bitrate this way).
func TestRateInPlaceFFmpeg(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if !keyForceWorks(ctx, ffmpeg) {
		t.Skip("this ffmpeg takes no filter commands (no zmq filter)")
	}
	if !hasEncoderNamed(ctx, ffmpeg, "libx264") {
		t.Skip("this ffmpeg has no libx264")
	}
	// Through every kind of socket the commands may travel on here
	// (kfMakers): the one the probe picked for this ffmpeg is among them.
	names := kfKindNames()
	ran := 0
	for i, maker := range kfMakers() {
		t.Run(names[i], func(t *testing.T) {
			if err := kfProbe(ctx, ffmpeg, maker); err != nil {
				t.Skipf("no key frames on demand through this kind of socket here: %v", err)
			}
			ran++
			rateInPlaceFFmpeg(t, ffmpeg, maker)
		})
	}
	if ran == 0 {
		t.Error("no kind of socket worked, though the probe found one")
	}
}

func rateInPlaceFFmpeg(t *testing.T, ffmpeg string, maker kfMaker) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	k, err := maker()
	if err != nil {
		t.Fatal(err)
	}
	defer k.close()
	k.withRate = true
	// The encoder as a session runs libx264: 60 fps and 1.5 Mbit/s of a
	// moving picture, paced as a capture is.
	enc := lookupEncoder("libx264")
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-re", "-f", "lavfi", "-i", "testsrc2=s=640x360:r=60",
		"-vf", k.filters() + ",format=yuv420p", "-copyts", "-fps_mode", "passthrough", "-enc_time_base", "1:1000"}
	args = append(args, enc.args(encParams{fps: 60, bitrate: 1_500_000, gop: 6000, pixels: 640 * 360})...)
	args = append(args, "-force_key_frames", kfExpr, "-flush_packets", "1", "-flvflags", "no_duration_filesize", "-f", "flv", "pipe:1")
	cmd := exec.CommandContext(ctx, ffmpeg, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	k.start()
	type packet struct {
		at  time.Time
		n   int
		key bool
	}
	packets := make(chan packet, 4096)
	go func() {
		defer close(packets)
		fr, err := newFLVReader(out)
		if err != nil {
			return
		}
		var avc *AVCInfo
		for {
			pkt, err := fr.next()
			if err != nil {
				return
			}
			if pkt.config {
				if info, err := parseAVCC(pkt.data); err == nil {
					avc = &info
				}
				continue
			}
			key := false
			if avc != nil {
				key, _ = avcIsIDR(pkt.data, avc.NALLength)
			}
			packets <- packet{time.Now(), len(pkt.data), key}
		}
	}()
	// measure counts what comes out over d, after a moment for the change
	// to take.
	measure := func(d time.Duration) (fps, mbps float64, keys int) {
		t.Helper()
		start := time.Now().Add(300 * time.Millisecond)
		end := start.Add(d)
		frames, bytes := 0, 0
		for {
			select {
			case p, ok := <-packets:
				if !ok {
					t.Fatalf("ffmpeg ended: %s", stderr.String())
				}
				if p.at.Before(start) {
					continue
				}
				if p.at.After(end) {
					return float64(frames) / d.Seconds(), float64(bytes) * 8 / d.Seconds() / 1e6, keys
				}
				frames++
				bytes += p.n
				if p.key {
					keys++
				}
			case <-ctx.Done():
				t.Fatalf("no frames: %s", stderr.String())
			}
		}
	}
	set := func(fps float64) {
		t.Helper()
		n := k.setRate(fps)
		for deadline := time.Now().Add(5 * time.Second); k.rateDone.Load() < n; time.Sleep(time.Millisecond) {
			if k.rateBroken.Load() || k.broken.Load() || time.Now().After(deadline) {
				t.Fatalf("the filters did not take %v fps: %s", fps, stderr.String())
			}
		}
	}
	const d = 1500 * time.Millisecond
	measure(d) // the start, with its key frame
	full, fullMbps, _ := measure(d)
	set(30)
	half, halfMbps, keys30 := measure(d)
	set(45)
	most, mostMbps, keys45 := measure(d)
	set(0)
	again, againMbps, keys60 := measure(d)
	t.Logf("every frame: %.1f fps %.2f Mbit/s; asked for 30: %.1f fps %.2f Mbit/s; for 45: %.1f fps %.2f Mbit/s; every frame again: %.1f fps %.2f Mbit/s",
		full, fullMbps, half, halfMbps, most, mostMbps, again, againMbps)
	near := func(got, want float64) bool { return got > want*0.85 && got < want*1.15 }
	if !near(full, 60) || !near(half, 30) || !near(most, 45) || !near(again, 60) {
		t.Errorf("frame rates %.1f, %.1f, %.1f, %.1f; want 60, 30, 45, 60", full, half, most, again)
	}
	if keys30+keys45+keys60 != 0 {
		t.Errorf("%d key frames with the changes of frame rate", keys30+keys45+keys60)
	}
	// The bitrate follows: half the frames are about half the bits.
	if halfMbps > 0.7*fullMbps || halfMbps < 0.3*fullMbps || mostMbps < halfMbps || mostMbps > 0.9*fullMbps || againMbps < 0.8*fullMbps {
		t.Errorf("bitrates %.2f, %.2f, %.2f, %.2f Mbit/s do not follow the frame rate", fullMbps, halfMbps, mostMbps, againMbps)
	}
}

// hasEncoderNamed reports whether ffmpeg lists the encoder.
func hasEncoderNamed(ctx context.Context, ffmpeg, name string) bool {
	out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-encoders").Output()
	return err == nil && strings.Contains(string(out), " "+name+" ")
}

// rateSession is a session whose running encoder was started for 60 fps at
// its target bitrate and takes frame rates by command.
func rateSession(t *testing.T) *hostSession {
	t.Helper()
	k, err := newKeyForcer()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(k.close)
	k.connected.Store(true)
	h := &hostSession{ctx: context.Background(), opts: Options{FPS: 60, Scale: 1}, fps: 60, start: time.Now(),
		spec: captureSpec{width: 1920, height: 1080}, enc: lookupEncoder("libx264"), ffmpeg: "test-ffmpeg-" + t.Name(), gen: 1, helloGen: 1, kfOK: true}
	h.bitrate = h.targetBitrate()
	h.proc = &encProc{gen: 1, kf: k, bitrate: h.bitrate, fps: 60, rate: 60, rateOK: true}
	h.proc.cfg.backend = "test"
	return h
}

// The running encoder serves the session's rates in place where it can:
// fewer frames for less bitrate, down to half the frame rate asked for.
func TestInPlace(t *testing.T) {
	h := rateSession(t)
	target := h.bitrate
	now := time.Now()
	check := func(what string, wantRate int, wantOK bool) {
		t.Helper()
		if rate, ok := h.inPlace(); ok != wantOK || (ok && rate != wantRate) {
			t.Errorf("%s: %d fps in place %v, want %d %v", what, rate, ok, wantRate, wantOK)
		}
	}
	check("as started", 60, true)
	h.bitrate = target * 7 / 10
	check("0.7 of the bitrate", 42, true)
	h.rateChanged(now, "test")
	if h.proc.rate != 42 || !h.restartAt.IsZero() || h.rateChanges != 1 || !h.served() {
		t.Errorf("after the change: passes %d fps, restart %v, %d changes", h.proc.rate, h.restartAt, h.rateChanges)
	}
	if r := h.proc.kf.rateWant.Load(); r == nil || r.fps != 42 {
		t.Errorf("the encoder was asked for %+v", r)
	}
	// A slow viewer: 40 fps, and the bitrate of 40 fps.
	h.bitrate, h.fps = target, 40
	h.bitrate = h.targetBitrate()
	check("40 fps for the viewer", 40, true)
	// Half the bitrate at the full frame rate is the least in place; less
	// is fewer bits per frame, with a restart, and the running encoder is
	// held to what the bitrate allows until then.
	h.fps, h.bitrate = 60, target/2
	check("half the bitrate", 30, true)
	h.bitrate = target * 4 / 10
	check("0.4 of the bitrate", 0, false)
	h.rateChanged(now, "test")
	if h.restartAt.IsZero() || !h.rateOnly || h.proc.rate != 24 {
		t.Errorf("below the least in place: restart %v, for the rate only %v, passes %d fps meanwhile", h.restartAt, h.rateOnly, h.proc.rate)
	}
	// The encoder that starts then: three quarters of the frames, with
	// bits per frame to match.
	if bitrate, rate := h.startRates(true); rate != 45 || bitrate != h.bitrate*60/45 {
		t.Errorf("started with %d bit/s and %d fps, want %d and 45", bitrate, rate, h.bitrate*60/45)
	}
	if bitrate, rate := h.startRates(false); rate != 60 || bitrate != h.bitrate {
		t.Errorf("without commands: started with %d bit/s and %d fps", bitrate, rate)
	}
	// More frames than the encoder was started for, a bitrate well above
	// what it gives, or no commands: a restart.
	h.restartAt, h.rateOnly = time.Time{}, false
	h.fps, h.bitrate = 60, target
	h.proc.fps, h.proc.rate = 40, 40
	check("more frames than the encoder's", 0, false)
	h.proc.fps, h.proc.rate, h.proc.bitrate = 60, 60, target/2
	check("twice the encoder's bitrate", 0, false)
	h.proc.bitrate = target
	h.proc.kf.connected.Store(false)
	check("as started, without commands", 60, true)
	h.bitrate = target * 7 / 10
	check("0.7 of the bitrate without commands", 0, false)
	h.proc.kf.connected.Store(true)
	h.rateOff = true
	check("switched off", 0, false)
	h.rateOff = false
	// An encoder that was started without the filter (its chain is not
	// known to take it) is never commanded.
	h.proc.rateOK = false
	check("an encoder without the filter", 0, false)
	h.proc.rateOK = true
	// Filters that refuse the command after all: the chain is off the
	// list, and its encoders get restarts.
	chain := h.rateChainOf("test", false)
	defer func() {
		rateProbeMu.Lock()
		delete(rateProbes, chain)
		rateProbeMu.Unlock()
	}()
	h.proc.kf.rateBroken.Store(true)
	check("refused", 0, false)
	if ok, known := rateProbed(chain); ok || !known {
		t.Errorf("after a refused frame rate the chain is known %v to work %v", known, ok)
	}
}

// What a test run's counts say.
func TestRateProbeVerdict(t *testing.T) {
	for _, c := range []struct {
		low, all int
		ok       bool
	}{
		{10, 60, true}, {11, 30, true}, {10, 15, true},
		{0, 0, false},   // nothing came out
		{60, 60, false}, // nothing was dropped
		{28, 30, false},
		{8, 9, false}, // a capture too slow to tell
	} {
		if err := rateProbeVerdict(c.low, c.all); (err == nil) != c.ok {
			t.Errorf("%d frames at %d fps and %d with every frame: %v, want ok %v", c.low, rateProbeFPS, c.all, err, c.ok)
		}
	}
}

// The test's rate and span for a capture's rate: the filter passes half
// the capture's frames at most, and as many frames are counted at every
// rate, so that the verdict's counts mean the same.
func TestRateProbePlan(t *testing.T) {
	for _, c := range []struct {
		fps  int
		rate float64
		span time.Duration
	}{
		{60, 10, time.Second}, {30, 10, time.Second}, {20, 10, time.Second},
		{15, 7.5, 4 * time.Second / 3}, {12, 6, 5 * time.Second / 3},
		{10, 5, 2 * time.Second}, // where a PC that cannot keep up stays
		{5, 2.5, 4 * time.Second}, {1, 1, 10 * time.Second},
	} {
		rate, span := rateProbePlan(c.fps)
		if rate != c.rate || (span-c.span).Abs() > time.Millisecond {
			t.Errorf("a capture at %d fps: the filter at %v fps for %v, want %v for %v", c.fps, rate, span, c.rate, c.span)
		}
		// What comes out where the filter works and the capture keeps up
		// passes, and what comes out where the filter drops nothing does
		// not.
		low, all := int(rate*span.Seconds()+0.5), int(float64(c.fps)*span.Seconds()+0.5)
		if c.fps >= 2 {
			if err := rateProbeVerdict(low, all); err != nil {
				t.Errorf("a capture at %d fps, %d frames with the filter and %d without: %v", c.fps, low, all, err)
			}
		}
		if err := rateProbeVerdict(all, all); err == nil {
			t.Errorf("a capture at %d fps, %d frames with the filter and without: passed", c.fps, all)
		}
	}
}

// pathLink is a link for the path's control to run against: it carries
// capacity bits a second, and what is sent beyond that queues.
type pathLink struct {
	capacity float64
	backlog  float64 // bits queued
	sent     int64   // bytes, in total
	acked    int64
}

// send puts dt of video at bitrate on the link and returns its queue.
func (l *pathLink) send(bitrate float64, dt time.Duration) time.Duration {
	in := bitrate * dt.Seconds()
	l.sent += int64(in / 8)
	out := min(l.backlog+in, l.capacity*dt.Seconds())
	l.backlog += in - out
	l.acked += int64(out / 8)
	return time.Duration(l.backlog / l.capacity * float64(time.Second))
}

// The path's control against a link narrower than the bitrate: frames are
// held back as soon as a queue shows, the bitrate comes down to what the
// link carries within seconds and stays close below it, and the queue
// stays short. When the link has room again, the bitrate climbs back.
func TestPathControl(t *testing.T) {
	const target = 3_300_000
	link := &pathLink{capacity: 20e6}
	var c pathControl
	now := time.Unix(1000, 0)
	bitrate := int64(target)
	var ceil int64
	var worst time.Duration
	downs := 0
	// run steps the control for d and returns the mean bitrate sent over
	// it.
	run := func(d time.Duration) float64 {
		var tail float64
		ticks := float64(d / adaptTick)
		for end := now.Add(d); now.Before(end); now = now.Add(adaptTick) {
			// What the encoder sends: the bitrate, less while frames are
			// held back.
			send := float64(bitrate)
			switch c.level {
			case pathDrip:
				send *= pathDrain
			case pathPause:
				send *= float64(minAdaptFPS) / 60
			}
			q := link.send(send, adaptTick)
			worst = max(worst, q)
			c.sample(now, link.sent, link.acked)
			next, down := c.step(pathInput{now: now, queue: q, srtt: 40*time.Millisecond + q, period: time.Second / 60,
				bitrate: bitrate, least: target / 4, most: target, ceil: ceil, tick: adaptTick})
			if down {
				downs++
				ceil = bitrate
			}
			bitrate = next
			tail += send / ticks
		}
		return tail
	}
	if sent := run(10 * time.Second); bitrate != target || downs != 0 || sent < 0.99*target {
		t.Fatalf("on a link with room: bitrate %d, %d decreases, %.0f bit/s sent", bitrate, downs, sent)
	}
	// The link narrows to 2.5 Mbit/s.
	link.capacity, worst = 2.5e6, 0
	run(5 * time.Second)
	t.Logf("5 s after the link narrowed to 2.5 Mbit/s: bitrate %.2f Mbit/s after %d decreases, longest queue %v", float64(bitrate)/1e6, downs, worst)
	if bitrate > 2_750_000 || bitrate < 1_700_000 || downs == 0 || downs > 3 {
		t.Errorf("bitrate %d after %d decreases, want about the link's 2.5 Mbit/s in a step or two", bitrate, downs)
	}
	if worst > 250*time.Millisecond {
		t.Errorf("the queue reached %v", worst)
	}
	worst, downs = 0, 0
	sent := run(60 * time.Second)
	t.Logf("a minute later: bitrate %.2f Mbit/s, %.2f sent, %d more decreases, longest queue %v", float64(bitrate)/1e6, sent/1e6, downs, worst)
	if sent < 0.75*link.capacity || sent > link.capacity*1.01 {
		t.Errorf("%.0f bit/s sent over a link of %.0f", sent, link.capacity)
	}
	if downs > 6 || worst > 150*time.Millisecond {
		t.Errorf("%d decreases in a minute at the link's rate, queue up to %v", downs, worst)
	}
	// The link has room again.
	link.capacity = 20e6
	run(30 * time.Second)
	if bitrate != target {
		t.Errorf("30 s after the link had room again: bitrate %d, want the target", bitrate)
	}
}

// A key frame's own queue holds frames back but does not lower the
// bitrate, and neither does jitter.
func TestPathControlKeyFrame(t *testing.T) {
	var c pathControl
	now := time.Unix(1000, 0)
	const bitrate = 2_000_000
	sent := int64(0)
	step := func(queue time.Duration, keyUntil time.Time) (int64, bool) {
		now = now.Add(adaptTick)
		sent += bitrate / 8 / 10
		c.sample(now, sent, sent)
		return c.step(pathInput{now: now, queue: queue, srtt: 40 * time.Millisecond, period: time.Second / 60,
			bitrate: bitrate, least: bitrate / 4, most: bitrate, keyUntil: keyUntil, tick: adaptTick})
	}
	for range 20 {
		step(0, time.Time{})
	}
	// A key frame every two seconds, each a queue of 200 ms that drains
	// in 400 ms, for a minute.
	for i := range 600 {
		q, key := time.Duration(0), time.Time{}
		if k := i % 20; k < 4 {
			q, key = time.Duration(200-50*k)*time.Millisecond, now.Add(time.Second)
		}
		if next, down := step(q, key); down || next != bitrate {
			t.Fatalf("a key frame's queue moved the bitrate to %d (down %v)", next, down)
		}
		// Held back as far as may be until the queue is down to 40 ms.
		if (q > 40*time.Millisecond) != (c.level == pathPause) {
			t.Fatalf("with a queue of %v frames are held back to level %d", q, c.level)
		}
	}
	// A queue of 30 ms that comes and goes (jitter) holds nothing back.
	for i := range 300 {
		if next, down := step(time.Duration(i%4)*10*time.Millisecond, time.Time{}); down || next != bitrate || c.level != pathFlow {
			t.Fatalf("jitter: bitrate %d (down %v), level %d", next, down, c.level)
		}
	}
	// The floor of the round trip follows a path that becomes longer.
	var p pathControl
	t0 := time.Unix(2000, 0)
	if q := p.queue(t0, 40*time.Millisecond, 0); q != 0 {
		t.Errorf("first queue %v", q)
	}
	if q := p.queue(t0.Add(time.Second), 100*time.Millisecond, 5*time.Millisecond); q != 65*time.Millisecond {
		t.Errorf("queue %v with the round trip 60 ms over its floor and 5 ms of waiting", q)
	}
	if q := p.queue(t0.Add(pathFloorSpan+5*time.Second), 100*time.Millisecond, 0); q != 0 {
		t.Errorf("queue %v on a path whose round trip has been 100 ms for longer than the floor looks back", q)
	}
}
