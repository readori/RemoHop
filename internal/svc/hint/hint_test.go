package hint

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/peer/peertest"
)

type rig struct {
	client *peer.Conn
	mu     sync.Mutex
	got    []string
	on     bool
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{on: true}
	reg := peer.HostServices.Wrapped(func(string, peer.Handler) peer.Handler { return nil })
	reg.Handle(ServiceName, Handler(func(c *peer.Conn, text string) error {
		r.mu.Lock()
		r.got = append(r.got, text)
		r.mu.Unlock()
		return nil
	}, func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.on }))
	r.client, _ = peertest.PairWith(t, reg)
	return r
}

func (r *rig) delivered() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.got...)
}

func (r *rig) send(text string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return Send(ctx, r.client, text)
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func fakeClock(t *testing.T) *clock {
	c := &clock{t: time.Unix(1000, 0)}
	old := now
	now = func() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
	t.Cleanup(func() { now = old })
	return c
}

func TestHintDelivered(t *testing.T) {
	fakeClock(t)
	r := newRig(t)
	if err := r.send("  look here  "); err != nil {
		t.Fatal(err)
	}
	if g := r.delivered(); len(g) != 1 || g[0] != "look here" {
		t.Fatalf("got %q", g)
	}
}

func TestHintLength(t *testing.T) {
	clk := fakeClock(t)
	r := newRig(t)
	if err := r.send(strings.Repeat("é", 121)); !errors.Is(err, ErrTooLong) {
		t.Fatalf("121 runes: %v", err)
	}
	clk.advance(10 * time.Second)
	if err := r.send(strings.Repeat("é", 120)); err != nil {
		t.Fatalf("120 runes: %v", err)
	}
}

func TestHintRateLimit(t *testing.T) {
	clk := fakeClock(t)
	r := newRig(t)
	if err := r.send("one"); err != nil {
		t.Fatal(err)
	}
	if err := r.send("two"); !errors.Is(err, ErrTooFast) {
		t.Fatalf("second: %v", err)
	}
	clk.advance(MinInterval + time.Millisecond)
	if err := r.send("three"); err != nil {
		t.Fatalf("after wait: %v", err)
	}
}

func TestHintOff(t *testing.T) {
	fakeClock(t)
	r := newRig(t)
	r.mu.Lock()
	r.on = false
	r.mu.Unlock()
	if err := r.send("hi"); !errors.Is(err, ErrOff) {
		t.Fatalf("got %v", err)
	}
}

func TestHintStripsControl(t *testing.T) {
	fakeClock(t)
	r := newRig(t)
	if err := r.send("a\x1b[2Jb\x00c"); err != nil {
		t.Fatal(err)
	}
	if g := r.delivered(); len(g) != 1 || strings.ContainsAny(g[0], "\x1b\x00") {
		t.Fatalf("got %q", g)
	}
}

func TestHintEmpty(t *testing.T) {
	fakeClock(t)
	r := newRig(t)
	for _, text := range []string{"", "   ", "\u200b\x00"} {
		if err := r.send(text); !errors.Is(err, ErrEmpty) {
			t.Fatalf("%q: %v", text, err)
		}
	}
	if g := r.delivered(); len(g) != 0 {
		t.Fatalf("delivered %q", g)
	}
}

// The rate limiter forgets a connection when it ends.
func TestHintLimiterForgetsEndedConn(t *testing.T) {
	tracked := func() int {
		limMu.Lock()
		defer limMu.Unlock()
		return len(last)
	}
	waitTracked := func(want int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); tracked() != want; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("tracked %d, want %d", tracked(), want)
			}
		}
	}
	waitTracked(0) // the connections of earlier tests have ended
	fakeClock(t)
	r := newRig(t)
	if err := r.send("one"); err != nil {
		t.Fatal(err)
	}
	if n := tracked(); n != 1 {
		t.Fatalf("tracked %d", n)
	}
	r.client.Close()
	waitTracked(0)
}
