package nat_test

import (
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/nat/vnet"
)

// Two symmetric NATs that hand out their ports in sequence, both sides
// taking part (joint.go): the host's window and the client's spares meet,
// also when other traffic behind either NAT has taken some ports since the
// measurement, and the session runs on the client's spare to the host's
// main socket.
func TestPunchJoint(t *testing.T) {
	t.Cleanup(nat.SetSpareLimitForTest(16 * nat.JointSpares))
	t.Cleanup(func() { checkBudgetWhole(t) })
	cases := []struct {
		name                     string
		clientStep, hostStep     int
		clientBurn, hostBurn     int
		clientLatency, hostDelay time.Duration
	}{
		{name: "+1 and +1", clientStep: 1, hostStep: 1},
		{name: "+2 client, +1 host", clientStep: 2, hostStep: 1},
		{name: "+1 client, +2 host", clientStep: 1, hostStep: 2},
		{name: "counting down", clientStep: -3, hostStep: 4},
		{name: "traffic behind the client's NAT", clientStep: 1, hostStep: 1, clientBurn: 3},
		{name: "traffic behind the host's NAT", clientStep: 1, hostStep: 1, hostBurn: 5},
		{name: "traffic behind both", clientStep: 2, hostStep: 1, clientBurn: 4, hostBurn: 11},
		{name: "most the client's slack covers", clientStep: 1, hostStep: 1, clientBurn: nat.JointClientSlack},
		{name: "most the host's slack covers", clientStep: 1, hostStep: 1, hostBurn: nat.JointHostSlack},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.net.SetLatency(10 * time.Millisecond)
			client, ch, cb := w.jointPeer("203.0.113.10", "192.168.1.10", tc.clientStep)
			host, hh, hb := w.jointPeer("203.0.113.20", "10.0.0.20", tc.hostStep)
			serve(t, host)
			cb.Burn(tc.clientBurn)
			hb.Burn(tc.hostBurn)
			if !nat.UsesJointPrediction(client.natType, host.natType, true, true, true) {
				t.Fatalf("NAT types %s/%s with predictions %+v/%+v do not call for joint prediction",
					client.natType, host.natType, client.predicted, host.predicted)
			}
			start := time.Now()
			path, err := connectPunched(t, client, host, 4*time.Second, 30*time.Millisecond)
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			if took := time.Since(start); took > 1500*time.Millisecond {
				t.Errorf("connect took %s", took)
			}
			if path.Remote.Addr() != netip.MustParseAddr("203.0.113.20") || path.Socket == nil || !path.Predicted || path.Hard {
				t.Errorf("path %+v, want one on a spare to the host's NAT, found by joint prediction", path)
			}
			// Every spare is closed once the punch is over, and the one
			// the connection ran on once it has ended.
			waitFor(t, func() bool { return ch.OpenSockets() == 1 && hh.OpenSockets() == 1 },
				func() string {
					return fmt.Sprintf("open sockets: client %d, host %d", ch.OpenSockets(), hh.OpenSockets())
				})
		})
	}
}

// jointPeer is w.hardPeer behind a symmetric NAT that hands out its ports
// with the given stride.
func (w *world) jointPeer(publicIP, privateIP string, step int) (*peer, *vnet.Host, *vnet.NAT) {
	var box *vnet.NAT
	p, h := w.hardPeer(publicIP, privateIP, vnet.Symmetric, func(b *vnet.NAT) {
		b.SetPortStep(step)
		box = b
	})
	if !p.predicted.Valid() || p.predicted.Step != step {
		w.t.Fatalf("prediction %+v, want stride %d", p.predicted, step)
	}
	return p, h, box
}

// What does not take the joint way: a side without the hint (an older
// peer), and a NAT whose ports cannot be predicted. Nobody opens spares or
// probes a window, and the punch fails as quickly as it did.
func TestPunchJointNotWithout(t *testing.T) {
	cases := []struct {
		name                     string
		clientOlder, hostOlder   bool
		clientRandom, hostRandom bool
	}{
		{name: "older client", clientOlder: true},
		{name: "older host", hostOlder: true},
		{name: "random client", clientRandom: true},
		{name: "random host", hostRandom: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			setup := func(random bool) func(*vnet.NAT) {
				return func(b *vnet.NAT) { b.SetRandomPorts(random) }
			}
			client, ch := w.hardPeer("203.0.113.10", "192.168.1.10", vnet.Symmetric, setup(tc.clientRandom))
			host, hh := w.hardPeer("203.0.113.20", "10.0.0.20", vnet.Symmetric, setup(tc.hostRandom))
			client.older, host.older = tc.clientOlder, tc.hostOlder
			serve(t, host)
			var mu sync.Mutex
			sent := 0
			w.net.SetTap(func(src, dst netip.AddrPort, _ []byte) {
				if dst.Addr() != netip.MustParseAddr(serverIP) {
					mu.Lock()
					sent++
					mu.Unlock()
				}
			})
			opened := 0
			for _, h := range []*vnet.Host{ch, hh} {
				go func() {
					for range 20 {
						time.Sleep(50 * time.Millisecond)
						if h.OpenSockets() > 1 {
							mu.Lock()
							opened++
							mu.Unlock()
						}
					}
				}()
			}
			start := time.Now()
			_, err := connectPunched(t, client, host, 1200*time.Millisecond, 0)
			if !errors.Is(err, nat.ErrNoPath) {
				t.Fatalf("err = %v, want ErrNoPath", err)
			}
			if took := time.Since(start); took > 2200*time.Millisecond {
				t.Errorf("failure took %s", took)
			}
			mu.Lock()
			defer mu.Unlock()
			if opened > 0 || sent > 60 {
				t.Errorf("spares seen open %d times, %d probes sent: no joint punching expected", opened, sent)
			}
		})
	}
}

// Past what the slack covers, the two sides do not meet: the meeting point
// is the one joint.go computes, not luck.
func TestPunchJointBeyondSlack(t *testing.T) {
	t.Cleanup(nat.SetSpareLimitForTest(4 * nat.JointSpares))
	t.Cleanup(func() { checkBudgetWhole(t) })
	for _, tc := range []struct {
		name                 string
		clientBurn, hostBurn int
	}{
		{"behind the client's NAT", nat.JointClientSlack + 1, 0},
		{"behind the host's NAT", 0, nat.JointHostSlack + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			client, _, cb := w.jointPeer("203.0.113.10", "192.168.1.10", 1)
			host, _, hb := w.jointPeer("203.0.113.20", "10.0.0.20", 1)
			serve(t, host)
			cb.Burn(tc.clientBurn)
			hb.Burn(tc.hostBurn)
			if _, err := connectPunched(t, client, host, 1500*time.Millisecond, 0); !errors.Is(err, nat.ErrNoPath) {
				t.Fatalf("err = %v, want ErrNoPath", err)
			}
		})
	}
}

// What a peer can make us send for joint prediction: a host probes only the
// window of the client's predicted ports, on the address the server
// observed the client at, a few times each; a client's spares, JointSpares
// of them, send only to one predicted port of the host, a few times each.
// A host takes part in at most MaxHostHard such punches at once.
func TestJointBounds(t *testing.T) {
	t.Cleanup(nat.SetSpareLimitForTest(4 * nat.JointSpares))
	const peerIP = "203.0.113.50"
	observed := netip.MustParseAddrPort(peerIP + ":40000")
	pred := nat.Prediction{IP: observed.Addr(), Last: 40001, Step: 1}
	for _, role := range []nat.Role{nat.RoleHost, nat.RoleClient} {
		name := map[nat.Role]string{nat.RoleHost: "host", nat.RoleClient: "client"}[role]
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			me, h, _ := w.jointPeer("203.0.113.20", "10.0.0.20", 1)
			var mu sync.Mutex
			to := map[netip.AddrPort]int{}
			w.net.SetTap(func(src, dst netip.AddrPort, _ []byte) {
				if src.Addr() == netip.MustParseAddr("203.0.113.20") && dst.Addr() != netip.MustParseAddr(serverIP) {
					mu.Lock()
					to[dst]++
					mu.Unlock()
				}
			})
			punch := func() *nat.Session {
				sess, err := me.sock.PunchWith(nat.PunchConfig{Nonce: newNonce(), Role: role, Remote: []netip.AddrPort{observed},
					Lifetime: 10 * time.Second, Predicted: pred, PeerNAT: nat.TypeSymmetric, PeerHard: true, Observed: observed})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(sess.Close)
				return sess
			}
			sess := punch()
			if !sess.Hard() {
				t.Fatal("the punch does not take part")
			}
			if role == nat.RoleClient {
				if n := nat.SpareCount(sess); n != nat.JointSpares {
					t.Errorf("%d spares, want %d", n, nat.JointSpares)
				}
			} else {
				for range nat.MaxHostHard - 1 {
					punch()
				}
				if extra := punch(); extra.Hard() {
					t.Error("a host takes part in more punches at once than it may")
				}
				if n := h.OpenSockets(); n != 1 {
					t.Errorf("a host opened %d sockets", n)
				}
			}
			time.Sleep(3 * time.Second) // every pass and every round
			mu.Lock()
			defer mu.Unlock()
			window := map[netip.AddrPort]bool{}
			for k := 1 + nat.JointClientSlack; k <= 1+nat.JointClientSlack+nat.JointHostSlack; k++ {
				window[netip.AddrPortFrom(pred.IP, pred.Port(k))] = true
			}
			target := netip.AddrPortFrom(pred.IP, pred.Port(1+nat.JointHostSlack))
			for dst, n := range to {
				switch {
				case dst == observed:
					// The ordinary probes, from the main socket.
				case role == nat.RoleHost && window[dst]:
					// Two low-TTL probes, which the NAT forwards, and two
					// passes with the normal TTL, per punch.
					if n > 4*nat.MaxHostHard {
						t.Errorf("%s probed %d times", dst, n)
					}
				case role == nat.RoleClient && dst == target:
					// A round of four per spare.
					if n > 4*nat.JointSpares {
						t.Errorf("%s probed %d times", dst, n)
					}
				default:
					t.Errorf("probed %s %d times, which is neither the candidate nor allowed for a %s", dst, n, name)
				}
			}
			if role == nat.RoleHost && len(to) != len(window)+1 {
				t.Errorf("%d addresses probed, want the window of %d and the candidate", len(to), len(window))
			}
		})
	}
	checkBudgetWhole(t)
}

// HardHint: a symmetric NAT with a prediction offers to take part, as a
// client only with room for spares and a way to open them.
func TestJointHardHint(t *testing.T) {
	w := newWorld(t)
	p, _, _ := w.jointPeer("203.0.113.20", "10.0.0.20", 1)
	if !hardHint(p, nat.RoleHost) || !hardHint(p, nat.RoleClient) {
		t.Error("no hint from a symmetric NAT with a prediction")
	}
	restore := nat.SetSpareLimitForTest(0)
	if hardHint(p, nat.RoleClient) {
		t.Error("a client offers without room for spares")
	}
	if !hardHint(p, nat.RoleHost) {
		t.Error("a host needs no spares for its part")
	}
	restore()
	p.sock.ListenSpare = nil
	if hardHint(p, nat.RoleClient) {
		t.Error("a client offers without a way to open spares")
	}
}
