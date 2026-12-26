package dial

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/quic-go"
	"github.com/readori/RemoHop/internal/signal"
)

// Moving a relayed session to a direct path.
//
// A session that ended up on the relay (punching failed, or a relay hint
// sent it there at once) would otherwise stay there for its whole life:
// slower, capped by the operator's budget, and at the operator's cost. Many
// of the reasons a punch fails pass: a NAT that only opens after a while, a
// race lost to timing, a network that changed under one side. So while the
// session lasts, the client keeps trying in the background, and when a
// direct path works it moves the session there without interrupting it.
//
// Each attempt is what the dial did: a fresh introduction through the
// rendezvous server (its existing "connect" request, which a host answers
// by punching as it always does) and a punch from the session's own socket.
// When a path answers, the session's QUIC connection probes it and switches
// to it: QUIC connection migration (see nat.PathConn). Every stream, the
// login and the host's authorisation carry over; nothing is asked of the
// host's owner, and the host needs nothing new (quic-go servers accept a
// validated migration by default). The new path is validated inside the
// session's own encryption, so only the host the session authenticated can
// make it work; an address that answers the punch but is not that host is
// simply never switched to.
//
// The relay is released a moment after the switch, when the host has had
// time to follow, and the session's Info says how it travels now.
//
// # Onto a hard-NAT path
//
// Between a symmetric NAT that picks its ports at random and a cone NAT, a
// punch finds a path only the hard-NAT way (internal/nat, hard.go): the
// symmetric side opens many spare sockets, each with a mapping of its own
// towards the cone side, and the path that the cone side's spray finds
// runs through one of them, not through the socket the session is on. A
// new session simply runs on that spare. An existing one has to be moved
// onto it, and in QUIC only the client moves its end of a connection.
//
//   - When the client is the symmetric side, the spare is the client's, and
//     a new local socket is just what quic-go's Conn.AddPath expects: the
//     spare's own QUIC transport (a spare taken over runs one, see hard.go)
//     becomes the new path. A PathConn would not do here: it only sends,
//     and what the host sends back arrives on the spare, where only the
//     spare's transport reads; the connection registers its IDs with that
//     transport when it probes the path, so the host's packets reach it.
//     QUIC sends to the address it dialled (the relay's, for a session that
//     began relayed), and the spare redirects that to the host's address
//     the spray found (nat.Socket.Redirect). The path is validated inside
//     the session's encryption before the connection switches to it, as on
//     any upgrade. The host needs nothing new: it takes part as for a new
//     session, spraying from its main socket, where its end of the
//     connection already is, and it follows the validated migration.
//   - When the host is the symmetric side, the spare that wins is the
//     host's, and its end of the connection is bound to its main socket's
//     transport. A QUIC server cannot move to another socket, and quic-go
//     cannot be handed a packet that did not come from the transport's own
//     socket: feeding the spare's packets in would mean reading the main
//     socket through a wrapper, which would cost every session on it
//     quic-go's batched receive. Forwarding between the spare and the main
//     socket over the loopback interface would avoid the wrapper, but the
//     host's connection would then see its client at a loopback address,
//     and the host could not tell from the introduction (a "connect" like
//     any other) that the spare is wanted for a move rather than a new
//     handshake. So this case is not done, and the client offers hard-NAT
//     punching on an upgrade only as the symmetric side. That matters for
//     more than wasted probes: the host serves a spare with its stateless
//     reset key, and would answer the moved connection's packets there,
//     which that transport does not know, with a reset that the client
//     takes as the end of the session.
//
// Between two symmetric NATs that both hand out their ports in sequence
// (internal/nat, joint.go) the same hint asks for punching them by both
// predictions. Its path runs from one of the client's spares to the
// host's main socket, where the host's end of the connection already is:
// the first case above, whichever side's NAT is which. The client's
// prediction may be older here than on a dial (its socket measures its
// NAT again with each upgrade's connection to the server, but the NAT may
// answer from the mappings of that first measurement), which only lowers
// the odds.
//
// Each try costs the client up to 256 sockets for a few seconds and the
// host a spray of up to 2,048 probes, and the attempts go on every few
// minutes for as long as the session is relayed. So the client offers it
// sparingly (livePath.mayTryHard): after a try the host took part in that
// found no path, not again for hardBackoff, doubling with every further
// miss up to hardBackoffMax; and at most maxHardMoves times over a
// session's life, as every spare a connection has moved to stays open
// until the connection ends (closing a QUIC transport ends every
// connection that ever probed a path on it). A try the host does not take
// part in (an older host, one whose places for hard-NAT punching are
// taken, one that is not a cone) costs nothing but the hint, and does not
// count. The spares come out of the process's budget like any punch's,
// and the bounds on the spray are those of hard.go.
//
// The path keeper (keeper.go) does not punch this way itself: its repairs
// have to be quick, and are retried every couple of seconds while the path
// stays dead, which is no pace for hundreds of sockets a try. A session
// between such NATs whose direct path dies goes to the relay, if there is
// one, and from there back to a direct path through the upgrade, which
// the keeper starts at once. For that, the keeper and the upgrade both
// work on the socket the connection sends on now (livePath.socket): after
// a move to a spare, binds, punches and redirects belong there.

// upgradeSchedule is the wait before each of the first attempts (counted
// from the previous one, the first from when the session was established),
// upgradeEvery the wait between the later ones. Variables for tests.
var (
	upgradeSchedule = []time.Duration{5 * time.Second, 20 * time.Second, 60 * time.Second}
	upgradeEvery    = 3 * time.Minute
	// netCheckEvery is how often the machine's addresses are compared
	// with the last ones; a change triggers an attempt at once.
	netCheckEvery = 5 * time.Second
	// probeTime bounds the validation of a new path: a PATH_CHALLENGE
	// goes out at once and is repeated with backoff (0.2, 0.4, 0.8, 1.6 s).
	probeTime = 4 * time.Second
	// relayDrain is how long the relay is kept after the switch, for the
	// packets the host sends through it until it has followed.
	relayDrain = 3 * time.Second
	// hardBackoff is the least wait after a hard-NAT try that found no
	// path before the next one, doubled with each further miss up to
	// hardBackoffMax.
	hardBackoff    = 3 * time.Minute
	hardBackoffMax = time.Hour
)

// maxHardMoves bounds how many spares upgrades move one session to.
const maxHardMoves = 3

// hardState is what a session's upgrades remember of hard-NAT punching.
type hardState struct {
	misses int       // tries in a row the host took part in that found no path
	next   time.Time // no try before this
	moves  int       // spares the connection was moved to
}

// mayTryHard reports whether an upgrade attempt at now may offer hard-NAT
// punching (see "Onto a hard-NAT path"), as far as the session's history
// goes.
func (lp *livePath) mayTryHard(now time.Time) bool {
	lp.mu.Lock()
	defer lp.mu.Unlock()
	return lp.hard.moves < maxHardMoves && !now.Before(lp.hard.next)
}

// hardTried records a try at now that the host took part in, and whether
// it found a path; a miss puts the next try off.
func (lp *livePath) hardTried(now time.Time, found bool, backoff, most time.Duration) {
	lp.mu.Lock()
	defer lp.mu.Unlock()
	if found {
		lp.hard.misses, lp.hard.next = 0, time.Time{}
		return
	}
	lp.hard.misses++
	wait := backoff
	for i := 1; i < lp.hard.misses && wait < most; i++ {
		wait *= 2
	}
	lp.hard.next = now.Add(min(wait, most))
}

// hardMoved records that the connection now sends from spare.
func (lp *livePath) hardMoved(spare *nat.Socket) {
	lp.mu.Lock()
	lp.sock, lp.pc = spare, nil
	lp.hard.moves++
	lp.mu.Unlock()
}

// onUpgradeAttempt, when set (by tests), is called before each attempt
// (n counts from 1); testHookUpgrader, when set, gets each upgrader made
// for a relayed session, whether or not it runs.
var (
	onUpgradeAttempt func(n int)
	testHookUpgrader func(u *upgrader)
)

// upgradeTiming is the schedule and limits one upgrader keeps to, taken
// from the variables above when it is made (so a test that changes them
// does not race with upgraders still winding down).
type upgradeTiming struct {
	schedule                      []time.Duration
	every, netCheck, probe, drain time.Duration
	hardBackoff, hardBackoffMax   time.Duration
	onAttempt                     func(n int)
}

func currentTiming() upgradeTiming {
	return upgradeTiming{schedule: upgradeSchedule, every: upgradeEvery, netCheck: netCheckEvery,
		probe: probeTime, drain: relayDrain, hardBackoff: hardBackoff, hardBackoffMax: hardBackoffMax, onAttempt: onUpgradeAttempt}
}

// upgradesAllowed reports whether relayed sessions may move to a direct
// path: not with REMOHOP_RELAY_UPGRADE set to 0, off, no or false.
func upgradesAllowed() bool {
	switch strings.ToLower(os.Getenv("REMOHOP_RELAY_UPGRADE")) {
	case "0", "off", "no", "false":
		return false
	}
	return true
}

// upgrader tries to move one relayed session to a direct path.
type upgrader struct {
	d *dialer
	t *target
	// sock is the socket the connection sent on when the upgrader was
	// made (livePath.socket); it punches from there.
	sock    *nat.Socket
	q       *quic.Conn
	conn    *peer.Conn
	lp      *livePath
	release func() // releases the relay session (once)
	start   time.Time
	timing  upgradeTiming

	// pc and tr are the path the connection moves to, made on first use
	// and kept (see nat.PathConn) until the connection has ended.
	pc *nat.PathConn
	tr *quic.Transport

	attempts int
}

// errNoMigration is an attempt's error that makes further ones pointless.
type errNoMigration struct{ err error }

func (e *errNoMigration) Error() string { return e.err.Error() }
func (e *errNoMigration) Unwrap() error { return e.err }

// run makes attempts on the schedule, and at once when the machine's
// network changes, until one succeeds or the session ends.
func (u *upgrader) run() {
	ctx := u.conn.Context()
	waitFor := func(i int) time.Duration {
		if i < len(u.timing.schedule) {
			return u.timing.schedule[i]
		}
		return u.timing.every
	}
	next := 0
	timer := time.NewTimer(waitFor(next))
	defer timer.Stop()
	netTick := time.NewTicker(u.timing.netCheck)
	defer netTick.Stop()
	network := netPrint(u.sock.Locals())
	for {
		scheduled := false
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			scheduled = true
		case <-netTick.C:
			n := netPrint(u.sock.Locals())
			if n == network {
				continue
			}
			network = n
			u.d.log.Debug("the network changed; looking for a direct path for the relayed session now", "target", u.t.canonical)
		}
		done, err := u.attempt(ctx)
		if done {
			return
		}
		if _, fatal := errors.AsType[*errNoMigration](err); fatal {
			u.d.log.Debug("the relayed session cannot move to a direct path; no more attempts", "target", u.t.canonical, "err", err)
			return
		}
		if err != nil && ctx.Err() == nil {
			u.d.log.Debug("no direct path for the relayed session yet", "target", u.t.canonical, "attempt", u.attempts, "err", err)
		}
		if scheduled {
			next++
			timer.Reset(waitFor(next))
		}
	}
}

// attempt gets a fresh introduction, punches, and moves the session to the
// first path that answers and validates. done reports success.
func (u *upgrader) attempt(ctx context.Context) (done bool, err error) {
	// One at a time with the keeper (keeper.go), which may have moved the
	// session off the relay already.
	u.lp.repair.Lock()
	defer u.lp.repair.Unlock()
	if _, _, relayed := u.lp.current(); !relayed {
		return true, nil
	}
	u.attempts++
	if u.timing.onAttempt != nil {
		u.timing.onAttempt(u.attempts)
	}
	d, t := u.d, u.t
	sctx, cancel := context.WithTimeout(ctx, signalTimeout)
	defer cancel()
	sc, err := signal.Dial(sctx, u.sock, d.signalAddr, d.sopts)
	if err != nil {
		return false, err
	}
	// The server's part is done with the introduction. The connection is
	// kept only for reporting a move (outcome.go), if reports go to it.
	report, reported := d.reportsTo(sc), false
	defer func() {
		if !reported {
			sc.Close()
		}
	}()
	natType := d.natType
	if natType == "" || natType == nat.TypeUnknown {
		natType = sc.NATType()
	}
	// Hard-NAT punching, as the symmetric side only (see "Onto a hard-NAT
	// path"). Its hint repeats the address the server observes the socket
	// at now, which a symmetric NAT may have changed since the dial: wait
	// for this connection's measurement of it.
	hard := natType == nat.TypeSymmetric && u.sock.ListenSpare != nil && u.lp.mayTryHard(time.Now())
	if hard {
		sc.NATType()
		sc.OfferHardNAT = true
	}
	intro, err := sc.Connect(sctx, t.id, u.sock.Candidates(), natType)
	if err != nil {
		return false, err
	}
	if !report {
		sc.Close()
	}
	if sc.Bridged() || intro.Peer.Bridged {
		return false, errors.New("a websocket bridge is in the way")
	}
	_, ownPred := u.sock.Prediction()
	predicted := nat.UsesPrediction(natType, intro.Peer.NAT, ownPred, intro.Peer.Prediction.Valid())
	peerHard := hard && intro.Peer.HardNAT
	// Between two predictable symmetric NATs the hint asks for the joint
	// way instead (internal/nat, joint.go), whose path also runs on one of
	// our spares.
	joint := nat.UsesJointPrediction(natType, intro.Peer.NAT, ownPred, intro.Peer.Prediction.Valid(), peerHard)
	punchTime := nat.PunchTime(natType, intro.Peer.NAT, predicted || joint)
	if d.opts.PunchTime != 0 {
		punchTime = d.opts.PunchTime
	}
	sess, err := u.sock.PunchWith(nat.PunchConfig{Nonce: intro.Nonce, Role: nat.RoleClient, Remote: intro.Peer.Candidates(),
		Lifetime: punchTime + u.timing.probe, Predicted: intro.Peer.Prediction,
		PeerNAT: intro.Peer.NAT, PeerHard: peerHard, Observed: intro.Peer.Reflexive})
	if err != nil {
		return false, err
	}
	defer sess.Close()
	// The host takes part and this side opened spares: a try that counts.
	hardTry := peerHard && sess.Hard()
	if hardTry {
		d.log.Debug("looking for a direct path for the relayed session the hard-NAT way", "target", t.canonical)
		defer func() {
			if ctx.Err() == nil {
				u.lp.hardTried(time.Now(), done, u.timing.hardBackoff, u.timing.hardBackoffMax)
			}
		}()
	}
	success := func(addr netip.AddrPort, spare *nat.Socket) (bool, error) {
		u.moved(intro, addr, spare)
		if report {
			reported = true
			d.report(sc, signal.Outcome{Path: signal.PathUpgraded, MS: outcomeMS(time.Since(u.start)),
				NAT: string(natType), PeerNAT: string(intro.Peer.NAT)})
		}
		return true, nil
	}
	deadline := time.NewTimer(punchTime)
	defer deadline.Stop()
	tried := 0
	var lastErr error
	for {
		select {
		case addr := <-sess.Paths():
			if tried == maxPathTries {
				continue
			}
			tried++
			d.log.Debug("a direct path answered; moving the relayed session to it", "target", t.canonical, "remote", addr)
			if err := u.migrate(ctx, addr); err != nil {
				if _, fatal := errors.AsType[*errNoMigration](err); fatal {
					return false, err
				}
				lastErr = fmt.Errorf("path to %s: %w", addr, err)
				continue
			}
			return success(addr, nil)
		case sp := <-sess.SparePaths():
			if tried == maxPathTries || !sess.TakeSpare(sp.Socket) {
				continue
			}
			tried++
			if !u.lp.own(sp.Socket) {
				return false, errors.New("the session has ended")
			}
			d.log.Debug("a direct path answered on a spare socket; moving the relayed session onto it", "target", t.canonical,
				"remote", sp.Remote)
			if err := u.migrateSpare(ctx, sp); err != nil {
				if _, fatal := errors.AsType[*errNoMigration](err); fatal {
					return false, err
				}
				lastErr = fmt.Errorf("path to %s from a spare socket: %w", sp.Remote, err)
				continue
			}
			return success(sp.Remote, sp.Socket)
		case <-deadline.C:
			switch {
			case lastErr != nil:
				return false, lastErr
			case hardTry && joint:
				return false, fmt.Errorf("%w: %s", nat.ErrNoPath, nat.ExplainJoint(natType, intro.Peer.NAT))
			case hardTry:
				return false, fmt.Errorf("%w: %s", nat.ErrNoPath, nat.ExplainHard(natType, intro.Peer.NAT))
			}
			return false, fmt.Errorf("%w: %s", nat.ErrNoPath, nat.Explain(natType, intro.Peer.NAT, predicted))
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// maxPathTries bounds the paths one attempt probes.
const maxPathTries = 3

// migrate probes addr as a new path of the session's connection and
// switches to it once validated.
func (u *upgrader) migrate(ctx context.Context, addr netip.AddrPort) error {
	if u.tr == nil {
		u.pc = u.sock.NewPathConn()
		u.tr = &quic.Transport{Conn: u.pc}
		pc, tr := u.pc, u.tr
		context.AfterFunc(u.conn.Context(), func() {
			tr.Close()
			pc.Close()
		})
	}
	u.pc.SetTarget(addr)
	return u.switchTo(ctx, u.tr)
}

// migrateSpare probes the path sp, found by hard-NAT punching on one of
// this side's spare sockets, as a new path of the session's connection,
// and switches to it once validated (see "Onto a hard-NAT path"). The
// caller owns the spare, and keeps it open until the connection ends.
func (u *upgrader) migrateSpare(ctx context.Context, sp nat.SparePath) error {
	// QUIC goes on sending to the address it dialled: from the spare,
	// that is to be the host's address the spray found.
	sp.Socket.Redirect(u.lp.dialled, sp.Remote)
	return u.switchTo(ctx, sp.Socket.Transport())
}

// switchTo probes the path through tr and switches the connection to it
// once validated.
func (u *upgrader) switchTo(ctx context.Context, tr *quic.Transport) error {
	path, err := u.q.AddPath(tr)
	if err != nil {
		// The host disabled migration (no RemoHop host does).
		return &errNoMigration{err}
	}
	pctx, cancel := context.WithTimeout(ctx, u.timing.probe)
	defer cancel()
	if err := path.Probe(pctx); err != nil {
		path.Close()
		return fmt.Errorf("not validated: %w", err)
	}
	if err := path.Switch(); err != nil {
		path.Close()
		return err
	}
	return nil
}

// moved records that the session now runs over addr: through the
// upgrader's PathConn, or from spare if that is not nil.
func (u *upgrader) moved(intro *signal.Introduction, addr netip.AddrPort, spare *nat.Socket) {
	d, t := u.d, u.t
	path := classify(addr, intro.Peer)
	if old := InfoOf(u.conn); old != nil {
		info := *old
		info.Path, info.Remote = path, addr
		if spare != nil {
			if la, ok := spare.LocalAddr().(*net.UDPAddr); ok {
				ap := la.AddrPort()
				info.Local = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
			}
		}
		u.conn.SetValue(infoKey{}, &info)
	}
	// Where the keeper finds the session now.
	if spare != nil {
		u.lp.hardMoved(spare)
	} else {
		u.lp.onPathConn(u.pc)
	}
	after := time.Since(u.start).Round(time.Second)
	d.log.Info("relayed session moved to a direct path after "+after.String(), "target", t.canonical, "path", path, "remote", addr, "attempt", u.attempts)
	// Punching works between these networks now: the next dial need not
	// set up the relay at once.
	setRelayHint(d.dir, t.canonical, intro.Reflexive, intro.Peer.Reflexive, false)
	time.AfterFunc(u.timing.drain, u.release)
}

// netPrint summarises the machine's addresses for spotting a network change:
// the IPv4 addresses and IPv6 /64s (temporary IPv6 addresses come and go
// within their /64).
func netPrint(addrs []netip.Addr) string {
	keys := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if a.Is6() {
			a = netip.PrefixFrom(a, 64).Masked().Addr()
		}
		keys = append(keys, a.String())
	}
	slices.Sort(keys)
	return strings.Join(slices.Compact(keys), ",")
}
