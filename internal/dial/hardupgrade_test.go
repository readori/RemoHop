package dial

import (
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/nat/vnet"
	"github.com/readori/RemoHop/internal/signal"
)

// ttlGate is a gate (upgrade_test.go) on a socket that can send with a
// chosen TTL, as the virtual network's can: spares behind it still prime
// their NAT with low TTLs (internal/nat, hard.go).
type ttlGate struct{ gate }

func (c ttlGate) WriteToTTL(p []byte, addr net.Addr, ttl int) (int, error) {
	if ua, ok := addr.(*net.UDPAddr); ok && !c.open.Load() && ua.AddrPort().Addr().Unmap() != netip.MustParseAddr("198.51.100.1") {
		return len(p), nil
	}
	return c.PacketConn.(interface {
		WriteToTTL(p []byte, addr net.Addr, ttl int) (int, error)
	}).WriteToTTL(p, addr, ttl)
}

// hardPair is a host behind hostNAT and a client behind clientNAT, both
// able to open spares, whose client's sockets (spares among them) are
// behind a gate that starts closed. listened counts the client's sockets.
func hardPair(t *testing.T, client, host func(*vnet.Net) *vnet.NAT) (*vnetWorld, *hostd.Host, *vnet.Host, Options, *atomic.Bool, *atomic.Int32) {
	t.Helper()
	t.Cleanup(nat.SetSpraySeedForTest(42))
	t.Cleanup(nat.SetSpareLimitForTest(512)) // whatever the file limit
	w := relayWorld(t, &signal.RelayConfig{})
	hh := host(w.net).Host("10.0.0.20")
	h := startHost(t, hostd.Config{
		Signal:      vnetSignal,
		PacketConn:  hh.MustListen(0),
		Locals:      func() []netip.Addr { return []netip.Addr{hh.Addr()} },
		ListenSpare: listenOn(hh),
	})
	ch := client(w.net).Host("192.168.1.10")
	open := &atomic.Bool{}
	var listened atomic.Int32
	opts := Options{
		Signal:   vnetSignal,
		Password: h.Password(),
		Dir:      t.TempDir(),
		Listen: func() (net.PacketConn, error) {
			pc, err := ch.Listen(0)
			if err != nil {
				return nil, err
			}
			listened.Add(1)
			return ttlGate{gate{pc, open}}, nil
		},
		Locals: func() []netip.Addr { return []netip.Addr{ch.Addr()} },
	}
	return w, h, ch, opts, open, &listened
}

func randomSymmetric(ip string) func(*vnet.Net) *vnet.NAT {
	return func(n *vnet.Net) *vnet.NAT {
		b := n.NAT(ip, vnet.Symmetric)
		b.SetRandomPorts(true)
		b.SeedPorts(7)
		return b
	}
}

func portRestricted(ip string) func(*vnet.Net) *vnet.NAT {
	return func(n *vnet.Net) *vnet.NAT { return n.NAT(ip, vnet.PortRestrictedCone) }
}

// A session between a random symmetric client and a port-restricted host
// that had to start on the relay (the client's firewall let nothing but the
// rendezvous server through while it dialled) moves to a direct path once
// one is possible, found the hard-NAT way and run on the client's spare
// socket (upgrade.go, "Onto a hard-NAT path"). A stream open across the
// move goes on; the relay is let go; every socket closes with the session.
func TestHardNATRelayedSessionMovesToDirectPath(t *testing.T) {
	attempts := fastUpgrades(t)
	w, host, ch, opts, open, _ := hardPair(t, randomSymmetric("203.0.113.10"), portRestricted("203.0.113.20"))
	var viaRelay atomic.Int64
	server := netip.MustParseAddr("198.51.100.1")
	w.net.SetTap(func(src, dst netip.AddrPort, _ []byte) {
		for _, a := range []netip.AddrPort{src, dst} {
			if a.Addr() == server && a.Port() != 21116 && a.Port() != 21117 {
				viaRelay.Add(1)
			}
		}
	})
	conn, err := Dial(testCtx(t), host.ID(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	before := InfoOf(conn)
	if before.Path != PathRelayed {
		t.Fatalf("path %s, want relayed to begin with", before.Path)
	}
	e := newEchoer(t, conn)
	if !e.say("over the relay; ", 5*time.Second) {
		t.Fatal("no echo over the relay")
	}

	open.Store(true)
	if !waitUntil(15*time.Second, func() bool { return InfoOf(conn).Path != PathRelayed }) {
		t.Fatalf("still relayed after %d attempts", attempts.Load())
	}
	info := InfoOf(conn)
	if info.Path != PathPunched || info.Remote.Addr() != netip.MustParseAddr("203.0.113.20") {
		t.Fatalf("moved to %s at %s, want punched to the host's NAT", info.Path, info.Remote)
	}
	if info.Local == before.Local {
		t.Errorf("the session still runs from %s, want a spare socket", info.Local)
	}
	if !e.say("and now directly.", 5*time.Second) {
		t.Fatal("the stream opened over the relay does not go on after the move")
	}
	echo(t, conn) // and new streams
	if !waitUntil(5*time.Second, func() bool {
		st := host.Status()
		return len(st.Clients) == 1 && st.Clients[0].Path == "punched"
	}) {
		t.Fatalf("host status: %+v", host.Status().Clients)
	}
	// The relay is let go after relayDrain, and nothing more goes through
	// it.
	time.Sleep(relayDrain + 300*time.Millisecond)
	n, relayed := attempts.Load(), viaRelay.Load()
	if !e.say(" Still direct.", 5*time.Second) {
		t.Fatal("no echo after the relay was let go")
	}
	time.Sleep(1500 * time.Millisecond)
	if attempts.Load() != n {
		t.Error("attempts go on after the move")
	}
	if d := viaRelay.Load() - relayed; d != 0 {
		t.Errorf("%d packets through the relay after the move", d)
	}

	// The client's sockets, the spare among them, close with the session.
	conn.Close()
	if !waitUntil(6*time.Second, func() bool { return ch.OpenSockets() == 0 }) {
		t.Errorf("%d of the client's sockets still open", ch.OpenSockets())
	}
}

// Two symmetric NATs that both hand out their ports in sequence, whose
// session had to start on the relay (the client's firewall let nothing but
// the rendezvous server through while it dialled): once a direct path is
// possible, the upgrade finds it by both predictions (internal/nat,
// joint.go) and moves the session onto the client's spare. The host's
// earlier punches have moved its NAT's ports on, which it accounts for.
func TestJointRelayedSessionMovesToDirectPath(t *testing.T) {
	attempts := fastUpgrades(t)
	sequential := func(ip string) func(*vnet.Net) *vnet.NAT {
		return func(n *vnet.Net) *vnet.NAT { return n.NAT(ip, vnet.Symmetric) }
	}
	_, host, ch, opts, open, _ := hardPair(t, sequential("203.0.113.10"), sequential("203.0.113.20"))
	opts.PunchTime = 1500 * time.Millisecond
	conn, err := Dial(testCtx(t), host.ID(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	before := InfoOf(conn)
	if before.Path != PathRelayed {
		t.Fatalf("path %s, want relayed to begin with", before.Path)
	}
	e := newEchoer(t, conn)
	if !e.say("over the relay; ", 5*time.Second) {
		t.Fatal("no echo over the relay")
	}
	open.Store(true)
	if !waitUntil(15*time.Second, func() bool { return InfoOf(conn).Path != PathRelayed }) {
		t.Fatalf("still relayed after %d attempts", attempts.Load())
	}
	info := InfoOf(conn)
	if info.Path != PathPunched || info.Remote.Addr() != netip.MustParseAddr("203.0.113.20") || info.Local == before.Local {
		t.Fatalf("moved to %s at %s from %s, want punched to the host's NAT from a spare", info.Path, info.Remote, info.Local)
	}
	if !e.say("and now directly.", 5*time.Second) {
		t.Fatal("the stream opened over the relay does not go on after the move")
	}
	echo(t, conn)
	conn.Close()
	if !waitUntil(6*time.Second, func() bool { return ch.OpenSockets() == 0 }) {
		t.Errorf("%d of the client's sockets still open", ch.OpenSockets())
	}
}

// A direct session on a hard-NAT path whose client's NAT forgets every
// mapping: the keeper moves it onto the relay, and the upgrade brings it
// back to a direct path the hard-NAT way, on a new spare. The same stream
// carries on throughout.
func TestHardNATSessionReturnsToDirectPathAfterRelay(t *testing.T) {
	r := fastKeeper(t, 400*time.Millisecond)
	attempts := fastUpgrades(t)
	cn := randomSymmetric("203.0.113.10")
	var clientNAT *vnet.NAT
	_, host, _, opts, open, _ := hardPair(t, func(n *vnet.Net) *vnet.NAT { clientNAT = cn(n); return clientNAT }, portRestricted("203.0.113.20"))
	open.Store(true) // a direct path to begin with
	conn, err := Dial(testCtx(t), host.ID(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	before := InfoOf(conn)
	if before.Path != PathPunched {
		t.Fatalf("path %s, want punched to begin with", before.Path)
	}
	e := newEchoer(t, conn)
	if !e.say("directly; ", 3*time.Second) {
		t.Fatal("no echo over the punched path")
	}

	clientNAT.Rebind()
	if !e.say("after the rebinding; ", 15*time.Second) {
		t.Fatalf("the session did not come back after the client's NAT was rebound (repairs: %q, %d failed)", r.how(), r.failed)
	}
	if !waitUntil(5*time.Second, func() bool { return strings.Contains(r.how(), "onto the relay") }) {
		t.Fatalf("repaired by %q, want onto the relay", r.how())
	}
	if !waitUntil(15*time.Second, func() bool { return InfoOf(conn).Path == PathPunched }) {
		t.Fatalf("still %s after %d upgrade attempts", InfoOf(conn).Path, attempts.Load())
	}
	after := InfoOf(conn)
	if after.Local == before.Local {
		t.Errorf("the session still runs from %s, want another spare socket", after.Local)
	}
	if !e.say("and directly again.", 5*time.Second) {
		t.Fatal("no echo after moving back to a direct path")
	}
	echo(t, conn)
}

// Hard-NAT punching on an upgrade costs hundreds of sockets a try: when
// one finds no path, the next attempts go without it (hardBackoff) and
// open no spares, while they keep looking for a direct path the ordinary
// way.
func TestHardNATUpgradeBacksOff(t *testing.T) {
	attempts := fastUpgrades(t)
	old := hardBackoff
	hardBackoff = time.Hour
	t.Cleanup(func() { hardBackoff = old })
	_, host, _, opts, _, listened := hardPair(t, randomSymmetric("203.0.113.10"), portRestricted("203.0.113.20"))
	opts.PunchTime = 1500 * time.Millisecond
	conn, err := Dial(testCtx(t), host.ID(), opts) // the gate stays closed
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if p := InfoOf(conn).Path; p != PathRelayed {
		t.Fatalf("path %s, want relayed", p)
	}
	atDial := listened.Load()
	if !waitUntil(15*time.Second, func() bool { return attempts.Load() >= 3 }) {
		t.Fatalf("%d attempts", attempts.Load())
	}
	time.Sleep(1600 * time.Millisecond) // the last one's punch
	spares := listened.Load() - atDial
	if spares == 0 || spares > 256 {
		t.Errorf("%d spares opened over %d attempts, want one try's worth", spares, attempts.Load())
	}
	if p := InfoOf(conn).Path; p != PathRelayed {
		t.Fatalf("path %s", p)
	}
	echo(t, conn)
}

// A port-restricted client and a random symmetric host: the spare that
// would win is the host's, where an existing session cannot move (see
// "Onto a hard-NAT path"), so an upgrade does not offer hard-NAT punching
// and the host opens no spares for it. The session stays on the relay,
// undisturbed.
func TestHardNATUpgradeNotAsCone(t *testing.T) {
	attempts := fastUpgrades(t)
	var hostSpares atomic.Int32
	w := relayWorld(t, &signal.RelayConfig{})
	hb := w.net.NAT("203.0.113.20", vnet.Symmetric)
	hb.SetRandomPorts(true)
	hh := hb.Host("10.0.0.20")
	host := startHost(t, hostd.Config{
		Signal:     vnetSignal,
		PacketConn: hh.MustListen(0),
		Locals:     func() []netip.Addr { return []netip.Addr{hh.Addr()} },
		ListenSpare: func() (net.PacketConn, error) {
			hostSpares.Add(1)
			return hh.Listen(0)
		},
	})
	ch := w.net.NAT("203.0.113.10", vnet.PortRestrictedCone).Host("192.168.1.10")
	open := &atomic.Bool{}
	opts := Options{
		Signal:     vnetSignal,
		Password:   host.Password(),
		Dir:        t.TempDir(),
		PacketConn: gate{ch.MustListen(0), open},
		Locals:     func() []netip.Addr { return []netip.Addr{ch.Addr()} },
		PunchTime:  1500 * time.Millisecond,
	}
	conn, err := Dial(testCtx(t), host.ID(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if p := InfoOf(conn).Path; p != PathRelayed {
		t.Fatalf("path %s, want relayed", p)
	}
	atDial := hostSpares.Load()
	open.Store(true)
	if !waitUntil(10*time.Second, func() bool { return attempts.Load() >= 2 }) {
		t.Fatalf("%d attempts", attempts.Load())
	}
	time.Sleep(1600 * time.Millisecond)
	if n := hostSpares.Load() - atDial; n != 0 {
		t.Errorf("the host opened %d spares for upgrades", n)
	}
	if p := InfoOf(conn).Path; p != PathRelayed {
		t.Fatalf("path %s", p)
	}
	echo(t, conn)
}

// The wait after hard-NAT tries that found no path doubles up to its
// bound, and a try that found one ends it; a session moved to maxHardMoves
// spares tries no more.
func TestHardUpgradeSchedule(t *testing.T) {
	lp := &livePath{}
	now := time.Unix(1000, 0)
	if !lp.mayTryHard(now) {
		t.Fatal("no first try")
	}
	for i, want := range []time.Duration{3 * time.Minute, 6 * time.Minute, 12 * time.Minute, 24 * time.Minute, 48 * time.Minute, time.Hour, time.Hour} {
		lp.hardTried(now, false, 3*time.Minute, time.Hour)
		if lp.mayTryHard(now.Add(want - time.Second)) {
			t.Fatalf("miss %d: a try again before %s", i+1, want)
		}
		if !lp.mayTryHard(now.Add(want)) {
			t.Fatalf("miss %d: no try after %s", i+1, want)
		}
	}
	lp.hardTried(now, true, 3*time.Minute, time.Hour)
	if !lp.mayTryHard(now) {
		t.Fatal("no try after one that found a path")
	}
	for range maxHardMoves {
		lp.hardMoved(nil)
	}
	if lp.mayTryHard(now.Add(24 * time.Hour)) {
		t.Fatalf("a try after %d moves", maxHardMoves)
	}
}
