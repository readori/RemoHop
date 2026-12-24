package desktop

import (
	"log/slog"
	"sync"
	"time"
)

// displayKeeper keeps a host's display on for as long as a remote desktop
// session runs, where the system only takes a request that lasts for one
// idle time (Windows, display_awake_windows.go): require is made when the
// first session starts, before it looks for a capture, and every `every`
// from then on until the last one ends.
type displayKeeper struct {
	require func() error
	every   time.Duration

	mu     sync.Mutex
	users  int
	stop   chan struct{}
	since  time.Time // when the first of the sessions that run started
	failed bool      // require's failure is in the log
}

// hold is keepDisplayOn: the returned function lets go.
func (k *displayKeeper) hold() func() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.users == 0 {
		k.since = time.Now()
		k.ask()
		stop := make(chan struct{})
		k.stop = stop
		go func() {
			t := time.NewTicker(k.every)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					k.mu.Lock()
					if k.stop == stop {
						k.ask()
					}
					k.mu.Unlock()
				}
			}
		}()
	}
	k.users++
	var once sync.Once
	return func() {
		once.Do(func() {
			k.mu.Lock()
			defer k.mu.Unlock()
			if k.users--; k.users == 0 {
				close(k.stop)
				k.stop = nil
			}
		})
	}
}

// ask makes the request; a failure is logged once until it works again.
func (k *displayKeeper) ask() {
	err := k.require()
	if err != nil && !k.failed {
		slog.Warn("desktop: cannot keep the display on for the remote desktop", "err", err)
	}
	k.failed = err != nil
}

// justAsked reports whether the first of the running sessions started
// within d: a display that was off may still be coming back on.
func (k *displayKeeper) justAsked(d time.Duration) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.users > 0 && time.Since(k.since) < d
}

// afterWake runs a test of the capture again, up to tries times with wait
// in between, while it fails and woke says the display was asked for just
// now. A display that Windows had turned off takes a moment to come back,
// and Desktop Duplication fails at once until it has.
func afterWake(run func() ([]byte, error), woke func() bool, tries int, wait time.Duration) ([]byte, error) {
	out, err := run()
	for ; err != nil && tries > 0 && woke(); tries-- {
		time.Sleep(wait)
		out, err = run()
	}
	return out, err
}
