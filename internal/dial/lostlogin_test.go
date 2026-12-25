package dial

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
)

// A login that was lost on the way is made again over the path the dial
// had found, whatever kind of path that is: the relay's session, or the
// hole in the NATs, is still there when the host hangs up, so the second
// login needs no second rendezvous. (Going through all of it again takes
// the four seconds redial waits for the old path first.)
func TestLostLoginKeepsThePath(t *testing.T) {
	if testing.Short() {
		t.Skip("dials over the virtual network")
	}
	const wait = 300 * time.Millisecond
	t.Cleanup(hostd.SetHelloTimeoutForTest(wait))
	oldCS, oldHS, oldCH, oldLoss := timingClientServer, timingHostServer, timingClientHost, timingLoss
	timingClientServer, timingHostServer, timingClientHost, timingLoss = 5*time.Millisecond, 5*time.Millisecond, 10*time.Millisecond, 0
	t.Cleanup(func() {
		timingClientServer, timingHostServer, timingClientHost, timingLoss = oldCS, oldHS, oldCH, oldLoss
		testHookLogin = nil
	})

	for _, c := range []struct {
		name, pair string
		path       Path
	}{
		{"punched", "full cone / full cone", PathPunched},
		{"relayed by the server", "port-restricted pair, UDP between them blocked", PathRelayed},
		{"relayed by a node", "port-restricted pair, UDP between them blocked, near relay node", PathRelayed},
	} {
		t.Run(c.name, func(t *testing.T) {
			var pair timingPair
			for _, p := range timingPairs() {
				if p.name == c.pair {
					pair = p
				}
			}
			if pair.name == "" {
				t.Fatalf("no pair %q", c.pair)
			}
			var tries atomic.Int32
			testHookLogin = func() {
				if tries.Add(1) == 1 {
					// The host hears nothing of this login for as long
					// as it waits, and hangs up.
					time.Sleep(wait + 400*time.Millisecond)
				}
			}
			r, err := timeOneDial(t, pair)
			if err != nil {
				t.Fatalf("a dial whose first login was lost: %v", err)
			}
			if r.path != c.path {
				t.Errorf("path %s, want %s", r.path, c.path)
			}
			if got := tries.Load(); got != 2 {
				t.Errorf("%d logins, want 2", got)
			}
			t.Logf("%s: connected after %v with two logins", r.path, r.total.Round(time.Millisecond))
			if r.total > 4*time.Second {
				t.Errorf("the dial took %v: the second login did not go over the path the first one had", r.total.Round(time.Millisecond))
			}
		})
	}
}
