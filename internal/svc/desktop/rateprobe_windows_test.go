package desktop

import (
	"os"
	"testing"

	"github.com/readori/RemoHop/internal/wintest"
)

// TestWinRateInPlace runs a session on this PC's own screen with the
// capture and encoder the host picks (Desktop Duplication and a GPU
// encoder where there are any) and reports whether the frame rate in
// place works in that chain (rateprobe.go). It needs REMOHOP_DESKTOP_E2E=1,
// like the other tests of the Windows desktop:
//
//	set REMOHOP_DESKTOP_E2E=1
//	set REMOHOP_RATE_CODEC=hevc
//	go test ./internal/svc/desktop -run TestWinRateInPlace -v -count=1
//
// The line that starts with RESULT says what was found. The test fails if
// the session does not survive: no frames, an encoder that falls back, or
// key frames on demand that take a restart, before or after the chain was
// tested. A chain in which the frame rate in place does not work is not a
// failure (the session then runs as it did before), unless
// REMOHOP_RATE_REQUIRE=1 says it must work on this PC.
func TestWinRateInPlace(t *testing.T) {
	winDesktopE2E(t)
	i := 0
	// REMOHOP_RATE_CODEC (hevc, h264 or av1) picks the codec, and with it
	// the encoder; without it the host picks as for a viewer that decodes
	// H.264 and AV1.
	res := rateProbeSession(t, Options{FPS: 60, Codec: os.Getenv("REMOHOP_RATE_CODEC")}, func() {
		i++
		wintest.SetCursorPos(10+i%200, 10+i%100) // keeps the screen changing
	})
	t.Logf("RESULT session: %s, capture %s, GPU chain %v; after the restart: frame rates in place %v, restarts %d (%s), host %+v",
		res.hello.Encoder, res.chain.backend, res.chain.gpu, res.after.RateInPlace, res.after.Restarts, res.after.RestartWhy, res.after)
	if !res.ok && os.Getenv("REMOHOP_RATE_REQUIRE") == "1" {
		t.Errorf("the frame rate in place does not work with %s: %v", res.chain, res.why)
	}
}
