package web

import (
	"context"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/peer/peertest"
)

// The gateway dials from goroutines of its own, which may outlive the test
// that started them. A pair that cannot be made is an error for the
// gateway, never a failure through t: t.Fatal from such a goroutine after
// the test had completed panicked the whole package's run
// ("Fail in goroutine after TestConnectFlowAndErrors has completed:
// peertest: dial: context deadline exceeded").
func TestTryPairReturnsErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var cleanups int
	c, h, err := peertest.TryPairOpts(ctx, func(func()) { cleanups++ }, peer.HostServices, peertest.Options{})
	if err == nil || c != nil || h != nil {
		t.Fatalf("pair with a done context: %v %v %v", c, h, err)
	}
	if cleanups != 0 {
		t.Errorf("%d cleanups handed over for a pair that failed; it closes its own", cleanups)
	}
}

// A pair made after the test's cleanups started is closed at once, not
// registered with t.
func TestDialerClosesLatePairs(t *testing.T) {
	var d *dialer
	t.Run("test", func(st *testing.T) {
		d = &dialer{t: st}
		c, err := d.dial(context.Background(), DialRequest{Target: "1", Password: "hostpw"})
		if err != nil || c == nil {
			st.Fatalf("dial: %v", err)
		}
	})
	// The inner test is over: its cleanup closed its pair and marked the
	// dialer over. A dial that had got past that check before is made to
	// finish now, as one still running in the gateway would.
	if !d.over.Load() {
		t.Fatal("the dialer is not over after its test ended")
	}
	c, h, err := peertest.TryPairOpts(context.Background(), d.cleanup, peer.HostServices, peertest.Options{})
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	select {
	case <-c.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a pair made after the test ended is still open")
	}
	select {
	case <-h.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("its host end is still open")
	}
	if _, err := d.dial(context.Background(), DialRequest{Target: "1", Password: "hostpw"}); err == nil {
		t.Error("a dial after the test ended succeeded")
	}
}
