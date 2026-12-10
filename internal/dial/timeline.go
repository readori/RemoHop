package dial

import (
	"log/slog"
	"sync"
	"time"
)

// timeline records when each step of a dial ended, for the debug log
// ("connect timing", shown by `remohop -v`) and for tests that measure
// where the time goes. A step's time is from the end of the step before.
type timeline struct {
	mu    sync.Mutex
	start time.Time
	steps []step
}

// step is one step of a dial and when it ended, from the dial's start.
type step struct {
	name string
	at   time.Duration
}

// The steps, in the order they normally happen.
const (
	stepRendezvous   = "rendezvous"   // the connection to the rendezvous server is up
	stepNAT          = "nat"          // this side's NAT type is known
	stepIntroduction = "introduction" // the host answered through the server
	stepPath         = "path"         // the first direct path answered a probe
	stepRelayStart   = "relay-start"  // the relay is being set up alongside the punch
	stepRelay        = "relay"        // the relayed QUIC connection is up
	stepQUIC         = "quic"         // the QUIC connection to the host is up
	stepLogin        = "login"        // the host has logged us in
)

func newTimeline() *timeline { return &timeline{start: time.Now()} }

// mark records that a step has just ended. A step that happens again (a
// second punch, a login after a wrong password) is recorded again.
func (tl *timeline) mark(name string) {
	tl.mu.Lock()
	tl.steps = append(tl.steps, step{name, time.Since(tl.start)})
	tl.mu.Unlock()
}

// snapshot returns the steps recorded so far.
func (tl *timeline) snapshot() []step {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	return append([]step(nil), tl.steps...)
}

// log writes the steps to the debug log, each with how long it took.
func (tl *timeline) log(l *slog.Logger, target string) {
	steps := tl.snapshot()
	args := []any{"target", target}
	var prev time.Duration
	for _, s := range steps {
		args = append(args, s.name, (s.at - prev).Round(time.Millisecond).String())
		prev = s.at
	}
	args = append(args, "total", prev.Round(time.Millisecond).String())
	l.Debug("connect timing", args...)
	if testHookTimeline != nil {
		testHookTimeline(steps)
	}
}

// testHookTimeline, when set (by tests), receives the steps of each dial
// that ended in a session.
var testHookTimeline func([]step)
