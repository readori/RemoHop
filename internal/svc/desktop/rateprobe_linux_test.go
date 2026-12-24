package desktop

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// A session finds out by itself whether its encoder's chain takes frame
// rates in place: here, x11grab and libx264, it does, and the encoder that
// starts next runs with the filter.
func TestRateProbeXvfb(t *testing.T) {
	const w, h = 640, 360
	x := startXvfb(t, w, h)
	animate(t, x, w, h)
	res := rateProbeSession(t, Options{FPS: 30, Codec: codecH264}, nil)
	if !res.ok {
		t.Errorf("the frame rate in place does not work with %s: %v", res.chain, res.why)
	}
	if res.chain.encoder != res.hello.Encoder || res.chain.gpu {
		t.Errorf("tested %+v for a session of %s", res.chain, res.hello.Encoder)
	}
}

// A session that runs at 10 frames a second, the least a session goes
// to and where a PC that cannot keep up stays, still finds out whether its
// chain takes frame rates in place. The test used to set the filter to 10
// frames a second whatever the capture's rate: at a capture of 10 it could
// tell nothing ("too few to tell whether any were dropped"), ran again
// every two minutes beside a session that was short of the PC's time
// already, and every change of rate stayed a restart of the encoder.
func TestRateProbeLowRateXvfb(t *testing.T) {
	const w, h = 640, 360
	x := startXvfb(t, w, h)
	animate(t, x, w, h)
	res := rateProbeSession(t, Options{FPS: 10, Codec: codecH264}, nil)
	if !res.ok {
		t.Errorf("the frame rate in place is not found to work at 10 fps with %s: %v", res.chain, res.why)
	}
}

// Where the test of the chain fails, the session stays as it was before
// there was a frame rate in place: no filter, key frames on demand from
// the running encoder (rateProbeSession checks both), and nothing is
// tested again.
func TestRateProbeFailsXvfb(t *testing.T) {
	const w, h = 640, 360
	x := startXvfb(t, w, h)
	animate(t, x, w, h)
	// A test that cannot pass: it wants more frames dropped than there are.
	old := rateProbeJudge
	rateProbeJudge = func(low, all int) error { return errors.New("test: the filter dropped nothing") }
	defer func() { rateProbeJudge = old }()
	res := rateProbeSession(t, Options{FPS: 30, Codec: codecH264}, nil)
	if res.ok || res.after.RateInPlace || res.after.RateChanges != 0 {
		t.Errorf("after a failed test: chain works %v, host %+v", res.ok, res.after)
	}
}

// An ffmpeg whose frame rate filter refuses its command (a wrapper that
// renames the filter, so that the command for it reaches nothing): the
// session's test of its chain fails on the command, the result is logged
// once and kept for that ffmpeg and chain, and the session stays as it was
// before there was a frame rate in place: the next encoder has no filter,
// key frames on demand come from the running encoder (rateProbeSession
// checks both), and nothing changes in place.
func TestRateProbeCommandRefusedXvfb(t *testing.T) {
	real, err := ffmpegPath()
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !canForceKeys(t) {
		t.Skip("this ffmpeg takes no filter commands (no zmq filter)")
	}
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\nfor a; do shift\n" +
		"case \"$a\" in *" + rateFilterName + "*) a=$(printf '%s\\n' \"$a\" | sed 's/" + rateFilterName + "/shuffleframes@remohop_elsewhere/g');; esac\n" +
		"set -- \"$@\" \"$a\"; done\n" +
		"exec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REMOHOP_FFMPEG", wrapper)
	logs := countLogs(t, "desktop: no frame rate in place with this encoder's filter chain")

	const w, h = 640, 360
	x := startXvfb(t, w, h)
	animate(t, x, w, h)
	res := rateProbeSession(t, Options{FPS: 30, Codec: codecH264}, nil)
	if res.ok || res.why == nil || !strings.Contains(res.why.Error(), "refused") {
		t.Errorf("the test of the chain: works %v (%v), want a refused command", res.ok, res.why)
	}
	if res.after.RateInPlace || res.after.RateChanges != 0 {
		t.Errorf("after a failed test the encoder takes frame rates in place: host %+v", res.after)
	}
	if res.chain.ffmpeg != wrapper {
		t.Errorf("tested the chain of %q, want the wrapper's", res.chain.ffmpeg)
	}
	if ok, known := rateProbed(res.chain); ok || !known {
		t.Errorf("the failed test is not kept: works %v, known %v", ok, known)
	}
	if rateProbeBegin(res.chain) {
		t.Error("the chain would be tested again")
	}
	other := res.chain
	other.ffmpeg = real
	if _, known := rateProbed(other); known {
		t.Error("the wrapper's result counts for the real ffmpeg too")
	}
	if n := logs.Load(); n != 1 {
		t.Errorf("the failed test was logged %d times, want once", n)
	}
}

// countLogs counts the log records whose message starts with msg until the
// test ends; they still go to stderr. It cannot wrap slog's own default
// handler: that one writes through the log package, which slog.SetDefault
// sends back into the new handler, and the second pass blocks on log's
// mutex for good.
func countLogs(t *testing.T, msg string) *atomic.Int64 {
	t.Helper()
	n := new(atomic.Int64)
	old := slog.Default()
	base := slog.NewTextHandler(os.Stderr, nil)
	slog.SetDefault(slog.New(countingHandler{Handler: base, msg: msg, n: n}))
	t.Cleanup(func() { slog.SetDefault(old) })
	return n
}

type countingHandler struct {
	slog.Handler
	msg string
	n   *atomic.Int64
}

func (h countingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h countingHandler) Handle(ctx context.Context, r slog.Record) error {
	if strings.HasPrefix(r.Message, h.msg) {
		h.n.Add(1)
	}
	if !h.Handler.Enabled(ctx, r.Level) {
		return nil
	}
	return h.Handler.Handle(ctx, r)
}

func (h countingHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return countingHandler{Handler: h.Handler.WithAttrs(as), msg: h.msg, n: h.n}
}

func (h countingHandler) WithGroup(name string) slog.Handler {
	return countingHandler{Handler: h.Handler.WithGroup(name), msg: h.msg, n: h.n}
}
