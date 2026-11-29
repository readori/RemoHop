package desktop

import (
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
