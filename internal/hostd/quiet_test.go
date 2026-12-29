package hostd_test

import (
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
)

// A paired client that is connected with nothing going on is marked, so
// that nothing waits for it to leave; one that logged in with a password
// never is, because it may have to ask again.
func TestQuietSessions(t *testing.T) {
	// Restored when the host has stopped (cleanups run last to first).
	t.Cleanup(hostd.SetQuietTiming(100*time.Millisecond, 10*time.Millisecond))
	h := startHost(t, hostd.Config{})
	dir := t.TempDir()
	guest, err := dial.Dial(testCtx(t), h.Addr().String(), dial.Options{Dir: dir, Password: h.Password(), Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	p, err := hostd.Pair(testCtx(t), guest, hostd.PairRequest{Name: "agent"})
	if err != nil {
		t.Fatal(err)
	}
	if err := dial.SavePairing(dial.InfoOf(guest), p, "", dir); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if st := h.Status(); st.Busy() != 1 || st.Clients[0].Quiet {
		t.Errorf("a password client with nothing going on: %d busy, %+v", st.Busy(), st.Clients)
	}
	guest.Close()
	waitUntil(t, "the guest to leave", 5*time.Second, func() bool { return len(h.Sessions()) == 0 })

	c, err := dial.Dial(testCtx(t), h.Addr().String(), dial.Options{Dir: dir, Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	busy := func(n int) func() bool {
		return func() bool { st := h.Status(); return st.Sessions == 1 && st.Busy() == n }
	}
	if !busy(1)() {
		t.Error("a client that just connected is not busy")
	}
	if _, err := hostd.Ping(testCtx(t), c, hostd.PingOptions{Count: 1}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the client to be quiet", 5*time.Second, busy(0))
	done := make(chan error, 1)
	go func() {
		_, err := hostd.Ping(testCtx(t), c, hostd.PingOptions{Count: 3, Interval: 300 * time.Millisecond})
		done <- err
	}()
	waitUntil(t, "the client to be busy again", 5*time.Second, busy(1))
	if err := <-done; err != nil {
		t.Error(err)
	}
}
