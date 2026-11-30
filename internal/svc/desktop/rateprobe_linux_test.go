package desktop

import (
	"errors"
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
