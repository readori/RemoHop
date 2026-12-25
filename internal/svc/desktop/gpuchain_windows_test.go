package desktop

import (
	"context"
	"errors"
	"os"
	"testing"
)

// Quick Sync's chains are tried in order: the video processor's NV12 chain,
// then, where it fails (Skylake), the encoder fed BGRA; the choice is
// remembered, and a machine where neither works uses the default chain.
func TestDDAGrabGPUChainFallback(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REMOHOP_FFMPEG", exe)
	t.Setenv("REMOHOP_WIN_GPU_CHAIN", "")
	works := map[string]bool{}
	var tried []string
	old := probeGPUChain
	probeGPUChain = func(_ string, _ int, _ *encoder, chain string) string {
		tried = append(tried, chain)
		if works[chain] {
			return ""
		}
		return "Could not create the texture (80070057)"
	}
	t.Cleanup(func() {
		probeGPUChain = old
		gpuMu.Lock()
		clear(gpuCache)
		gpuMu.Unlock()
	})
	reset := func() {
		gpuMu.Lock()
		clear(gpuCache)
		gpuMu.Unlock()
		tried = nil
	}
	qsv := lookupEncoder("h264_qsv")

	reset()
	works[qsvDirectChain] = true
	if c, ok := ddagrabGPUChain(0, qsv, 0, 0, Region{}); !ok || c != qsvDirectChain {
		t.Fatalf("vpp fails: %q %v, want the BGRA chain", c, ok)
	}
	if len(tried) != 2 || tried[0] != qsvVPPChain {
		t.Errorf("tried %q, want the NV12 chain first", tried)
	}
	if _, ok := ddagrabGPUChain(0, qsv, 1280, 720, Region{}); ok {
		t.Error("the BGRA chain cannot scale")
	}
	if len(tried) != 2 {
		t.Errorf("probed again: %q", tried)
	}

	reset()
	works[qsvVPPChain] = true
	if c, ok := ddagrabGPUChain(0, qsv, 0, 0, Region{}); !ok || c != qsvVPPChain || len(tried) != 1 {
		t.Errorf("vpp works: %q %v (tried %q)", c, ok, tried)
	}

	reset()
	clear(works)
	if _, ok := ddagrabGPUChain(0, qsv, 0, 0, Region{}); ok {
		t.Error("neither works: ok")
	}
}

// The GPU chain that worked is kept for the host's next start, which makes
// no test run for it; another output is tested, and so is a chain that a
// session found failing.
func TestDDAGrabGPUChainKept(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REMOHOP_FFMPEG", exe)
	t.Setenv("REMOHOP_WIN_GPU_CHAIN", "")
	keepProbesIn(t, t.TempDir(), "system A")
	var tried []string
	old := probeGPUChain
	probeGPUChain = func(_ string, _ int, _ *encoder, chain string) string {
		tried = append(tried, chain)
		if chain == qsvDirectChain {
			return ""
		}
		return "Could not create the texture (80070057)"
	}
	// host: a host that starts knows what the file says, and no more.
	host := func() {
		gpuMu.Lock()
		clear(gpuCache)
		gpuMu.Unlock()
		restart()
		tried = nil
	}
	t.Cleanup(func() {
		probeGPUChain = old
		gpuMu.Lock()
		clear(gpuCache)
		gpuMu.Unlock()
	})
	qsv := lookupEncoder("h264_qsv")

	host()
	if c, ok := ddagrabGPUChain(0, qsv, 0, 0, Region{}); !ok || c != qsvDirectChain || len(tried) != 2 {
		t.Fatalf("first host: %q %v (tried %q)", c, ok, tried)
	}
	host()
	if c, ok := ddagrabGPUChain(0, qsv, 0, 0, Region{}); !ok || c != qsvDirectChain || len(tried) != 0 {
		t.Fatalf("second host: %q %v (tried %q), want the kept chain and no test run", c, ok, tried)
	}
	if _, ok := ddagrabGPUChain(1, qsv, 0, 0, Region{}); !ok || len(tried) != 2 {
		t.Fatalf("another output: %v (tried %q), want its own test runs", ok, tried)
	}

	// A session's encoder failed on the chain: this host leaves it out,
	// and the next one tests it again.
	forgetGPUChain(0, qsv)
	if _, ok := ddagrabGPUChain(0, qsv, 0, 0, Region{}); ok {
		t.Fatal("the chain that failed in a session is still used")
	}
	host()
	if c, ok := ddagrabGPUChain(0, qsv, 0, 0, Region{}); !ok || c != qsvDirectChain || len(tried) != 2 {
		t.Fatalf("the host after a failure: %q %v (tried %q), want test runs", c, ok, tried)
	}
}

// At the host's start a failed test run of Desktop Duplication is not kept
// (the screen may be off or locked then, and a session wakes it first): a
// session runs the test itself. A success is kept, and so is a session's
// own failure, which the host's start does not test again.
func TestWarmDDAGrabKeepsOnlyASuccess(t *testing.T) {
	runs, fail := 0, true
	old := probeOutput
	probeOutput = func(context.Context, string, []string) ([]byte, error) {
		runs++
		if fail {
			return []byte("[Parsed_ddagrab_0 @ 0000] Failed to duplicate output\n"), errors.New("exit status 1")
		}
		return nil, nil
	}
	reset := func() {
		ddaMu.Lock()
		clear(ddaCache)
		ddaMu.Unlock()
	}
	t.Cleanup(func() {
		probeOutput = old
		reset()
	})
	reset()
	const ffmpeg = "ffmpeg-for-the-test"

	if warmDDAGrab(ffmpeg, 0) || warmDDAGrab(ffmpeg, 0) {
		t.Fatal("a failed test run counts as working")
	}
	if runs != 2 {
		t.Errorf("%d runs, want 2: the failure must not be kept", runs)
	}
	fail = false
	if p := ddagrabProblem(ffmpeg, 0); p != "" || runs != 3 {
		t.Errorf("a session after a failed start: problem %q after %d runs, want its own run and no problem", p, runs)
	}
	if !warmDDAGrab(ffmpeg, 0) || runs != 3 {
		t.Errorf("the success was not kept (%d runs)", runs)
	}

	reset()
	fail = true
	if p := ddagrabProblem(ffmpeg, 0); p == "" {
		t.Fatal("a session's failed test run: no problem")
	}
	n := runs
	if warmDDAGrab(ffmpeg, 0) || runs != n {
		t.Errorf("the host's start tested again after a session's failure (%d more runs)", runs-n)
	}
}

// TestDDAGrabInputPoll: without REMOHOP_WIN_DDA_POLL ddagrab asks for a
// frame once a frame, as before; with it, that many times a second, and an
// fps filter in the same graph gives the session its frame rate. A value
// that is not above the frame rate, or not a rate at all, changes nothing.
func TestDDAGrabInputPoll(t *testing.T) {
	graph := func(poll string, fps, mouse int) string {
		t.Setenv("REMOHOP_WIN_DDA_POLL", poll)
		in := ddagrabInput(1, fps, mouse)
		if len(in) != 6 || in[0] != "-use_wallclock_as_timestamps" || in[1] != "1" || in[2] != "-f" || in[3] != "lavfi" || in[4] != "-i" {
			t.Fatalf("poll %q: input %q", poll, in)
		}
		return in[5]
	}
	for _, c := range []struct {
		poll       string
		fps, mouse int
		want       string
	}{
		{"", 60, 1, "ddagrab=output_idx=1:framerate=60:draw_mouse=1"},
		{"250", 60, 1, "ddagrab=output_idx=1:framerate=250:draw_mouse=1,fps=60"},
		{"1000", 36, 0, "ddagrab=output_idx=1:framerate=1000:draw_mouse=0,fps=36"},
		{"60", 60, 1, "ddagrab=output_idx=1:framerate=60:draw_mouse=1"},
		{"30", 60, 1, "ddagrab=output_idx=1:framerate=60:draw_mouse=1"},
		{"2000", 60, 1, "ddagrab=output_idx=1:framerate=60:draw_mouse=1"},
		{"fast", 60, 1, "ddagrab=output_idx=1:framerate=60:draw_mouse=1"},
	} {
		if got := graph(c.poll, c.fps, c.mouse); got != c.want {
			t.Errorf("REMOHOP_WIN_DDA_POLL=%q at %d frames a second: %q, want %q", c.poll, c.fps, got, c.want)
		}
	}
}
