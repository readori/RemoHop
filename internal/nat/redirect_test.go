package nat_test

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/nat"
)

// A redirect sends a connection's QUIC packets somewhere else than they are
// addressed, and nothing else: the socket's own packets (punch probes) and
// a migrated path (PathConn) go where they say.
func TestSocketRedirect(t *testing.T) {
	listen := func() (*net.UDPConn, netip.AddrPort) {
		t.Helper()
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c, c.LocalAddr().(*net.UDPAddr).AddrPort()
	}
	old, oldAddr := listen()
	moved, movedAddr := listen()
	// got reports which of the two the next packet arrives at.
	got := func() string {
		t.Helper()
		buf := make([]byte, 64)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			for name, c := range map[string]*net.UDPConn{"old": old, "moved": moved} {
				c.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
				if n, _, err := c.ReadFrom(buf); err == nil && n > 0 {
					return name
				}
			}
		}
		t.Fatal("the packet arrived nowhere")
		return ""
	}

	for _, wrapped := range []bool{false, true} {
		// Listen's socket (the wrapper around a kernel socket) and a
		// socket made from any packet connection.
		var sock *nat.Socket
		var err error
		if wrapped {
			sock, err = nat.Listen("127.0.0.1:0")
		} else {
			var pc net.PacketConn
			if pc, err = net.ListenPacket("udp4", "127.0.0.1:0"); err == nil {
				sock, err = nat.NewSocket(plainConn{pc})
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		defer sock.Close()
		quicPacket := []byte{0x40, 1, 2, 3, 4, 5, 6, 7} // a short-header QUIC packet's first byte
		probe := []byte{0x01, 'S', 'D', 'K', 1, 2, 3, 4}
		send := func(p []byte) {
			t.Helper()
			if _, err := sock.Transport().WriteTo(p, net.UDPAddrFromAddrPort(oldAddr)); err != nil {
				t.Fatal(err)
			}
		}

		send(quicPacket)
		if at := got(); at != "old" {
			t.Fatalf("wrapped=%v: without a redirect the packet arrived at %s", wrapped, at)
		}
		sock.Redirect(oldAddr, movedAddr)
		send(quicPacket)
		if at := got(); at != "moved" {
			t.Fatalf("wrapped=%v: a redirected QUIC packet arrived at %s", wrapped, at)
		}
		send(probe)
		if at := got(); at != "old" {
			t.Fatalf("wrapped=%v: a punch probe was redirected to %s", wrapped, at)
		}
		pc := sock.NewPathConn()
		pc.SetTarget(oldAddr)
		if _, err := pc.WriteTo(quicPacket, nil); err != nil {
			t.Fatal(err)
		}
		if at := got(); at != "old" {
			t.Fatalf("wrapped=%v: a migrated path's packet was redirected to %s", wrapped, at)
		}
		pc.Close()
		// Back to where the connection was dialled ends the redirect.
		sock.Redirect(oldAddr, oldAddr)
		send(quicPacket)
		if at := got(); at != "old" {
			t.Fatalf("wrapped=%v: after the redirect ended the packet arrived at %s", wrapped, at)
		}
	}
}
