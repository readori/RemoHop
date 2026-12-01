package desktop

import (
	"context"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer/peertest"
)

// rateProbeResult is what a session found out about the frame rate in
// place for its encoder's chain.
type rateProbeResult struct {
	chain rateChain
	// ok: the test run passed; why: its failure.
	ok  bool
	why error
	// first is the host's statistics before the test's result was used,
	// after those after an encoder restart that could use it.
	first, after HostStats
	hello        Hello
}

// forgetRateProbes makes every chain unknown again, now and when the test
// ends.
func forgetRateProbes(t *testing.T) {
	t.Helper()
	clear := func() {
		rateProbeMu.Lock()
		for k := range rateProbes {
			delete(rateProbes, k)
		}
		rateProbeMu.Unlock()
	}
	clear()
	t.Cleanup(clear)
}

// rateProbeSession runs a session on the screen as it is here, with the
// capture and encoder the host picks, from nothing known:
//
//   - its first encoder runs without the frame rate's filter (as before
//     there was one), and key frames on demand work;
//   - beside it the session tests its chain (rateprobe.go), and the result
//     is logged;
//   - an encoder restart then (the viewer's settings) starts an encoder
//     with the filter where the test passed and without it where it did
//     not, and either way frames keep coming and key frames on demand
//     work.
//
// It fails if the session does not survive any of that; whether the chain
// passed is the caller's to judge. keepChanging is called while the
// session runs, to keep frames coming where a still screen gives none.
func rateProbeSession(t *testing.T, opts Options, keepChanging func()) rateProbeResult {
	t.Helper()
	forgetRateProbes(t)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	sess, err := Open(ctx, client, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if keepChanging != nil {
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(50 * time.Millisecond):
					keepChanging()
				}
			}
		}()
	}
	var res rateProbeResult
	res.hello = sess.Hello()
	var st HostStats
	frames, keys := 0, 0
	// statsN counts the host's statistics, and helloStats is statsN when
	// the newest Hello came: statistics after it describe its encoder.
	statsN, helloStats := 0, 0
	// pump reads the session until done says so or d has passed.
	pump := func(what string, d time.Duration, done func() bool) bool {
		t.Helper()
		for end := time.Now().Add(d); time.Now().Before(end); {
			ev, err := sess.Next(ctx)
			if err != nil {
				t.Fatalf("%s: the session ended: %v", what, err)
			}
			switch {
			case ev.Stats != nil:
				st = *ev.Stats
				statsN++
			case ev.Hello != nil:
				res.hello = *ev.Hello
				helloStats = statsN
			case ev.Frame != nil:
				frames++
				if ev.Frame.Key {
					keys++
				}
			}
			if done() {
				return true
			}
		}
		return false
	}
	// keyOnDemand asks for a key frame and wants it from the running
	// encoder: no restart.
	keyOnDemand := func(what string) {
		t.Helper()
		restarts, forced, had := st.Restarts, st.ForcedKeys, keys
		sess.RequestKeyframe()
		if !pump(what, 10*time.Second, func() bool { return keys > had && st.ForcedKeys > forced }) {
			t.Errorf("%s: no key frame on demand within 10 s (key frames %d, forced %d -> %d)", what, keys-had, forced, st.ForcedKeys)
		}
		if st.Restarts != restarts {
			t.Errorf("%s: the key frame took an encoder restart (%d -> %d): %s", what, restarts, st.Restarts, st.RestartWhy)
		}
	}
	if !pump("the first frames", 30*time.Second, func() bool { return frames >= 30 && st.FPS > 0 }) {
		t.Fatalf("only %d frames in 30 s", frames)
	}
	if st.RateInPlace {
		t.Errorf("the first encoder runs with the frame rate's filter although nothing is known of its chain: %+v", st)
	}
	if !canForceKeys(t) {
		t.Skip("this ffmpeg takes no filter commands (no zmq filter): there are no key frames on demand and no frame rate in place to test")
	}
	keyOnDemand("before the test of the chain")
	// The test of the chain runs beside the session.
	known := func() bool {
		rateProbeMu.Lock()
		defer rateProbeMu.Unlock()
		for chain, p := range rateProbes {
			if !p.running {
				res.chain, res.ok, res.why = chain, p.err == nil, p.err
				return true
			}
		}
		return false
	}
	if !pump("the test of the chain", 90*time.Second, known) {
		t.Fatalf("the session did not test its chain within 90 s (host %+v)", st)
	}
	res.first = st
	t.Logf("RESULT frame rate in place, %s: works %v (%v)", res.chain, res.ok, res.why)
	// An encoder restart: with the filter where the test passed. The host
	// counts a restart when the new encoder starts, beside the old one
	// that goes on serving until the new one delivers and its Hello goes
	// out; the statistics describe the new encoder only from then on.
	restarts, gen := st.Restarts, res.hello.Generation
	if err := sess.Configure(Config{FPS: opts.FPS}); err != nil {
		t.Fatal(err)
	}
	if !pump("the restart", 30*time.Second, func() bool { return st.Restarts > restarts }) {
		t.Fatalf("no encoder restart within 30 s of new settings (host %+v)", st)
	}
	if !pump("the new encoder's Hello", 30*time.Second, func() bool { return res.hello.Generation != gen && statsN > helloStats }) {
		t.Fatalf("the new encoder did not take over within 30 s of its start (generation %d, host %+v)", res.hello.Generation, st)
	}
	had := frames
	if !pump("after the restart", 20*time.Second, func() bool { return frames >= had+30 && statsN > helloStats }) {
		t.Fatalf("only %d frames in 20 s after the restart (host %+v)", frames-had, st)
	}
	if st.RateInPlace != res.ok {
		t.Errorf("after the restart the encoder takes frame rates in place: %v, though the test of its chain said %v", st.RateInPlace, res.ok)
	}
	keyOnDemand("after the restart")
	res.after = st
	return res
}

// canForceKeys reports whether this machine's ffmpeg serves key frames on
// demand.
func canForceKeys(t *testing.T) bool {
	t.Helper()
	ffmpeg, err := ffmpegPath()
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return keyForceWorks(ctx, ffmpeg)
}
