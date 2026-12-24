package desktop

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// stallSession is a session that has shown a picture with good, on a
// capture that has a fallback (as Windows' Desktop Duplication has GDI).
func stallSession(t *testing.T, good encConfig) (h *hostSession, primaryFailed *int) {
	t.Helper()
	primaryFailed = new(int)
	h = &hostSession{ctx: context.Background(), enc: good.enc, fps: good.fps, bitrate: good.bitrate, opts: Options{FPS: good.fps, Scale: 1}, delivered: true}
	h.spec = captureSpec{
		width: 1920, height: 1080, backend: "ddagrab",
		displays: []DisplayInfo{{Width: 1920, Height: 1080}},
		fallback: func() (captureSpec, error) {
			return captureSpec{width: 1920, height: 1080, backend: "gdigrab", warning: "capturing with GDI"}, nil
		},
		primaryFailed: func() { *primaryFailed++ },
	}
	h.good = &good
	return h, primaryFailed
}

func stalledExit(gen int, cfg encConfig) encExit {
	return encExit{gen: gen, stalled: true, after: restartFrameTimeout, cfg: cfg, gpu: cfg.gpu, kf: cfg.kf,
		err: errors.New("ffmpeg delivered no video within 8s of starting (capture or encoder stalled)")}
}

// An encoder that hangs after the session has shown a picture does not end
// the session: it goes back to the last settings that delivered, then
// tries the CPU path, the capture's fallback, no key frames on demand and
// the pointer in the video, one at a time, then the same once more, and
// only then ends, naming all of it.
func TestStallLadder(t *testing.T) {
	x264 := lookupEncoder("libx264")
	good := encConfig{enc: x264, fps: 30, bitrate: 15_000_000, backend: "ddagrab"}
	h, primaryFailed := stallSession(t, good)

	// The pipeline was given a lower rate (fitRate), and that encoder hung.
	bad := good
	bad.fps, bad.bitrate = 20, 10_000_000
	h.fps, h.bitrate = bad.fps, bad.bitrate
	if err := h.onEncoderExit(stalledExit(2, bad)); err != nil {
		t.Fatalf("session ended: %v", err)
	}
	if h.fps != 30 || h.bitrate != 15_000_000 || !h.noOverlap || h.restartAt.IsZero() {
		t.Fatalf("not back to the last good settings: fps %d bitrate %d noOverlap %v restart %v", h.fps, h.bitrate, h.noOverlap, h.restartAt)
	}
	if !strings.Contains(h.stallWarn, "the last settings that worked (libx264, ddagrab, 30 fps") {
		t.Fatalf("warning %q", h.stallWarn)
	}

	// The same settings hang now too: one step at a time, each once.
	cur := good
	cur.gpu, cur.kf, cur.noCursor = true, true, true
	steps := []struct {
		what  string
		check func() bool
	}{
		{"the CPU path instead of the GPU chain", func() bool { return h.noGPU && h.gpuSuspect }},
		{"gdigrab capture instead of ddagrab", func() bool { return h.altCapture && h.captureSuspect }},
		{"the encoder without key frames on demand", func() bool { return h.kfOff }},
		{"the pointer drawn into the video", func() bool { return h.cursorBroken }},
	}
	h.good = &cur // what the session ran with when it last delivered
	for i, s := range steps {
		h.restartAt = time.Time{}
		if err := h.onEncoderExit(stalledExit(3+i, cur)); err != nil {
			t.Fatalf("step %d: session ended: %v", i, err)
		}
		if !s.check() || h.restartAt.IsZero() || h.tried[len(h.tried)-1] != s.what {
			t.Fatalf("step %d: tried %q, want %q", i, h.tried, s.what)
		}
		// The next encoder runs as the step says, and hangs as well.
		switch i {
		case 0:
			cur.gpu = false
		case 1:
			cur.altCapture, cur.backend = true, "gdigrab"
		case 2:
			cur.kf = false
		case 3:
			cur.noCursor = false
		}
		h.good = &cur
	}
	// The fallback capture: the spec's, with the monitor list kept.
	if alt := h.altSpec(h.spec); alt.backend != "gdigrab" || len(alt.displays) != 1 {
		t.Fatalf("fallback capture %+v", alt)
	}
	// Nothing left but the same once more...
	h.restartAt = time.Time{}
	if err := h.onEncoderExit(stalledExit(10, cur)); err != nil || h.paused == "" || h.restartAt.IsZero() {
		t.Fatalf("no last retry: err %v paused %q", err, h.paused)
	}
	// ...and then the session ends, saying what was tried.
	err := h.onEncoderExit(stalledExit(11, cur))
	if err == nil {
		t.Fatal("the session goes on with nothing left to try")
	}
	msg := err.Error()
	for _, want := range []string{"screen capture/encoding failed: ffmpeg delivered no video within 8s", "the last settings that worked",
		"the CPU path instead of the GPU chain", "gdigrab capture instead of ddagrab", "the encoder without key frames on demand", "the pointer drawn into the video"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the message does not say %q: %s", want, msg)
		}
	}
	if *primaryFailed != 0 {
		t.Errorf("the first-choice capture was condemned without the fallback working")
	}
}

// Desktop Duplication that hangs as the session's first capture (nothing
// shown yet, no settings to go back to) moves the session to GDI, and once
// GDI delivers, later sessions start with it.
func TestStallFirstEncoderFallsBackToGDI(t *testing.T) {
	x264 := lookupEncoder("libx264")
	h, primaryFailed := stallSession(t, encConfig{})
	h.good, h.delivered = nil, false
	cfg := encConfig{enc: x264, fps: 30, bitrate: 15_000_000, backend: "ddagrab"}
	e := stalledExit(1, cfg)
	e.after = firstFrameTimeout
	if err := h.onEncoderExit(e); err != nil {
		t.Fatalf("session ended: %v", err)
	}
	if !h.altCapture || h.tried[0] != "gdigrab capture instead of ddagrab" {
		t.Fatalf("tried %q", h.tried)
	}
	// The GDI encoder delivers.
	cfg.altCapture, cfg.backend = true, "gdigrab"
	h.proc = &encProc{gen: 2, cfg: cfg}
	h.noteGood()
	if *primaryFailed != 1 || h.good == nil || !h.good.altCapture {
		t.Fatalf("after GDI delivered: primaryFailed %d, good %+v", *primaryFailed, h.good)
	}
	h.proc = &encProc{gen: 3, cfg: cfg}
	h.noteGood()
	if *primaryFailed != 1 {
		t.Fatalf("primaryFailed called %d times", *primaryFailed)
	}
}

// A replacement that hangs while the running encoder streams leaves the
// running one alone; the next start stops it first. One whose running
// encoder ended meanwhile was all the session had, and goes through the
// steps for an encoder that delivers nothing.
func TestReplacementStall(t *testing.T) {
	x264 := lookupEncoder("libx264")
	good := encConfig{enc: x264, fps: 30, bitrate: 15_000_000, backend: "ddagrab"}
	h, _ := stallSession(t, good)
	old := &encProc{gen: 1, cfg: good, good: true}
	h.proc, h.gen = old, 1
	h.next = &encProc{gen: 2}
	if err := h.onNextExit(stalledExit(2, good)); err != nil {
		t.Fatal(err)
	}
	if h.proc != old || h.next != nil || !h.noOverlap || h.restartAt.IsZero() {
		t.Fatalf("after the replacement hung: proc %v next %v noOverlap %v restart %v", h.proc, h.next, h.noOverlap, h.restartAt)
	}
	if len(h.tried) != 1 || !strings.Contains(h.tried[0], "stopped first") || !strings.Contains(h.stallWarn, "within 8s") {
		t.Fatalf("tried %q, warning %q", h.tried, h.stallWarn)
	}

	h, _ = stallSession(t, good)
	h.next = &encProc{gen: 2}
	bad := good
	bad.fps = 20
	if err := h.onNextExit(stalledExit(2, bad)); err != nil {
		t.Fatal(err)
	}
	if h.fps != 30 || !strings.Contains(h.tried[len(h.tried)-1], "the last settings that worked") {
		t.Fatalf("with no running encoder: fps %d, tried %q", h.fps, h.tried)
	}
}

// While a replacement is slow to deliver, a viewer that waits for a key
// frame gets one from the running encoder, where it can be forced.
func TestKeyWhileReplacing(t *testing.T) {
	k, err := newKeyForcer()
	if err != nil {
		t.Fatal(err)
	}
	defer k.close()
	k.connected.Store(true)
	now := time.Now()
	h := &hostSession{ctx: context.Background(), enc: lookupEncoder("libx264"), fps: 30, gen: 1, helloGen: 1}
	h.proc = &encProc{gen: 1, kf: k}
	h.next = &encProc{gen: 2, started: now.Add(-nextKeyWait / 2)}
	h.requestKeyframe(now)
	if h.forcedKeys != 0 {
		t.Fatal("asked the running encoder although the replacement has only just started")
	}
	h.next.started = now.Add(-2 * nextKeyWait)
	h.requestKeyframe(now)
	h.requestKeyframe(now)
	if h.forcedKeys != 1 || h.forceAsked.IsZero() || !h.restartAt.IsZero() {
		t.Fatalf("forced %d, asked %v, restart %v", h.forcedKeys, h.forceAsked, h.restartAt)
	}
}

func TestCaptureName(t *testing.T) {
	for _, c := range []struct {
		spec captureSpec
		want string
	}{
		{captureSpec{backend: "gdigrab"}, "gdigrab"},
		{captureSpec{input: []string{"-f", "x11grab", "-i", ":0"}}, "x11grab"},
		{captureSpec{input: []string{"-use_wallclock_as_timestamps", "1", "-f", "lavfi", "-i", "ddagrab=output_idx=0:framerate=30"}}, "ddagrab"},
		{captureSpec{}, ""},
	} {
		if got := captureName(c.spec); got != c.want {
			t.Errorf("captureName(%v) = %q, want %q", c.spec.input, got, c.want)
		}
	}
}

// A GPU encoder that is fed frames by an attached capture (the Windows
// service's console-session helper) and delivers nothing has hung itself:
// the session moves on to an encoder on another API, here libx264, rather
// than a sibling on the same GPU API, and does not take the capture for
// the culprit. Fed nothing, it is the capture's turn as before (laptop
// service, 2026-11-29: hevc_qsv in session 0 took four 15 s tries without
// ever leaving QSV or naming a reason).
func TestStallFedEncoderFallsBack(t *testing.T) {
	ffmpeg, _ := countingFFmpeg(t, t.TempDir(), []string{"hevc_qsv", "h264_qsv", "libx264"}, []string{"hevc_qsv", "h264_qsv", "libx264"})
	qsv := lookupEncoder("hevc_qsv")
	newSession := func() *hostSession {
		h := &hostSession{ctx: context.Background(), ffmpeg: ffmpeg, enc: qsv, fps: 60, bitrate: 20_000_000, opts: Options{FPS: 60, Scale: 1}}
		h.spec = captureSpec{width: 1920, height: 1080, backend: "console-session helper (GDI)", displays: []DisplayInfo{{Width: 1920, Height: 1080}},
			attach: func(int, bool, *keyForcer) (*os.File, func(), func() (int64, error), error) {
				return nil, nil, nil, errors.New("unused")
			}}
		return h
	}
	cfg := encConfig{enc: qsv, fps: 60, bitrate: 20_000_000, kf: true, backend: "console-session helper (GDI)"}
	exit := func(fed int64) encExit {
		return encExit{gen: 1, stalled: true, after: firstFrameTimeout, cfg: cfg, kf: true, fed: fed,
			err: errors.New("ffmpeg delivered no video within 15s of starting")}
	}

	h := newSession()
	if err := h.onEncoderExit(exit(120)); err != nil {
		t.Fatalf("session ended: %v", err)
	}
	if h.enc.name != "libx264" || h.restartAt.IsZero() {
		t.Fatalf("fed and stalled: next encoder %s (restart %v), want libx264", h.enc.name, h.restartAt)
	}
	if h.kfOff {
		t.Fatal("key frames on demand were given up first; the encoder was the culprit")
	}

	h = newSession()
	if err := h.onEncoderExit(exit(0)); err != nil {
		t.Fatalf("session ended: %v", err)
	}
	if h.enc.name != "hevc_qsv" || !h.kfOff {
		t.Fatalf("fed nothing: encoder %s kfOff %v, want the capture's ladder (key frames off first)", h.enc.name, h.kfOff)
	}
}

func TestAPISiblings(t *testing.T) {
	got := strings.Join(apiSiblings("hevc_qsv"), ",")
	if !strings.Contains(got, "h264_qsv") || !strings.Contains(got, "av1_qsv") || strings.Contains(got, "hevc_qsv") || strings.Contains(got, "nvenc") {
		t.Fatalf("siblings of hevc_qsv: %s", got)
	}
	if s := apiSiblings("libx264"); len(s) != 0 {
		t.Fatalf("siblings of libx264: %v", s)
	}
}

// The stats count restarts by cause, without the numbers.
func TestRestartCause(t *testing.T) {
	for why, want := range map[string]string{
		"probing the frame rate or bitrate back up: 60 fps, 37.0 Mbit/s": "probing the frame rate or bitrate back up",
		"repeated congestion (3 in 30 s)":                                "repeated congestion",
		"the encoder exited":                                             "the encoder exited",
		"":                                                               "",
	} {
		if got := restartCause(why); got != want {
			t.Errorf("restartCause(%q) = %q, want %q", why, got, want)
		}
	}
}

// forcedSession is a session whose running encoder took a forced key frame
// request at asked.
func forcedSession(t *testing.T, asked time.Time) (*hostSession, *keyForcer) {
	t.Helper()
	k, err := newKeyForcer()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(k.close)
	k.connected.Store(true)
	h := &hostSession{ctx: context.Background(), enc: lookupEncoder("h264_qsv"), ffmpeg: "test-ffmpeg-" + t.Name(), fps: 60, bitrate: 8e6, gen: 1, helloGen: 1, kfOK: true}
	h.proc = &encProc{gen: 1, kf: k, bitrate: 8e6, fps: 60, rate: 60}
	h.requestKeyframe(asked)
	if h.forcedKeys != 1 {
		t.Fatalf("forced %d key frames", h.forcedKeys)
	}
	return h, k
}

// A forced key frame that is late because the encoder is behind (the
// filter took the command, but few frames have come out since) is not
// taken for an encoder that ignores forced key frames: that switched the
// session to a restart for every key frame, each restart put the viewer
// behind again, and the session restarted every two seconds (seen with
// Quick Sync behind Desktop Duplication).
func TestForcedKeyLateBehind(t *testing.T) {
	asked := time.Now()
	h, k := forcedSession(t, asked)
	k.appliedSeq.Store(h.forceSeq)
	k.appliedAt.Store(asked.Add(20 * time.Millisecond).UnixNano())
	h.encOut += 3
	h.checkForced(asked.Add(700 * time.Millisecond))
	if h.kfOff || k.broken.Load() || !h.restartAt.IsZero() {
		t.Fatalf("after 3 frames: kfOff %v, broken %v, restart %v", h.kfOff, k.broken.Load(), h.restartAt)
	}
	h.checkForced(asked.Add(keyForceStall + 100*time.Millisecond))
	if h.kfOff || k.broken.Load() {
		t.Errorf("a slow encoder lost key frames on demand: kfOff %v, broken %v", h.kfOff, k.broken.Load())
	}
	if h.restartAt.IsZero() {
		t.Error("no restart for the late key frame")
	}
	if _, refused := kfRefused.Load(kfRefusedKey(h.ffmpeg, h.enc.name)); refused {
		t.Error("recorded as ignoring forced key frames")
	}
}

// served has the session's first forced key frame come out, as a real one
// does: the filter took the command, the key frame was read, and frames
// went on coming for a while.
func served(h *hostSession, k *keyForcer, asked time.Time) {
	k.appliedSeq.Store(h.forceSeq)
	k.appliedAt.Store(asked.Add(20 * time.Millisecond).UnixNano())
	h.checkForced(asked.Add(30 * time.Millisecond)) // sees the command applied
	h.forceAsked, h.lastKey = time.Time{}, asked.Add(60*time.Millisecond)
	h.encOut += 500
}

// A key frame asked of the running encoder while a replacement starts is
// judged by the frames coded after that request, not by those since an
// earlier forced key frame of the session. On a PC whose encoder was
// behind (Quick Sync at 10 frames a second behind Desktop Duplication,
// with a second encoder starting beside it) the old count was past the
// limit at once: half a second after the command the encoder was recorded
// as ignoring forced key frames, and that session and every later one of
// the host restarted its encoder for each key frame.
func TestForcedKeyWhileReplacingLateBehind(t *testing.T) {
	first := time.Now()
	h, k := forcedSession(t, first)
	defer kfRefused.Delete(kfRefusedKey(h.ffmpeg, h.enc.name))
	served(h, k, first)

	asked := first.Add(20 * time.Second)
	h.next = &encProc{gen: 2, started: asked.Add(-2 * nextKeyWait)}
	h.requestKeyframe(asked)
	if h.forcedKeys != 2 || h.forceAsked != asked {
		t.Fatalf("forced %d key frames, asked at %v, want the running encoder asked", h.forcedKeys, h.forceAsked)
	}
	k.appliedSeq.Store(h.forceSeq)
	k.appliedAt.Store(asked.Add(20 * time.Millisecond).UnixNano())
	h.encOut += 3
	h.checkForced(asked.Add(700 * time.Millisecond))
	if h.kfOff || k.broken.Load() {
		t.Fatalf("3 frames after the command: kfOff %v, broken %v", h.kfOff, k.broken.Load())
	}
	if _, refused := kfRefused.Load(kfRefusedKey(h.ffmpeg, h.enc.name)); refused {
		t.Fatal("an encoder that was behind is recorded as ignoring forced key frames")
	}
	// The frames count from when the filter took this command: one that
	// does code that many past it without the key frame is still found.
	h.encOut += kfIgnoredFrames(h.fps)
	h.checkForced(asked.Add(900 * time.Millisecond))
	if !h.kfOff || !k.broken.Load() {
		t.Errorf("%d frames after the command: kfOff %v, broken %v", 3+kfIgnoredFrames(h.fps), h.kfOff, k.broken.Load())
	}
}

// The same for a key frame that comes with a change of region.
func TestForcedKeyWithRegionLateBehind(t *testing.T) {
	first := time.Now()
	h, k := forcedSession(t, first)
	defer kfRefused.Delete(kfRefusedKey(h.ffmpeg, h.enc.name))
	served(h, k, first)

	asked := first.Add(20 * time.Second)
	h.proc.roiCmd = true
	h.roiTarget = Region{X: 0, Y: 0, W: 640, H: 360}
	if !h.roiCommand(asked) {
		t.Fatal("the region did not go by command")
	}
	k.appliedSeq.Store(h.forceSeq)
	k.appliedAt.Store(asked.Add(20 * time.Millisecond).UnixNano())
	h.encOut += 3
	h.checkForced(asked.Add(700 * time.Millisecond))
	if h.kfOff || k.broken.Load() {
		t.Fatalf("3 frames after the command: kfOff %v, broken %v", h.kfOff, k.broken.Load())
	}
	if _, refused := kfRefused.Load(kfRefusedKey(h.ffmpeg, h.enc.name)); refused {
		t.Fatal("an encoder that was behind is recorded as ignoring forced key frames")
	}
}

// One that codes frame after frame past the command without the key
// frame ignores forced key frames.
func TestForcedKeyIgnored(t *testing.T) {
	asked := time.Now()
	h, k := forcedSession(t, asked)
	defer kfRefused.Delete(kfRefusedKey(h.ffmpeg, h.enc.name))
	k.appliedSeq.Store(h.forceSeq)
	k.appliedAt.Store(asked.Add(20 * time.Millisecond).UnixNano())
	h.checkForced(asked.Add(30 * time.Millisecond)) // sees the command applied
	h.encOut += kfIgnoredFrames(h.fps)
	h.checkForced(asked.Add(700 * time.Millisecond))
	if !h.kfOff || !k.broken.Load() {
		t.Fatalf("kfOff %v, broken %v", h.kfOff, k.broken.Load())
	}
	if _, refused := kfRefused.Load(kfRefusedKey(h.ffmpeg, h.enc.name)); !refused {
		t.Error("not recorded as ignoring forced key frames")
	}
}

// One that ignores a forced key frame with the frame rate's filter in its
// chain takes that filter off the chain, not key frames on demand off the
// encoder: the next encoder runs as before there was the filter.
func TestForcedKeyIgnoredWithRate(t *testing.T) {
	asked := time.Now()
	h, k := forcedSession(t, asked)
	k.withRate = true
	h.proc.cfg.backend, h.proc.gpu = "ddagrab", true
	chain := h.rateChainOf("ddagrab", true)
	rateProbeSet(chain, nil, "")
	defer func() {
		rateProbeMu.Lock()
		delete(rateProbes, chain)
		rateProbeMu.Unlock()
		kfRefused.Delete(kfRefusedKey(h.ffmpeg, h.enc.name))
	}()
	k.appliedSeq.Store(h.forceSeq)
	k.appliedAt.Store(asked.Add(20 * time.Millisecond).UnixNano())
	h.checkForced(asked.Add(30 * time.Millisecond))
	h.encOut += kfIgnoredFrames(h.fps)
	h.checkForced(asked.Add(700 * time.Millisecond))
	if h.kfOff || !k.broken.Load() {
		t.Fatalf("kfOff %v, broken %v", h.kfOff, k.broken.Load())
	}
	if _, refused := kfRefused.Load(kfRefusedKey(h.ffmpeg, h.enc.name)); refused {
		t.Error("the encoder was recorded as ignoring forced key frames")
	}
	if ok, known := rateProbed(chain); ok || !known {
		t.Errorf("the chain still takes the frame rate's filter: ok %v, known %v", ok, known)
	}
	if h.restartAt.IsZero() {
		t.Error("no restart for the key frame")
	}
}

// One whose filter never takes the command while frames come out has lost
// its socket: key frames come from restarts for the rest of the session.
func TestForcedKeySocketGone(t *testing.T) {
	asked := time.Now()
	h, k := forcedSession(t, asked)
	h.encOut += 100
	h.checkForced(asked.Add(keyForceStall + 100*time.Millisecond))
	if !h.kfOff || !k.broken.Load() {
		t.Fatalf("kfOff %v, broken %v", h.kfOff, k.broken.Load())
	}
	if _, refused := kfRefused.Load(kfRefusedKey(h.ffmpeg, h.enc.name)); refused {
		t.Error("recorded as ignoring forced key frames")
	}
}

// A viewer that asks for a key frame right after each restart's key frame
// (it asks on every hello for the same stream, which a restarted encoder
// sends just ahead of its first key frame) is served twice, not a third
// time in a row: with an encoder that cannot force key frames, each
// request restarted it, and the session restarted every keyRestartGap.
// A request that comes later is served again.
func TestKeyRequestEchoes(t *testing.T) {
	h := &hostSession{ctx: context.Background(), enc: lookupEncoder("hevc_qsv"), fps: 60, bitrate: 8e6, gen: 2, helloGen: 2}
	h.proc = &encProc{gen: 2, bitrate: 8e6, fps: 60, rate: 60}
	h.acks.srtt = 30 * time.Millisecond
	h.lastWhy = keyRestartWhy
	for i := 1; i <= 3; i++ {
		h.restartAt, h.lastKeyRestart = time.Time{}, time.Time{}
		h.lastKey = time.Now().Add(-50 * time.Millisecond)
		h.onControl(Control{Type: ctlKeyframe})
		if served := !h.restartAt.IsZero(); served != (i < 3) {
			t.Errorf("request %d right after a restart's key frame: served %v", i, served)
		}
	}
	h.lastKey = time.Now().Add(-2 * time.Second)
	h.onControl(Control{Type: ctlKeyframe})
	if h.restartAt.IsZero() || h.keyEchoes != 0 {
		t.Fatalf("a later request: restart %v, in a row %d", h.restartAt, h.keyEchoes)
	}
	// After a key frame of the encoder's own, a request is served.
	h.restartAt, h.lastKeyRestart, h.lastWhy = time.Time{}, time.Time{}, "the session starts"
	h.lastKey = time.Now().Add(-50 * time.Millisecond)
	for i := 0; i < 3; i++ {
		h.onControl(Control{Type: ctlKeyframe})
	}
	if h.restartAt.IsZero() {
		t.Fatal("a request after another key frame was not served")
	}
}

// A capture taken while a better one could not be had (the Windows
// service's helper capture during the secure desktop) restarts the session
// once its better says so, at most every betterCheckEvery, and not while
// the session runs on a fallback after the first choice failed.
func TestCheckBetter(t *testing.T) {
	now := time.Now()
	asked, avail := 0, false
	h := &hostSession{ctx: context.Background(), enc: lookupEncoder("libx264"), fps: 30, gen: 1, helloGen: 1}
	h.spec = captureSpec{width: 1920, height: 1080, backend: "console-session helper (GDI)",
		better: func() bool { asked++; return avail }}
	h.checkBetter(now)
	if asked != 1 || !h.restartAt.IsZero() {
		t.Fatalf("asked %d, restart %v", asked, h.restartAt)
	}
	avail = true
	h.checkBetter(now.Add(betterCheckEvery / 2))
	if asked != 1 {
		t.Fatalf("asked again after %v", betterCheckEvery/2)
	}
	h.checkBetter(now.Add(betterCheckEvery))
	if asked != 2 || h.restartAt.IsZero() {
		t.Fatalf("asked %d, restart %v once a better capture is available", asked, h.restartAt)
	}
	h.restartAt, h.altCapture = time.Time{}, true
	h.checkBetter(now.Add(3 * betterCheckEvery))
	if asked != 2 || !h.restartAt.IsZero() {
		t.Fatal("asked while on the fallback capture")
	}
}
