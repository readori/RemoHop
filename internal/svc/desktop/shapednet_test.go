package desktop

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/grant"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/quic-go"
)

// A weak network between a host and a client, in this process: what tc's
// netem and tbf do to a link, applied to the UDP packets of a real QUIC
// session on loopback. It needs no root, no network namespace and no kernel
// module, so it runs wherever the tests do (a container without sch_netem
// included). peertest's pair has a fixed delay and random loss; this one
// also has a bandwidth, a queue in front of it that drops from its tail, and
// jitter, and every one of them can change while the session runs.

// linkShape is one direction of a shaped link. Its fields may be set while
// packets flow.
type linkShape struct {
	// rate is the link's bandwidth in bits per second (0: unlimited). A
	// packet takes its size over the rate to cross; packets wait their
	// turn, and one that would wait longer than queue is dropped (a full
	// router queue).
	rate  atomic.Int64
	queue atomic.Int64 // nanoseconds
	// delay is added to every packet, and up to jitter more to each, at
	// random; packets keep their order (a link that holds packets back and
	// lets them go in a burst, as Wi-Fi and cellular links do).
	delay, jitter atomic.Int64 // nanoseconds
	// loss is the share of packets dropped at random, in parts per million.
	lossPPM atomic.Int64

	sent, lost, tail atomic.Int64 // packets taken, lost at random, dropped by the queue
}

// linkParams are a linkShape's settings.
type linkParams struct {
	rate          int64 // bits per second, 0: unlimited
	delay, jitter time.Duration
	loss          float64
	queue         time.Duration // 0: defaultLinkQueue
}

// defaultLinkQueue is how long a packet may wait for a rate-limited link: a
// home router's or a cellular link's buffer.
const defaultLinkQueue = 250 * time.Millisecond

func (l *linkShape) set(p linkParams) {
	if p.queue <= 0 {
		p.queue = defaultLinkQueue
	}
	l.rate.Store(p.rate)
	l.queue.Store(int64(p.queue))
	l.delay.Store(int64(p.delay))
	l.jitter.Store(int64(p.jitter))
	l.lossPPM.Store(int64(p.loss * 1e6))
}

// shapedConn sends what is written to it through a linkShape.
type shapedConn struct {
	net.PacketConn
	shape *linkShape

	mu     sync.Mutex
	closed bool
	free   time.Time // when the link is free again
	last   time.Time // when the last packet arrives
	out    chan shapedPacket
}

type shapedPacket struct {
	at   time.Time
	b    []byte
	addr net.Addr
}

func newShapedConn(pc *net.UDPConn, shape *linkShape) *shapedConn {
	c := &shapedConn{PacketConn: pc, shape: shape, out: make(chan shapedPacket, 1<<15)}
	go func() {
		for p := range c.out {
			if w := time.Until(p.at); w > 0 {
				time.Sleep(w)
			}
			pc.WriteTo(p.b, p.addr)
		}
	}()
	return c
}

func (c *shapedConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	now := time.Now()
	s := c.shape
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	s.sent.Add(1)
	if ppm := s.lossPPM.Load(); ppm > 0 && mrand.Int64N(1e6) < ppm {
		s.lost.Add(1)
		return len(b), nil
	}
	at := now
	if rate := s.rate.Load(); rate > 0 {
		if c.free.Before(now) {
			c.free = now
		}
		if c.free.Sub(now) > time.Duration(s.queue.Load()) {
			s.tail.Add(1)
			return len(b), nil
		}
		c.free = c.free.Add(time.Duration(int64(len(b)) * 8 * int64(time.Second) / rate))
		at = c.free
	}
	at = at.Add(time.Duration(s.delay.Load()))
	if j := s.jitter.Load(); j > 0 {
		at = at.Add(time.Duration(mrand.Int64N(j)))
	}
	if at.Before(c.last) {
		at = c.last
	}
	c.last = at
	select {
	case c.out <- shapedPacket{at, append([]byte(nil), b...), addr}:
	default:
		s.tail.Add(1)
	}
	return len(b), nil
}

// SetReadBuffer and SetWriteBuffer let quic-go size the socket's buffers.
func (c *shapedConn) SetReadBuffer(n int) error {
	return c.PacketConn.(*net.UDPConn).SetReadBuffer(n)
}

func (c *shapedConn) SetWriteBuffer(n int) error {
	return c.PacketConn.(*net.UDPConn).SetWriteBuffer(n)
}

func (c *shapedConn) Close() error {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.out)
	}
	c.mu.Unlock()
	return c.PacketConn.Close()
}

// shapedLink is both directions of a shaped link: down carries what the
// host sends (the video), up what the client sends (acks, input).
type shapedLink struct {
	down, up linkShape
}

// set shapes both directions alike.
func (l *shapedLink) set(p linkParams) {
	l.down.set(p)
	l.up.set(p)
}

// shapedPair is peertest.Pair over a shaped link: a connected client and
// host session whose packets cross link, which the test may change while
// the session runs. The host serves peer.HostServices.
func shapedPair(t testing.TB, p linkParams) (client *peer.Conn, link *shapedLink) {
	t.Helper()
	link = &shapedLink{}
	link.set(p)
	listen := func(shape *linkShape) *quic.Transport {
		uc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		tr := &quic.Transport{Conn: newShapedConn(uc, shape)}
		t.Cleanup(func() { tr.Close() })
		return tr
	}
	st := listen(&link.down)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := st.Listen(&tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
		NextProtos:   []string{peer.ALPN},
	}, peer.QUICConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	accepted := make(chan *quic.Conn, 1)
	go func() {
		if q, err := ln.Accept(ctx); err == nil {
			accepted <- q
		}
	}()
	cq, err := listen(&link.up).Dial(ctx, ln.Addr(), &tls.Config{InsecureSkipVerify: true, NextProtos: []string{peer.ALPN}}, peer.QUICConfig())
	if err != nil {
		t.Fatalf("dial over the shaped link: %v", err)
	}
	var hq *quic.Conn
	select {
	case hq = <-accepted:
	case <-ctx.Done():
		t.Fatal("the host end did not accept")
	}
	host := peer.New(peer.QUICMux(hq), peer.Options{Role: peer.RoleHost, RemoteID: "test-client", Services: peer.HostServices})
	grant.AttachFull(host)
	host.Start()
	client = peer.NewConn(peer.QUICMux(cq), peer.Options{Role: peer.RoleClient, RemoteID: "test-host"})
	t.Cleanup(func() {
		client.Close()
		host.Close()
		host.WaitHandlers(10 * time.Second)
	})
	return client, link
}

// TestShapedLink checks the link itself: its bandwidth, delay and loss are
// what was asked for, within what a loaded machine's timers allow.
func TestShapedLink(t *testing.T) {
	recv, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer recv.Close()
	send, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	var shape linkShape
	shape.set(linkParams{rate: 2_000_000, delay: 30 * time.Millisecond, loss: 0.1, queue: 100 * time.Millisecond})
	c := newShapedConn(send, &shape)
	defer c.Close()

	type arrival struct {
		n  int
		at time.Time
	}
	got := make(chan arrival, 4096)
	go func() {
		b := make([]byte, 2000)
		for {
			n, _, err := recv.ReadFrom(b)
			if err != nil {
				close(got)
				return
			}
			got <- arrival{n, time.Now()}
		}
	}()
	// One packet alone takes the delay and its own time on the link.
	start := time.Now()
	shape.lossPPM.Store(0)
	c.WriteTo(make([]byte, 1000), recv.LocalAddr())
	a := <-got
	if d := a.at.Sub(start); d < 33*time.Millisecond || d > 80*time.Millisecond {
		t.Errorf("a packet took %v over a 30 ms link of 2 Mbit/s (4 ms for its 1000 bytes)", d)
	}
	// A second of traffic at five times the link's rate: a fifth gets
	// through at the rate, less the tenth that is lost; the rest finds the
	// queue full.
	shape.lossPPM.Store(100_000)
	const size, n = 1000, 1250
	start = time.Now()
	for i := range n {
		c.WriteTo(make([]byte, size), recv.LocalAddr())
		time.Sleep(time.Until(start.Add(time.Duration(i+1) * time.Second / n)))
	}
	time.Sleep(250 * time.Millisecond)
	recv.Close()
	bytes, count := 0, 0
	var last time.Time
	for a := range got {
		bytes += a.n
		count++
		last = a.at
	}
	span := last.Sub(start).Seconds()
	rate := float64(bytes) * 8 / span
	t.Logf("%d of %d packets in %.2f s: %.2f Mbit/s; lost %d at random, %d at the queue's tail", count, n, span, rate/1e6, shape.lost.Load(), shape.tail.Load())
	if rate < 1.5e6 || rate > 2.2e6 {
		t.Errorf("%.2f Mbit/s crossed a 2 Mbit/s link", rate/1e6)
	}
	if lost := float64(shape.lost.Load()) / n; lost < 0.06 || lost > 0.15 {
		t.Errorf("%.1f %% lost at random, want about 10 %%", lost*100)
	}
	if shape.tail.Load() < n/2 {
		t.Errorf("the queue dropped %d of %d packets sent at five times the rate", shape.tail.Load(), n)
	}
}
