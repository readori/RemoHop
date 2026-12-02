package desktop

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeHubProducer is a hub producer in memory: the test writes the frames.
type fakeHubProducer struct {
	mu      sync.Mutex
	sources []*fakeHubSource
	failMsg string // errorText of every source
	// lazyStop: stop only marks the source, so the test can still hand the
	// hub a frame from a capture that was replaced.
	lazyStop bool
}

type fakeHubSource struct {
	r       *io.PipeReader
	w       *io.PipeWriter
	msg     string
	stopped atomic.Bool
	lazy    bool
}

func (s *fakeHubSource) Read(p []byte) (int, error) { return s.r.Read(p) }
func (s *fakeHubSource) stop() {
	s.stopped.Store(true)
	if s.lazy {
		return
	}
	s.r.CloseWithError(errors.New("stopped"))
}
func (s *fakeHubSource) wait()             {}
func (s *fakeHubSource) errorText() string { return s.msg }

func (p *fakeHubProducer) producer(name string, sparse bool) hubProducer {
	return hubProducer{name: name, key: name, sparse: sparse, start: func(fps int, cursor bool) (hubSource, error) {
		r, w := io.Pipe()
		s := &fakeHubSource{r: r, w: w, msg: p.failMsg, lazy: p.lazyStop}
		p.mu.Lock()
		p.sources = append(p.sources, s)
		p.mu.Unlock()
		return s, nil
	}}
}

// current is the newest source, waiting for it to start.
func (p *fakeHubProducer) current(t *testing.T) *fakeHubSource {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		p.mu.Lock()
		n := len(p.sources)
		var s *fakeHubSource
		if n > 0 {
			s = p.sources[n-1]
		}
		p.mu.Unlock()
		if s != nil {
			return s
		}
	}
	t.Fatal("the capture did not start")
	return nil
}

// frame is a frame of size bytes filled with b.
func hubTestFrame(size int, b byte) []byte { return bytes.Repeat([]byte{b}, size) }

// readHubFrames reads raw frames of size from r for d and returns them.
func readHubFrames(t *testing.T, r *os.File, size int, d time.Duration) [][]byte {
	t.Helper()
	var out [][]byte
	r.SetReadDeadline(time.Now().Add(d))
	for {
		buf := make([]byte, size)
		if _, err := io.ReadFull(r, buf); err != nil {
			return out
		}
		out = append(out, buf)
	}
}

const hubTestW, hubTestH = 16, 8

var hubTestSize = hubTestW * hubTestH * 3 / 2

var hubProducerKeys atomic.Int32

func hubProducerKey() string { return fmt.Sprintf("producer-test-%d", hubProducerKeys.Add(1)) }

func TestSparseCaptureRepeatsTheLastFrame(t *testing.T) {
	var fp fakeHubProducer
	prod := fp.producer("fake", true)
	key := hubProducerKey()
	done := make(chan error, 1)
	var r *os.File
	var release func()
	go func() {
		var err error
		r, release, err = attachProducer(key, prod, hubTestW, hubTestH, 20, false, hubOut{})
		done <- err
	}()
	src := fp.current(t)
	if _, err := src.w.Write(hubTestFrame(hubTestSize, 7)); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	defer release()
	defer r.Close()
	// One frame from the capture, then nothing: the hub repeats it at about
	// 20 fps (one period and a half after the last, then every period).
	got := readHubFrames(t, r, hubTestSize, 600*time.Millisecond)
	if len(got) < 9 || len(got) > 14 {
		t.Fatalf("got %d frames in 600 ms of a still screen at 20 fps, want about 10", len(got))
	}
	for i, f := range got {
		if f[0] != 7 || f[len(f)-1] != 7 {
			t.Fatalf("frame %d is not the captured one", i)
		}
	}
	// A new frame from the capture replaces the repeated one.
	if _, err := src.w.Write(hubTestFrame(hubTestSize, 9)); err != nil {
		t.Fatal(err)
	}
	got = readHubFrames(t, r, hubTestSize, 300*time.Millisecond)
	if len(got) == 0 || got[len(got)-1][0] != 9 {
		t.Fatalf("after a new frame the reader got %d frames, last not the new one", len(got))
	}
}

func TestSparseCaptureNewReaderOnAStillScreen(t *testing.T) {
	var fp fakeHubProducer
	prod := fp.producer("fake", true)
	key := hubProducerKey()
	done := make(chan error, 1)
	var r1 *os.File
	var release1 func()
	go func() {
		var err error
		r1, release1, err = attachProducer(key, prod, hubTestW, hubTestH, 10, false, hubOut{})
		done <- err
	}()
	src := fp.current(t)
	src.w.Write(hubTestFrame(hubTestSize, 3))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	defer release1()
	defer r1.Close()
	// A second reader joins while the screen does not change: it must not
	// wait for a new capture frame (hubFirstWait), and it gets the picture.
	start := time.Now()
	r2, release2, err := attachProducer(key, prod, hubTestW, hubTestH, 10, false, hubOut{})
	if err != nil {
		t.Fatal(err)
	}
	defer release2()
	defer r2.Close()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("joining a still sparse capture took %v", d)
	}
	got := readHubFrames(t, r2, hubTestSize, 500*time.Millisecond)
	if len(got) == 0 || got[0][0] != 3 {
		t.Fatalf("the second reader got %d frames, want the still picture", len(got))
	}
}

func TestSteadyCaptureIsNotRepeated(t *testing.T) {
	var fp fakeHubProducer
	prod := fp.producer("fake", false)
	key := hubProducerKey()
	done := make(chan error, 1)
	var r *os.File
	var release func()
	go func() {
		var err error
		r, release, err = attachProducer(key, prod, hubTestW, hubTestH, 20, false, hubOut{})
		done <- err
	}()
	src := fp.current(t)
	src.w.Write(hubTestFrame(hubTestSize, 1))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	defer release()
	defer r.Close()
	// As before the producers: an ffmpeg capture that stalls is not
	// papered over with repeats.
	if got := readHubFrames(t, r, hubTestSize, 400*time.Millisecond); len(got) != 1 {
		t.Fatalf("got %d frames from a capture that delivered 1", len(got))
	}
}

func TestProducerFailureNamesTheCapture(t *testing.T) {
	fp := fakeHubProducer{failMsg: "no permission to record the screen"}
	prod := fp.producer("screencapturekit", true)
	done := make(chan error, 1)
	go func() {
		_, _, err := attachProducer(hubProducerKey(), prod, hubTestW, hubTestH, 10, false, hubOut{})
		done <- err
	}()
	src := fp.current(t)
	src.w.CloseWithError(io.EOF) // ends without a frame
	err := <-done
	if err == nil || !strings.Contains(err.Error(), "screencapturekit: no permission to record the screen") {
		t.Fatalf("err = %v, want the capture's name and message", err)
	}
}

func TestLastReaderLeavingStopsASparseCapture(t *testing.T) {
	var fp fakeHubProducer
	prod := fp.producer("fake", true)
	key := hubProducerKey()
	done := make(chan error, 1)
	var r *os.File
	var release func()
	go func() {
		var err error
		r, release, err = attachProducer(key, prod, hubTestW, hubTestH, 10, false, hubOut{})
		done <- err
	}()
	src := fp.current(t)
	src.w.Write(hubTestFrame(hubTestSize, 5))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	release()
	r.Close()
	for deadline := time.Now().Add(hubLinger + 2*time.Second); !src.stopped.Load(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the capture still runs after the last reader left")
		}
	}
}

func TestFrameFromAReplacedCaptureIsDropped(t *testing.T) {
	fp := fakeHubProducer{lazyStop: true}
	prod := fp.producer("fake", true)
	key := hubProducerKey()
	done := make(chan error, 1)
	var r1 *os.File
	var release1 func()
	go func() {
		var err error
		r1, release1, err = attachProducer(key, prod, hubTestW, hubTestH, 20, false, hubOut{})
		done <- err
	}()
	old := fp.current(t)
	old.w.Write(hubTestFrame(hubTestSize, 1))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	defer release1()
	defer r1.Close()
	// A reader that needs the pointer in the picture: the capture is
	// replaced.
	go func() {
		r2, release2, err := attachProducer(key, prod, hubTestW, hubTestH, 20, true, hubOut{})
		if err == nil {
			t.Cleanup(func() { release2(); r2.Close() })
		}
		done <- err
	}()
	for !old.stopped.Load() {
		time.Sleep(time.Millisecond)
	}
	var fresh *fakeHubSource
	for fresh == nil || fresh == old {
		fresh = fp.current(t)
	}
	readHubFrames(t, r1, hubTestSize, 100*time.Millisecond) // what was queued before
	// Now the old capture still hands over a frame that was in its pipe.
	if _, err := old.w.Write(hubTestFrame(hubTestSize, 0xEE)); err != nil {
		t.Fatal(err)
	}
	old.w.Close()
	time.Sleep(50 * time.Millisecond)
	fresh.w.Write(hubTestFrame(hubTestSize, 2))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got := readHubFrames(t, r1, hubTestSize, 400*time.Millisecond)
	if len(got) == 0 {
		t.Fatal("no frames after the capture was replaced")
	}
	for i, f := range got {
		if f[0] == 0xEE {
			t.Fatalf("frame %d after the replacement is the replaced capture's", i)
		}
	}
}
