// Package vnet is an in-process UDP network with simulated NAT boxes, for
// testing rendezvous and hole punching without real routers.
//
// A Net is the public internet. Hosts attach to it directly (public
// address) or behind a NAT that owns one public address and translates for
// the private hosts on its LAN. Host.Listen returns a net.PacketConn, so
// real protocol stacks (quic-go) run over the simulation unchanged.
//
// The NAT models follow the classic taxonomy:
//
//   - FullCone: endpoint-independent mapping, no inbound filtering.
//   - RestrictedCone: endpoint-independent mapping; inbound allowed only
//     from IP addresses the socket has sent to.
//   - PortRestrictedCone: endpoint-independent mapping; inbound allowed
//     only from exact address:port pairs the socket has sent to.
//   - Symmetric: a fresh public port per destination address:port, inbound
//     allowed only from that destination. Ports are handed out in sequence
//     (SetPortStep sets the stride, Burn simulates other traffic on the
//     LAN taking some), or at random with SetRandomPorts (reproducibly
//     after SeedPorts).
//   - ConntrackCone: a port-restricted cone that, like a Linux router whose
//     input chain accepts unsolicited packets, remembers a packet it had no
//     mapping for. When the inside socket later sends to that packet's
//     source, the remembered flow is in the way and the NAT gives this one
//     destination a fresh public port.
//
// Packets carry a TTL. A NAT forwards a packet only if it arrives with a
// TTL of at least 2 and decrements it; the public internet between any two
// public addresses counts as a configurable number of routers (SetHops)
// that do the same. A packet whose TTL runs out is dropped silently.
//
// It is test support: delivery is immediate (plus optional latency, the
// same everywhere or per pair of public addresses, and loss, of a random
// share of the packets or of the ones a test chooses), there is no
// MTU unless SetMTU sets one (then larger packets are
// dropped silently, as on a path whose ICMP is filtered), and mappings
// never expire unless NAT.Rebind drops them.
package vnet

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"
)

// NATKind selects a NAT box's mapping and filtering behaviour.
type NATKind int

const (
	FullCone NATKind = iota
	RestrictedCone
	PortRestrictedCone
	Symmetric
	ConntrackCone
)

// defaultTTL is what sockets send with unless told otherwise.
const defaultTTL = 64

func (k NATKind) String() string {
	switch k {
	case FullCone:
		return "full-cone"
	case RestrictedCone:
		return "restricted-cone"
	case PortRestrictedCone:
		return "port-restricted-cone"
	case Symmetric:
		return "symmetric"
	case ConntrackCone:
		return "conntrack-cone"
	}
	return fmt.Sprintf("NATKind(%d)", int(k))
}

// Net is the simulated public internet.
type Net struct {
	mu      sync.Mutex
	hosts   map[netip.Addr]*Host
	nats    map[netip.Addr]*NAT
	latency time.Duration
	paths   map[pathKey]time.Duration // SetPathLatency
	lines   map[lineKey]*delayLine
	loss    float64
	hops    int
	mtu     int
	tap     func(src, dst netip.AddrPort, data []byte)
	drop    func(src, dst netip.AddrPort, data []byte) bool
}

// New returns an empty network whose public internet is three routers wide.
func New() *Net {
	return &Net{hosts: map[netip.Addr]*Host{}, nats: map[netip.Addr]*NAT{}, hops: 3}
}

// SetHops sets how many routers a packet crosses between two public
// addresses. Zero puts every public address on one segment.
func (n *Net) SetHops(hops int) {
	n.mu.Lock()
	n.hops = hops
	n.mu.Unlock()
}

// SetLatency delays every packet crossing the public internet by d.
func (n *Net) SetLatency(d time.Duration) {
	n.mu.Lock()
	n.latency = d
	n.mu.Unlock()
}

// SetPathLatency delays the packets between the public addresses a and b
// by d in each direction, instead of the latency SetLatency sets for all
// others: a test can give the client, the host and the rendezvous server
// each their own distance. Zero goes back to SetLatency's.
func (n *Net) SetPathLatency(a, b string, d time.Duration) {
	k := pathKeyOf(netip.MustParseAddr(a), netip.MustParseAddr(b))
	n.mu.Lock()
	if n.paths == nil {
		n.paths = map[pathKey]time.Duration{}
	}
	if d == 0 {
		delete(n.paths, k)
	} else {
		n.paths[k] = d
	}
	n.mu.Unlock()
}

// pathKey is an unordered pair of public addresses.
type pathKey struct{ a, b netip.Addr }

func pathKeyOf(a, b netip.Addr) pathKey {
	if b.Less(a) {
		a, b = b, a
	}
	return pathKey{a, b}
}

// lineKey is one direction between two public addresses.
type lineKey struct{ src, dst netip.Addr }

// delayLine delivers the delayed packets of one direction in the order
// they were sent, each at its time, as a real link does. (A timer per
// packet would let packets sent a moment apart overtake each other.)
type delayLine struct {
	mu      sync.Mutex
	q       []delayed
	running bool
}

type delayed struct {
	at      time.Time
	deliver func()
}

func (l *delayLine) push(at time.Time, deliver func()) {
	l.mu.Lock()
	l.q = append(l.q, delayed{at, deliver})
	start := !l.running
	l.running = true
	l.mu.Unlock()
	if start {
		go l.run()
	}
}

func (l *delayLine) run() {
	for {
		l.mu.Lock()
		if len(l.q) == 0 {
			l.q, l.running = nil, false
			l.mu.Unlock()
			return
		}
		p := l.q[0]
		l.q = l.q[1:]
		l.mu.Unlock()
		if d := time.Until(p.at); d > 0 {
			time.Sleep(d)
		}
		p.deliver()
	}
}

// SetLoss drops each packet crossing the public internet with probability p.
func (n *Net) SetLoss(p float64) {
	n.mu.Lock()
	n.loss = p
	n.mu.Unlock()
}

// SetMTU drops every packet crossing the public internet whose IPv4 packet
// (UDP payload plus 28 bytes of headers) would exceed mtu. Zero is no limit.
func (n *Net) SetMTU(mtu int) {
	n.mu.Lock()
	n.mtu = mtu
	n.mu.Unlock()
}

// SetTap calls f for every packet that enters the public internet, before
// TTL, loss or MTU decide its fate, so a test can see what was sent where.
// f must not block; nil removes the tap.
func (n *Net) SetTap(f func(src, dst netip.AddrPort, data []byte)) {
	n.mu.Lock()
	n.tap = f
	n.mu.Unlock()
}

// SetDrop makes the public internet lose every packet that f reports true
// for, so that a test can lose the packets it chooses instead of a random
// share of all of them. f is asked after the tap, for packets that TTL and
// MTU let through; it must not block, and nil removes it.
func (n *Net) SetDrop(f func(src, dst netip.AddrPort, data []byte) bool) {
	n.mu.Lock()
	n.drop = f
	n.mu.Unlock()
}

// Host attaches a machine with a public address.
func (n *Net) Host(ip string) *Host {
	h := &Host{net: n, ip: netip.MustParseAddr(ip), conns: map[uint16]*Conn{}}
	n.mu.Lock()
	n.hosts[h.ip] = h
	n.mu.Unlock()
	return h
}

// NAT attaches a NAT box with the given public address.
func (n *Net) NAT(publicIP string, kind NATKind) *NAT {
	b := &NAT{
		net:      n,
		pub:      netip.MustParseAddr(publicIP),
		kind:     kind,
		lan:      map[netip.Addr]*Host{},
		byKey:    map[mapKey]*mapping{},
		byPort:   map[uint16]*mapping{},
		stray:    map[strayKey]bool{},
		nextPort: 40000,
		step:     1,
	}
	n.mu.Lock()
	n.nats[b.pub] = b
	n.mu.Unlock()
	return b
}

// route delivers a packet that is on the public internet.
func (n *Net) route(src, dst netip.AddrPort, data []byte, ttl int) {
	n.mu.Lock()
	host, box := n.hosts[dst.Addr()], n.nats[dst.Addr()]
	latency, loss, hops, mtu, tap, drop := n.latency, n.loss, n.hops, n.mtu, n.tap, n.drop
	if d, ok := n.paths[pathKeyOf(src.Addr(), dst.Addr())]; ok {
		latency = d
	}
	var line *delayLine
	if latency > 0 {
		k := lineKey{src.Addr(), dst.Addr()}
		if line = n.lines[k]; line == nil {
			if n.lines == nil {
				n.lines = map[lineKey]*delayLine{}
			}
			line = &delayLine{}
			n.lines[k] = line
		}
	}
	n.mu.Unlock()
	if tap != nil {
		tap(src, dst, data)
	}
	if mtu > 0 && len(data)+28 > mtu {
		return
	}
	// Each router on the way needs the packet to arrive with TTL >= 2.
	if ttl <= hops {
		return
	}
	if drop != nil && drop(src, dst, data) {
		return
	}
	if loss > 0 && rand.Float64() < loss {
		return
	}
	deliver := func() {
		switch {
		case host != nil:
			host.deliver(src, dst.Port(), data)
		case box != nil:
			box.inbound(src, dst.Port(), data)
		}
	}
	if line != nil {
		line.push(time.Now().Add(latency), deliver)
		return
	}
	deliver()
}

// NAT is one address-translating router.
type NAT struct {
	net  *Net
	pub  netip.Addr
	kind NATKind

	mu       sync.Mutex
	hairpin  bool
	isolated bool
	lan      map[netip.Addr]*Host
	byKey    map[mapKey]*mapping
	byPort   map[uint16]*mapping
	stray    map[strayKey]bool // ConntrackCone: unsolicited packets seen
	nextPort uint16
	step     int        // stride between ports handed out in sequence
	random   bool       // hand out ports at random instead
	rng      *rand.Rand // the source of random ports, if seeded (SeedPorts)
	drawn    []uint16   // the last random ports (see farLocked)
	forwards map[uint16]*forward
	distance int // routers between the LAN's machines and the NAT
}

// SetDistance puts n routers between the machines on the NAT's LAN and the
// NAT itself, as in an office network whose firewall sits behind switches
// and core routers, or with a carrier-grade NAT some hops into a
// provider's network: a packet needs a TTL of at least n+2 to be
// translated at all. The default is 0, a home router.
func (b *NAT) SetDistance(n int) {
	b.mu.Lock()
	b.distance = n
	b.mu.Unlock()
}

// forward is a static port forward; see Forward.
type forward struct {
	inside netip.AddrPort
	// peers are the remote addresses that have sent in through the
	// forward: the inside socket's packets to them leave from its port.
	peers map[netip.AddrPort]bool
}

// Forward forwards the NAT's public port to the inside address, as a
// router's port forward (or one set up by PCP, NAT-PMP or UPnP) does:
// whatever arrives at the port is let in, whatever the NAT kind, and the
// inside socket's replies to those senders leave from the port. Its other
// traffic is translated as before. It returns the public address.
func (b *NAT) Forward(port uint16, inside netip.AddrPort) netip.AddrPort {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.forwards == nil {
		b.forwards = map[uint16]*forward{}
	}
	b.forwards[port] = &forward{inside: inside, peers: map[netip.AddrPort]bool{}}
	return netip.AddrPortFrom(b.pub, port)
}

// strayKey identifies an unsolicited inbound flow: a remote address that
// sent to one of the NAT's public ports without being allowed in.
type strayKey struct {
	port   uint16
	remote netip.AddrPort
}

type mapKey struct {
	inside netip.AddrPort
	dst    netip.AddrPort // zero for endpoint-independent mappings
}

type mapping struct {
	inside netip.AddrPort
	port   uint16
	// sent records where the inside socket has sent through this mapping:
	// full addresses, and bare IPs (port 0) for address-restricted filtering.
	sent map[netip.AddrPort]bool
}

// SetHairpin controls whether a packet from the LAN addressed to the NAT's
// own public address is looped back inside. Off by default, like many
// consumer routers.
func (b *NAT) SetHairpin(on bool) {
	b.mu.Lock()
	b.hairpin = on
	b.mu.Unlock()
}

// SetIsolation keeps the machines on the NAT's LAN from reaching each
// other directly, as Wi-Fi client isolation or a guest network does; they
// still reach the router and through it the internet.
func (b *NAT) SetIsolation(on bool) {
	b.mu.Lock()
	b.isolated = on
	b.mu.Unlock()
}

// Rebind forgets every mapping, as a router does when it reboots or its
// public address changes: the next packet out of each socket gets a new
// public port, and packets to the old ones are dropped.
func (b *NAT) Rebind() {
	b.mu.Lock()
	b.byKey = map[mapKey]*mapping{}
	b.byPort = map[uint16]*mapping{}
	b.stray = map[strayKey]bool{}
	b.mu.Unlock()
}

// SetPortStep sets how far apart the public ports of successive new
// mappings are (1 by default; negative counts down), as with a router whose
// allocator moves on by a fixed stride.
func (b *NAT) SetPortStep(step int) {
	b.mu.Lock()
	if step != 0 {
		b.step = step
	}
	b.mu.Unlock()
}

// SetRandomPorts makes the NAT give each new mapping a random free public
// port, as NATs that randomise their ports do, instead of the next one in
// sequence. The ports keep a distance from the ones handed out just before:
// about once in 2000 draws two of them would lie so close together that a
// NAT measurement takes them, rightly, for a sequence.
func (b *NAT) SetRandomPorts(on bool) {
	b.mu.Lock()
	b.random = on
	b.mu.Unlock()
}

// SeedPorts makes the random ports of SetRandomPorts reproducible: they are
// drawn from a source seeded with seed instead of the global one, so a test
// sees the same ports every run (given the same order of new mappings).
func (b *NAT) SeedPorts(seed uint64) {
	b.mu.Lock()
	b.rng = rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	b.mu.Unlock()
}

// Burn makes the allocator hand out n public ports without mapping
// anything, as other traffic from the LAN would have taken them.
func (b *NAT) Burn(n int) {
	b.mu.Lock()
	for range n {
		b.allocLocked()
	}
	b.mu.Unlock()
}

// Expire forgets the mappings towards dst that a Symmetric NAT made for it,
// as a router does when such a mapping has been idle for its timeout. The
// next packet to dst gets a new public port.
func (b *NAT) Expire(dst netip.AddrPort) {
	b.mu.Lock()
	for k, m := range b.byKey {
		if k.dst == dst {
			delete(b.byKey, k)
			delete(b.byPort, m.port)
		}
	}
	b.mu.Unlock()
}

// allocLocked returns a public port no mapping uses.
func (b *NAT) allocLocked() uint16 {
	for {
		var p uint16
		if b.random && b.rng != nil {
			p = uint16(1024 + b.rng.IntN(65536-1024))
		} else if b.random {
			p = uint16(1024 + rand.IntN(65536-1024))
		} else {
			p = b.nextPort
			b.nextPort = uint16(int(b.nextPort) + b.step)
		}
		if p != 0 && b.byPort[p] == nil && b.forwards[p] == nil && (!b.random || b.farLocked(p)) {
			return p
		}
	}
}

// farLocked reports whether a random port is further from the last eight
// than any stride that is taken for a sequence, and notes it if so.
func (b *NAT) farLocked(p uint16) bool {
	for _, q := range b.drawn {
		if d := int16(p - q); d > -256 && d < 256 {
			return false
		}
	}
	b.drawn = append(b.drawn, p)
	if len(b.drawn) > 8 {
		b.drawn = b.drawn[1:]
	}
	return true
}

// Host attaches a machine to the NAT's LAN with a private address.
func (b *NAT) Host(privateIP string) *Host {
	h := &Host{net: b.net, nat: b, ip: netip.MustParseAddr(privateIP), conns: map[uint16]*Conn{}}
	b.mu.Lock()
	b.lan[h.ip] = h
	b.mu.Unlock()
	return h
}

// outbound translates and forwards a packet leaving the LAN.
func (b *NAT) outbound(src, dst netip.AddrPort, data []byte, ttl int) {
	b.mu.Lock()
	ttl -= b.distance // the routers on the way to the NAT
	if ttl < 2 {
		b.mu.Unlock()
		return // expired at or before this router, before any mapping is made
	}
	ttl--
	for port, f := range b.forwards {
		if f.inside == src && f.peers[dst] {
			b.mu.Unlock()
			b.net.route(netip.AddrPortFrom(b.pub, port), dst, data, ttl)
			return
		}
	}
	key := mapKey{inside: src}
	if b.kind == Symmetric {
		key.dst = dst
	}
	m := b.byKey[key]
	if b.kind == ConntrackCone && m != nil && b.stray[strayKey{m.port, dst}] {
		// The translation every other destination gets is taken, for
		// this destination, by the flow the stray packet created.
		key.dst = dst
		m = b.byKey[key]
	}
	if m == nil {
		m = &mapping{inside: src, port: b.allocLocked(), sent: map[netip.AddrPort]bool{}}
		b.byKey[key] = m
		b.byPort[m.port] = m
	}
	m.sent[dst] = true
	m.sent[netip.AddrPortFrom(dst.Addr(), 0)] = true
	ext := netip.AddrPortFrom(b.pub, m.port)
	hairpin := b.hairpin
	b.mu.Unlock()

	if dst.Addr() == b.pub {
		if hairpin {
			b.inbound(ext, dst.Port(), data)
		}
		return
	}
	b.net.route(ext, dst, data, ttl)
}

// inbound filters and forwards a packet arriving at the public address.
func (b *NAT) inbound(src netip.AddrPort, port uint16, data []byte) {
	b.mu.Lock()
	if f := b.forwards[port]; f != nil {
		f.peers[src] = true
		host := b.lan[f.inside.Addr()]
		b.mu.Unlock()
		if host != nil {
			host.deliver(src, f.inside.Port(), data)
		}
		return
	}
	m := b.byPort[port]
	var host *Host
	if m != nil {
		allowed := false
		switch b.kind {
		case FullCone:
			allowed = true
		case RestrictedCone:
			allowed = m.sent[netip.AddrPortFrom(src.Addr(), 0)]
		case PortRestrictedCone, Symmetric, ConntrackCone:
			allowed = m.sent[src]
		}
		if allowed {
			host = b.lan[m.inside.Addr()]
		}
	}
	if host == nil && b.kind == ConntrackCone {
		b.stray[strayKey{port, src}] = true
	}
	b.mu.Unlock()
	if host != nil {
		host.deliver(src, m.inside.Port(), data)
	}
}

// Host is one machine: a set of UDP sockets on a single address.
type Host struct {
	net *Net
	nat *NAT // nil for hosts on the public internet
	ip  netip.Addr

	mu    sync.Mutex
	conns map[uint16]*Conn
	next  uint16
}

// Addr is the host's own (interface) address.
func (h *Host) Addr() netip.Addr { return h.ip }

// Listen opens a UDP socket on port, or on a free port if port is 0.
func (h *Host) Listen(port int) (*Conn, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := uint16(port)
	if p == 0 {
		for {
			h.next++
			p = 50000 + h.next
			if h.conns[p] == nil {
				break
			}
		}
	}
	if h.conns[p] != nil {
		return nil, fmt.Errorf("vnet: %s:%d already in use", h.ip, p)
	}
	c := &Conn{
		host:   h,
		local:  netip.AddrPortFrom(h.ip, p),
		inbox:  make(chan packet, 2048),
		closed: make(chan struct{}),
		wake:   make(chan struct{}),
	}
	h.conns[p] = c
	return c, nil
}

// OpenSockets is the number of the host's sockets that are open.
func (h *Host) OpenSockets() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.conns)
}

// MustListen is Listen for test setup code.
func (h *Host) MustListen(port int) *Conn {
	c, err := h.Listen(port)
	if err != nil {
		panic(err)
	}
	return c
}

func (h *Host) deliver(src netip.AddrPort, port uint16, data []byte) {
	h.mu.Lock()
	c := h.conns[port]
	h.mu.Unlock()
	if c == nil {
		return
	}
	select {
	case c.inbox <- packet{src: src, data: data}:
	default: // receive buffer full: drop, like a real socket
	}
}

func (h *Host) send(src, dst netip.AddrPort, data []byte, ttl int) {
	if ttl < 1 {
		return
	}
	if h.nat == nil {
		h.net.route(src, dst, data, ttl)
		return
	}
	// Same LAN: delivered by the switch, never touching the NAT.
	h.nat.mu.Lock()
	sibling, isolated := h.nat.lan[dst.Addr()], h.nat.isolated
	h.nat.mu.Unlock()
	if sibling != nil {
		if !isolated {
			sibling.deliver(src, dst.Port(), data)
		}
		return
	}
	if dst.Addr().IsPrivate() {
		return // some other LAN's address: unroutable from here
	}
	h.nat.outbound(src, dst, data, ttl)
}

type packet struct {
	src  netip.AddrPort
	data []byte
}

// Conn is a simulated UDP socket.
type Conn struct {
	host  *Host
	local netip.AddrPort
	inbox chan packet

	closeOnce sync.Once
	closed    chan struct{}

	mu       sync.Mutex
	deadline time.Time
	wake     chan struct{} // closed and replaced whenever deadline changes
}

var _ net.PacketConn = (*Conn)(nil)

// ReadFrom implements net.PacketConn.
func (c *Conn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		c.mu.Lock()
		deadline, wake := c.deadline, c.wake
		c.mu.Unlock()

		var timeout <-chan time.Time
		if !deadline.IsZero() {
			d := time.Until(deadline)
			if d <= 0 {
				return 0, nil, os.ErrDeadlineExceeded
			}
			t := time.NewTimer(d)
			defer t.Stop()
			timeout = t.C
		}
		select {
		case pkt := <-c.inbox:
			return copy(p, pkt.data), net.UDPAddrFromAddrPort(pkt.src), nil
		case <-c.closed:
			return 0, nil, net.ErrClosed
		case <-timeout:
			return 0, nil, os.ErrDeadlineExceeded
		case <-wake:
			// deadline changed; re-evaluate
		}
	}
}

// WriteTo implements net.PacketConn.
func (c *Conn) WriteTo(p []byte, addr net.Addr) (int, error) {
	return c.WriteToTTL(p, addr, defaultTTL)
}

// WriteToTTL sends one packet with the given TTL.
func (c *Conn) WriteToTTL(p []byte, addr net.Addr, ttl int) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}
	ua, ok := addr.(*net.UDPAddr)
	if !ok {
		return 0, errors.New("vnet: not a UDP address")
	}
	dst := ua.AddrPort()
	dst = netip.AddrPortFrom(dst.Addr().Unmap(), dst.Port())
	if dst.Addr().Is4() != c.local.Addr().Is4() {
		// The simulated hosts are single-stack.
		return 0, &net.OpError{Op: "write", Net: "udp", Addr: addr, Err: errors.New("network is unreachable")}
	}
	c.host.send(c.local, dst, append([]byte(nil), p...), ttl)
	return len(p), nil
}

// Close implements net.PacketConn.
func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		close(c.closed)
		c.host.mu.Lock()
		delete(c.host.conns, c.local.Port())
		c.host.mu.Unlock()
	})
	return nil
}

// LocalAddr implements net.PacketConn.
func (c *Conn) LocalAddr() net.Addr { return net.UDPAddrFromAddrPort(c.local) }

// SetDeadline implements net.PacketConn. Writes never block, so only the
// read deadline has an effect.
func (c *Conn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }

// SetReadDeadline implements net.PacketConn.
func (c *Conn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	close(c.wake)
	c.wake = make(chan struct{})
	c.mu.Unlock()
	return nil
}

// SetWriteDeadline implements net.PacketConn.
func (c *Conn) SetWriteDeadline(time.Time) error { return nil }

// SetReadBuffer and SetWriteBuffer exist so quic-go does not warn about a
// socket whose buffers it cannot size.
func (c *Conn) SetReadBuffer(int) error  { return nil }
func (c *Conn) SetWriteBuffer(int) error { return nil }
