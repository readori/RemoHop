package dial

import (
	"bytes"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nat/vnet"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/quic-go"
	"github.com/readori/RemoHop/internal/signal"
)

func TestPathWatch(t *testing.T) {
	t0 := time.Now()
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	// st: packets received and sent, and a round-trip measurement that
	// changes whenever an acknowledgement has arrived.
	st := func(recv, sent uint64, rtt int) quic.ConnectionStats {
		return quic.ConnectionStats{PacketsReceived: recv, PacketsSent: sent, LatestRTT: time.Duration(rtt) * time.Microsecond}
	}
	long := stallAfter + time.Second

	// Both sides quiet, and the one packet that acknowledges the last
	// thing heard: nothing is expected, nothing is suspect.
	w := pathWatch{stall: stallAfter, unacked: unackedEvery}
	w.suspect(st(10, 10, 1), at(0))
	if w.suspect(st(10, 10, 1), at(long)) || w.suspect(st(10, 11, 1), at(2*long)) {
		t.Fatal("an idle session is suspect")
	}
	// More was sent, and nothing came back.
	if !w.suspect(st(10, 12, 1), at(3*long)) {
		t.Fatal("two packets without an answer are not suspect")
	}
	// Not before stallAfter.
	w = pathWatch{stall: stallAfter, unacked: unackedEvery}
	w.suspect(st(10, 10, 1), at(0))
	if w.suspect(st(10, 15, 1), at(stallAfter-time.Millisecond)) {
		t.Fatal("suspect before stallAfter")
	}
	// A steady flow from the host that stops in mid-flow, while this side
	// sent nothing but acknowledgements.
	w = pathWatch{stall: stallAfter, unacked: unackedEvery}
	for i := 0; i < 6; i++ {
		if w.suspect(st(uint64(100+10*i), uint64(50+i), 1+i), at(time.Duration(i)*keeperTick)) {
			t.Fatal("suspect while packets arrive")
		}
	}
	last := 5 * keeperTick
	if w.suspect(st(150, 55, 6), at(last+stallAfter/2)) {
		t.Fatal("suspect half-way through stallAfter")
	}
	if !w.suspect(st(150, 55, 6), at(last+long)) {
		t.Fatal("a flow that stopped is not suspect")
	}
	// Checked and found alive: not again until something arrives.
	w.checked(st(150, 55, 6), at(last+long))
	if w.suspect(st(150, 56, 6), at(last+2*long)) {
		t.Fatal("suspect again without anything new")
	}
	// A burst is not a flow: two looks with packets, then quiet.
	w = pathWatch{stall: stallAfter, unacked: unackedEvery}
	w.suspect(st(1, 1, 1), at(0))
	w.suspect(st(5, 2, 2), at(keeperTick))
	w.suspect(st(9, 3, 3), at(2*keeperTick))
	if w.suspect(st(9, 4, 3), at(2*keeperTick+long)) {
		t.Fatal("a short exchange that ended is suspect")
	}

	// One direction dead: packets keep arriving (the host retransmits),
	// this side keeps sending, and no acknowledgement ever comes.
	w = pathWatch{stall: stallAfter, unacked: unackedEvery}
	w.suspect(st(10, 10, 1), at(0))
	tick := stallAfter / 5
	for i := 1; i <= 4; i++ {
		if w.suspect(st(uint64(10+i), uint64(10+2*i), 1), at(time.Duration(i)*tick)) {
			t.Fatalf("suspect after %d looks, before stallAfter", i)
		}
	}
	if !w.suspect(st(16, 22, 1), at(6*tick)) {
		t.Fatal("sending without any acknowledgement is not suspect")
	}
	// While acknowledgements arrive, the same traffic is fine.
	w = pathWatch{stall: stallAfter, unacked: unackedEvery}
	w.suspect(st(10, 10, 1), at(0))
	for i := 1; i <= 10; i++ {
		if w.suspect(st(uint64(10+i), uint64(10+2*i), 1+i), at(time.Duration(i)*tick)) {
			t.Fatal("suspect while acknowledgements arrive")
		}
	}
	// A side that only receives sends many packets and measures seldom:
	// one check, and then no more than one every unackedEvery.
	w = pathWatch{stall: stallAfter, unacked: unackedEvery}
	w.suspect(st(10, 10, 1), at(0))
	checks := 0
	for i := 1; i <= 100; i++ {
		now := at(time.Duration(i) * tick)
		if s := st(uint64(10+20*i), uint64(10+5*i), 1); w.suspect(s, now) {
			checks++
			w.checked(s, now)
		}
	}
	if span := 100 * tick; checks == 0 || checks > int(span/unackedEvery)+2 {
		t.Fatalf("%d checks of a receive-only flow in %v", checks, span)
	}
}

// fastKeeper shortens the keeper's waits for a test and collects what each
// repair attempt did.
func fastKeeper(t *testing.T, stall time.Duration) *repairs {
	t.Helper()
	r := &repairs{}
	ot, os, op, or := keeperTick, stallAfter, keeperPingTime, keeperRetry
	keeperTick, stallAfter, keeperPingTime, keeperRetry = 50*time.Millisecond, stall, 400*time.Millisecond, 300*time.Millisecond
	onKeeperRepair = func(how string, err error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if err == nil {
			r.done = append(r.done, how)
		} else {
			r.failed++
		}
	}
	t.Cleanup(func() {
		keeperTick, stallAfter, keeperPingTime, keeperRetry = ot, os, op, or
		onKeeperRepair = nil
	})
	return r
}

type repairs struct {
	mu     sync.Mutex
	done   []string
	failed int
}

func (r *repairs) how() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.done, "; ")
}

// echoer is an echo stream over a session and what has come back on it.
type echoer struct {
	t  *testing.T
	s  peer.Stream
	mu sync.Mutex
	in bytes.Buffer
}

func newEchoer(t *testing.T, conn *peer.Conn) *echoer {
	t.Helper()
	s, err := conn.Open(testCtx(t), echoService, nil)
	if err != nil {
		t.Fatal(err)
	}
	e := &echoer{t: t, s: s}
	t.Cleanup(func() { s.Close() })
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := s.Read(buf)
			e.mu.Lock()
			e.in.Write(buf[:n])
			e.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return e
}

// say writes msg and waits up to d for all of it to have come back.
func (e *echoer) say(msg string, d time.Duration) bool {
	e.t.Helper()
	e.mu.Lock()
	before := e.in.Len()
	e.mu.Unlock()
	if _, err := e.s.Write([]byte(msg)); err != nil {
		e.t.Fatalf("write %q: %v", msg, err)
	}
	return waitUntil(d, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.in.Len() >= before+len(msg) && strings.HasSuffix(e.in.String(), msg)
	})
}

// A client's NAT that forgets its mappings under a punched session (its
// router reconnected, a mobile network moved it): the host's packets no
// longer get in and the client's come from an address the host's NAT does
// not know. The session notices, has the NATs opened again through a fresh
// introduction, and goes on: the same streams, no new login.
func TestSessionSurvivesClientRebind(t *testing.T) {
	r := fastKeeper(t, 400*time.Millisecond)
	w := newVnetWorld(t)
	hh := w.net.NAT("203.0.113.20", vnet.PortRestrictedCone).Host("10.0.0.20")
	host := w.host(hh)
	cn := w.net.NAT("203.0.113.10", vnet.PortRestrictedCone)
	ch := cn.Host("192.168.1.10")
	conn, err := Dial(testCtx(t), host.ID(), w.options(ch, host.Password()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	before := InfoOf(conn)
	if before.Path != PathPunched {
		t.Fatalf("path %s, want punched", before.Path)
	}
	e := newEchoer(t, conn)
	if !e.say("before the rebinding; ", 3*time.Second) {
		t.Fatal("no echo over the punched path")
	}

	cn.Rebind()
	if !e.say("after the rebinding; ", 10*time.Second) {
		t.Fatalf("the session did not come back after the client's NAT was rebound (repairs: %q, %d failed)", r.how(), r.failed)
	}
	if !waitUntil(3*time.Second, func() bool { return strings.Contains(r.how(), "open again") }) {
		t.Errorf("repaired by %q, want the path opened again", r.how())
	}
	if in := InfoOf(conn); in.Path != PathPunched || in.Remote != before.Remote {
		t.Errorf("the session now runs %s to %s; it should be where it was, %s to %s", in.Path, in.Remote, before.Path, before.Remote)
	}
	// And once more: the repair is not a one-time thing.
	cn.Rebind()
	if !e.say("after another one.", 10*time.Second) {
		t.Fatalf("the session did not come back after a second rebinding (repairs: %q)", r.how())
	}
}

// A direct path that stops carrying the session for good (a firewall rule,
// a network that starts to block the peer): with a relay on offer the
// session moves onto it instead of dying, says so, and moves back to a
// direct path when one works again.
func TestSessionFallsBackToRelayAndReturns(t *testing.T) {
	r := fastKeeper(t, 400*time.Millisecond)
	attempts := fastUpgrades(t)
	_, host, opts, open := relayedPair(t)
	open.Store(true) // the direct path works to begin with
	var notes []string
	var nmu sync.Mutex
	opts.Notify = func(msg string) {
		nmu.Lock()
		notes = append(notes, msg)
		nmu.Unlock()
	}
	conn, err := Dial(testCtx(t), host.ID(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if p := InfoOf(conn).Path; p != PathPunched {
		t.Fatalf("path %s, want punched to begin with", p)
	}
	e := newEchoer(t, conn)
	if !e.say("directly; ", 3*time.Second) {
		t.Fatal("no echo over the punched path")
	}

	open.Store(false) // nothing gets from the client to the host any more
	if !e.say("through the relay; ", 15*time.Second) {
		t.Fatalf("the session did not move onto the relay (repairs: %q, %d failed)", r.how(), r.failed)
	}
	// The echo is back a moment before the repair has returned: the
	// session's traffic moves onto the relay (keeper.sendTo) before the
	// repair records the new path (keeper.moved).
	relayed := func() bool {
		in := InfoOf(conn)
		return in.Path == PathRelayed && in.Remote.Addr() == netip.MustParseAddr("198.51.100.1")
	}
	if !waitUntil(3*time.Second, relayed) {
		in := InfoOf(conn)
		t.Fatalf("the session runs %s to %s, want relayed through the server", in.Path, in.Remote)
	}
	said := func() string {
		nmu.Lock()
		defer nmu.Unlock()
		return strings.Join(notes, "\n")
	}
	if !waitUntil(3*time.Second, func() bool { return strings.Contains(r.how(), "onto the relay") }) {
		t.Errorf("repaired by %q", r.how())
	}
	if !waitUntil(3*time.Second, func() bool { return strings.Contains(said(), "was lost") && strings.Contains(said(), "relay") }) {
		t.Errorf("the user was not told that the session is relayed now: %q", said())
	}
	if n := len(host.Sessions()); n != 1 {
		t.Errorf("the host has %d sessions, want the one that moved", n)
	}

	// The network lets the direct path through again: back to it.
	open.Store(true)
	if !waitUntil(15*time.Second, func() bool { return InfoOf(conn).Path == PathPunched }) {
		t.Fatalf("still relayed after %d upgrade attempts", attempts.Load())
	}
	if !e.say("and directly again.", 5*time.Second) {
		t.Fatal("no echo after moving back to the direct path")
	}
}

// A relayed session whose client's NAT is rebound binds to its relay again
// from the new address, and goes on.
func TestRelayedSessionSurvivesClientRebind(t *testing.T) {
	r := fastKeeper(t, 2500*time.Millisecond) // the relay moves a binding after two quiet seconds
	old := upgradeSchedule
	upgradeSchedule = []time.Duration{time.Hour}
	t.Cleanup(func() { upgradeSchedule = old })
	w := relayWorld(t, &signal.RelayConfig{})
	hh := w.net.NAT("203.0.113.20", vnet.Symmetric).Host("10.0.0.20")
	host := startHost(t, hostd.Config{Signal: vnetSignal, PacketConn: hh.MustListen(0),
		Locals: func() []netip.Addr { return []netip.Addr{hh.Addr()} }})
	cn := w.net.NAT("203.0.113.10", vnet.Symmetric)
	cn.SetRandomPorts(true)
	ch := cn.Host("192.168.1.10")
	conn, err := Dial(testCtx(t), host.ID(), w.options(ch, host.Password()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if p := InfoOf(conn).Path; p != PathRelayed {
		t.Fatalf("path %s, want relayed", p)
	}
	e := newEchoer(t, conn)
	if !e.say("before the rebinding; ", 3*time.Second) {
		t.Fatal("no echo over the relay")
	}
	cn.Rebind()
	if !e.say("after the rebinding.", 12*time.Second) {
		t.Fatalf("the relayed session did not come back (repairs: %q, %d failed)", r.how(), r.failed)
	}
	if !waitUntil(3*time.Second, func() bool { return strings.Contains(r.how(), "bound to the relay again") }) {
		t.Errorf("repaired by %q, want a new binding to the same relay", r.how())
	}
	if in := InfoOf(conn); in.Path != PathRelayed {
		t.Errorf("path %s after the repair, want relayed", in.Path)
	}
}

// With the keeper turned off a session is left alone.
func TestKeeperTurnedOff(t *testing.T) {
	var ran atomic.Bool
	fastKeeper(t, 200*time.Millisecond)
	onKeeperRepair = func(string, error) { ran.Store(true) }
	t.Setenv("REMOHOP_PATH_KEEPER", "0")
	w := newVnetWorld(t)
	hh := w.net.NAT("203.0.113.20", vnet.PortRestrictedCone).Host("10.0.0.20")
	host := w.host(hh)
	cn := w.net.NAT("203.0.113.10", vnet.PortRestrictedCone)
	conn, err := Dial(testCtx(t), host.ID(), w.options(cn.Host("192.168.1.10"), host.Password()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	e := newEchoer(t, conn)
	cn.Rebind()
	if e.say("into the void", 2*time.Second) || ran.Load() {
		t.Fatal("the session was repaired although the keeper is off")
	}
}
