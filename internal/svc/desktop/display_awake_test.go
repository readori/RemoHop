package desktop

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// The display is asked for when the first session starts, before anything
// else, again and again while sessions run, and no more once the last one
// has ended; a second session beside the first asks nothing of its own.
func TestDisplayKeeper(t *testing.T) {
	var n atomic.Int64
	k := &displayKeeper{every: 20 * time.Millisecond, require: func() error { n.Add(1); return nil }}
	if k.justAsked(time.Minute) {
		t.Error("asked for the display with no session")
	}
	first := k.hold()
	if n.Load() != 1 {
		t.Fatalf("asked %d times when the first session started, want once before it goes on", n.Load())
	}
	if !k.justAsked(time.Minute) {
		t.Error("the first session's request is not known to be recent")
	}
	second := k.hold()
	if n.Load() != 1 {
		t.Errorf("a second session asked again at its start: %d", n.Load())
	}
	waitFor(t, "the request to be repeated", func() bool { return n.Load() >= 4 })
	first()
	first() // twice is once
	at := n.Load()
	waitFor(t, "the request to go on for the second session", func() bool { return n.Load() >= at+2 })
	second()
	time.Sleep(30 * time.Millisecond) // one that was under way
	at = n.Load()
	time.Sleep(100 * time.Millisecond)
	if got := n.Load(); got != at {
		t.Errorf("asked %d more times after the last session ended", got-at)
	}
	if k.justAsked(time.Minute) {
		t.Error("asked for the display with no session")
	}
	// The next session starts over.
	defer k.hold()()
	if got := n.Load(); got != at+1 {
		t.Errorf("the next session asked %d times at its start, want once", got-at)
	}
}

// A request that fails does not stop the session or the next request.
func TestDisplayKeeperFails(t *testing.T) {
	var n atomic.Int64
	k := &displayKeeper{every: 10 * time.Millisecond, require: func() error { n.Add(1); return errors.New("test: no") }}
	defer k.hold()()
	waitFor(t, "the request to be tried again", func() bool { return n.Load() >= 3 })
}

// A test of the capture that fails right after the display was asked for
// is run again, until it works or the tries are used up; one that fails at
// any other time is not.
func TestAfterWake(t *testing.T) {
	failing := errors.New("test: Desktop duplication access denied")
	for _, c := range []struct {
		name     string
		woke     bool
		failures int
		wantRuns int
		wantErr  bool
		tries    int
	}{
		{"works at once", true, 0, 1, false, 2},
		{"fails with the display on all along", false, 5, 1, true, 2},
		{"works once the display is back", true, 1, 2, false, 2},
		{"works on the last try", true, 2, 3, false, 2},
		{"never works", true, 5, 3, true, 2},
	} {
		runs := 0
		out, err := afterWake(func() ([]byte, error) {
			runs++
			if runs <= c.failures {
				return []byte("no"), failing
			}
			return []byte("ok"), nil
		}, func() bool { return c.woke }, c.tries, time.Millisecond)
		if runs != c.wantRuns || (err != nil) != c.wantErr {
			t.Errorf("%s: %d runs, err %v; want %d runs, err %v", c.name, runs, err, c.wantRuns, c.wantErr)
		}
		if want := map[bool]string{true: "no", false: "ok"}[c.wantErr]; string(out) != want {
			t.Errorf("%s: output %q, want the last run's %q", c.name, out, want)
		}
	}
}
