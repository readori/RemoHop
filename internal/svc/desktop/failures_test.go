package desktop

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// exitFakeClock sets exitClock to a clock the test moves, for the duration of
// the test.
func exitFakeClock(t *testing.T) *time.Time {
	t.Helper()
	now := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	old := exitClock
	exitClock = func() time.Time { return now }
	t.Cleanup(func() { exitClock = old })
	return &now
}

// fakeSelect makes selectEncoderFn pick the first of names that the
// request does not exclude.
func fakeSelect(t *testing.T, names ...string) {
	t.Helper()
	old := selectEncoderFn
	selectEncoderFn = func(_ *hostSession, req encRequest) (*encoder, error) {
		for _, n := range names {
			if !slices.Contains(req.exclude, n) {
				return lookupEncoder(n), nil
			}
		}
		return nil, errors.New("no encoder left")
	}
	t.Cleanup(func() { selectEncoderFn = old })
}

func qsvSession() *hostSession {
	h := &hostSession{ctx: context.Background(), enc: lookupEncoder("hevc_qsv"), fps: 60,
		spec: captureSpec{width: 1920, height: 1080}, opts: Options{Scale: 1}, delivered: true}
	h.bitrate = h.targetBitrate()
	return h
}

var (
	qsvInvalid = errors.New("[hevc_qsv @ 0x1] Invalid FrameType:0.; [enc:hevc_qsv] Error encoding a frame: Invalid data found when processing input")
	qsvFailed  = errors.New("[hevc_qsv @ 0x1] Error during encoding: device failed (-17); [enc:hevc_qsv] Error encoding a frame: Input/output error")
)

// A Quick Sync encoder that fails every 10 s, as on a PC that has just
// started: the fast rule (more than 3 in 30 s) never ends the session, but
// the GPU chain is given up at the second failure and the hardware encoder
// at the fourth, for a software one; the hardware encoder is tried again
// after hwRetryFirst, and given a longer wait if it fails again.
func TestEncoderTrickleFallsBackToSoftware(t *testing.T) {
	now := exitFakeClock(t)
	fakeSelect(t, "hevc_qsv", "h264_qsv", "libx264")
	h := qsvSession()
	exit := func(gen int, gpu bool) {
		t.Helper()
		h.restartAt = time.Time{} // the restart it asks for has been made
		if err := h.onEncoderExit(encExit{gen: gen, gpu: gpu, frames: 600, err: qsvFailed}); err != nil {
			t.Fatalf("exit %d at %v ended the session: %v", gen, now.Format(time.TimeOnly), err)
		}
		if h.restartAt.IsZero() {
			t.Fatalf("exit %d: no restart", gen)
		}
		*now = now.Add(10 * time.Second)
	}

	exit(1, true)
	if h.noGPU || h.enc.name != "hevc_qsv" {
		t.Fatalf("after one failure: noGPU %v, encoder %s", h.noGPU, h.enc.name)
	}
	exit(2, true)
	if !h.noGPU || h.enc.name != "hevc_qsv" {
		t.Fatalf("after two GPU chain failures: noGPU %v, encoder %s", h.noGPU, h.enc.name)
	}
	exit(3, false)
	if h.enc.name != "hevc_qsv" {
		t.Fatalf("after three failures the encoder is already %s", h.enc.name)
	}
	exit(4, false)
	if h.enc.name != "libx264" {
		t.Fatalf("after four failures in %v: encoder %s, want libx264 (not another Quick Sync one)", slowFailWindow, h.enc.name)
	}
	if !strings.Contains(h.encWarn, "hevc_qsv kept failing") || !strings.Contains(strings.Join(h.restartWhy, "; "), "the hardware encoder keeps failing") {
		t.Fatalf("warning %q, restart reason %q", h.encWarn, strings.Join(h.restartWhy, "; "))
	}
	if len(h.failures) != 0 {
		t.Fatalf("the software encoder starts with %d failures", len(h.failures))
	}

	// The software encoder failing as well, at the same pace, goes on.
	for i := range 6 {
		exit(5+i, false)
	}
	if h.enc.name != "libx264" {
		t.Fatalf("encoder %s", h.enc.name)
	}

	// Not yet time to try the hardware encoder again.
	h.restartAt = time.Time{}
	h.checkHWRetry(*now)
	if h.enc.name != "libx264" {
		t.Fatalf("hardware retried after %v", now.Sub(h.hwFall.retryAt.Add(-hwRetryFirst)))
	}
	*now = h.hwFall.retryAt
	h.checkHWRetry(*now)
	if h.enc.name != "hevc_qsv" || h.noGPU || h.restartAt.IsZero() || h.encWarn != "" {
		t.Fatalf("after the wait: encoder %s, noGPU %v, restart %v, warning %q", h.enc.name, h.noGPU, h.restartAt, h.encWarn)
	}
	if slices.Contains(h.excluded, "hevc_qsv") || slices.Contains(h.excluded, "h264_qsv") {
		t.Fatalf("hardware encoders still excluded: %v", h.excluded)
	}

	// Failing again: back to software, with twice the wait.
	*now = now.Add(time.Second)
	for i := range 4 {
		exit(20+i, false)
	}
	if h.enc.name != "libx264" || h.hwFall.backoff != 2*hwRetryFirst {
		t.Fatalf("second fallback: encoder %s, wait %v", h.enc.name, h.hwFall.backoff)
	}
	gen := 30
	for _, want := range []time.Duration{4 * hwRetryFirst, hwRetryMax, hwRetryMax} {
		*now = h.hwFall.retryAt
		h.restartAt = time.Time{}
		h.checkHWRetry(*now)
		for range 4 {
			gen++
			exit(gen, false)
		}
		if h.enc.name != "libx264" || h.hwFall.backoff != want {
			t.Fatalf("encoder %s, wait %v, want %v", h.enc.name, h.hwFall.backoff, want)
		}
	}
}

// A Quick Sync key frame that does not fit the encoder's buffer (each
// encoder of the session died at its first scheduled key frame, 10 s in)
// doubles the buffer for the next encoder, without giving up the GPU
// chain; once the buffer is as large as it gets, the slow rule moves the
// session to software.
func TestQSVOverflowGrowsBuffer(t *testing.T) {
	now := exitFakeClock(t)
	fakeSelect(t, "hevc_qsv", "libx264")
	h := qsvSession()
	vbv := func() string {
		args := h.enc.args(encParams{fps: 10, bitrate: 2_000_000, gop: 100, pixels: 1920 * 1080, qsvBoost: h.qsvBoost})
		return args[slices.Index(args, "-bufsize")+1]
	}
	if got := vbv(); got != "1036800" {
		t.Fatalf("buffer at the start %s", got)
	}
	for i, want := range []string{"2073600", "4147200", "8294400"} {
		h.restartAt = time.Time{}
		if err := h.onEncoderExit(encExit{gen: i + 1, gpu: true, frames: 100, err: qsvInvalid}); err != nil {
			t.Fatal(err)
		}
		if got := vbv(); got != want || h.noGPU || h.enc.name != "hevc_qsv" || h.restartAt.IsZero() {
			t.Fatalf("overflow %d: buffer %s (want %s), noGPU %v, encoder %s", i+1, got, want, h.noGPU, h.enc.name)
		}
		*now = now.Add(10 * time.Second)
	}
	if err := h.onEncoderExit(encExit{gen: 4, gpu: true, frames: 100, err: qsvInvalid}); err != nil {
		t.Fatal(err)
	}
	if h.enc.name != "libx264" {
		t.Fatalf("with the largest buffer failing too: encoder %s", h.enc.name)
	}

	// The error text without the encoder's line (before exitText) is the
	// same failure; other encoders' failures are not.
	if !qsvOverflowExit(lookupEncoder("h264_qsv"), errors.New("[enc:h264_qsv] Error encoding a frame: Invalid data found when processing input; Task finished with error code -1094995529; Terminating thread")) {
		t.Error("the peer's error text is not taken for an overflow")
	}
	if qsvOverflowExit(lookupEncoder("libx264"), qsvInvalid) || qsvOverflowExit(lookupEncoder("hevc_qsv"), qsvFailed) {
		t.Error("other failures taken for an overflow")
	}
}

// Failures far enough apart never add up to the slow rule.
func TestEncoderRareFailuresKeepEncoder(t *testing.T) {
	now := exitFakeClock(t)
	fakeSelect(t, "libx264")
	h := qsvSession()
	for i := range 10 {
		h.restartAt = time.Time{}
		if err := h.onEncoderExit(encExit{gen: i + 1, frames: 600, err: qsvInvalid}); err != nil {
			t.Fatal(err)
		}
		*now = now.Add(time.Minute)
	}
	if h.enc.name != "hevc_qsv" {
		t.Fatalf("a failure a minute moved the session to %s", h.enc.name)
	}
}

// The fast rule is unchanged: more than three failures within 30 s end the
// session, before the slow rule could move it to software.
func TestEncoderFastFailuresEndSession(t *testing.T) {
	now := exitFakeClock(t)
	fakeSelect(t, "libx264")
	h := qsvSession()
	for i := range 3 {
		if err := h.onEncoderExit(encExit{gen: i + 1, frames: 10, err: qsvInvalid}); err != nil {
			t.Fatalf("failure %d: %v", i+1, err)
		}
		*now = now.Add(5 * time.Second)
	}
	err := h.onEncoderExit(encExit{gen: 4, frames: 10, err: qsvInvalid})
	if err == nil || !strings.Contains(err.Error(), "encoder keeps failing") {
		t.Fatalf("fourth failure in 15 s: %v", err)
	}
}

// An encoder the viewer chose is not replaced, and a trickle of failures
// does not end its session.
func TestEncoderTrickleForcedEncoder(t *testing.T) {
	now := exitFakeClock(t)
	fakeSelect(t, "libx264")
	h := qsvSession()
	h.opts.Encoder = "hevc_qsv"
	for i := range 30 {
		if err := h.onEncoderExit(encExit{gen: i + 1, frames: 600, err: qsvInvalid}); err != nil {
			t.Fatal(err)
		}
		*now = now.Add(10 * time.Second)
	}
	if h.enc.name != "hevc_qsv" || h.hwFall != nil {
		t.Fatalf("forced encoder replaced by %s", h.enc.name)
	}
}

// With no software encoder, the session stays on the hardware one.
func TestEncoderTrickleNoSoftware(t *testing.T) {
	now := exitFakeClock(t)
	fakeSelect(t, "hevc_qsv", "h264_qsv")
	h := qsvSession()
	for i := range 8 {
		if err := h.onEncoderExit(encExit{gen: i + 1, frames: 600, err: qsvInvalid}); err != nil {
			t.Fatal(err)
		}
		*now = now.Add(10 * time.Second)
	}
	if h.enc.name != "hevc_qsv" || len(h.excluded) != 0 || h.hwFall == nil || h.hwFall.to != nil {
		t.Fatalf("encoder %s, excluded %v", h.enc.name, h.excluded)
	}
}

// ddagrab ending because the screen changed (its "Output parameters
// changed!") restarts the session without counting a failure or giving up
// the GPU chain, unless it keeps happening.
func TestCaptureChangedExit(t *testing.T) {
	now := exitFakeClock(t)
	h := qsvSession()
	changed := errors.New("[Parsed_ddagrab_0 @ 0000] Output parameters changed!; Error while filtering: Output changed")
	for i := range captureChangeLimit {
		h.restartAt = time.Time{}
		if err := h.onEncoderExit(encExit{gen: i + 1, gpu: true, frames: 100, err: changed}); err != nil {
			t.Fatal(err)
		}
		if h.restartAt.IsZero() || len(h.failures) != 0 || h.noGPU {
			t.Fatalf("change %d: restart %v, failures %d, noGPU %v", i+1, h.restartAt, len(h.failures), h.noGPU)
		}
		*now = now.Add(2 * time.Second)
	}
	if err := h.onEncoderExit(encExit{gen: 10, gpu: true, frames: 100, err: changed}); err != nil {
		t.Fatal(err)
	}
	if len(h.failures) != 1 {
		t.Fatalf("a screen that keeps changing: %d failures counted, want 1", len(h.failures))
	}
	*now = now.Add(fastFailWindow)
	h.failures = nil
	if err := h.onEncoderExit(encExit{gen: 11, gpu: true, frames: 100, err: changed}); err != nil || len(h.failures) != 0 {
		t.Fatalf("a change after a quiet while: err %v, failures %d", err, len(h.failures))
	}
}

func TestDisplayChanged(t *testing.T) {
	two := []DisplayInfo{{X: 0, Y: 0, Width: 2560, Height: 1440}, {X: 2560, Y: 0, Width: 1920, Height: 1080}}
	for _, c := range []struct {
		name string
		spec captureSpec
		ds   []DisplayInfo
		want bool
	}{
		{"same primary", captureSpec{width: 2560, height: 1440}, two, false},
		{"primary resized", captureSpec{width: 1024, height: 768}, two, true},
		{"secondary same", captureSpec{x: 2560, width: 1920, height: 1080}, two, false},
		{"secondary rotated", captureSpec{x: 2560, width: 1080, height: 1920}, two, true},
		{"origin gone", captureSpec{x: 3840, width: 1920, height: 1080}, two, false},
		{"unknown size", captureSpec{}, two, false},
		{"no monitors", captureSpec{width: 2560, height: 1440}, nil, false},
		{"all same", captureSpec{all: true, width: 4480, height: 1440}, two, false},
		{"all, one unplugged", captureSpec{all: true, width: 4480, height: 1440}, two[:1], true},
	} {
		if got := displayChanged(c.spec, c.ds); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// An encoder's exit keeps the line that names the cause, written before
// the three lines of ffmpeg's own report (seen with hevc_qsv right after
// Windows started).
func TestExitTextKeepsCause(t *testing.T) {
	tail := &tailBuffer{max: 8 << 10}
	tail.Write([]byte("[hevc_qsv @ 000001d2c3a4b5c0] Invalid FrameType:0.\r\n" +
		"[enc:hevc_qsv @ 000001d2c3a4b6d0] Error encoding a frame: Invalid data found when processing input\r\n" +
		"[enc:hevc_qsv @ 000001d2c3a4b6d0] Task finished with error code: -1094995529 (Invalid data found when processing input)\r\n" +
		"[enc:hevc_qsv @ 000001d2c3a4b6d0] Terminating thread with return code -1094995529 (Invalid data found when processing input)\r\n"))
	got := tail.exitText()
	if !strings.HasPrefix(got, "[hevc_qsv @ 000001d2c3a4b5c0] Invalid FrameType:0.; [enc:hevc_qsv") || strings.Count(got, "; ") != 3 {
		t.Fatalf("exit text %q", got)
	}
	if strings.Contains(tail.errorText(), "FrameType") {
		t.Fatalf("errorText keeps only the last three lines: %q", tail.errorText())
	}

	// A plain line before the report is not a cause, and short output is
	// kept whole.
	tail = &tailBuffer{max: 8 << 10}
	tail.Write([]byte("frame=  10 fps=0.0\na\nb\nc\n"))
	if got := tail.exitText(); got != "a; b; c" {
		t.Fatalf("exit text %q", got)
	}
	// The same, as the peer's log showed it, without addresses.
	tail = &tailBuffer{max: 8 << 10}
	tail.Write([]byte("[hevc_qsv] Invalid FrameType:0.\n[enc:hevc_qsv] Error encoding a frame: Invalid data found when processing input\n" +
		"Task finished with error code -1094995529\nTerminating thread\n"))
	if got := tail.exitText(); !strings.HasPrefix(got, "[hevc_qsv] Invalid FrameType:0.; ") {
		t.Fatalf("exit text %q", got)
	}
	tail = &tailBuffer{max: 8 << 10}
	tail.Write([]byte("[vost#0:0/hevc_qsv @ 0x2] earlier report\na\nb\nc\n"))
	if got := tail.exitText(); got != "a; b; c" {
		t.Fatalf("exit text %q", got)
	}
	tail = &tailBuffer{max: 8 << 10}
	tail.Write([]byte("[ddagrab @ 0x1] Output parameters changed!\nError while filtering\n"))
	if got := tail.exitText(); got != "[ddagrab @ 0x1] Output parameters changed!; Error while filtering" {
		t.Fatalf("exit text %q", got)
	}
}
