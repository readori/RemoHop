// Package peertest gives service packages a real client<->host session to
// test against without rendezvous, hole punching or passwords: two QUIC
// endpoints on loopback wired straight into the session layer.
//
// It is test support only. Nothing outside _test.go files may import it,
// because the sessions it creates are unauthenticated.
package peertest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/grant"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/quic-go"
)

// Pair returns a connected client and host session. The host side serves
// peer.HostServices, so importing a service package (which registers itself
// from init) is all a test needs to do. Both ends are closed when the test
// finishes.
func Pair(t testing.TB) (client, host *peer.Conn) {
	t.Helper()
	return PairWith(t, peer.HostServices)
}

// PairWith is Pair with an explicit host-side registry.
func PairWith(t testing.TB, services *peer.Registry) (client, host *peer.Conn) {
	t.Helper()
	return PairOpts(t, services, Options{})
}

// Options tunes the host end of a test session.
type Options struct {
	// Authorize is passed to the host's peer.Options.
	Authorize func(service string) error
	// NoStart returns the host end unstarted (peer.New): it serves no
	// stream until the test calls Start.
	NoStart bool
	// Latency delays every packet either end sends by this much, so the
	// round trip is twice it: what timing tests use to see how an
	// operation behaves on a real network rather than on loopback.
	Latency time.Duration
	// Loss drops this share of the packets either end sends (0 to 1), each
	// at random, as a lossy link (Wi-Fi, a phone's radio) would. The
	// handshake goes through it too, which QUIC copes with.
	Loss float64
}

// PairOpts is PairWith with host options.
func PairOpts(t testing.TB, services *peer.Registry, o Options) (client, host *peer.Conn) {
	t.Helper()
	client, host, err := TryPairOpts(context.Background(), t.Cleanup, services, o)
	if err != nil {
		t.Fatal(err)
	}
	return client, host
}

// TryPairOpts is PairOpts for code that runs outside the test's own
// goroutine, such as a dial function a gateway calls in the background: it
// returns an error rather than failing the test, which would panic the
// whole run if the test had ended meanwhile, and it gives up when ctx is
// done. cleanup receives what closes the pair and its transports, in the
// order they are made; called in reverse order (as t.Cleanup does), the
// sessions close before their transports. On an error, what was made is
// closed already.
func TryPairOpts(ctx context.Context, cleanup func(func()), services *peer.Registry, o Options) (client, host *peer.Conn, err error) {
	// What to close if this fails part way, newest first.
	var undo []func()
	add := func(f func()) { undo = append(undo, f) }
	defer func() {
		if err != nil {
			for i := len(undo) - 1; i >= 0; i-- {
				undo[i]()
			}
			return
		}
		for _, f := range undo {
			cleanup(f)
		}
	}()

	newTransport := func() (*quic.Transport, error) {
		uc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, fmt.Errorf("peertest: listen: %w", err)
		}
		var pc net.PacketConn = uc
		if o.Latency > 0 || o.Loss > 0 {
			pc = newDelayConn(uc, o.Latency, o.Loss)
		}
		return &quic.Transport{Conn: pc}, nil
	}

	st, err := newTransport()
	if err != nil {
		return nil, nil, err
	}
	stls, err := serverTLS()
	if err != nil {
		st.Close()
		return nil, nil, err
	}
	ln, err := st.Listen(stls, peer.QUICConfig())
	if err != nil {
		st.Close()
		return nil, nil, fmt.Errorf("peertest: listen: %w", err)
	}
	add(func() { ln.Close(); st.Close() })

	// The first loopback handshake of a process has been seen to stall on a
	// loaded macOS runner, so dial a few times rather than once for long.
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	accepted := make(chan *quic.Conn, 8)
	go func() {
		for {
			q, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			accepted <- q
		}
	}()

	clientTLS := &tls.Config{InsecureSkipVerify: true, NextProtos: []string{peer.ALPN}}
	var cq *quic.Conn
	for attempt := 1; ; attempt++ {
		dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
		ct, terr := newTransport()
		if terr != nil {
			dcancel()
			return nil, nil, terr
		}
		cq, err = ct.Dial(dctx, ln.Addr(), clientTLS, peer.QUICConfig())
		dcancel()
		if err == nil {
			add(func() { ct.Close() })
			break
		}
		ct.Close()
		if attempt == 3 || ctx.Err() != nil {
			return nil, nil, fmt.Errorf("peertest: dial: %w", err)
		}
	}
	// Match the host side of this client connection; an abandoned earlier
	// attempt may have been accepted too.
	var hq *quic.Conn
	for hq == nil {
		select {
		case q := <-accepted:
			if samePort(q.RemoteAddr(), cq.LocalAddr()) {
				hq = q
			} else {
				q.CloseWithError(0, "superseded")
			}
		case <-ctx.Done():
			cq.CloseWithError(0, "no host")
			return nil, nil, fmt.Errorf("peertest: accept: %w", ctx.Err())
		}
	}

	host = peer.New(peer.QUICMux(hq), peer.Options{
		Role:      peer.RoleHost,
		RemoteID:  "test-client",
		Services:  services,
		Authorize: o.Authorize,
	})
	// Like a host daemon's session with full access; a test that wants a
	// granted session attaches its own guard.
	grant.AttachFull(host)
	if !o.NoStart {
		host.Start()
	}
	client = peer.NewConn(peer.QUICMux(cq), peer.Options{
		Role:     peer.RoleClient,
		RemoteID: "test-host",
	})
	add(func() {
		client.Close()
		host.Close()
		// Let the host's handlers finish before the next test starts: a
		// handler still running would hold shared state (a reserved
		// network, a swapped test seam) into it.
		host.WaitHandlers(10 * time.Second)
	})
	return client, host, nil
}

func serverTLS() (*tls.Config, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
		NextProtos:   []string{peer.ALPN},
	}, nil
}

// delayConn sends every packet a fixed time after it was written, in the
// order written, and drops a share of them at random.
type delayConn struct {
	net.PacketConn
	delay time.Duration
	loss  float64

	mu     sync.Mutex
	closed bool
	queue  chan delayed
}

type delayed struct {
	at   time.Time
	b    []byte
	addr net.Addr
}

func newDelayConn(pc *net.UDPConn, delay time.Duration, loss float64) *delayConn {
	c := &delayConn{PacketConn: pc, delay: delay, loss: loss, queue: make(chan delayed, 1<<14)}
	go func() {
		for p := range c.queue {
			if w := time.Until(p.at); w > 0 {
				time.Sleep(w)
			}
			pc.WriteTo(p.b, p.addr)
		}
	}()
	return c
}

func (c *delayConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	if c.loss > 0 && mrand.Float64() < c.loss {
		return len(b), nil // lost on the way
	}
	select {
	case c.queue <- delayed{time.Now().Add(c.delay), append([]byte(nil), b...), addr}:
	default: // a full queue drops the packet, as a full router queue would
	}
	return len(b), nil
}

// SetReadBuffer and SetWriteBuffer let quic-go size the socket's buffers.
func (c *delayConn) SetReadBuffer(n int) error {
	return c.PacketConn.(*net.UDPConn).SetReadBuffer(n)
}

func (c *delayConn) SetWriteBuffer(n int) error {
	return c.PacketConn.(*net.UDPConn).SetWriteBuffer(n)
}

func (c *delayConn) Close() error {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.queue)
	}
	c.mu.Unlock()
	return c.PacketConn.Close()
}

// samePort matches the two ends of one loopback connection by port.
func samePort(a, b net.Addr) bool {
	ua, ok1 := a.(*net.UDPAddr)
	ub, ok2 := b.(*net.UDPAddr)
	return ok1 && ok2 && ua.Port == ub.Port
}
