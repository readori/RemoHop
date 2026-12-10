package nat

import (
	"crypto/hmac"
	crand "crypto/rand"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// # Hard-NAT punching
//
// A symmetric NAT that picks each new mapping's public port at random
// gives its side's probes to the peer a port nobody can know. Facing a full
// or restricted cone that does not matter: such a NAT lets in any port of
// an address it has sent to, and the probe's port is adopted as a
// peer-reflexive candidate. Facing a port-restricted cone it does, and
// port prediction (predict.go) cannot help either: there is nothing to
// predict. Such pairs used to end up on the relay.
//
// They can still meet by numbers, the "birthday" way. The symmetric side
// opens many mappings towards the one address of the peer it knows: the
// address the rendezvous server observed the cone side at, which is where
// all of the cone side's packets come from. Each mapping lets in packets
// from exactly that address. The cone side meanwhile probes random ports
// on the address the server observed the symmetric side at ("the spray").
// A probe that lands on one of the mappings is let in, and the answer to
// it goes back out through the same mapping, to a port the cone side's
// NAT has just sent to, so it is let in there too. With maxSpares
// mappings among the 64,512 ports above 1023, each sprayed port has a 1 in
// 252 chance of being one of them: the first hit comes after about 250
// probes, 1024 probes miss them all about once in 60 attempts, and
// maxSpray about once in 3,000.
//
// A NAT reuses the mapping of one socket towards one destination, so each
// mapping needs a socket of its own: a spare (Socket.ListenSpare), which
// probes the peer's observed address. Its first probes go out with low
// TTLs, as a host's priming does (see "Who sends first" in the package
// comment): they open our own NAT without reaching the peer's, so that a
// cone NAT that remembers unsolicited packets is not given a stray entry
// for a port it is about to spray. The later rounds use the normal TTL,
// for a NAT farther away than the low TTLs reach and for sockets that
// cannot set a TTL per packet; such a probe gets in where the spray has
// already opened the cone side's NAT for its port, and is answered from
// there. The spray itself goes out with the normal TTL, as it must reach
// the other NAT. A host that sprays waits sprayLead first, for the client
// to open its spares; a host's spares are open before it answers the
// introduction, so a client sprays at once.
//
// # Which socket the session runs on
//
// The path the spray finds runs through one spare on the symmetric side,
// so the QUIC connection has to run on that socket: what the main socket
// sends leaves the NAT through its own mapping, which the cone side never
// sent to. Feeding the spare's packets into the main socket's QUIC
// transport instead would mean reading the main socket through a wrapper,
// which would cost every session the batched receive path quic-go uses.
// So the session moves instead: the spare a valid probe of the session
// arrives on is taken over as a Socket of its own the moment it arrives,
// before it is answered, so that the QUIC handshake that follows finds a
// transport there.
//
//   - A client dials QUIC from it. Connect returns it in Punched.Socket;
//     the caller runs the session on it and closes it after.
//   - A host serves QUIC on it as on its main socket (ServeSpare), and the
//     client dials it like any peer-reflexive candidate.
//
// What runs on the spare is an ordinary session. A session that exists
// can move onto a spare too, but only on the client: the relay upgrade
// (internal/dial, upgrade.go) punches this way when the client is the
// symmetric side, and moves the connection onto the spare that wins by
// QUIC connection migration, with the spare's own transport as the new
// path. The spare is the client's: a QUIC server cannot move its own end
// of a connection to another socket, so when the host is the symmetric
// side an existing session cannot use this kind of punching (upgrade.go
// says why in full). The path keeper does not punch this way itself; a
// session whose path dies goes to the relay as before, and from there
// back to a direct path through the upgrade.
//
// A spare is taken over only for a probe from the peer, which the peer
// sends only to a port of ours it sprayed or adopted, and so will listen
// to (see read). The spares not taken over are closed when the punch ends
// or spareLife after they were opened, whichever comes first.
//
// # Who takes part
//
// Both sides have to take part, and know that the other does; otherwise
// one sends hundreds of probes nobody waits for. Each says so with a hint
// in its candidates (HardHint): its own address as the server observes it,
// once more, before any port prediction's hint. To an older peer it is a
// duplicate of a candidate it already probes, so it costs nothing, and an
// older server passes it on like any candidate on the observed address. A
// client adds it when it asks for a new session, and for a relay upgrade
// when it is the symmetric side (and the upgrade's own limits allow, see
// upgrade.go), but not for the path keeper; a host only when the client's
// request had it, and its punch for it takes part (Session.Hard, see
// Bounds). A side adds it only when it can do its part: a cone (it
// sprays), or a symmetric NAT without a prediction that can open spares (a
// host also needs ServeSpare). Neither the server nor an older peer needs
// to change.
//
// # Bounds
//
// The spray goes to one address only: the IP the rendezvous server
// observed the peer at, from which the peer's own packets came (the same
// rule as for a prediction). It is never aimed at an address the peer
// merely names. It is at most maxSpray probes of 36 bytes, sprayBatch every
// sprayTick (1,000 a second), once per introduction, and it stops as soon
// as anything is heard from the peer. The spares send to one address and
// port only, the peer's observed one: at most maxSpares sockets with
// len(spareRounds) rounds each, most of them with a TTL too low to leave
// our own network. Neither the peer nor the server can point any of this
// elsewhere or make it more. A dishonest server could, as for every
// candidate, claim a third party's address as the peer's: that party would
// then receive at most maxSpray probes (74 KB over two seconds) and the
// spares' maxSpares × 3 normal probes (28 KB) per introduction, the third
// from spares that cannot set a TTL per packet.
//
// The spares are also bounded across punches, as each is a file
// descriptor, and a host takes introductions from anyone who knows its ID:
// with maxSessions punches on a Socket it could otherwise be made to hold
// maxSessions × maxSpares sockets at once, and even one punch's spares
// would take every descriptor a process gets by default on macOS (256).
//
//   - The whole process keeps at most liveSpareLimit spares open at once,
//     over all punches on all Sockets: maxLiveSpares, or a quarter of the
//     soft limit on open files where that is lower (read once; Go raises
//     the soft limit to the hard one at start where it can). A punch
//     takes what is left of it, as little as none, and gives it back as
//     its spares close. A spare taken over gives its place back at once:
//     from then on it is the socket of a session, there are at most
//     maxLearned of them per punch, and it lives as long as the session,
//     which may be hours, and should not shrink every later punch's odds
//     meanwhile. Counting it until it closes would mean wrapping the
//     socket, and losing the batched receive path quic-go takes on it.
//   - A host takes part, spraying or with spares (or probing the window of
//     a punch between two predictable symmetric NATs, joint.go), in at
//     most maxHostHard introductions at a time on one Socket. Others are
//     punched the ordinary way, and so usually reach the relay; the host's
//     answer to them has no HardHint, so the client neither sprays nor
//     opens spares for them.
//
// Fewer spares only lower the odds: with 64 (a quarter of macOS's 256),
// maxSpray probes miss them all about once in eight punches. A host knows
// how many it got before it answers, and adds no HardHint if none. A
// client has to say whether it takes part before the punch; it does not
// if the budget is used up when it asks, but it may still be by the time
// the punch starts, and then the host sprays to ports nobody opened. That
// costs no more than the bounds above, and the punch goes on the
// ordinary way.

const (
	// maxSpares bounds the spare sockets, and so the mappings, the
	// symmetric side opens for one punch.
	maxSpares = 256

	// maxSpray bounds the random ports the cone side probes in one punch.
	maxSpray = 2048

	// sprayBatch probes go out every sprayTick: 1,000 a second, a pace a
	// home router and the NATs on the way take without dropping, which
	// sprays maxSpray ports in two seconds.
	sprayBatch = 4
	sprayTick  = 4 * time.Millisecond

	// sprayLead is how long a host waits before it sprays: the client
	// opens its spares within a round trip of the host's answer. Spraying
	// before they exist wastes the probes, and a symmetric NAT that keeps
	// state for unsolicited packets would avoid the very ports sprayed.
	sprayLead = 500 * time.Millisecond

	// spareLife is how long the spares wait for the spray, from when they
	// were opened: past the end of a host's spray (sprayLead plus two
	// seconds) with margin for the client's late start.
	spareLife = 5 * time.Second

	// maxSpareErrors ends a spare whose reads keep failing.
	maxSpareErrors = 16

	// maxLiveSpares bounds the spares open at once in the process, over
	// all punches (see Bounds): two punches' worth.
	maxLiveSpares = 2 * maxSpares

	// maxHostHard bounds the introductions a host takes part in hard-NAT
	// punching (or joint prediction, joint.go) for at once, on one Socket.
	maxHostHard = 2
)

// spareBudget counts the spares open in the process against its limit.
var spareBudget struct {
	mu    sync.Mutex
	live  int
	limit int
	set   bool // limit has been read (or set by a test)
}

// liveSpareLimitLocked returns the process's limit on open spares, reading
// it the first time.
func liveSpareLimitLocked() int {
	if !spareBudget.set {
		spareBudget.limit, spareBudget.set = maxLiveSpares, true
		if soft := openFileLimit(); soft > 0 && soft/4 < maxLiveSpares {
			spareBudget.limit = soft / 4
		}
	}
	return spareBudget.limit
}

// reserveSpares takes up to n places for spares from the budget, and
// returns how many it got.
func reserveSpares(n int) int {
	spareBudget.mu.Lock()
	defer spareBudget.mu.Unlock()
	n = max(0, min(n, liveSpareLimitLocked()-spareBudget.live))
	spareBudget.live += n
	return n
}

// releaseSpares gives n places back.
func releaseSpares(n int) {
	spareBudget.mu.Lock()
	spareBudget.live -= n
	spareBudget.mu.Unlock()
}

// sparesLeft is how many spares a punch could open now.
func sparesLeft() int {
	spareBudget.mu.Lock()
	defer spareBudget.mu.Unlock()
	return max(0, liveSpareLimitLocked()-spareBudget.live)
}

// SetSpareLimitForTest sets the process's limit on open spares to n, until
// restore.
func SetSpareLimitForTest(n int) (restore func()) {
	spareBudget.mu.Lock()
	defer spareBudget.mu.Unlock()
	old, oldSet := spareBudget.limit, spareBudget.set
	spareBudget.limit, spareBudget.set = n, true
	return func() {
		spareBudget.mu.Lock()
		spareBudget.limit, spareBudget.set = old, oldSet
		spareBudget.mu.Unlock()
	}
}

// takeHardSlot takes one of the Socket's maxHostHard places for a host's
// session, if one is free.
func (s *Socket) takeHardSlot() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hard >= maxHostHard {
		return false
	}
	s.hard++
	return true
}

// endHard gives back the session's place among its Socket's hard-NAT
// punches, if it has one, once its spray or its spares are done.
func (p *Session) endHard() {
	p.hardOnce.Do(func() {
		if p.hardSlot {
			p.sock.mu.Lock()
			p.sock.hard--
			p.sock.mu.Unlock()
		}
	})
}

// Hard reports whether the session takes part in hard-NAT punching (it
// sprays, or it has opened spares) or in punching two predictable
// symmetric NATs (joint.go). A host answers an introduction with a
// HardHint only if so.
func (p *Session) Hard() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sprayed) > 0 || p.spares != nil || p.joint
}

// spareRounds are the rounds of probes each spare sends the peer's
// observed address: when (from the moment it was opened), and with which
// TTLs; none means the normal one. The low TTLs cover a NAT up to four
// routers away and stay well short of the peer's. The normal rounds come
// late, once most of the spray has gone out: a normal probe that reaches
// a cone NAT which remembers unsolicited packets before the spray has
// opened it for the probe's port loses that port. Until then they only
// matter where the low TTLs do not reach our NAT. A spare that cannot set
// a TTL per packet sends one normal probe in the first round instead and
// skips the other low one.
var spareRounds = []spareRound{
	{0, []int{2, 3}},
	{150 * time.Millisecond, []int{4, 6}},
	{1600 * time.Millisecond, nil},
	{2800 * time.Millisecond, nil},
}

// spareRound is one round of a spare's probes: when, from the moment the
// spare was opened, and with which TTLs (none: the normal one).
type spareRound struct {
	after time.Duration
	ttls  []int
}

// HardHint returns the candidate that tells the peer this side takes part
// in hard-NAT punching, if it can for natType, the NAT type it reports: a
// cone sprays; a symmetric NAT without a prediction opens spares, which
// takes ListenSpare and, for a host, ServeSpare. A symmetric NAT with a
// prediction takes part in punching another one (joint.go): a client
// opens spares for it, a host only probes from its main socket. The
// candidate is the address the rendezvous server observes the socket at,
// as ProbeNAT saw it; signal puts it right before a prediction's hint (see
// ReadHardHint).
//
// A symmetric client also needs room for spares in the process's budget
// when it asks (see Bounds); a host decides with the punch, which it
// starts before it answers, and passes the hint on only if Session.Hard.
func (s *Socket) HardHint(natType Type, role Role) (netip.AddrPort, bool) {
	s.mu.Lock()
	observed, pred := s.observed, s.pred
	s.mu.Unlock()
	if !observed.Addr().Is4() || observed.Port() == 0 {
		return netip.AddrPort{}, false
	}
	switch {
	case natType == TypeCone:
	case natType == TypeSymmetric && !pred.Valid() && s.ListenSpare != nil && role == RoleClient && sparesLeft() > 0:
	case natType == TypeSymmetric && !pred.Valid() && s.ListenSpare != nil && role == RoleHost && s.ServeSpare != nil:
	case natType == TypeSymmetric && pred.Valid() && s.ListenSpare != nil && role == RoleClient && sparesLeft() > 0:
	case natType == TypeSymmetric && pred.Valid() && role == RoleHost:
	default:
		return netip.AddrPort{}, false
	}
	return observed, true
}

// ReadHardHint looks for a HardHint at the end of a peer's self-reported
// candidates local (after any prediction's hint has been taken off, see
// ReadHint): the address the rendezvous server observed it at, reflexive.
// It reports whether there is one, and returns the candidates without it.
// No honest list ends with that address otherwise: a peer behind a NAT has
// no interface with its public address, and a router-mapped address that
// happens to equal it comes first, before the interface addresses.
func ReadHardHint(reflexive netip.AddrPort, local []netip.AddrPort) (bool, []netip.AddrPort) {
	n := len(local)
	if n == 0 || !reflexive.Addr().Is4() || local[n-1] != reflexive {
		return false, local
	}
	return true, local[: n-1 : n-1]
}

// UsesHardNAT reports whether a punch between two sides with these NAT
// types takes the hard-NAT way: one is symmetric without a prediction
// (localPred, remotePred), the other a cone, and the peer said it takes
// part (peerHard). Both sides come to the same answer.
func UsesHardNAT(local, remote Type, localPred, remotePred, peerHard bool) bool {
	return peerHard && ((local == TypeSymmetric && !localPred && remote == TypeCone) ||
		(local == TypeCone && remote == TypeSymmetric && !remotePred))
}

// hardPlan decides this side's part in a punch: the ports to spray, or the
// address to open spares towards (see UsesHardNAT). observed must be a
// candidate the session probes anyway, globally routable, IPv4.
func (p *Session) hardPlan(cfg PunchConfig, natType Type) (spray []netip.AddrPort, spares netip.AddrPort) {
	s := p.sock
	obs := normalize(cfg.Observed)
	if !cfg.PeerHard || !obs.Addr().Is4() || obs.Port() == 0 || !Routable(obs.Addr()) || s.excludes(obs.Addr()) || !p.known[obs] {
		return nil, netip.AddrPort{}
	}
	_, ownPred := s.Prediction()
	if !UsesHardNAT(natType, cfg.PeerNAT, ownPred, cfg.Predicted.Valid(), true) {
		return nil, netip.AddrPort{}
	}
	if natType == TypeCone {
		return sprayTargets(obs.Addr(), maxSpray, p.known, newSprayRand()), netip.AddrPort{}
	}
	if s.ListenSpare == nil || (p.role == RoleHost && s.ServeSpare == nil) {
		return nil, netip.AddrPort{}
	}
	return nil, obs
}

// spraySeed, when not zero, seeds every spray instead of crypto/rand.
var spraySeed atomic.Uint64

// SetSpraySeedForTest makes the random ports of every spray come from seed
// (tests of other packages that need a reproducible punch), until restore.
func SetSpraySeedForTest(seed uint64) (restore func()) {
	old := spraySeed.Swap(seed)
	return func() { spraySeed.Store(old) }
}

func newSprayRand() *rand.Rand {
	seed := spraySeed.Load()
	if seed == 0 {
		var b [8]byte
		crand.Read(b[:])
		seed = binary.LittleEndian.Uint64(b[:])
	}
	return rand.New(rand.NewPCG(seed, seed^0x6a09e667f3bcc909))
}

// sprayTargets returns n distinct random ports on ip, from the range NATs
// allocate from (1024 and up), none of them among skip.
func sprayTargets(ip netip.Addr, n int, skip map[netip.AddrPort]bool, r *rand.Rand) []netip.AddrPort {
	seen := make(map[uint16]bool, n)
	out := make([]netip.AddrPort, 0, n)
	for len(out) < n {
		port := uint16(1024 + r.IntN(65536-1024))
		to := netip.AddrPortFrom(ip, port)
		if seen[port] || skip[to] {
			continue
		}
		seen[port] = true
		out = append(out, to)
	}
	return out
}

// spray probes targets, sprayBatch every sprayTick after lead, until the
// peer is heard from or the session ends.
func (p *Session) spray(targets []netip.AddrPort, lead time.Duration) {
	defer p.endHard()
	if lead > 0 && !p.sprayWait(lead) {
		return
	}
	for i := 0; i < len(targets); i += sprayBatch {
		for _, to := range targets[i:min(i+sprayBatch, len(targets))] {
			p.sock.send(p.packet(pktProbe, nil), to)
		}
		if !p.sprayWait(sprayTick) {
			return
		}
	}
}

// sprayWait waits for d, and reports false if the spray should stop.
func (p *Session) sprayWait(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-p.heard:
	case <-p.closed:
	case <-p.sock.done:
	}
	return false
}

// spares are the spare sockets of one punch, each with a mapping of its own
// towards target: the peer's observed address, or for joint prediction
// (joint.go) a predicted port on it. rounds are the probes each sends.
type spares struct {
	sess   *Session
	target netip.AddrPort
	rounds []spareRound
	opened time.Time
	taken  atomic.Int32 // how many have been taken over

	closeOnce sync.Once
	done      chan struct{}

	mu   sync.Mutex
	open []*spare // the ones not taken over, until closed
}

type spare struct {
	pc  net.PacketConn
	ttl func(p []byte, to netip.AddrPort, ttl int) error
}

// openSpares opens up to n spares, as many as the process's budget has
// room for, one every pace, and sends each one's first round of rounds as
// it opens; the later rounds follow in the background. It returns nil if
// it could open none.
func openSpares(sess *Session, target netip.AddrPort, n int, rounds []spareRound, pace time.Duration) *spares {
	n = reserveSpares(n)
	ss := &spares{sess: sess, target: target, rounds: rounds, opened: time.Now(), done: make(chan struct{})}
	for i := range n {
		if i > 0 && pace > 0 && !sess.wait(pace) {
			releaseSpares(n - i) // the session is over
			break
		}
		pc, err := sess.sock.ListenSpare()
		if err != nil {
			releaseSpares(n - i) // out of sockets: do with the ones there are
			break
		}
		sp := &spare{pc: pc, ttl: ttlWriter(pc)}
		ss.mu.Lock()
		ss.open = append(ss.open, sp)
		ss.mu.Unlock()
		ss.probe(sp, 0)
		go ss.read(sp)
	}
	if ss.count() == 0 {
		return nil
	}
	go ss.run()
	return ss
}

// run sends the later rounds and closes the spares when their time is up.
func (ss *spares) run() {
	defer ss.close()
	for i := 1; i < len(ss.rounds); i++ {
		t := time.NewTimer(time.Until(ss.opened.Add(ss.rounds[i].after)))
		select {
		case <-t.C:
		case <-ss.done:
			t.Stop()
			return
		case <-ss.sess.closed:
			t.Stop()
			return
		}
		ss.mu.Lock()
		open := append([]*spare(nil), ss.open...)
		ss.mu.Unlock()
		for _, sp := range open {
			ss.probe(sp, i)
		}
	}
	t := time.NewTimer(time.Until(ss.opened.Add(spareLife)))
	defer t.Stop()
	select {
	case <-t.C:
	case <-ss.done:
	case <-ss.sess.closed:
	}
}

// probe sends round i of sp's probes.
func (ss *spares) probe(sp *spare, i int) {
	r := ss.rounds[i]
	pkt := ss.sess.packet(pktProbe, nil)
	switch {
	case r.ttls == nil || (sp.ttl == nil && i == 0):
		sp.pc.WriteTo(pkt, net.UDPAddrFromAddrPort(ss.target))
	case sp.ttl != nil:
		for _, ttl := range r.ttls {
			sp.ttl(pkt, ss.target, ttl)
		}
	}
}

// read waits for the session's first valid probe from the target on sp,
// and takes sp over when it comes.
//
// Only a probe: the peer probes an address of ours only when it has
// sprayed it or adopted it as a candidate, so it will take an answer from
// it. An ack only says that our probe got through, and the peer may have
// run out of candidates it adopts (maxLearned) by then, if several
// spares' probes reached it: a spare taken over for that would answer a
// peer that does not listen, while the spares it does listen to closed.
func (ss *spares) read(sp *spare) {
	buf := make([]byte, 128)
	failures := 0
	for {
		n, from, err := sp.pc.ReadFrom(buf)
		if err != nil {
			// Closed, or something like an oversized datagram on
			// Windows: only the former ends the spare, unless errors
			// keep coming.
			if failures++; errors.Is(err, net.ErrClosed) || failures == maxSpareErrors {
				return
			}
			continue
		}
		failures = 0
		src, ok := addrPortOf(from)
		if !ok || src != ss.target || n != probeLen {
			continue
		}
		pkt := buf[:n]
		if pkt[0] != pktProbe || !hasHeader(pkt, pkt[0]) || [8]byte(pkt[4:12]) != ss.sess.tag ||
			!hmac.Equal(pkt[20:36], ss.sess.mac(pkt[:20], ss.sess.role.peer())) {
			continue
		}
		ss.takeOver(sp, append([]byte(nil), pkt...), src)
		return
	}
}

// takeOver makes sp, on which the probe pkt from the peer arrived, a
// Socket that the session can run on (see "Which socket the session runs
// on"), with a punch session of its own that answers pkt and the probes
// after it. At most maxLearned spares are taken over, as many as the peer
// adopts: usually one, the spray's first hit; more when the spares' own
// probes reach a peer whose NAT lets them in. The others stay open until
// the punch ends, in case the peer still probes one.
func (ss *spares) takeOver(sp *spare, pkt []byte, src netip.AddrPort) {
	if ss.taken.Add(1) > maxLearned {
		return // the peer has all it adopts; this one is closed with the rest
	}
	ss.mu.Lock()
	i := slices.Index(ss.open, sp)
	if i >= 0 {
		ss.open = slices.Delete(ss.open, i, i+1)
	}
	ss.mu.Unlock()
	if i < 0 {
		return // closed with the rest meanwhile
	}
	releaseSpares(1) // a session's socket from now on (see Bounds)

	p := ss.sess
	life := time.Until(p.deadline)
	if life <= 0 {
		sp.pc.Close()
		return
	}
	var aux *Socket
	var err error
	if p.role == RoleHost {
		aux, err = p.sock.ServeSpare(sp.pc) // it owns the socket from now on
	} else {
		aux, err = NewSocket(sp.pc)
	}
	if err != nil {
		sp.pc.Close()
		return
	}
	aux.Locals, aux.Excluded = p.sock.Locals, p.sock.Excluded
	if p.role == RoleClient {
		// A session that runs here may later be moved from here to a
		// new path the same way (internal/dial, upgrade.go).
		aux.ListenSpare = p.sock.ListenSpare
	}
	aux.mu.Lock()
	aux.natType = TypeSymmetric // so that a host's session on it does not hold back
	aux.mu.Unlock()
	drop := func() {
		if p.role == RoleClient {
			aux.Close()
		}
	}
	sub, err := aux.PunchWith(PunchConfig{Nonce: p.nonce, Role: p.role, Remote: []netip.AddrPort{src}, Lifetime: life, parent: p})
	if err != nil {
		drop()
		return
	}
	if !p.adopt(aux, sub) {
		sub.Close()
		drop()
		return
	}
	sub.handle(pkt, src)
}

// close closes every spare not taken over.
func (ss *spares) close() {
	ss.closeOnce.Do(func() {
		close(ss.done)
		ss.mu.Lock()
		open := ss.open
		ss.open = nil
		ss.mu.Unlock()
		for _, sp := range open {
			sp.pc.Close()
		}
		releaseSpares(len(open))
		ss.sess.endHard()
	})
}

// count is the number of spares still open, for tests.
func (ss *spares) count() int {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return len(ss.open)
}

// SparePath is a path proven on a spare that was taken over: Remote
// answered probes on Socket, the spare, which runs a QUIC transport of its
// own (see "Which socket the session runs on").
type SparePath struct {
	Remote netip.AddrPort
	Socket *Socket
}

// adopt records a spare taken over, with the punch session on it; it
// reports false if the session has ended meanwhile.
func (p *Session) adopt(aux *Socket, sub *Session) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ended {
		return false
	}
	p.subs = append(p.subs, sub)
	if p.role == RoleClient {
		p.spareSocks = append(p.spareSocks, aux)
	}
	return true
}

// TakeSpare hands the spare socket of a SparePath to the caller, who
// closes it from then on. It reports false if the socket is not the
// session's to hand out (any more): the session has ended and closed it,
// or somebody took it already.
func (p *Session) TakeSpare(aux *Socket) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, s := range p.spareSocks {
		if s == aux {
			p.spareSocks = append(p.spareSocks[:i], p.spareSocks[i+1:]...)
			return true
		}
	}
	return false
}

// closeSpares ends what hard-NAT punching left running: spares not taken
// over, the punch sessions on those that were, and (for a client) the
// sockets nobody took.
func (p *Session) closeSpares() {
	p.mu.Lock()
	p.ended = true
	ss, subs, socks := p.spares, p.subs, p.spareSocks
	p.subs, p.spareSocks = nil, nil
	p.mu.Unlock()
	if ss != nil {
		ss.close()
	}
	for _, sub := range subs {
		sub.Close()
	}
	for _, s := range socks {
		s.Close()
	}
}

// spareCount is the number of the session's spares still open, for tests.
func (p *Session) spareCount() int {
	p.mu.Lock()
	ss := p.spares
	p.mu.Unlock()
	if ss == nil {
		return 0
	}
	return ss.count()
}
