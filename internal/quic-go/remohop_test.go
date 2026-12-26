package quic_test

// RemoHop's tests of its copy of quic-go (see README.md): it talks to the
// original, and it does better than the original on a long line that loses
// packets.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	original "github.com/quic-go/quic-go"

	quic "github.com/readori/RemoHop/internal/quic-go"
)

// library is one of the two, seen through what the tests need of it.
type library struct {
	name   string
	listen func(net.PacketConn, *tls.Config) (listener, error)
	dial   func(context.Context, net.PacketConn, net.Addr, *tls.Config) (conn, error)
}

type listener interface {
	accept(context.Context) (conn, error)
	io.Closer
}

type conn interface {
	open(context.Context) (io.ReadWriteCloser, error)
	accept(context.Context) (io.ReadWriteCloser, error)
	SendDatagram([]byte) error
	ReceiveDatagram(context.Context) ([]byte, error)
	close()
}

type (
	copyListener struct {
		*quic.Listener
		tr *quic.Transport
	}
	copyConn struct {
		*quic.Conn
		tr *quic.Transport // nil for a connection that was accepted
	}
	originalListener struct {
		*original.Listener
		tr *original.Transport
	}
	originalConn struct {
		*original.Conn
		tr *original.Transport
	}
)

func (l copyListener) accept(ctx context.Context) (conn, error) {
	c, err := l.Accept(ctx)
	return copyConn{c, nil}, err
}
func (l copyListener) Close() error                                       { l.Listener.Close(); return l.tr.Close() }
func (c copyConn) open(ctx context.Context) (io.ReadWriteCloser, error)   { return c.OpenStreamSync(ctx) }
func (c copyConn) accept(ctx context.Context) (io.ReadWriteCloser, error) { return c.AcceptStream(ctx) }
func (c copyConn) close() {
	c.CloseWithError(0, "")
	if c.tr != nil {
		c.tr.Close()
	}
}

func (l originalListener) accept(ctx context.Context) (conn, error) {
	c, err := l.Accept(ctx)
	return originalConn{c, nil}, err
}
func (l originalListener) Close() error { l.Listener.Close(); return l.tr.Close() }
func (c originalConn) open(ctx context.Context) (io.ReadWriteCloser, error) {
	return c.OpenStreamSync(ctx)
}
func (c originalConn) accept(ctx context.Context) (io.ReadWriteCloser, error) {
	return c.AcceptStream(ctx)
}
func (c originalConn) close() {
	c.CloseWithError(0, "")
	if c.tr != nil {
		c.tr.Close()
	}
}

var (
	theCopy = library{
		name: "the copy",
		listen: func(pc net.PacketConn, t *tls.Config) (listener, error) {
			tr := &quic.Transport{Conn: pc}
			l, err := tr.Listen(t, &quic.Config{EnableDatagrams: true})
			return copyListener{l, tr}, err
		},
		dial: func(ctx context.Context, pc net.PacketConn, to net.Addr, t *tls.Config) (conn, error) {
			tr := &quic.Transport{Conn: pc}
			c, err := tr.Dial(ctx, to, t, &quic.Config{EnableDatagrams: true, MaxStreamReceiveWindow: 32 << 20, MaxConnectionReceiveWindow: 64 << 20})
			return copyConn{c, tr}, err
		},
	}
	theOriginal = library{
		name: "the original",
		listen: func(pc net.PacketConn, t *tls.Config) (listener, error) {
			tr := &original.Transport{Conn: pc}
			l, err := tr.Listen(t, &original.Config{EnableDatagrams: true})
			return originalListener{l, tr}, err
		},
		dial: func(ctx context.Context, pc net.PacketConn, to net.Addr, t *tls.Config) (conn, error) {
			tr := &original.Transport{Conn: pc}
			c, err := tr.Dial(ctx, to, t, &original.Config{EnableDatagrams: true, MaxStreamReceiveWindow: 32 << 20, MaxConnectionReceiveWindow: 64 << 20})
			return originalConn{c, tr}, err
		},
	}
)

func tlsPair(t *testing.T) (server, client *tls.Config) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	return &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"test"}},
		&tls.Config{InsecureSkipVerify: true, NextProtos: []string{"test"}}
}

// connect has client dial server, each with a socket of its own.
func connect(t *testing.T, server, client library, sc, cc net.PacketConn) (s, c conn) {
	t.Helper()
	stls, ctls := tlsPair(t)
	l, err := server.listen(sc, stls)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if c, err = client.dial(ctx, cc, sc.LocalAddr(), ctls); err != nil {
		t.Fatalf("%s dials %s: %v", client.name, server.name, err)
	}
	if s, err = l.accept(ctx); err != nil {
		t.Fatalf("%s accepts %s: %v", server.name, client.name, err)
	}
	return s, c
}

// The copy and the original talk to each other, over real sockets.
func TestInterop(t *testing.T) {
	for _, p := range [][2]library{{theCopy, theOriginal}, {theOriginal, theCopy}, {theCopy, theCopy}} {
		t.Run(p[1].name+" to "+p[0].name, func(t *testing.T) {
			socket := func() net.PacketConn {
				pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { pc.Close() })
				return pc
			}
			s, c := connect(t, p[0], p[1], socket(), socket())
			defer s.close()
			defer c.close()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			// Three megabytes there and back.
			want := make([]byte, 3<<20)
			rand.Read(want)
			go func() {
				st, err := s.accept(ctx)
				if err != nil {
					t.Error(err)
					return
				}
				if _, err := io.Copy(st, st); err != nil {
					t.Error(err)
				}
				st.Close()
			}()
			st, err := c.open(ctx)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				st.Write(want)
				st.Close()
			}()
			got, err := io.ReadAll(st)
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("sent %d bytes, got %d back (the same: %v), %v", len(want), len(got), bytes.Equal(got, want), err)
			}

			// A datagram each way.
			for _, d := range [][2]conn{{s, c}, {c, s}} {
				if err := d[0].SendDatagram([]byte("datagram")); err != nil {
					t.Fatal(err)
				}
				if b, err := d[1].ReceiveDatagram(ctx); err != nil || string(b) != "datagram" {
					t.Errorf("datagram: %q, %v", b, err)
				}
			}
		})
	}
}

// A line carries packets one way, over a bottleneck with a queue in front of
// it, and loses some of them whatever is sent.
type line struct {
	delay time.Duration
	rate  float64       // bits per second
	queue time.Duration // how long a packet may wait for the bottleneck
	loss  float64

	mu      sync.Mutex
	rng     *mrand.Rand
	free    time.Time // when the bottleneck is done with what it has
	sent    int
	dropped int // by the full queue
}

func (l *line) carry(b []byte, to *lineEnd) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.sent++
	if l.rng.Float64() < l.loss {
		return
	}
	if l.free.Before(now) {
		l.free = now
	}
	if l.free.Sub(now) > l.queue {
		l.dropped++
		return
	}
	l.free = l.free.Add(time.Duration(float64(len(b)*8) / l.rate * float64(time.Second)))
	p := bytes.Clone(b)
	time.AfterFunc(l.free.Add(l.delay).Sub(now), func() { to.in <- p })
}

// lineEnd is a socket at one end of two lines.
type lineEnd struct {
	addr *net.UDPAddr
	peer *lineEnd
	out  *line
	in   chan []byte
	stop chan struct{}
	once sync.Once
}

func lines(there, back *line) (a, b *lineEnd) {
	end := func(last byte, out *line, seed uint64) *lineEnd {
		out.rng = mrand.New(mrand.NewPCG(seed, 1))
		return &lineEnd{addr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, last), Port: 1}, out: out, in: make(chan []byte, 1<<14), stop: make(chan struct{})}
	}
	a, b = end(1, there, 1), end(2, back, 2)
	a.peer, b.peer = b, a
	return a, b
}

func (e *lineEnd) ReadFrom(b []byte) (int, net.Addr, error) {
	select {
	case p := <-e.in:
		return copy(b, p), e.peer.addr, nil
	case <-e.stop:
		return 0, nil, os.ErrDeadlineExceeded
	}
}

func (e *lineEnd) WriteTo(b []byte, _ net.Addr) (int, error) {
	e.out.carry(b, e.peer)
	return len(b), nil
}

// SetReadDeadline is how a transport ends the read that waits; there is no
// other use of it here.
func (e *lineEnd) SetReadDeadline(t time.Time) error {
	if !t.IsZero() {
		e.once.Do(func() { close(e.stop) })
	}
	return nil
}

func (e *lineEnd) LocalAddr() net.Addr              { return e.addr }
func (e *lineEnd) SetDeadline(time.Time) error      { return nil }
func (e *lineEnd) SetWriteDeadline(time.Time) error { return nil }
func (e *lineEnd) Close() error                     { return nil }

// throughput is what lib gets across a line with a round trip of 300 ms in 40
// seconds, without the first ten: in Mbit/s, and the share of the packets that
// the bottleneck's queue drops. The clock is synctest's, so this takes a second.
func throughput(t *testing.T, lib library, rate float64, queue time.Duration, loss float64) (mbps, dropped float64) {
	synctest.Test(t, func(t *testing.T) {
		there := &line{delay: 150 * time.Millisecond, rate: rate, queue: queue, loss: loss}
		sc, cc := lines(there, &line{delay: 150 * time.Millisecond, rate: 1e9, queue: time.Second, loss: loss})
		s, c := connect(t, lib, lib, sc, cc)
		start := time.Now()
		go func() {
			st, err := s.open(t.Context())
			if err != nil {
				t.Error(err)
				return
			}
			b := make([]byte, 64<<10)
			for err == nil {
				_, err = st.Write(b)
			}
		}()
		st, err := c.accept(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		b, n := make([]byte, 64<<10), 0
		for time.Since(start) < 40*time.Second {
			got, err := st.Read(b)
			if err != nil {
				t.Fatal(err)
			}
			if time.Since(start) > 10*time.Second {
				n += got
			}
		}
		mbps = float64(n) * 8 / 30 / 1e6
		there.mu.Lock()
		dropped = float64(there.dropped) / float64(there.sent)
		there.mu.Unlock()
		c.close()
		s.close()
	})
	return mbps, dropped
}

// A line to another continent that loses one packet in a hundred: quic-go
// takes every loss for congestion and all but stops; the copy does not.
func TestFarLineThatLosesPackets(t *testing.T) {
	t.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
	got, _ := throughput(t, theCopy, 20e6, 100*time.Millisecond, 0.01)
	before, _ := throughput(t, theOriginal, 20e6, 100*time.Millisecond, 0.01)
	t.Logf("%.1f of 20 Mbit/s, %.1f with quic-go", got, before)
	if got < 5 || got < 5*before {
		t.Errorf("%.1f of 20 Mbit/s, %.1f with quic-go", got, before)
	}
}

// Where the losses are the sender's own, at a bottleneck with a short queue,
// the copy behaves: it neither floods the queue nor leaves the line empty.
func TestFarLineWithAShortQueue(t *testing.T) {
	t.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
	got, dropped := throughput(t, theCopy, 5e6, 30*time.Millisecond, 0)
	before, droppedBefore := throughput(t, theOriginal, 5e6, 30*time.Millisecond, 0)
	t.Logf("%.1f of 5 Mbit/s and %.2f %% dropped, with quic-go %.1f and %.2f %%", got, dropped*100, before, droppedBefore*100)
	if got < 3 || dropped > 0.02 {
		t.Errorf("%.1f of 5 Mbit/s and %.2f %% dropped, with quic-go %.1f and %.2f %%", got, dropped*100, before, droppedBefore*100)
	}
}
