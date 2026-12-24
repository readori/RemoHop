package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/nowindow"
)

// The frame rate in place only where it is known to work.
//
// The filter that drops frames (rate.go) sits in the encoder's filter
// chain, and a chain is not the same everywhere: behind Desktop
// Duplication with a GPU encoder it carries the GPU's frames, not
// pictures in memory, and whether a given ffmpeg passes those through the
// filter, takes its command and drops frames for it cannot be told from
// here. A session that put the filter into such a chain untested and was
// wrong would start no encoder, and fall back to one without key frames
// on demand (stall.go).
//
// So an encoder gets the filter only in a chain that a test run has shown
// to work, and until then, and where the test fails, it runs exactly as
// it did before there was one: key frames on demand, and a restart for
// every change of rate. The test (rateProbeJob.run) is the session's own
// command line, the real capture, filter chain and encoder, with the
// filter at rateProbeFPS, run beside the session once its encoder has
// delivered: frames must come out, fewer than the capture gives, the
// command for every frame must be taken, and more must come out after
// it. Where the capture runs at less than twice rateProbeFPS the filter
// is set to half the capture's rate instead, for as long as it takes to
// count as many frames (rateProbePlan): a session at 10 frames a second,
// where a PC that cannot keep up stays, could tell nothing with the filter
// at 10 too, ran the test again every two minutes beside an encoder that
// was short of the PC's time already, and kept a restart for every change
// of rate. It runs once per ffmpeg, encoder, capture and kind of chain
// (rateChain) for as long as the host runs; the session that ran it uses
// the result from its next encoder on, later sessions from their first.
// A failed test is logged once with its reason and tried again after
// failedProbeLife, as the other probes are. An encoder that got the
// filter and then delivers nothing, or whose filters refuse a command,
// takes the chain off the list again.

// rateChain names a filter chain, as far as the frame rate's filter is
// concerned.
type rateChain struct {
	ffmpeg, encoder, backend string
	// gpu: the capture's GPU chain feeds the encoder (the filter sees the
	// GPU's frames).
	gpu bool
}

func (c rateChain) String() string {
	chain := "pictures in memory"
	if c.gpu {
		chain = "the GPU's frames"
	}
	return fmt.Sprintf("%s behind %s (%s)", c.encoder, c.backend, chain)
}

// rateProbeFPS is the frame rate the filter is set to at the start of the
// test, and rateProbeSpan how long frames are counted for at each rate,
// where the capture gives twice rateProbeFPS or more (rateProbePlan).
const (
	rateProbeFPS  = 10
	rateProbeSpan = time.Second
)

// rateProbePlan is the test for a capture at fps frames a second: the
// rate the filter is set to at its start, and how long frames are counted
// for at each rate. The filter passes half the capture's frames at most,
// and the count lasts until rateProbeFPS frames a second for rateProbeSpan
// would have come at that rate, so that rateProbeVerdict's counts mean the
// same at every rate: 5 frames a second for two seconds at a capture of
// 10.
func rateProbePlan(fps int) (rate float64, span time.Duration) {
	rate = min(rateProbeFPS, max(float64(fps)/2, 1))
	return rate, time.Duration(float64(rateProbeSpan) * rateProbeFPS / rate)
}

// rateProbe is what is known of a chain: the test's result (running: it
// is under way, and nothing is known yet).
type rateProbe struct {
	probed
	running bool
}

var (
	rateProbeMu sync.Mutex
	rateProbes  = map[rateChain]*rateProbe{}
)

// rateProbed reports whether the frame rate's filter works in chain (ok)
// and whether that is known at all.
func rateProbed(chain rateChain) (ok, known bool) {
	rateProbeMu.Lock()
	defer rateProbeMu.Unlock()
	p := rateProbes[chain]
	if p == nil || p.running {
		return false, false
	}
	if !p.bin.current(stampOf(chain.ffmpeg), p.at, failedProbeLife) {
		delete(rateProbes, chain) // another ffmpeg, or a failure long ago
		return false, false
	}
	return p.err == nil, true
}

// rateProbeBegin claims the test of chain: false if it is known or under
// way already.
func rateProbeBegin(chain rateChain) bool {
	if _, known := rateProbed(chain); known {
		return false
	}
	rateProbeMu.Lock()
	defer rateProbeMu.Unlock()
	if rateProbes[chain] != nil {
		return false
	}
	rateProbes[chain] = &rateProbe{running: true}
	return true
}

// rateProbeSet records what is known of chain: err nil if the filter
// works there. It logs the first time, and when the answer changes.
func rateProbeSet(chain rateChain, err error, detail string) {
	rateProbeMu.Lock()
	old := rateProbes[chain]
	news := old == nil || old.running || (old.err == nil) != (err == nil)
	rateProbes[chain] = &rateProbe{probed: probed{err: err, at: time.Now(), bin: stampOf(chain.ffmpeg)}}
	rateProbeMu.Unlock()
	switch {
	case !news:
	case err == nil:
		slog.Info("desktop: the frame rate in place works with this encoder's filter chain", "chain", chain.String(), "test", detail)
	default:
		slog.Info("desktop: no frame rate in place with this encoder's filter chain; changes of frame rate and bitrate restart the encoder, as before",
			"chain", chain.String(), "why", err, "test", detail)
	}
}

// rateProbeForget drops a test that learnt nothing (its session ended).
func rateProbeForget(chain rateChain) {
	rateProbeMu.Lock()
	if p := rateProbes[chain]; p != nil && p.running {
		delete(rateProbes, chain)
	}
	rateProbeMu.Unlock()
}

// rateProbeJob is one test run.
type rateProbeJob struct {
	chain  rateChain
	ffmpeg string
	env    []string
	spec   captureSpec
	args   []string
	k      *keyForcer
	fps    int
	cursor bool // the pointer is in the picture (captureSpec.attach)
	flv    bool
	// rate is what the filter is set to at the start, and span how long
	// frames are counted for at each rate (rateProbePlan).
	rate float64
	span time.Duration
}

// rateProbeVerdict judges a test's counts: low frames came out with the
// filter at the test's rate, all with every frame passed, each counted
// for the test's span: rateProbeFPS frames are to come at the first, and
// twice that or more at the second (rateProbePlan). nil if the filter
// dropped frames.
func rateProbeVerdict(low, all int) error {
	switch {
	case low == 0 && all == 0:
		return errors.New("no frames came out")
	case all < rateProbeFPS*12/10:
		return fmt.Errorf("the capture gave %d frames where %d or more were to come, too few to tell whether any were dropped", all, 2*rateProbeFPS)
	case low*4 > all*3:
		return fmt.Errorf("the filter dropped no frames: %d came out with it, %d with every frame", low, all)
	}
	return nil
}

// run runs the test and returns its verdict, with the counts for the log.
func (j rateProbeJob) run(ctx context.Context) (detail string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	defer j.k.close()
	tail := &tailBuffer{max: 4 << 10}
	var stdout io.Reader
	var child encChild
	if j.spec.launch != nil {
		c, out, err := j.spec.launch(j.ffmpeg, j.args, tail)
		if err != nil {
			return "", fmt.Errorf("start ffmpeg: %w", err)
		}
		child, stdout = c, out
	} else {
		cmd := nowindow.Set(exec.Command(j.ffmpeg, j.args...))
		cmd.Env = j.env
		if j.spec.attach != nil {
			stdin, release, _, err := j.spec.attach(j.fps, j.cursor, nil)
			if err != nil {
				return "", err
			}
			defer release()
			defer stdin.Close()
			cmd.Stdin = stdin
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			return "", err
		}
		cmd.Stderr = tail
		if err := startGroup(cmd); err != nil {
			return "", fmt.Errorf("start ffmpeg: %w", err)
		}
		child, stdout = cmdChild{cmd}, out
	}
	exited := make(chan struct{})
	defer func() { child.Kill(); <-exited }()
	frames := make(chan struct{}, 1024)
	go func() {
		defer close(exited)
		defer child.Wait()
		defer close(frames)
		next := func() (config bool, err error) { return false, io.EOF }
		if j.flv {
			if fr, err := newFLVReader(stdout); err == nil {
				next = func() (bool, error) {
					pkt, err := fr.next()
					return pkt.config, err
				}
			}
		} else if ir, err := newIVFReader(stdout); err == nil {
			next = func() (bool, error) {
				_, _, err := ir.next()
				return false, err
			}
		}
		for {
			config, err := next()
			if err != nil {
				return
			}
			if !config {
				select {
				case frames <- struct{}{}:
				default:
				}
			}
		}
	}()
	j.k.start()
	ended := func() error {
		if msg := tail.errorText(); msg != "" {
			return fmt.Errorf("ffmpeg ended: %s", msg)
		}
		return errors.New("ffmpeg ended")
	}
	// count is the frames that come out over d.
	count := func(d time.Duration) (int, error) {
		n := 0
		end := time.After(d)
		for {
			select {
			case _, ok := <-frames:
				if !ok {
					return n, ended()
				}
				n++
			case <-end:
				return n, nil
			case <-ctx.Done():
				return n, ctx.Err()
			}
		}
	}
	select {
	case _, ok := <-frames:
		if !ok {
			return "", ended()
		}
	case <-time.After(firstFrameTimeout):
		return "", fmt.Errorf("no frame came out within %v", firstFrameTimeout)
	case <-ctx.Done():
		return "", ctx.Err()
	}
	low, err := count(j.span)
	if err != nil {
		return "", err
	}
	// Every frame, by command.
	n := j.k.setRate(0)
	for deadline := time.Now().Add(5 * time.Second); j.k.rateDone.Load() < n; {
		switch {
		case j.k.rateBroken.Load():
			return "", errors.New("the filter refused the command")
		case j.k.broken.Load():
			return "", errors.New("the command socket could not be reached")
		case time.Now().After(deadline):
			return "", errors.New("the filter took no command within 5 s")
		}
		select {
		case <-time.After(10 * time.Millisecond):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if _, err := count(200 * time.Millisecond); err != nil { // what was under way
		return "", err
	}
	all, err := count(j.span)
	if err != nil {
		return "", err
	}
	detail = fmt.Sprintf("%d frames in %v at %.3g fps, %d with every frame", low, j.span.Round(10*time.Millisecond), j.rate, all)
	return detail, rateProbeJudge(low, all)
}

// rateProbeJudge is rateProbeVerdict; a variable so that a test can have
// the test of a chain fail.
var rateProbeJudge = rateProbeVerdict

// rateChainOf names the chain of an encoder of the session with capture
// backend and the GPU chain or not.
func (h *hostSession) rateChainOf(backend string, gpu bool) rateChain {
	return rateChain{ffmpeg: h.ffmpeg, encoder: h.enc.name, backend: backend, gpu: gpu}
}

// rateProbeTick runs periodically: once the session's encoder has
// delivered for a while, it starts the test of its chain if nothing is
// known of it. The test runs beside the session, like the replacement
// encoder of a restart; a session that cannot run two encoders at once
// does not test.
func (h *hostSession) rateProbeTick(now time.Time) {
	p := h.proc
	if h.rateOff || p == nil || p.kf == nil || p.kf.inband || p.rateOK || !p.good || h.next != nil || !h.restartAt.IsZero() || h.noOverlap ||
		now.Sub(h.lastRestart) < startupGrace || now.Sub(h.rateProbeAt) < time.Minute {
		return
	}
	h.rateProbeAt = now
	chain := h.rateChainOf(p.cfg.backend, p.gpu)
	if !rateProbeBegin(chain) {
		return
	}
	k, err := newKeyForcerFor(h.ffmpeg)
	if err != nil {
		rateProbeForget(chain)
		return
	}
	rate, span := rateProbePlan(h.fps)
	k.withRate, k.rate0, k.quiet = true, rate, true
	// The command line of the encoder that runs, with the filter. argsFor
	// notes what it built for startEncoder; that stays as it was.
	cursorArgs, gpuChain, roiArgs, tenBitArgs := h.cursorArgs, h.gpuChain, h.roiArgs, h.tenBitArgs
	h.kfArgs, h.argBitrate = k, p.bitrate
	args := h.argsFor(h.spec)
	same := h.gpuChain == p.gpu
	h.kfArgs, h.argBitrate = nil, 0
	j := rateProbeJob{chain: chain, ffmpeg: h.ffmpeg, env: h.spec.env, spec: h.spec, args: args, k: k, fps: h.fps, cursor: !h.cursorArgs, flv: p.flv, rate: rate, span: span}
	h.cursorArgs, h.gpuChain, h.roiArgs, h.tenBitArgs = cursorArgs, gpuChain, roiArgs, tenBitArgs
	if !same {
		// The session's settings moved on since the encoder started: the
		// next one's chain is tested when it runs.
		k.close()
		rateProbeForget(chain)
		return
	}
	slog.Debug("desktop: testing the frame rate in place beside the session", "chain", chain.String())
	ctx := h.ctx
	go func() {
		detail, err := j.run(ctx)
		if ctx.Err() != nil {
			rateProbeForget(chain) // the session ended first
			return
		}
		rateProbeSet(chain, err, detail)
	}()
}
