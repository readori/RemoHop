package nat_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/nat/vnet"
)

// hardPeer is w.behind with what hard-NAT punching needs: spare sockets on
// the same machine, and (for a host) QUIC served on the one a punch takes
// over, as hostd does.
func (w *world) hardPeer(publicIP, privateIP string, kind vnet.NATKind, setup func(*vnet.NAT)) (*peer, *vnet.Host) {
	box := w.net.NAT(publicIP, kind)
	if kind == vnet.Symmetric {
		box.SeedPorts(7)
	}
	if setup != nil {
		setup(box)
	}
	h := box.Host(privateIP)
	p := w.peer(h)
	p.sock.ListenSpare = func() (net.PacketConn, error) { return h.Listen(0) }
	p.hard = true
	return p, h
}

// hardHint reports whether p would add the hard-NAT hint to what it tells
// the peer, read back as the peer reads it.
func hardHint(p *peer, role nat.Role) bool {
	hint, ok := p.sock.HardHint(p.natType, role)
	if !ok {
		return false
	}
	local := append(slices.Clone(p.candidates[1:]), hint)
	got, _ := nat.ReadHardHint(p.reflexive, local)
	return got
}

// serveSpares makes host serve QUIC, echoing, on every spare a punch takes
// over, as on its main socket (see serve), until the connection on it ends
// or none has come for three seconds.
func serveSpares(t *testing.T, host *peer) {
	t.Helper()
	id, err := auth.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	tlsConf, err := id.ServerTLS(testALPN, false)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(wg.Wait)
	host.sock.ServeSpare = func(pc net.PacketConn) (*nat.Socket, error) {
		sock, err := nat.NewSocket(pc)
		if err != nil {
			return nil, err
		}
		ln, err := sock.Transport().Listen(tlsConf, quicConf())
		if err != nil {
			sock.Close()
			return nil, err
		}
		wg.Go(func() {
			defer sock.Close()
			defer ln.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			q, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			for {
				s, err := q.AcceptStream(context.Background())
				if err != nil {
					return
				}
				go func() { io.Copy(s, s); s.Close() }()
			}
		})
		return sock, nil
	}
}

// A symmetric NAT that picks its ports at random and a cone, whichever side
// is the client: the spray meets one of the spares, and the session runs
// on that spare's socket.
func TestPunchHardNAT(t *testing.T) {
	t.Cleanup(nat.SetSpraySeedForTest(42))
	random := func(b *vnet.NAT) { b.SetRandomPorts(true) }
	cases := []struct {
		name         string
		client, host vnet.NATKind
		clientNAT    func(*vnet.NAT)
		hostNAT      func(*vnet.NAT)
		// hard: the path must be one hard-NAT punching found; otherwise
		// the ordinary punch gets there first.
		hard bool
		// hops widens the internet (see vnet.SetHops).
		hops int
	}{
		{"random symmetric client to port-restricted host", vnet.Symmetric, vnet.PortRestrictedCone, random, nil, true, 0},
		{"port-restricted client to random symmetric host", vnet.PortRestrictedCone, vnet.Symmetric, nil, random, true, 0},
		{"random symmetric client to full-cone host", vnet.Symmetric, vnet.FullCone, random, nil, false, 0},
		{"full-cone client to random symmetric host", vnet.FullCone, vnet.Symmetric, nil, random, false, 0},
		{"random symmetric client to restricted host", vnet.Symmetric, vnet.RestrictedCone, random, nil, false, 0},
		{"restricted client to random symmetric host", vnet.RestrictedCone, vnet.Symmetric, nil, random, false, 0},
		// A cone that remembers unsolicited packets: the spares' first
		// probes must not reach it (they open our NAT only), or the
		// ports they come from are lost to the spray.
		{"random symmetric client to conntrack host", vnet.Symmetric, vnet.ConntrackCone, random, nil, true, 8},
		{"conntrack client to random symmetric host", vnet.ConntrackCone, vnet.Symmetric, nil, random, true, 8},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			if tc.hops > 0 {
				w.net.SetHops(tc.hops)
			}
			client, ch := w.hardPeer("203.0.113.10", "192.168.1.10", tc.client, tc.clientNAT)
			host, hh := w.hardPeer("203.0.113.20", "10.0.0.20", tc.host, tc.hostNAT)
			serve(t, host)
			serveSpares(t, host)
			for _, p := range []*peer{client, host} {
				if p.predicted.Valid() {
					t.Fatalf("a prediction for a NAT with random ports: %+v", p.predicted)
				}
			}
			if !nat.UsesHardNAT(client.natType, host.natType, false, false, true) {
				t.Fatalf("NAT types %s/%s do not call for hard-NAT punching", client.natType, host.natType)
			}

			start := time.Now()
			path, err := connectPunched(t, client, host, 4*time.Second, 0)
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("connect took %s", took)
			}
			if path.Remote.Addr() != netip.MustParseAddr("203.0.113.20") {
				t.Errorf("path %s does not lead to the host's NAT", path.Remote)
			}
			if tc.hard && !path.Hard {
				t.Errorf("path %+v was not found by hard-NAT punching", path)
			}
			// Only a random symmetric client runs on a spare.
			if wantSpare := path.Hard && tc.client == vnet.Symmetric; (path.Socket != nil) != wantSpare {
				t.Errorf("session on a spare: %v, want %v", path.Socket != nil, wantSpare)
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

// Two NATs that pick their ports at random still cannot be punched; nobody
// opens spares or sprays, and the failure takes no longer than it did.
func TestPunchHardNATNotForTwoSymmetric(t *testing.T) {
	random := func(b *vnet.NAT) { b.SetRandomPorts(true) }
	w := newWorld(t)
	client, ch := w.hardPeer("203.0.113.10", "192.168.1.10", vnet.Symmetric, random)
	host, hh := w.hardPeer("203.0.113.20", "10.0.0.20", vnet.Symmetric, random)
	serve(t, host)
	serveSpares(t, host)
	if nat.UsesHardNAT(client.natType, host.natType, false, false, true) {
		t.Fatal("two symmetric NATs call for hard-NAT punching")
	}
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
	if opened > 0 || sent > 100 {
		t.Errorf("spares seen open %d times, %d probes sent: no hard-NAT punching expected", opened, sent)
	}
}

// What a peer can make us send through hard-NAT punching: a spray of at
// most MaxSpray probes, paced, only to the address the rendezvous server
// observed it at; spares that only ever send to that one address and port.
// Nothing at all for an address that is not the observed candidate.
func TestHardNATBounds(t *testing.T) {
	const proberIP = "192.0.2.50"
	observed := netip.MustParseAddrPort("203.0.113.20:40000")
	type sent struct {
		dst netip.AddrPort
		at  time.Time
	}
	cases := []struct {
		name     string
		kind     vnet.NATKind // the prober's NAT
		remote   []netip.AddrPort
		observed netip.AddrPort
		peerNAT  nat.Type
		peerHard bool
		spray    bool
		spares   bool
	}{
		{"spray", vnet.PortRestrictedCone, []netip.AddrPort{observed}, observed, nat.TypeSymmetric, true, true, false},
		{"spares", vnet.Symmetric, []netip.AddrPort{observed}, observed, nat.TypeCone, true, false, true},
		{"peer does not take part", vnet.PortRestrictedCone, []netip.AddrPort{observed}, observed, nat.TypeSymmetric, false, false, false},
		{"observed address not a candidate", vnet.PortRestrictedCone, []netip.AddrPort{observed},
			netip.MustParseAddrPort("198.51.100.99:5000"), nat.TypeSymmetric, true, false, false},
		{"private address", vnet.PortRestrictedCone, []netip.AddrPort{observed, netip.MustParseAddrPort("10.9.9.9:1")},
			netip.MustParseAddrPort("10.9.9.9:1"), nat.TypeSymmetric, true, false, false},
		{"spares towards a symmetric peer", vnet.Symmetric, []netip.AddrPort{observed}, observed, nat.TypeSymmetric, true, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			prober, ph := w.hardPeer(proberIP, "192.168.1.10", tc.kind, func(b *vnet.NAT) { b.SetRandomPorts(true) })
			var mu sync.Mutex
			var log []sent
			w.net.SetTap(func(src, dst netip.AddrPort, _ []byte) {
				if src.Addr() == netip.MustParseAddr(proberIP) && dst.Addr() != netip.MustParseAddr(serverIP) {
					mu.Lock()
					log = append(log, sent{dst, time.Now()})
					mu.Unlock()
				}
			})
			sess, err := prober.sock.PunchWith(nat.PunchConfig{Nonce: newNonce(), Role: nat.RoleClient, Remote: tc.remote,
				Lifetime: 4 * time.Second, PeerNAT: tc.peerNAT, PeerHard: tc.peerHard, Observed: tc.observed})
			if err != nil {
				t.Fatal(err)
			}
			if got := nat.SpareCount(sess); (got == nat.MaxSpares) != tc.spares || (!tc.spares && got != 0) {
				t.Errorf("%d spares open, want spares: %v", got, tc.spares)
			}
			time.Sleep(3 * time.Second) // the whole spray, and the spares' rounds
			sess.Close()
			if n := nat.SpareCount(sess); n != 0 || ph.OpenSockets() != 1 {
				t.Errorf("after the session: %d spares and %d sockets open", n, ph.OpenSockets())
			}

			mu.Lock()
			defer mu.Unlock()
			allowed := map[netip.AddrPort]bool{}
			for _, r := range tc.remote {
				allowed[r] = true
			}
			sprayed := map[netip.AddrPort]int{}
			var first, last time.Time
			toObserved := 0
			for _, s := range log {
				if s.dst == observed {
					toObserved++
				}
				if allowed[s.dst] {
					continue
				}
				if !tc.spray || s.dst.Addr() != observed.Addr() {
					t.Errorf("probed %s, which is neither a candidate nor on the observed address", s.dst)
					continue
				}
				if first.IsZero() {
					first = s.at
				}
				last = s.at
				sprayed[s.dst]++
			}
			if tc.spray {
				if len(sprayed) != nat.MaxSpray {
					t.Errorf("%d ports sprayed, want %d", len(sprayed), nat.MaxSpray)
				}
				for dst, n := range sprayed {
					if n != 1 {
						t.Errorf("%s sprayed %d times", dst, n)
					}
				}
				// 1,000 a second.
				if took := last.Sub(first); took < 1800*time.Millisecond {
					t.Errorf("%d probes sprayed in %s, faster than allowed", len(sprayed), took)
				}
			}
			// The main socket probes the candidate a few times; the
			// spares at most once per round each.
			bound := 40
			if tc.spares {
				bound += nat.MaxSpares * 7
			}
			if toObserved > bound {
				t.Errorf("%d probes to the observed address, want at most %d", toObserved, bound)
			}
			if tc.spares && toObserved < nat.MaxSpares*3 {
				t.Errorf("only %d probes to the observed address from %d spares", toObserved, nat.MaxSpares)
			}
		})
	}
}

// The spares close spareLife after they were opened, also while the punch
// session that opened them goes on.
func TestHardNATSparesExpire(t *testing.T) {
	w := newWorld(t)
	prober, ph := w.hardPeer("192.0.2.50", "192.168.1.10", vnet.Symmetric, func(b *vnet.NAT) { b.SetRandomPorts(true) })
	observed := netip.MustParseAddrPort("203.0.113.20:40000")
	sess, err := prober.sock.PunchWith(nat.PunchConfig{Nonce: newNonce(), Role: nat.RoleClient, Remote: []netip.AddrPort{observed},
		Lifetime: 20 * time.Second, PeerNAT: nat.TypeCone, PeerHard: true, Observed: observed})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if n := nat.SpareCount(sess); n != nat.MaxSpares {
		t.Fatalf("%d spares open, want %d", n, nat.MaxSpares)
	}
	time.Sleep(5500 * time.Millisecond)
	if n := nat.SpareCount(sess); n != 0 || ph.OpenSockets() != 1 {
		t.Fatalf("%d spares and %d sockets still open", n, ph.OpenSockets())
	}
}

func TestReadHardHint(t *testing.T) {
	refl := netip.MustParseAddrPort("203.0.113.7:40000")
	lan := netip.MustParseAddrPort("192.168.1.10:5000")
	v6 := netip.MustParseAddrPort("[2001:db8::7]:5000")
	for name, tc := range map[string]struct {
		local []netip.AddrPort
		hint  bool
		rest  []netip.AddrPort
	}{
		"hint":              {[]netip.AddrPort{lan, v6, refl}, true, []netip.AddrPort{lan, v6}},
		"hint alone":        {[]netip.AddrPort{refl}, true, []netip.AddrPort{}},
		"none":              {[]netip.AddrPort{lan, v6}, false, []netip.AddrPort{lan, v6}},
		"empty":             {nil, false, nil},
		"not at the end":    {[]netip.AddrPort{refl, lan}, false, []netip.AddrPort{refl, lan}},
		"another port":      {[]netip.AddrPort{lan, netip.MustParseAddrPort("203.0.113.7:40001")}, false, nil},
		"another address":   {[]netip.AddrPort{lan, netip.MustParseAddrPort("203.0.113.8:40000")}, false, nil},
		"before prediction": {[]netip.AddrPort{lan, refl}, true, []netip.AddrPort{lan}},
	} {
		got, rest := nat.ReadHardHint(refl, tc.local)
		want := tc.rest
		if want == nil {
			want = tc.local
		}
		if got != tc.hint || !slices.Equal(rest, want) {
			t.Errorf("%s: ReadHardHint(%v) = %v, %v; want %v, %v", name, tc.local, got, rest, tc.hint, want)
		}
	}
	// Over IPv6 there is none.
	refl6 := netip.MustParseAddrPort("[2001:db8::7]:40000")
	if got, _ := nat.ReadHardHint(refl6, []netip.AddrPort{refl6}); got {
		t.Error("IPv6 hint read")
	}
}

// waitFor waits up to ten seconds for cond; state says what it was.
func waitFor(t *testing.T, cond func() bool, state func() string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met in time: %s", state())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
