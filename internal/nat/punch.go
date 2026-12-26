package nat

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/quic-go"
)

const (
	// NonceSize is the length of the session nonce the rendezvous server
	// hands to both peers.
	NonceSize = 32

	// maxLearned bounds how many peer-reflexive addresses one session
	// adopts, so forged probes cannot turn us into a packet source aimed
	// at arbitrary addresses.
	maxLearned = 4

	probeFirstInterval = 40 * time.Millisecond
	probeMaxInterval   = 400 * time.Millisecond

	// DefaultPunchTime is how long the peers keep probing before the
	// attempt is declared failed. NATs that are going to open do so within
	// the first few probes; the rest is margin for packet loss.
	DefaultPunchTime = 8 * time.Second

	// maxDials bounds the QUIC handshakes raced over working paths.
	maxDials = 3

	// maxHedges bounds the extra handshakes started over a path whose
	// first one has not finished (see hedgeAfter).
	maxHedges = 6

	// maxRoutable bounds how many globally routable addresses one session
	// probes on somebody's say-so. The candidates come from the other peer
	// through the rendezvous server, neither of which is trusted not to
	// name a third party. An honest peer has up to three: the public IPv4
	// address the server saw, a port its router forwards on that same
	// address (internal/portmap), and one IPv6 address. The server lets
	// no more through either: self-reported IPv4 addresses only on the
	// address it observed, and at most one IPv6 address it cannot check.
	maxRoutable = 3

	// hostHold is how long a host waits to hear from the client before it
	// sends normal-TTL probes to the client's public candidates, and
	// primeTTLs are the TTLs it probes with meanwhile; see "Who sends
	// first" in the package comment. The hold normally ends early, when
	// the client's first probe arrives; its length only has to outlast
	// the time from the host's answer to that probe: the answer's trip
	// through the rendezvous server to the client, and the client getting
	// round to probing, which on a loaded or slow machine can take a good
	// part of a second. A hold that ends too soon loses the punch between
	// NATs that remember unsolicited packets. A long one costs time only
	// when the client's probes cannot reach the host, which is the case
	// until the host's own NAT has been opened: see primeLadder.
	hostHold = 2 * time.Second

	// hostLinger is how long a host keeps a punch session going after the
	// path has been proven. By then the client is already dialling QUIC
	// through the open mappings; the short tail only covers a client that
	// lost our first acks. Ending early keeps a busy host's session table
	// (maxSessions) free for new clients.
	hostLinger = 2 * time.Second
)

// primeLadder is what a holding host probes the client's public candidates
// with: the TTLs of each rung, from the time after the start of the punch
// that the rung names.
//
// A priming probe has to get past the host's own NATs, to open them for
// the client, without reaching the client's NAT before the client has sent
// (see "Who sends first"). TTL 2 opens a NAT one hop away, TTL 3 also a
// second one right behind it (a home router behind the provider's box),
// and neither gets anywhere near the other side. That is all the first
// rung sends, and it is enough at home.
//
// It is not enough where the NAT is further out: an office's firewall
// behind its switches and core routers, a carrier-grade NAT some hops into
// the provider's network. There the first rung opens nothing, the client's
// probes are dropped at the host's NAT, and the host hears nothing until
// the hold ends: every such punch took two seconds, long enough that a
// relay, where one is offered, was set up first and carried the session
// although a direct path existed. So the TTL grows while the hold lasts,
// slowly: each higher rung comes later, when the client is more certain
// to have sent its first probe (it does within a round trip or two of the
// host's answer, which is when the ladder starts), and a probe that does
// reach the client's NAT after that is expected there and does no harm.
// A rung that is still short of the host's NAT costs 200 ms; one that
// overshoots matters only towards a NAT that remembers unsolicited
// packets and a client that had not sent by then.
var primeLadder = [...]primeRung{
	{0, [2]int{2, 3}},
	{200 * time.Millisecond, [2]int{4, 5}},
	{400 * time.Millisecond, [2]int{6, 7}},
	{600 * time.Millisecond, [2]int{8, 10}},
	{800 * time.Millisecond, [2]int{12, 16}},
}

type primeRung struct {
	after time.Duration
	ttls  [2]int
}

// Session is one punch in progress towards one peer.
type Session struct {
	sock     *Socket
	role     Role
	nonce    []byte
	key      []byte
	tag      [8]byte
	deadline time.Time

	paths chan netip.AddrPort
	// proven is closed when the first path has been found, heard when the
	// first valid packet from the peer has arrived.
	proven     chan struct{}
	provenOnce sync.Once
	heard      chan struct{}
	heardOnce  sync.Once

	closeOnce sync.Once
	closed    chan struct{}

	// holding is set while the host holds back normal probes (see
	// "Who sends first"); the predicted-port sweep reads it. rung is the
	// rung of primeLadder its priming probes are on.
	holding atomic.Bool
	rung    atomic.Int32
	// predicted is the window of predicted ports being probed (fixed
	// before the session is registered), hit closed when a packet from
	// one of them has arrived, which ends the sweep.
	predicted map[netip.AddrPort]bool
	hit       chan struct{}
	hitOnce   sync.Once

	// Hard-NAT punching (hard.go): sprayed are the random ports this side
	// probes (fixed before the session is registered), sparePaths the
	// paths proven on spares taken over, parent the session a session on
	// such a spare belongs to. hardSlot says a host's session holds one of
	// its Socket's maxHostHard places, given back once by endHard.
	sprayed    map[netip.AddrPort]bool
	sparePaths chan SparePath
	parent     *Session
	hardSlot   bool
	hardOnce   sync.Once
	// joint says the session takes part in punching two predictable
	// symmetric NATs (joint.go): a host's probes its window, a client's
	// has opened spares for it. Set before the session is registered (a
	// host's) or under mu (a client's). A host's jointMade is how many
	// new mappings its punch makes, from jointPred, its prediction then.
	joint     bool
	jointPred Prediction
	jointMade int

	mu      sync.Mutex
	remotes []netip.AddrPort
	known   map[netip.AddrPort]bool
	working map[netip.AddrPort]bool
	learned int
	// spares are the spare sockets this side opened, if any; subs the
	// punch sessions on those taken over, spareSocks (a client's) those
	// sockets until Connect hands one out; ended is set once closed.
	spares     *spares
	subs       []*Session
	spareSocks []*Socket
	ended      bool
}

var sha256New = sha256.New

func derive(nonce []byte, label string) []byte {
	m := hmac.New(sha256.New, nonce)
	m.Write([]byte(label))
	return m.Sum(nil)
}

// Punch starts probing remote, the peer's candidates, and answering the
// peer's probes, for at most lifetime. Both peers must call it with the
// same nonce and opposite roles. The caller should Close the session once
// it has what it wanted.
func (s *Socket) Punch(nonce []byte, role Role, remote []netip.AddrPort, lifetime time.Duration) (*Session, error) {
	return s.PunchWith(PunchConfig{Nonce: nonce, Role: role, Remote: remote, Lifetime: lifetime})
}

// PunchConfig describes a punch session; see Punch.
type PunchConfig struct {
	Nonce    []byte
	Role     Role
	Remote   []netip.AddrPort
	Lifetime time.Duration
	// Predicted is the peer's port prediction (see predict.go) as the
	// rendezvous exchange delivered it: its IP is the address the server
	// observed the peer at. When it is valid and our NAT is a cone (or
	// there is none), the session also probes up to maxPredicted
	// predicted ports on that address. It is ignored for an address that
	// is not among Remote or not globally routable.
	Predicted Prediction
	// PeerNAT is the NAT type the peer reported, PeerHard that it takes
	// part in hard-NAT punching (its candidates had a HardHint), and
	// Observed its address as the rendezvous server observed it. With
	// them, a punch between a symmetric NAT whose ports cannot be
	// predicted and a cone sprays random ports on Observed's IP from the
	// cone, or opens spare sockets towards Observed from the symmetric
	// side (see hard.go). Observed must be among Remote.
	//
	// When both NATs are symmetric and both sides have a prediction,
	// PeerHard says the peer takes part in punching them by their
	// predictions (see joint.go): a host then probes a window of
	// Predicted's ports, a client opens spares towards one of them.
	PeerNAT  Type
	PeerHard bool
	Observed netip.AddrPort

	// parent is the session whose spare this session's socket is.
	parent *Session
}

// PunchWith is Punch with the whole configuration.
func (s *Socket) PunchWith(cfg PunchConfig) (*Session, error) {
	nonce, role, remote, lifetime := cfg.Nonce, cfg.Role, cfg.Remote, cfg.Lifetime
	if len(nonce) != NonceSize {
		return nil, errors.New("nat: bad session nonce")
	}
	sess := &Session{
		sock:       s,
		role:       role,
		nonce:      append([]byte(nil), nonce...),
		key:        derive(nonce, "remohop punch key"),
		tag:        [8]byte(derive(nonce, "remohop punch tag")),
		deadline:   time.Now().Add(lifetime),
		paths:      make(chan netip.AddrPort, 16),
		proven:     make(chan struct{}),
		heard:      make(chan struct{}),
		closed:     make(chan struct{}),
		hit:        make(chan struct{}),
		sparePaths: make(chan SparePath, 4),
		parent:     cfg.parent,
		known:      map[netip.AddrPort]bool{},
		working:    map[netip.AddrPort]bool{},
	}
	routable := 0
	for _, r := range remote {
		r = normalize(r)
		if !r.IsValid() || r.Port() == 0 || sess.known[r] || len(sess.remotes) >= 2*MaxCandidates {
			continue
		}
		if s.excludes(r.Addr()) {
			// Reached only through our own tunnel (exclude.go).
			continue
		}
		if Routable(r.Addr()) {
			if routable == maxRoutable {
				continue
			}
			routable++
		}
		sess.known[r] = true
		sess.remotes = append(sess.remotes, r)
	}

	// Port prediction: the window is probed only on an address the peer
	// was given as a candidate (its observed one), and only from a NAT
	// that keeps one public port for all destinations. From a symmetric
	// NAT every probe would take a port of its own, and move our own
	// allocator on past what the peer may have predicted of us.
	natType := s.NATType()
	var sweep []netip.AddrPort
	if pred := cfg.Predicted; pred.Valid() && (natType == TypeCone || natType == TypeNone) &&
		Routable(pred.IP) && !s.excludes(pred.IP) && sess.remoteIP(pred.IP) {
		sweep = pred.targets(maxPredicted)
		sess.predicted = make(map[netip.AddrPort]bool, len(sweep))
		for _, t := range sweep {
			sess.predicted[t] = true
		}
	}

	// Hard-NAT punching (hard.go): this side's part, if any.
	spray, spareTo := sess.hardPlan(cfg, natType)
	if (len(spray) > 0 || spareTo.IsValid()) && role == RoleHost {
		if sess.hardSlot = s.takeHardSlot(); !sess.hardSlot {
			spray, spareTo = nil, netip.AddrPort{} // punch the ordinary way
		}
	}
	if len(spray) > 0 {
		sess.sprayed = make(map[netip.AddrPort]bool, len(spray))
		for _, t := range spray {
			sess.sprayed[t] = true
		}
	}
	// Two predictable symmetric NATs (joint.go): this side's part, if
	// any. A host's counts among its hard-NAT punches.
	window, jointTo := sess.jointPlan(cfg, natType)
	if len(window) > 0 {
		if sess.hardSlot = s.takeHardSlot(); !sess.hardSlot {
			window = nil // punch the ordinary way
		} else {
			sess.joint = true
			// A probe from one of them ends the sweep (see handle).
			sess.predicted = make(map[netip.AddrPort]bool, len(window))
			for _, t := range window {
				sess.predicted[t] = true
			}
			// The mappings this punch makes: the window's, and the
			// round's to the public IPv4 candidates.
			sess.jointPred, _ = s.Prediction()
			sess.jointMade = len(window)
			for _, r := range sess.remotes {
				if r.Addr().Is4() && Routable(r.Addr()) {
					sess.jointMade++
				}
			}
		}
	}

	s.mu.Lock()
	if len(s.sessions) >= maxSessions {
		s.mu.Unlock()
		sess.endHard()
		return nil, errors.New("nat: too many connection attempts in progress")
	}
	if _, dup := s.sessions[sess.tag]; dup {
		s.mu.Unlock()
		sess.endHard()
		return nil, errors.New("nat: session nonce reused")
	}
	s.sessions[sess.tag] = sess
	s.mu.Unlock()

	// A host that can prime its NAT holds back normal probes to public
	// candidates until the client has spoken or the hold runs out. Not
	// without a NAT (nothing to prime), and not behind a symmetric NAT:
	// its mapping towards the client is new whoever sends first, so the
	// client can only learn it from the host's real probes, which then
	// should not wait. A symmetric host whose ports the client predicts
	// is no exception: its probes open the mapping at the predicted port
	// that the client's probes are then let in at.
	holding := role == RoleHost && s.ttl != nil && natType != TypeSymmetric && natType != TypeNone
	sess.holding.Store(holding)
	// The mappings of a joint punch come first, before the round makes
	// any of its own: see "Order of the packets" in joint.go.
	if len(window) > 0 {
		sess.jointPrime(window)
	}
	if jointTo.IsValid() {
		if ss := openSpares(sess, jointTo, jointSpares, jointSpareRounds, predictPace); ss != nil {
			sess.mu.Lock()
			sess.spares, sess.joint = ss, true
			ended := sess.ended
			sess.mu.Unlock()
			if ended {
				ss.close()
			}
		}
	}
	// The first round goes out before Punch returns. A host calls Punch
	// before it answers the introduction, so its NAT is primed before the
	// client can know where to send: the client's first probe can never
	// arrive ahead of the priming, however the two machines schedule.
	sess.round(holding)
	go sess.run(lifetime, holding)
	if len(sweep) > 0 {
		passes, lead := predictSweeps, time.Duration(0)
		switch {
		case holding:
			// A host that primes probes the window with low TTLs too,
			// which opens its NAT for those ports without reaching the
			// peer's. The first pass goes out at once, unpaced (it only
			// reaches our own router), for the reason the first round
			// does: before the client's first probe can arrive, which on
			// a NAT that remembers unsolicited packets would otherwise
			// close the very port it came from.
			for _, to := range sweep {
				for _, ttl := range sess.primeTTLs() {
					s.ttl(sess.packet(pktProbe, nil), to, ttl)
				}
			}
			passes, lead = predictSweeps-1, predictRepeat
		case role == RoleHost:
			// One that cannot prime gives the client time to open its
			// mapping first.
			lead = predictLead
		}
		go sess.sweep(sweep, passes, lead)
	}
	if len(window) > 0 {
		go sess.jointSweep(window)
	}
	if spareTo.IsValid() {
		// After the first round: the main socket's own probes come first.
		if ss := openSpares(sess, spareTo, maxSpares, spareRounds, 0); ss == nil {
			sess.endHard() // none to be had: an ordinary punch
		} else {
			sess.mu.Lock()
			sess.spares = ss
			ended := sess.ended
			sess.mu.Unlock()
			if ended {
				ss.close()
			}
		}
	}
	if len(spray) > 0 {
		lead := time.Duration(0)
		if role == RoleHost {
			lead = sprayLead
		}
		go sess.spray(spray, lead)
	}
	return sess, nil
}

// remoteIP reports whether ip is the address of one of the candidates.
func (p *Session) remoteIP(ip netip.Addr) bool {
	for _, r := range p.remotes {
		if r.Addr() == ip {
			return true
		}
	}
	return false
}

// sweep probes the predicted ports, paced, in up to passes passes (the
// first after lead), until one of them is heard from or the session ends.
func (p *Session) sweep(targets []netip.AddrPort, passes int, lead time.Duration) {
	for i := range passes {
		wait := predictRepeat
		if i == 0 {
			wait = lead
		}
		if wait > 0 && !p.pause(wait) {
			return
		}
		for _, to := range targets {
			if p.holding.Load() {
				for _, ttl := range p.primeTTLs() {
					p.sock.ttl(p.packet(pktProbe, nil), to, ttl)
				}
			} else {
				p.sock.send(p.packet(pktProbe, nil), to)
			}
			if !p.pause(predictPace) {
				return
			}
		}
	}
}

// wait waits for d, and reports false if the session has ended instead.
func (p *Session) wait(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-p.closed:
	case <-p.sock.done:
	}
	return false
}

// pause waits for d, and reports false if the sweep should stop instead.
func (p *Session) pause(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-p.hit:
	case <-p.closed:
	case <-p.sock.done:
	}
	return false
}

// round sends one probe to every candidate, low-TTL priming probes only to
// public IPv4 candidates while holding.
func (p *Session) round(holding bool) {
	p.mu.Lock()
	targets := append([]netip.AddrPort(nil), p.remotes...)
	p.mu.Unlock()
	for _, r := range targets {
		// Errors are per destination (no route to an IPv6 candidate from
		// an IPv4-only machine, say) and simply mean that candidate will
		// not answer.
		if holding && r.Addr().Is4() && !lanLike(r.Addr()) {
			for _, ttl := range p.primeTTLs() {
				p.sock.ttl(p.packet(pktProbe, nil), r, ttl)
			}
			continue
		}
		p.sock.send(p.packet(pktProbe, nil), r)
	}
}

// primeTTLs are the TTLs of the priming probes right now (see primeLadder).
func (p *Session) primeTTLs() [2]int {
	return primeLadder[min(int(p.rung.Load()), len(primeLadder)-1)].ttls
}

// Paths delivers each remote address a probe-ack arrived from, i.e. each
// address proven reachable in both directions, in the order they answered.
func (p *Session) Paths() <-chan netip.AddrPort { return p.paths }

// SparePaths delivers, for a client, each path that hard-NAT punching
// proved on one of its spares (see hard.go). Paths does not include them:
// they do not run from this socket. Connect uses them itself; a caller
// that punches with PunchWith and moves a connection onto one takes its
// socket with TakeSpare.
func (p *Session) SparePaths() <-chan SparePath { return p.sparePaths }

// Close stops the session.
func (p *Session) Close() {
	p.closeOnce.Do(func() {
		close(p.closed)
		p.sock.mu.Lock()
		delete(p.sock.sessions, p.tag)
		p.sock.mu.Unlock()
		p.closeSpares()
		// A spray notices the close only between its batches: give its
		// place back now, so the next punch can have it.
		p.endHard()
	})
}

func (p *Session) run(lifetime time.Duration, holding bool) {
	defer p.Close()
	end := time.NewTimer(lifetime)
	defer end.Stop()
	proven := p.proven
	if p.role != RoleHost {
		proven = nil // the dialling side closes the session itself
	}
	var holdEnd, nextRung <-chan time.Time
	var rungTimer *time.Timer
	heard := p.heard
	if holding {
		t := time.NewTimer(min(hostHold, lifetime))
		defer t.Stop()
		holdEnd = t.C
		if len(primeLadder) > 1 {
			rungTimer = time.NewTimer(primeLadder[1].after)
			defer rungTimer.Stop()
			nextRung = rungTimer.C
		}
	} else {
		heard = nil
	}

	interval := probeFirstInterval
	for {
		// Punch sent the first round; each later one follows a pause, the
		// next rung of the priming ladder, or the end of the hold.
		t := time.NewTimer(interval)
		select {
		case <-t.C:
			interval = min(interval*3/2, probeMaxInterval)
		case <-nextRung:
			t.Stop()
			n := int(p.rung.Add(1))
			if n+1 < len(primeLadder) {
				rungTimer.Reset(primeLadder[n+1].after - primeLadder[n].after)
			} else {
				nextRung = nil
			}
		case <-heard:
			t.Stop()
			heard, holdEnd, nextRung, holding = nil, nil, nil, false
			p.holding.Store(false)
		case <-holdEnd:
			t.Stop()
			heard, holdEnd, nextRung, holding = nil, nil, nil, false
			p.holding.Store(false)
		case <-proven:
			t.Stop()
			proven = nil
			end.Reset(min(hostLinger, lifetime))
			continue
		case <-end.C:
			t.Stop()
			return
		case <-p.closed:
			t.Stop()
			return
		case <-p.sock.done:
			t.Stop()
			return
		}
		p.round(holding)
	}
}

// packet builds a probe or an ack. An ack echoes the probe's txid.
func (p *Session) packet(typ byte, txid []byte) []byte {
	pkt := make([]byte, probeLen)
	putHeader(pkt, typ)
	copy(pkt[4:12], p.tag[:])
	if txid == nil {
		rand.Read(pkt[12:20])
	} else {
		copy(pkt[12:20], txid)
	}
	copy(pkt[20:], p.mac(pkt[:20], p.role))
	return pkt
}

func (p *Session) mac(body []byte, sender Role) []byte {
	m := hmac.New(sha256.New, p.key)
	m.Write([]byte{byte(sender)})
	m.Write(body)
	return m.Sum(nil)[:16]
}

// handle processes a probe or ack carrying this session's tag.
func (p *Session) handle(pkt []byte, src netip.AddrPort) {
	if !hmac.Equal(pkt[20:36], p.mac(pkt[:20], p.role.peer())) {
		return
	}
	if p.sock.excludes(src.Addr()) {
		// It came through our own tunnel (exclude.go): neither answer it
		// nor adopt or prove the address.
		return
	}
	select {
	case <-p.closed:
		return
	default:
	}
	p.heardOnce.Do(func() { close(p.heard) })
	if p.predicted[src] {
		p.hitOnce.Do(func() { close(p.hit) })
	}

	p.mu.Lock()
	adopt := false
	if !p.known[src] && p.learned < maxLearned {
		// Peer-reflexive: the peer reaches us from an address nobody
		// advertised. Probe it like any other candidate.
		p.known[src] = true
		p.learned++
		p.remotes = append(p.remotes, src)
		adopt = true
	}
	newPath := false
	if pkt[0] == pktProbeAck && p.known[src] && !p.working[src] {
		p.working[src] = true
		newPath = true
	}
	p.mu.Unlock()

	if pkt[0] == pktProbe {
		p.sock.send(p.packet(pktProbeAck, pkt[12:20]), src)
	}
	if adopt {
		p.sock.send(p.packet(pktProbe, nil), src)
	}
	if newPath {
		p.provenOnce.Do(func() { close(p.proven) })
		select {
		case p.paths <- src:
		default:
		}
		if up := p.parent; up != nil {
			// A path on a spare taken over is the punch's path.
			up.provenOnce.Do(func() { close(up.proven) })
			select {
			case up.sparePaths <- SparePath{src, p.sock}:
			default:
			}
		}
	}
}

// ConnectConfig describes a P2P connection attempt.
type ConnectConfig struct {
	Nonce  []byte           // session nonce from the rendezvous server
	Remote []netip.AddrPort // the host's candidates
	TLS    *tls.Config
	QUIC   *quic.Config
	// PunchTime overrides DefaultPunchTime.
	PunchTime time.Duration
	// Prefer, if set, marks candidates worth waiting for: the host's
	// address on an overlay network both peers are on, such as a tailnet.
	// A proven path that is neither preferred nor on a LAN is held back
	// for up to PreferWait (default DefaultPreferWait) in case a
	// preferred one answers, and while a handshake over a preferred path
	// is in progress. Preferring a path never changes what runs over it:
	// the same QUIC session and login, whatever the path.
	Prefer     func(netip.AddrPort) bool
	PreferWait time.Duration
	// Predicted is the host's port prediction; see PunchConfig.
	Predicted Prediction
	// PeerNAT, PeerHard and Observed describe the host for hard-NAT
	// punching; see PunchConfig.
	PeerNAT  Type
	PeerHard bool
	Observed netip.AddrPort
	// Logger, if set, gets the timing of each step at debug level: when
	// each path answered, when each handshake started and how it ended.
	Logger *slog.Logger
	// OnPath, if set, is called (from Connect's goroutine) when the first
	// path has answered: a direct connection is under way. A caller racing
	// a relay against the punch uses it to keep waiting for the direct one.
	OnPath func()
	// Eager, if valid, is a candidate whose QUIC handshake starts at once,
	// with the first probe, instead of after the probe's answer: the
	// host's address as the rendezvous server saw it, between two NATs
	// that keep one mapping for every destination (a cone, or none). The
	// host has been opening its NAT for this side since before the
	// introduction arrived here, so the handshake's first packet gets in
	// where the first probe does, and the connection is up a round trip
	// sooner: the whole of a far host's punch. Where it does not get in,
	// nothing is lost: the path's answer starts a handshake as it always
	// did (after eagerGrace). It is one handshake, to an address the
	// probes go to anyway, and it is given up with the punch if that
	// address never answers a probe. Ignored with Prefer, which is about
	// waiting for another path. See "The handshake with the first probe"
	// in the package comment.
	Eager netip.AddrPort
}

// eagerGrace is how long a path that answers waits for the handshake that
// went out with its first probe (ConnectConfig.Eager) before another one
// starts over it. The handshake's answer left the host right behind the
// probe's, so it is due within what the two machines take to compute it:
// a few milliseconds, more on a slow phone. A handshake whose first
// packets were lost would otherwise wait for QUIC to send them again,
// which it does after 0.2 s and then ever more slowly.
const eagerGrace = 50 * time.Millisecond

// eagerLinger is how long the punch goes on after an eager handshake has
// won. The connection is up as the host's first probes arrive, or before,
// and it is the answers to them that end the host's side of the punch:
// without them it would probe for its whole lifetime.
const eagerLinger = time.Second

// hedgeAfter are the delays, from a path's first QUIC handshake, after
// which another handshake is started over the same path if none has
// finished. The punch has proven the path both ways, so a handshake that
// has not completed within a few round trips lost its first packets (a
// Wi-Fi station waking up, a neighbour or firewall entry being set up,
// an access point in power save), and QUIC retransmits a lost Initial
// with exponential backoff: after 0.3, 0.9, 2.1, 4.5 and 9.3 s, so
// packets lost for the first few seconds cost up to ten. A fresh
// handshake sends its Initial at once. Whichever finishes first wins and
// the others are closed, as when several paths race.
var hedgeAfter = []time.Duration{400 * time.Millisecond, 1200 * time.Millisecond, 2400 * time.Millisecond, 4 * time.Second}

// DefaultPreferWait is how long a proven but not preferred path waits for
// a preferred one. An overlay network answers within its round trip, which
// through its own relays can be a few hundred milliseconds.
const DefaultPreferWait = time.Second

// preferHold bounds how long a handshake over a preferred path holds back
// proven other paths: one that has not finished by then lost its packets
// or found a path that does not carry QUIC, and would otherwise hold them
// until it timed out (10 s, more with hedges). A variable for tests.
var preferHold = 2500 * time.Millisecond

// Punched is the path Connect found.
type Punched struct {
	// Remote is the host address the connection runs to.
	Remote netip.AddrPort
	// Predicted reports that Remote is one of the host's predicted ports
	// this side probed (ConnectConfig.Predicted), adopted when it answered,
	// or that the path was found by punching two predictable symmetric
	// NATs (joint.go); then the connection runs on a spare socket.
	Predicted bool
	// Hard reports that the path was found by hard-NAT punching (hard.go):
	// Remote is one of the ports this side sprayed, or the connection runs
	// on a spare socket that hard-NAT punching opened.
	Hard bool
	// Socket, if not nil, is the spare socket the connection runs on
	// instead of the one Connect was called on (see "Which socket the
	// session runs on" in hard.go). The caller owns it: the session's
	// further traffic belongs on it, and it is to be closed after the
	// connection.
	Socket *Socket
}

// Connect punches towards the host and establishes QUIC over the first
// path that works, returning the connection and the path it runs on. When
// several candidates answer, their handshakes race and the losers are
// cancelled. It returns an error wrapping ErrNoPath when no candidate
// answers within the punch time.
func (s *Socket) Connect(ctx context.Context, cfg ConnectConfig) (*quic.Conn, Punched, error) {
	punchTime := cfg.PunchTime
	if punchTime == 0 {
		punchTime = DefaultPunchTime
	}
	// Keep answering and probing a little past the deadline so a handshake
	// started at the last moment still finds its hole open.
	sess, err := s.PunchWith(PunchConfig{Nonce: cfg.Nonce, Role: RoleClient, Remote: cfg.Remote,
		Lifetime: punchTime + 5*time.Second, Predicted: cfg.Predicted,
		PeerNAT: cfg.PeerNAT, PeerHard: cfg.PeerHard, Observed: cfg.Observed})
	if err != nil {
		return nil, Punched{}, err
	}
	// linger: the session is closed a little later instead (eagerLinger).
	linger := false
	defer func() {
		if linger {
			time.AfterFunc(eagerLinger, sess.Close)
		} else {
			sess.Close()
		}
	}()

	// A path is a host address and the socket it was proven from: this
	// one, or a spare taken over by hard-NAT punching.
	type path struct {
		addr netip.AddrPort
		sock *Socket
	}
	type result struct {
		q    *quic.Conn
		at   path
		err  error
		pref bool
	}
	logf := func(msg string, args ...any) {
		if cfg.Logger != nil {
			cfg.Logger.Debug(msg, args...)
		}
	}
	begin := time.Now()
	since := func() string { return time.Since(begin).Round(time.Millisecond).String() }
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan result, maxDials+maxHedges+2) // and the eager one, twice at most
	started, active, hedges := 0, 0, 0
	var lastErr error
	// pending counts the unfinished handshakes per path; hedge receives a
	// path whose hedge delay has passed.
	pending := map[path]int{}
	type hedgeReq struct {
		at   path
		pref bool
	}
	hedge := make(chan hedgeReq, (maxDials+1)*(len(hedgeAfter)+1))
	var timers []*time.Timer
	defer func() {
		for _, t := range timers {
			t.Stop()
		}
	}()

	// Preference (see ConnectConfig.Prefer): held are proven paths waiting
	// for a preferred one, holdC fires when they have waited long enough.
	var held []path
	var holdC, prefStaleC <-chan time.Time
	holdOver := cfg.Prefer == nil
	prefActive := 0
	prefStale := false // the preferred handshakes have had their time
	prefDone := func() bool { return prefActive == 0 || prefStale }
	dialOneIn := func(ctx context.Context, at path, pref bool) {
		active++
		pending[at]++
		if pref {
			prefActive++
			if prefStaleC == nil && !prefStale {
				t := time.NewTimer(preferHold)
				timers = append(timers, t)
				prefStaleC = t.C
			}
		}
		go func() {
			q, err := at.sock.tr.Dial(ctx, net.UDPAddrFromAddrPort(at.addr), cfg.TLS, cfg.QUIC)
			results <- result{q, at, err, pref}
		}()
	}
	dialOne := func(at path, pref bool) { dialOneIn(dctx, at, pref) }
	// hedgeIn asks for another handshake over at after each of the delays,
	// if none has finished by then.
	hedgeIn := func(at path, pref bool, delays ...time.Duration) {
		for _, d := range delays {
			timers = append(timers, time.AfterFunc(d, func() {
				select {
				case hedge <- hedgeReq{at, pref}:
				default:
				}
			}))
		}
	}
	startDial := func(at path, pref bool) {
		if started == maxDials {
			return
		}
		started++
		logf("punch: QUIC handshake started", "remote", at.addr, "spare", at.sock != s, "after", since())
		dialOne(at, pref)
		hedgeIn(at, pref, hedgeAfter...)
	}
	// The eager handshake (ConnectConfig.Eager): under way from the first
	// probe, on a context of its own, so that it can be given up when the
	// punch's time is over and its path has still not answered. It is one
	// more than maxDials, and gets no hedges until its path answers.
	var eager path
	eagerAnswered := false
	stopEager := func() {}
	if cfg.Eager.IsValid() && cfg.Prefer == nil {
		eager = path{normalize(cfg.Eager), s} // as the session names its paths
		var ectx context.Context
		ectx, stopEager = context.WithCancel(dctx)
		logf("punch: QUIC handshake started with the first probe", "remote", eager.addr)
		dialOneIn(ectx, eager, false)
	}
	defer stopEager()
	release := func() {
		for _, a := range held {
			startDial(a, false)
		}
		held = nil
	}
	answered := func(at path) {
		logf("punch: path answered", "remote", at.addr, "spare", at.sock != s, "after", since())
		if cfg.OnPath != nil {
			cfg.OnPath()
			cfg.OnPath = nil
		}
		if eager.sock != nil && at == eager && !eagerAnswered {
			eagerAnswered = true
			if pending[at] > 0 {
				// Its handshake's answer is due now. If it does not
				// come, the next one starts as it would have without
				// the eager one, and the hedges follow from here.
				hedgeIn(at, false, append([]time.Duration{eagerGrace}, hedgeAfter...)...)
				return
			}
			// The eager handshake has failed already (the socket said
			// so): once more, now that the path answers.
			logf("punch: QUIC handshake started", "remote", at.addr, "spare", false, "after", since())
			dialOne(at, false)
			hedgeIn(at, false, hedgeAfter...)
			return
		}
		pref := at.sock == s && cfg.Prefer != nil && cfg.Prefer(at.addr)
		if pref || lanLike(at.addr.Addr()) || (holdOver && prefDone()) {
			startDial(at, pref)
			return
		}
		held = append(held, at)
		if holdC == nil && !holdOver {
			wait := cfg.PreferWait
			if wait <= 0 {
				wait = DefaultPreferWait
			}
			t := time.NewTimer(wait)
			timers = append(timers, t)
			holdC = t.C
		}
	}

	deadline := time.NewTimer(punchTime)
	defer deadline.Stop()
	expired := false
	for {
		if expired && active == 0 {
			if lastErr != nil {
				return nil, Punched{}, fmt.Errorf("%w: %v", ErrNoPath, lastErr)
			}
			return nil, Punched{}, ErrNoPath
		}
		select {
		case h := <-hedge:
			if pending[h.at] > 0 && hedges < maxHedges {
				hedges++
				logf("punch: QUIC handshake not finished; starting another", "remote", h.at.addr, "after", since())
				dialOne(h.at, h.pref)
			}
		case addr := <-sess.Paths():
			answered(path{addr, s})
		case sp := <-sess.sparePaths:
			answered(path{sp.Remote, sp.Socket})
		case <-holdC:
			holdC, holdOver = nil, true
			if prefDone() {
				release()
			}
		case <-prefStaleC:
			prefStaleC, prefStale = nil, true
			if holdOver {
				logf("punch: preferred path still has no QUIC connection; releasing the others", "after", since())
				release()
			}
		case r := <-results:
			active--
			pending[r.at]--
			if r.pref {
				prefActive--
			}
			if r.err != nil {
				logf("punch: QUIC handshake failed", "remote", r.at.addr, "after", since(), "err", r.err)
				if pending[r.at] > 0 {
					continue // another handshake over this path is still running
				}
				if eager.sock != nil && r.at == eager && !eagerAnswered {
					continue // a try over a path that never answered: no failure to report
				}
				lastErr = fmt.Errorf("QUIC handshake with %s: %w", r.at.addr, r.err)
				if holdOver && prefDone() {
					release()
				}
				continue
			}
			// Winner. Stop the other handshakes, and close any that
			// completed in the same instant.
			logf("punch: QUIC handshake done", "remote", r.at.addr, "spare", r.at.sock != s, "after", since())
			if eager.sock != nil && r.at == eager {
				linger = true
				if !eagerAnswered && cfg.OnPath != nil {
					// The handshake proved the path before a probe did.
					cfg.OnPath()
					cfg.OnPath = nil
				}
			}
			cancel()
			go func(n int) {
				for ; n > 0; n-- {
					if l := <-results; l.err == nil {
						l.q.CloseWithError(0, "another path won")
					}
				}
			}(active)
			win := Punched{Remote: r.at.addr}
			if r.at.sock != s {
				sess.TakeSpare(r.at.sock)
				win.Socket = r.at.sock
				sess.mu.Lock()
				win.Predicted = sess.joint
				sess.mu.Unlock()
				win.Hard = !win.Predicted
			} else {
				win.Predicted = sess.predicted[r.at.addr]
				win.Hard = sess.sprayed[r.at.addr]
			}
			return r.q, win, nil
		case <-deadline.C:
			expired, holdOver = true, true
			if !eagerAnswered {
				stopEager() // nothing answered there: not worth waiting for its handshake to time out
			}
			release()
		case <-ctx.Done():
			cancel()
			go func(n int) {
				for ; n > 0; n-- {
					if l := <-results; l.err == nil {
						l.q.CloseWithError(0, "cancelled")
					}
				}
			}(active)
			return nil, Punched{}, ctx.Err()
		}
	}
}
