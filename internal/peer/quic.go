package peer

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/quic-go"
)

// ALPN is the application protocol negotiated on every RemoHop P2P session.
const ALPN = "remohop/1"

// MaxStreams bounds how many streams the peer may have open towards us at
// once. It is enforced before login, and QUIC makes the receiver create state
// for every stream ID up to the highest one used, so it has to be small: a
// stranger costs at most this many stream objects per connection. A thousand
// is still far more concurrent forwarded connections than anyone needs.
const MaxStreams = 1024

// IdleTimeout ends a P2P session that has received nothing for this long;
// see QUICConfig.
const IdleTimeout = 20 * time.Second

// QUICConfig returns the QUIC parameters used for P2P sessions. Keep-alives
// hold the NAT mappings open; the generous flow-control windows let file
// transfer and video use the whole path.
//
// The idle timeout decides how long a peer that vanished (killed, unplugged,
// lid closed) goes unnoticed: a frozen picture for the viewer, capture and
// encoding running on for nobody on the host. It runs from the last packet
// received or, after that, the first keep-alive sent, so a vanished peer is
// noticed about 20 to 28 s later (25 s measured; it was 52 s with 45 s and
// 10 s). 20 s with a keep-alive after 8 s of silence leaves room for two keep-alives, each retransmitted within
// a round trip or two if lost, so a lossy but working path is not taken for
// a dead one; and a phone's radio is woken little more often than with the
// 10 s keep-alive before. Peers negotiate the smaller of their two idle
// timeouts, and older peers send keep-alives every 10 s, inside it.
func QUICConfig() *quic.Config {
	return &quic.Config{
		HandshakeIdleTimeout:           10 * time.Second,
		MaxIdleTimeout:                 IdleTimeout,
		KeepAlivePeriod:                8 * time.Second,
		MaxIncomingStreams:             MaxStreams,
		MaxIncomingUniStreams:          -1, // unused: refuse them
		InitialStreamReceiveWindow:     2 << 20,
		MaxStreamReceiveWindow:         32 << 20,
		InitialConnectionReceiveWindow: 4 << 20,
		MaxConnectionReceiveWindow:     128 << 20,
		EnableDatagrams:                true,
		InitialPacketSize:              nat.InitialPacketSize, // see there: tunnels at MTU 1280
	}
}

// QUICMux adapts an established QUIC connection to Mux.
func QUICMux(q *quic.Conn) Mux { return &quicMux{q: q} }

// QUICClientMux is QUICMux for a client connection that may move to another
// path while it runs (internal/dial moves a relayed session to a direct
// path). quic-go replaces a client connection's send path on a switch
// without synchronising that with LocalAddr and RemoteAddr, so this mux
// takes both once, now, and keeps answering with them.
func QUICClientMux(q *quic.Conn) Mux {
	return &quicMux{q: q, local: q.LocalAddr(), remote: q.RemoteAddr()}
}

// QUICStreamMux adapts a QUIC connection that is not the path to the peer:
// a local hop to whoever relays the session (hostd's front end). The session
// has its streams and nothing else of it: QUICConn answers nil, so no feature
// takes the hop's round trip and losses for the path's, and there are no
// datagrams (features fall back to a stream).
func QUICStreamMux(q *quic.Conn) Mux { return streamMux{&quicMux{q: q}} }

type streamMux struct{ *quicMux }

// QUICConn returns the QUIC connection underneath c, or nil if c does not run
// directly on QUIC. It is for features that need datagrams or path stats.
func QUICConn(c *Conn) *quic.Conn {
	if m, ok := c.mux.(*quicMux); ok {
		return m.q
	}
	return nil
}

// ClosedByPeer is the reason the other side gave (Conn.CloseWithReason)
// when it ended the session; ok is false while the session lasts and when
// it ended any other way (closed here, timed out, a network error).
func ClosedByPeer(c *Conn) (reason string, ok bool) {
	if c.Context().Err() == nil {
		return "", false
	}
	if e, isApp := errors.AsType[*quic.ApplicationError](context.Cause(c.Context())); isApp && e.Remote {
		return e.ErrorMessage, true
	}
	return "", false
}

type quicMux struct {
	q *quic.Conn
	// local and remote, when set, are answered instead of asking q.
	local, remote net.Addr
}

func (m *quicMux) OpenStream(ctx context.Context) (Stream, error) {
	s, err := m.q.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	return quicStream{s}, nil
}

func (m *quicMux) AcceptStream(ctx context.Context) (Stream, error) {
	s, err := m.q.AcceptStream(ctx)
	if err != nil {
		return nil, err
	}
	return quicStream{s}, nil
}

func (m *quicMux) Close(reason string) error { return m.q.CloseWithError(0, reason) }
func (m *quicMux) Context() context.Context  { return m.q.Context() }

func (m *quicMux) LocalAddr() net.Addr {
	if m.local != nil {
		return m.local
	}
	return m.q.LocalAddr()
}

func (m *quicMux) RemoteAddr() net.Addr {
	if m.remote != nil {
		return m.remote
	}
	return m.q.RemoteAddr()
}

type quicStream struct{ *quic.Stream }

func (s quicStream) CloseWrite() error { return s.Stream.Close() }

func (s quicStream) Close() error {
	s.Stream.CancelRead(0)
	return s.Stream.Close()
}

func (s quicStream) Reset() {
	s.Stream.CancelRead(1)
	s.Stream.CancelWrite(1)
}
