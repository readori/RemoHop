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
