package dial

import (
	"net/netip"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/nat/vnet"
	"github.com/readori/RemoHop/internal/signal"
)

// A symmetric NAT that picks its ports at random and a port-restricted
// cone, whichever side is the client: with both sides taking part in
// hard-NAT punching (internal/nat, hard.go) the whole stack connects
// directly, through an unchanged rendezvous server that offers a relay,
// which the direct path beats.
func TestEndToEndHardNAT(t *testing.T) {
	t.Cleanup(nat.SetSpraySeedForTest(42))
	t.Cleanup(nat.SetSpareLimitForTest(512)) // both cases at once, whatever the file limit
	random := func(b *vnet.NAT) { b.SetRandomPorts(true); b.SeedPorts(7) }
	for _, tc := range []struct {
		name               string
		client, host       vnet.NATKind
		clientNAT, hostNAT func(*vnet.NAT)
	}{
		{"random symmetric client to port-restricted host", vnet.Symmetric, vnet.PortRestrictedCone, random, nil},
		{"port-restricted client to random symmetric host", vnet.PortRestrictedCone, vnet.Symmetric, nil, random},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := relayWorld(t, &signal.RelayConfig{})
			box := func(ip string, kind vnet.NATKind, setup func(*vnet.NAT)) *vnet.NAT {
				b := w.net.NAT(ip, kind)
				if setup != nil {
					setup(b)
				}
				return b
			}
			hh := box("203.0.113.20", tc.host, tc.hostNAT).Host("10.0.0.20")
			host := startHost(t, hostd.Config{
				Signal:      vnetSignal,
				PacketConn:  hh.MustListen(0),
				Locals:      func() []netip.Addr { return []netip.Addr{hh.Addr()} },
				ListenSpare: listenOn(hh),
			})
			ch := box("203.0.113.10", tc.client, tc.clientNAT).Host("192.168.1.10")
			opts := w.options(ch, host.Password())
			opts.PacketConn.Close() // sockets come from Listen instead
			opts.PacketConn, opts.Listen, opts.PunchTime = nil, listenOn(ch), 0
			start := time.Now()
			conn, err := Dial(testCtx(t), host.ID(), opts)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			took := time.Since(start)
			info := InfoOf(conn)
			if info.Path != PathPunched || info.Remote.Addr() != netip.MustParseAddr("203.0.113.20") {
				t.Fatalf("path %s to %s, want punched to the host's NAT", info.Path, info.Remote)
			}
			if took > 3*time.Second {
				t.Errorf("connect took %s", took)
			}
			echo(t, conn)
			sessions := host.Sessions()
			if len(sessions) != 1 || sessions[0].Remote.Addr() != netip.MustParseAddr("203.0.113.10") {
				t.Errorf("host sessions: %+v", sessions)
			}
			// The client's sockets, the spare its session ran on among
			// them, are all closed with the session.
			conn.Close()
			deadline := time.Now().Add(5 * time.Second)
			for ch.OpenSockets() != 0 && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if n := ch.OpenSockets(); n != 0 {
				t.Errorf("%d of the client's sockets still open", n)
			}
		})
	}
}

// Two symmetric NATs that both pick their ports at random, both able to
// open spares: hard-NAT punching cannot help, so nothing changes. The relay
// is set up at once, as between any two symmetric NATs.
func TestHardNATNotBetweenTwoSymmetric(t *testing.T) {
	w := relayWorld(t, &signal.RelayConfig{})
	random := func(ip string) *vnet.NAT {
		b := w.net.NAT(ip, vnet.Symmetric)
		b.SetRandomPorts(true)
		return b
	}
	hh := random("203.0.113.20").Host("10.0.0.20")
	host := startHost(t, hostd.Config{
		Signal:      vnetSignal,
		PacketConn:  hh.MustListen(0),
		Locals:      func() []netip.Addr { return []netip.Addr{hh.Addr()} },
		ListenSpare: listenOn(hh),
	})
	ch := random("203.0.113.10").Host("192.168.1.10")
	opts := w.options(ch, host.Password())
	opts.PacketConn.Close() // sockets come from Listen instead
	opts.PacketConn, opts.Listen, opts.PunchTime = nil, listenOn(ch), 0
	most := 0
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(20 * time.Millisecond):
			}
			if n := ch.OpenSockets() + hh.OpenSockets(); n > most {
				most = n
			}
		}
	}()
	start := time.Now()
	conn, err := Dial(testCtx(t), host.ID(), opts)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if took := time.Since(start); took > 2500*time.Millisecond {
		t.Errorf("relayed connect took %s", took)
	}
	if InfoOf(conn).Path != PathRelayed {
		t.Fatalf("path %s", InfoOf(conn).Path)
	}
	echo(t, conn)
	done <- struct{}{}
	if most > 2 {
		t.Errorf("%d sockets open at once: spares were opened", most)
	}
}

// With no room for spares in the process (see internal/nat, hard.go), a
// random symmetric client does not offer hard-NAT punching, and reaches a
// port-restricted host through the relay as it did before there was any.
func TestHardNATNoSparesRelays(t *testing.T) {
	t.Cleanup(nat.SetSpareLimitForTest(0))
	w := relayWorld(t, &signal.RelayConfig{})
	hb := w.net.NAT("203.0.113.20", vnet.PortRestrictedCone)
	hh := hb.Host("10.0.0.20")
	host := startHost(t, hostd.Config{
		Signal:      vnetSignal,
		PacketConn:  hh.MustListen(0),
		Locals:      func() []netip.Addr { return []netip.Addr{hh.Addr()} },
		ListenSpare: listenOn(hh),
	})
	cb := w.net.NAT("203.0.113.10", vnet.Symmetric)
	cb.SetRandomPorts(true)
	ch := cb.Host("192.168.1.10")
	opts := w.options(ch, host.Password())
	opts.PacketConn.Close() // sockets come from Listen instead
	opts.PacketConn, opts.Listen, opts.PunchTime = nil, listenOn(ch), 0
	start := time.Now()
	conn, err := Dial(testCtx(t), host.ID(), opts)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if InfoOf(conn).Path != PathRelayed {
		t.Fatalf("path %s, want relayed", InfoOf(conn).Path)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("relayed connect took %s", took)
	}
	echo(t, conn)
}
