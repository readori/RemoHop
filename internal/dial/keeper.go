package dial

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/quic-go"
	"github.com/readori/RemoHop/internal/signal"
)

// Keeping a session when its path dies.
//
// A path between two NATs lasts as long as both NATs remember it. A router
// that reconnects to its provider, a mobile network that hands out a new
// address, a firewall that forgets a mapping: the machines are still there
// and the session's keys are still good, but every packet now leaves from,
// or goes to, an address the other side's NAT does not let through. QUIC
// follows a peer whose address changed only if its packets still arrive,
// and between two NATs they do not. The session used to sit silent until
// its idle timeout, twenty seconds later, and end.
//
// The keeper notices that a session has gone silent when it should not be
// (pathWatch), checks with a ping that the path is really dead, and then
// does again what the dial did, for the session that exists:
//
//   - a relayed session binds to its relay again, which moves it to the
//     address this machine has now (see internal/nat, relay.go);
//   - otherwise a fresh introduction through the rendezvous server, which
//     tells each side where the other is now, and a punch from the
//     session's own socket. When the host is where it was, opening the
//     NATs again is all it takes: the host sees the session's packets come
//     from a new address and follows (QUIC validates the new address
//     first). When the host has a new address, the session's packets are
//     sent there instead (nat.Socket.Redirect; a QUIC client has no notion
//     of a server that moves);
//   - if no path answers and the server offers a relay that neither side
//     refuses, the session's packets go to the relay, and from there back
//     to a direct path when one appears (upgrade.go).
//
// Every time, the session is asked over the new way whether the host is
// there (a ping), and a way the host does not answer on is taken back.
// Nothing is logged in again and no key changes hands: every path carries
// the same QUIC connection, whose packets only the host that holds the
// session's keys can answer, so sending them to anybody else gets silence
// and nothing more. The rendezvous server and the relay learn what they
// learn from a new dial.
//
// REMOHOP_PATH_KEEPER=0 on the client turns it off.

// Variables for tests.
var (
	// keeperTick is how often the session's counters are looked at.
	keeperTick = 500 * time.Millisecond
	// stallAfter is how long a session that should be hearing from the
	// host may hear nothing before the path is checked. It is longer than
	// the relay's quiet time for moving a binding (two seconds).
	stallAfter = 2500 * time.Millisecond
	// keeperPingTime bounds the check: a ping over the session, at least.
	keeperPingTime = time.Second
	// keeperRetry is the pause between repair attempts on a path that
	// stays dead.
	keeperRetry = 2 * time.Second
	// onKeeperRepair, when set (by tests), is called after each attempt.
	onKeeperRepair func(how string, err error)
)

// keeperTiming is what one keeper goes by, taken from the variables above
// when it is made (so that a test that changes them does not race with a
// keeper that is still winding down).
type keeperTiming struct {
	tick, stall, ping, retry, unacked time.Duration
	onRepair                          func(how string, err error)
}

func currentKeeperTiming() keeperTiming {
	return keeperTiming{tick: keeperTick, stall: stallAfter, ping: keeperPingTime, retry: keeperRetry, unacked: unackedEvery, onRepair: onKeeperRepair}
}

// keeperAllowed reports whether sessions are kept across a dead path: not
// with REMOHOP_PATH_KEEPER set to 0, off, no or false.
func keeperAllowed() bool {
	switch strings.ToLower(os.Getenv("REMOHOP_PATH_KEEPER")) {
	case "0", "off", "no", "false":
		return false
	}
	return true
}

// livePath is what a session's path is right now, shared by everything
// that may change it: the relay it is bound to, if it is relayed.
type livePath struct {
	// repair serialises the keeper and the upgrader: one of them at a
	// time asks for an introduction and moves the connection.
	repair sync.Mutex

	releasing sync.Mutex // see release

	// dialled is the address the connection was dialled at, which is what
	// QUIC goes on calling the host whatever path it takes.
	dialled netip.AddrPort

	mu      sync.Mutex
	relayed bool
	relay   netip.AddrPort
	nonce   []byte
	// relaySock is the socket bound to the relay: the relay takes a
	// release only from the address that bound.
	relaySock *nat.Socket
	// sock is the socket whose transport the connection sends on: the one
	// it was dialled on, or a spare that a hard-NAT upgrade moved it to
	// (upgrade.go). Binds, punches and redirects for the session belong
	// on it.
	sock *nat.Socket
	// pc is the path the connection was moved onto by QUIC migration
	// (upgrade.go), nil while it still sends from sock's own transport,
	// to dialled or wherever sock redirects that.
	pc *nat.PathConn
	// owned are the spare sockets upgrades moved the connection to. Each
	// stays open until the connection ends, also once the connection has
	// moved on: closing a QUIC transport ends every connection that ever
	// probed a path on it.
	owned  []*nat.Socket
	closed bool // the connection has ended and owned were closed
	hard   hardState
}

// onPathConn records that the connection now sends through pc.
func (lp *livePath) onPathConn(pc *nat.PathConn) {
	lp.mu.Lock()
	lp.pc = pc
	lp.mu.Unlock()
}

// socket is the socket the connection sends on now.
func (lp *livePath) socket() *nat.Socket {
	lp.mu.Lock()
	defer lp.mu.Unlock()
	return lp.sock
}

// own makes the connection's end close s; it reports false, having closed
// s, if the connection has ended already.
func (lp *livePath) own(s *nat.Socket) bool {
	lp.mu.Lock()
	if lp.closed {
		lp.mu.Unlock()
		s.Close()
		return false
	}
	lp.owned = append(lp.owned, s)
	lp.mu.Unlock()
	return true
}

// closeOwned closes the spare sockets the connection was moved to, once it
// has ended (and the relay has been released).
func (lp *livePath) closeOwned() {
	lp.mu.Lock()
	owned := lp.owned
	lp.owned, lp.closed = nil, true
	lp.mu.Unlock()
	for _, s := range owned {
		s.Close()
	}
}

func (lp *livePath) pathConn() *nat.PathConn {
	lp.mu.Lock()
	defer lp.mu.Unlock()
	return lp.pc
}

func (lp *livePath) current() (relay netip.AddrPort, nonce []byte, relayed bool) {
	lp.mu.Lock()
	defer lp.mu.Unlock()
	return lp.relay, lp.nonce, lp.relayed
}

// onRelay records that the session now runs over this relay session,
// bound from sock.
func (lp *livePath) onRelay(relay netip.AddrPort, nonce []byte, sock *nat.Socket) {
	lp.mu.Lock()
	lp.relayed, lp.relay, lp.nonce, lp.relaySock = true, relay, nonce, sock
	lp.mu.Unlock()
}

// release frees the relay session, if the session is on one. Callers at
// the same time wait for each other: the one that closes the socket next
// must not get there before the other has sent the release.
func (lp *livePath) release() {
	lp.releasing.Lock()
	defer lp.releasing.Unlock()
	lp.mu.Lock()
	relay, nonce, relayed, sock := lp.relay, lp.nonce, lp.relayed, lp.relaySock
	lp.relayed = false
	lp.mu.Unlock()
	if relayed && nonce != nil && sock != nil {
		sock.ReleaseRelay(relay, nonce, nat.RoleClient)
	}
}

// pathWatch decides from a connection's counters when its path is suspect:
// something that should have happened did not, for stallAfter.
//
//   - Nothing arrives although something should. The host was sending
//     steadily and stopped in mid-flow (a transfer, a screen, a command's
//     output); or this side has sent more than the one packet that
//     acknowledges the last thing it heard, and nothing came back.
//   - Nothing this side sends is acknowledged, although packets arrive: the
//     way to the host is dead and the way back is not (a firewall rule in
//     one direction, a NAT that lost one mapping). QUIC does not say when
//     an acknowledgement arrives, but its round-trip measurements change
//     when one does, and they have stopped changing while packets go out.
//     A side that only receives measures seldom too, so this rule asks for
//     a check at most every unackedEvery.
//
// A session where both sides are simply quiet is not suspect, and is left
// alone. Suspicion costs a ping; only a ping without an answer starts a
// repair.
type pathWatch struct {
	stall, unacked time.Duration // stallAfter and unackedEvery
	started        bool

	recv, sentAtRecv uint64 // counters at the last packet heard
	recvAt           time.Time
	steady           int // consecutive looks with new packets
	flowing          bool
	checkedSilence   bool

	rtt         [2]time.Duration // the measurements at their last change
	sentAtAck   uint64
	ackAt       time.Time
	unackedNext time.Time // no check by the second rule before this
}

// unackedEvery bounds how often sending without a sign of acknowledgement
// leads to a check. A variable for tests.
var unackedEvery = 5 * time.Second

func (w *pathWatch) suspect(st quic.ConnectionStats, now time.Time) bool {
	rtt := [2]time.Duration{st.LatestRTT, st.SmoothedRTT}
	if !w.started {
		*w = pathWatch{stall: w.stall, unacked: w.unacked, started: true, recv: st.PacketsReceived, sentAtRecv: st.PacketsSent, recvAt: now,
			rtt: rtt, sentAtAck: st.PacketsSent, ackAt: now}
		return false
	}
	heard := st.PacketsReceived != w.recv
	if heard {
		w.steady++
		w.recv, w.sentAtRecv, w.recvAt, w.checkedSilence = st.PacketsReceived, st.PacketsSent, now, false
		w.flowing = w.steady >= 4
	} else {
		w.steady = 0
	}
	if rtt != w.rtt {
		w.rtt, w.sentAtAck, w.ackAt = rtt, st.PacketsSent, now
	}
	if !heard && !w.checkedSilence && now.Sub(w.recvAt) >= w.stall && (w.flowing || st.PacketsSent >= w.sentAtRecv+2) {
		return true
	}
	return now.Sub(w.ackAt) >= w.stall && st.PacketsSent >= w.sentAtAck+3 && !now.Before(w.unackedNext)
}

// checked records that the path was just checked and found alive.
func (w *pathWatch) checked(st quic.ConnectionStats, now time.Time) {
	w.checkedSilence = true
	w.sentAtAck, w.ackAt = st.PacketsSent, now
	w.unackedNext = now.Add(w.unacked)
}

// keeper watches one session's path and repairs it.
type keeper struct {
	d    *dialer
	t    *target
	q    *quic.Conn
	conn *peer.Conn
	// lp is the session's path, and the socket it sends on now.
	lp *livePath
	// upgrade, if set, starts looking for a direct path for a session the
	// keeper has moved onto a relay.
	upgrade func()

	timing keeperTiming
}

func (k *keeper) run() {
	ctx := k.conn.Context()
	tick := time.NewTicker(k.timing.tick)
	defer tick.Stop()
	fresh := pathWatch{stall: k.timing.stall, unacked: k.timing.unacked}
	w := fresh
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !w.suspect(k.q.ConnectionStats(), time.Now()) {
			continue
		}
		if k.alive(ctx) {
			w.checked(k.q.ConnectionStats(), time.Now())
			continue
		}
		k.d.log.Debug("the session's path went silent; repairing it", "target", k.t.canonical)
		start := time.Now()
		for attempt := 1; ctx.Err() == nil; attempt++ {
			how, err := k.repair(ctx)
			if k.timing.onRepair != nil {
				k.timing.onRepair(how, err)
			}
			if err == nil {
				k.d.log.Info("the session's path was lost and is restored: "+how, "target", k.t.canonical,
					"after", time.Since(start).Round(100*time.Millisecond).String(), "attempt", attempt)
				break
			}
			k.d.log.Debug("the session's path is not restored yet", "target", k.t.canonical, "attempt", attempt, "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(k.timing.retry):
			}
			if k.alive(ctx) {
				break // it came back by itself
			}
		}
		w = fresh
	}
}

// alive reports whether the host answers over the session right now: any
// answer counts, also a refusal.
func (k *keeper) alive(ctx context.Context) bool {
	wait := max(k.timing.ping, 4*k.q.ConnectionStats().SmoothedRTT)
	pctx, cancel := context.WithTimeout(ctx, min(wait, 3*time.Second))
	defer cancel()
	_, err := hostd.Ping(pctx, k.conn, hostd.PingOptions{Count: 1})
	return err == nil || (pctx.Err() == nil && ctx.Err() == nil)
}

// repair makes one attempt to give the session a working path, and says
// how it did.
func (k *keeper) repair(ctx context.Context) (how string, err error) {
	k.lp.repair.Lock()
	defer k.lp.repair.Unlock()
	d, t := k.d, k.t
	// Everything happens on the socket the session sends on now, which an
	// upgrade may have changed (upgrade.go).
	sock := k.lp.socket()

	// A relayed session: bind again from wherever this machine is now.
	if relay, nonce, relayed := k.lp.current(); relayed && nonce != nil {
		bctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := sock.BindRelay(bctx, relay, nonce, nat.RoleClient)
		cancel()
		if err == nil && k.alive(ctx) {
			return "bound to the relay again", nil
		}
		d.log.Debug("binding to the relay again did not restore the session", "target", t.canonical, "err", err)
	}

	sctx, cancel := context.WithTimeout(ctx, signalTimeout)
	defer cancel()
	sc, err := signal.Dial(sctx, sock, d.signalAddr, d.sopts)
	if err != nil {
		return "", err
	}
	defer sc.Close()
	natType := d.natType
	if natType == "" || natType == nat.TypeUnknown {
		natType = sc.NATType()
	}
	intro, err := sc.Connect(sctx, t.id, sock.Candidates(), natType)
	if err != nil {
		return "", err
	}
	if sc.Bridged() || intro.Peer.Bridged {
		return "", errors.New("a websocket bridge is in the way")
	}
	_, ownPred := sock.Prediction()
	predicted := nat.UsesPrediction(natType, intro.Peer.NAT, ownPred, intro.Peer.Prediction.Valid())
	// A punch that is going to work does so within a second or two; with
	// a relay to fall back on it is not given more.
	punchTime := min(nat.PunchTime(natType, intro.Peer.NAT, predicted), 4*time.Second)
	if intro.RelayOffered && !d.opts.NoRelay && signal.RelayAllowed(d.opts.Dir) {
		punchTime = min(punchTime, 2500*time.Millisecond)
	}
	if d.opts.PunchTime != 0 {
		punchTime = d.opts.PunchTime
	}
	sess, err := sock.PunchWith(nat.PunchConfig{Nonce: intro.Nonce, Role: nat.RoleClient, Remote: intro.Peer.Candidates(),
		Lifetime: punchTime + probeTime, Predicted: intro.Peer.Prediction})
	if err != nil {
		return "", err
	}
	defer sess.Close()
	deadline := time.NewTimer(punchTime)
	defer deadline.Stop()
	tried := 0
	var lastErr error
punch:
	for {
		select {
		case addr := <-sess.Paths():
			if tried == maxPathTries {
				continue
			}
			tried++
			if cur := k.remote(); cur == addr {
				// The host is where it was and the NATs are open again:
				// say something, so that it sees where we are now.
				if k.alive(ctx) {
					return "the path to " + addr.String() + " is open again", nil
				}
				lastErr = fmt.Errorf("path to %s: open again, but the host does not answer on it", addr)
				continue
			}
			if !k.sendTo(ctx, addr) {
				lastErr = fmt.Errorf("path to %s: it answered the punch, but the host does not answer the session there", addr)
				continue
			}
			k.moved(classify(addr, intro.Peer), addr)
			k.lp.release() // a relay it was on is no longer needed
			setRelayHint(d.dir, t.canonical, intro.Reflexive, intro.Peer.Reflexive, false)
			return "moved to " + addr.String(), nil
		case <-deadline.C:
			break punch
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	noPath := lastErr
	if noPath == nil {
		noPath = fmt.Errorf("%w: %s", nat.ErrNoPath, nat.Explain(natType, intro.Peer.NAT, predicted))
	}
	// No direct path any more: the relay, as a dial would.
	if !intro.RelayOffered || d.opts.NoRelay || !signal.RelayAllowed(d.opts.Dir) {
		return "", noPath
	}
	rctx, rcancel := context.WithTimeout(ctx, 6*time.Second)
	defer rcancel()
	relay, err := sc.RelayAs(rctx, intro.Nonce, d.accountIdentity(sc))
	if err != nil {
		return "", fmt.Errorf("%w; the relay could not be used either: %v", noPath, err)
	}
	if err := sock.BindRelay(rctx, relay, intro.Nonce, nat.RoleClient); err != nil {
		sock.ReleaseRelay(relay, intro.Nonce, nat.RoleClient)
		return "", fmt.Errorf("%w; the relay could not be used either: %v", noPath, err)
	}
	if !k.sendTo(ctx, relay) {
		sock.ReleaseRelay(relay, intro.Nonce, nat.RoleClient)
		return "", fmt.Errorf("%w; no answer from the host through the relay", noPath)
	}
	k.lp.release() // the relay session it was on before, if any
	k.lp.onRelay(relay, intro.Nonce, sock)
	k.moved(PathRelayed, relay)
	setRelayHint(d.dir, t.canonical, intro.Reflexive, intro.Peer.Reflexive, true)
	d.notify("the direct path to " + t.display + " was lost: the session continues through " + relayName(sc, relay) + " (still end-to-end encrypted, but slower)")
	if k.upgrade != nil {
		k.upgrade()
	}
	return "moved onto the relay", nil
}

// remote is the address the session runs to now.
func (k *keeper) remote() netip.AddrPort {
	if in := InfoOf(k.conn); in != nil {
		return in.Remote
	}
	return netip.AddrPort{}
}

// sendTo makes the session send to addr and asks the host over it. If the
// host does not answer, the session sends where it did before, and sendTo
// reports false.
func (k *keeper) sendTo(ctx context.Context, addr netip.AddrPort) bool {
	prev := k.remote()
	k.target(addr)
	if k.alive(ctx) {
		return true
	}
	k.target(prev)
	return false
}

// target points the session's packets at addr.
func (k *keeper) target(addr netip.AddrPort) {
	if pc := k.lp.pathConn(); pc != nil {
		pc.SetTarget(addr)
		return
	}
	k.lp.socket().Redirect(k.lp.dialled, addr) // ends the redirect if addr is where it was dialled
}

// moved records that the session now runs over addr.
func (k *keeper) moved(path Path, addr netip.AddrPort) {
	if old := InfoOf(k.conn); old != nil {
		info := *old
		info.Path, info.Remote = path, addr
		k.conn.SetValue(infoKey{}, &info)
	}
}
