package hostd

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/quic-go"
	"github.com/readori/RemoHop/internal/wire"
)

// A session lent to other programs of the same user.
//
// The front channel (front.go) carries QUIC packets between two programs on
// one computer, over a Unix socket or a named pipe. The commands that share
// one connection to a host (internal/dial, shared.go) use the same way: the
// program that holds the session listens on a local channel, a command
// opens it, and the streams the command opens there are copied to streams
// of the session. Who may open the channel is settled by the socket's
// directory or the pipe's access list: the same user, who can read the
// saved pairing anyway.

// LocalLink is one end of a local channel between two programs.
type LocalLink struct {
	q    *quic.Conn
	link *frontLink
	tr   *quic.Transport
	ln   *quic.Listener
}

// localQUIC is the QUIC configuration of a local channel. Unlike a front
// channel it is not there for a live picture but for files too: its windows
// are large enough not to hold them up.
func localQUIC() *quic.Config {
	c := frontQUIC()
	c.InitialStreamReceiveWindow, c.MaxStreamReceiveWindow = 2<<20, 8<<20
	c.InitialConnectionReceiveWindow, c.MaxConnectionReceiveWindow = 4<<20, 16<<20
	c.InitialPacketSize = 1452
	return c
}

// localPump reads the channel's packets until it ends.
func localPump(l *frontLink) {
	defer l.close()
	r := bufio.NewReaderSize(l.c, 64<<10)
	var hdr [3]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return
		}
		p := make([]byte, binary.BigEndian.Uint16(hdr[1:]))
		if _, err := io.ReadFull(r, p); err != nil || hdr[0] != framePkt {
			return
		}
		select {
		case l.pkts <- p:
		case <-l.done:
			return
		}
	}
}

// newLocal starts a channel on c; Close closes c too.
func newLocal(c net.Conn) *LocalLink {
	link := newFrontLink(c)
	go localPump(link)
	return &LocalLink{link: link, tr: &quic.Transport{Conn: frontPackets{link}}}
}

// AcceptLocal takes the holder's end of a channel a command opened.
func AcceptLocal(ctx context.Context, c net.Conn) (*LocalLink, error) {
	l := newLocal(c)
	conf, err := frontTLS(true)
	if err == nil {
		l.ln, err = l.tr.Listen(conf, localQUIC())
	}
	if err == nil {
		l.q, err = l.ln.Accept(ctx)
	}
	if err != nil {
		l.Close("")
		return nil, err
	}
	return l, nil
}

// JoinLocal takes the command's end of a channel.
func JoinLocal(ctx context.Context, c net.Conn) (*LocalLink, error) {
	l := newLocal(c)
	conf, err := frontTLS(false)
	if err == nil {
		l.q, err = l.tr.Dial(ctx, frontAddr{}, conf, localQUIC())
	}
	if err != nil {
		l.Close("")
		return nil, err
	}
	return l, nil
}

// Ask sends req, the first thing said on a channel, and reads the answer.
func (l *LocalLink) Ask(ctx context.Context, req, answer any) error {
	s, err := l.q.OpenStreamSync(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	defer context.AfterFunc(ctx, func() { s.CancelRead(0) })()
	if err := wire.WriteJSON(s, req); err != nil {
		return err
	}
	return wire.ReadJSONLimit(s, answer, 64<<10)
}

// Answer reads what the other end asks first and returns how to answer it.
func (l *LocalLink) Answer(ctx context.Context, req any) (reply func(any) error, err error) {
	s, err := l.q.AcceptStream(ctx)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { s.CancelRead(0) })
	defer stop()
	if err := wire.ReadJSONLimit(s, req, 64<<10); err != nil {
		return nil, err
	}
	return func(v any) error {
		defer s.Close()
		return wire.WriteJSON(s, v)
	}, nil
}

// Done is closed when the channel has ended.
func (l *LocalLink) Done() <-chan struct{} { return l.q.Context().Done() }

// Conn is the command's view of the session: streams it opens are opened
// on the session. It has no datagrams, and nothing of the path
// (peer.QUICStreamMux). Closing it ends the channel and not the session.
func (l *LocalLink) Conn(remoteID string) *peer.Conn {
	return peer.NewConn(peer.QUICStreamMux(l.q), peer.Options{Role: peer.RoleClient, RemoteID: remoteID,
		OnClose: func() { l.Close("") }})
}

// Close ends the channel, with a reason for the other end.
func (l *LocalLink) Close(reason string) {
	if l.q != nil {
		l.q.CloseWithError(closeNormal, reason)
	}
	if l.ln != nil {
		l.ln.Close()
	}
	l.tr.Close()
	l.link.close()
}

// Relay copies the streams the other end opens to streams of session,
// until the channel or the session ends. When the channel ends, what it had
// open on the session is reset: the host then ends the command, as it does
// when the connection of a command that was interrupted goes away.
func (l *LocalLink) Relay(session *peer.Conn) error {
	remote := peer.QUICConn(session)
	if remote == nil {
		return errors.New("this session cannot be shared")
	}
	defer context.AfterFunc(remote.Context(), func() {
		_, reason := closeWords(remote, "the connection to the host was lost")
		l.q.CloseWithError(closeNormal, reason)
	})()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		s, err := l.q.AcceptStream(l.q.Context())
		if err != nil {
			return nil
		}
		wg.Go(func() {
			d, err := remote.OpenStreamSync(l.q.Context())
			if err != nil {
				s.CancelRead(1)
				s.CancelWrite(1)
				return
			}
			defer context.AfterFunc(l.q.Context(), func() {
				d.CancelRead(1)
				d.CancelWrite(1)
			})()
			var both sync.WaitGroup
			both.Go(func() { relayHalf(d, s) })
			both.Go(func() { relayHalf(s, d) })
			both.Wait()
		})
	}
}

// localWait bounds the opening of a local channel.
const localWait = 2 * time.Second
