package nat

import (
	"net"
	"net/netip"
	"sync/atomic"
)

// Redirecting a socket's sends.
//
// A QUIC client's connection has one address for its server, fixed when it
// was dialled: a server does not move (RFC 9000 has only clients migrate).
// A RemoHop host is not a server in that sense. It sits behind a NAT like
// the client, and when that NAT gives it another public address, the
// address the client's connection sends to leads nowhere, while everything
// else about the connection is intact: the host still has its keys and
// still sends, from the new address, packets the client accepts.
//
// What it takes to go on is for the client's packets to reach the host
// again, and a redirect does just that: everything this socket is asked to
// send to one address goes to another instead. The connection keeps
// calling the host by its old address and never learns the difference. No
// path validation is involved, and none is needed for safety: what is sent
// is the connection's ciphertext, which only the host can answer, so a
// redirect to anybody else gets silence, and the caller (internal/dial,
// keeper.go) takes it back. Moving a connection onto a relay is the same
// operation: the relay's address stands in for the host's.
//
// Only QUIC packets are redirected. The socket's own packets (punch
// probes, relay binds; their first byte is below 0x40, see the package
// comment) go where they are addressed: a punch towards the address the
// connection was dialled at must reach that address, not whatever stands
// in for it.
type redirect struct {
	from netip.AddrPort
	to   *net.UDPAddr
}

// redirector is the part of a packet connection that applies a redirect
// (softsend.go's wrappers, and redirConn for everything else).
type redirector struct{ r atomic.Pointer[redirect] }

func (d *redirector) setRedirect(from, to netip.AddrPort) {
	if !from.IsValid() || !to.IsValid() || from == to {
		d.r.Store(nil)
		return
	}
	d.r.Store(&redirect{from: normalize(from), to: net.UDPAddrFromAddrPort(normalize(to))})
}

// udp returns where the packet p for addr really goes.
func (d *redirector) udp(p []byte, addr *net.UDPAddr) *net.UDPAddr {
	r := d.r.Load()
	if r == nil || addr == nil || len(p) == 0 || p[0] < 0x40 {
		return addr
	}
	if ap := addr.AddrPort(); netip.AddrPortFrom(ap.Addr().Unmap().WithZone(""), ap.Port()) == r.from {
		return r.to
	}
	return addr
}

func (d *redirector) addr(p []byte, addr net.Addr) net.Addr {
	if d.r.Load() == nil {
		return addr
	}
	if ua, ok := addr.(*net.UDPAddr); ok {
		return d.udp(p, ua)
	}
	return addr
}

type canRedirect interface {
	setRedirect(from, to netip.AddrPort)
	// writeDirect sends p to addr itself, whatever the redirect says.
	writeDirect(p []byte, addr net.Addr) (int, error)
}

// redirConn adds redirects to a packet connection that has none.
type redirConn struct {
	net.PacketConn
	redirector
}

func (c *redirConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	return c.PacketConn.WriteTo(p, c.addr(p, addr))
}

func (c *redirConn) writeDirect(p []byte, addr net.Addr) (int, error) {
	return c.PacketConn.WriteTo(p, addr)
}

// redirectable returns pc with redirects: itself if it has them.
func redirectable(pc net.PacketConn) net.PacketConn {
	if _, ok := pc.(canRedirect); ok {
		return pc
	}
	return &redirConn{PacketConn: pc}
}

// Redirect makes the socket send every QUIC packet addressed to from to
// the address to instead, until another call replaces the redirect; an invalid
// to (the zero value) ends it. Packets from either address arrive as they
// are. See the comment above for what it is for.
func (s *Socket) Redirect(from, to netip.AddrPort) {
	if r, ok := s.pc.(canRedirect); ok {
		r.setRedirect(from, to)
	}
}

// sendDirect sends a packet to the address given, past any redirect: for
// a path of a connection that names its own destination (PathConn).
func (s *Socket) sendDirect(p []byte, to net.Addr) (int, error) {
	if r, ok := s.pc.(canRedirect); ok {
		return r.writeDirect(p, to)
	}
	return s.tr.WriteTo(p, to)
}
