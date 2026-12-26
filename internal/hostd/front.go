package hostd

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/quic-go"
	"github.com/readori/RemoHop/internal/wire"
	"github.com/readori/RemoHop/internal/wsdgram"
)

// The front end.
//
// A computer has one ID, and the host that serves it holds it: the RemoHop
// service, or `remohop host` left running. The desktop app of the person at
// the computer cannot run a second host next to it. That person still wants
// what the app always gave them: a temporary password to read out to a
// helper, and a question on the screen before the helper gets in.
//
// So the serving host lends its ID (Config.Front). The app attaches to it
// over a local channel, the front channel (a Unix socket in the host's
// directory, a named pipe on Windows), and offers it the temporary password.
// The host accepts that password next to its own (auth.Server.Guest). A
// client that proves it is not served by the host. The host passes the
// client's streams on, as they are, to the app, which asks the person and
// serves the session itself: as the user who runs the app. That is the
// point on Windows, where the service is SYSTEM: a session that the person
// at the computer lets in has that person's rights, never the service's.
//
// The app's side is a Host as well (Config.FrontOf): the same policy, the
// same question, the same services, but no socket and no ID of its own.
//
// On the channel go frames: a type, a length of two bytes and that many
// bytes. A control frame is a JSON message (frontMsg). A packet frame is
// one QUIC packet: the host and the front end speak QUIC over the channel,
// the host dialling one connection for each client it hands over. The first
// stream of such a connection is the host's: it says who the client is
// (frontLogin) and waits there for the front end's verdict. After a yes the
// host welcomes the client and copies streams between the two connections
// until one of them ends. The host reads nothing of what it copies.

const (
	frontALPN = "remohop-front/1"

	frameCtl byte = 1
	framePkt byte = 2

	// maxFrontLogins bounds the clients that wait for the front end's
	// verdict, maxFrontRelays those it serves at a time.
	maxFrontLogins = 8
	maxFrontRelays = 16
	// frontWaitMax bounds how long a front end may say its person takes
	// to answer.
	frontWaitMax = 10 * time.Minute
	// frontCodeWait bounds the front end's check of a two-step code.
	frontCodeWait = 10 * time.Second
	// frontWriteWait: a front channel that takes nothing for this long
	// is closed.
	frontWriteWait = 15 * time.Second
	// frontHelloWait bounds the first exchange on a handed-over
	// connection.
	frontHelloWait = 10 * time.Second
)

// frontRetry is how long a front end waits before it attaches again. A
// variable for tests.
var frontRetry = 2 * time.Second

// frontMsg is a control message of the front channel.
type frontMsg struct {
	// Offer, from the front end: the password to accept for it.
	Offer *frontOffer `json:"offer,omitempty"`
	// Lent, from the host: what became of the last offer.
	Lent *frontLent `json:"lent,omitempty"`
	// Code: from the host, a two-step code a client gave, to check; from
	// the front end, the answer.
	Code *frontCode `json:"code,omitempty"`
}

type frontOffer struct {
	// Password is the front end's temporary password, normalised; ""
	// takes it back.
	Password string `json:"password"`
	// Gen is the front end's name for this password; never 0.
	Gen uint64 `json:"gen"`
	// TOTP: the front end's two-step check is on.
	TOTP bool `json:"totp,omitempty"`
	// Wait is how many seconds the front end's person may take to answer.
	Wait int `json:"wait"`
}

type frontLent struct {
	// OK: the host accepts the password on its ID now.
	OK     bool   `json:"ok"`
	Reason string `json:"reason,omitempty"`
	// ID is the host's ID ("" while it has none).
	ID string `json:"id,omitempty"`
}

type frontCode struct {
	N    uint64 `json:"n"`
	Code string `json:"code,omitempty"`
	OK   bool   `json:"ok,omitempty"`
}

// frontLogin is what the host says about a client it hands over.
type frontLogin struct {
	Key  []byte `json:"key"`
	Name string `json:"name,omitempty"`
	From string `json:"from"`
	Path string `json:"path"`
	// Gen is the offer's, of the password the client proved.
	Gen  uint64 `json:"gen"`
	TOTP bool   `json:"totp,omitempty"`
}

// frontVerdict is the front end's answer: in, or the refusal's code.
type frontVerdict struct {
	OK   bool   `json:"ok"`
	Code string `json:"code,omitempty"`
}

type frontAddr struct{}

func (frontAddr) Network() string { return "front" }
func (frontAddr) String() string  { return "front" }

// frontLink is one end of a front channel.
type frontLink struct {
	c    net.Conn
	wmu  sync.Mutex
	pkts chan []byte
	done chan struct{}
	once sync.Once

	// The read deadline of the packet side (quic-go ends its reader with
	// one).
	dmu sync.Mutex
	dl  time.Time
	dch chan struct{}
}

func newFrontLink(c net.Conn) *frontLink {
	return &frontLink{c: c, pkts: make(chan []byte, 256), done: make(chan struct{}), dch: make(chan struct{})}
}

func (l *frontLink) close() {
	l.once.Do(func() {
		close(l.done)
		l.c.Close()
	})
}

func (l *frontLink) write(typ byte, p []byte) error {
	if len(p) > 0xffff {
		return errors.New("front channel: frame too large")
	}
	buf := make([]byte, 3+len(p))
	buf[0] = typ
	binary.BigEndian.PutUint16(buf[1:], uint16(len(p)))
	copy(buf[3:], p)
	l.wmu.Lock()
	defer l.wmu.Unlock()
	l.c.SetWriteDeadline(time.Now().Add(frontWriteWait))
	if _, err := l.c.Write(buf); err != nil {
		// Half a frame may be out: nothing more can be said here.
		l.close()
		return err
	}
	return nil
}

func (l *frontLink) send(m frontMsg) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return l.write(frameCtl, b)
}

// read takes frames until the channel ends: packets go to the packet side,
// control messages to onCtl.
func (l *frontLink) read(onCtl func(frontMsg)) error {
	defer l.close()
	r := bufio.NewReaderSize(l.c, 64<<10)
	var hdr [3]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return err
		}
		p := make([]byte, binary.BigEndian.Uint16(hdr[1:]))
		if _, err := io.ReadFull(r, p); err != nil {
			return err
		}
		switch hdr[0] {
		case framePkt:
			select {
			case l.pkts <- p:
			case <-l.done:
				return net.ErrClosed
			}
		case frameCtl:
			var m frontMsg
			if err := json.Unmarshal(p, &m); err != nil {
				return fmt.Errorf("front channel: %w", err)
			}
			onCtl(m)
		default:
			return fmt.Errorf("front channel: unknown frame type %d", hdr[0])
		}
	}
}

// frontPackets is the packet side of a link: the net.PacketConn QUIC runs
// on.
type frontPackets struct{ l *frontLink }

func (p frontPackets) ReadFrom(b []byte) (int, net.Addr, error) {
	l := p.l
	for {
		l.dmu.Lock()
		dl, changed := l.dl, l.dch
		l.dmu.Unlock()
		var tm *time.Timer
		var timer <-chan time.Time
		if !dl.IsZero() {
			d := time.Until(dl)
			if d <= 0 {
				return 0, nil, os.ErrDeadlineExceeded
			}
			tm = time.NewTimer(d)
			timer = tm.C
		}
		select {
		case pkt := <-l.pkts:
			if tm != nil {
				tm.Stop()
			}
			return copy(b, pkt), frontAddr{}, nil
		case <-l.done:
			if tm != nil {
				tm.Stop()
			}
			return 0, nil, net.ErrClosed
		case <-timer:
			return 0, nil, os.ErrDeadlineExceeded
		case <-changed:
			if tm != nil {
				tm.Stop()
			}
		}
	}
}

func (p frontPackets) WriteTo(b []byte, _ net.Addr) (int, error) {
	if err := p.l.write(framePkt, b); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (p frontPackets) Close() error        { p.l.close(); return nil }
func (p frontPackets) LocalAddr() net.Addr { return frontAddr{} }

func (p frontPackets) SetDeadline(t time.Time) error { return p.SetReadDeadline(t) }

func (p frontPackets) SetReadDeadline(t time.Time) error {
	l := p.l
	l.dmu.Lock()
	l.dl = t
	close(l.dch)
	l.dch = make(chan struct{})
	l.dmu.Unlock()
	return nil
}

func (p frontPackets) SetWriteDeadline(time.Time) error { return nil }

// SetReadBuffer and SetWriteBuffer exist so quic-go does not warn about a
// socket whose buffers it cannot size.
func (p frontPackets) SetReadBuffer(int) error  { return nil }
func (p frontPackets) SetWriteBuffer(int) error { return nil }

// frontQUIC is the QUIC configuration of the connections on a front
// channel. The windows are small: what waits in them is what a slow client
// has not taken yet, and the sender (a screen encoder) should feel that
// soon.
func frontQUIC() *quic.Config {
	c := peer.QUICConfig()
	c.InitialStreamReceiveWindow, c.MaxStreamReceiveWindow = 256<<10, 256<<10
	c.InitialConnectionReceiveWindow, c.MaxConnectionReceiveWindow = 1<<20, 1<<20
	c.EnableDatagrams = false
	c.DisablePathMTUDiscovery = true
	return c
}

// frontTLS makes the TLS configuration of one end of the QUIC connections
// on a front channel. The keys are made for the occasion and prove nothing:
// who is at the other end is settled by who may open the channel.
func frontTLS(server bool) (*tls.Config, error) {
	id, err := auth.NewIdentity()
	if err != nil {
		return nil, err
	}
	if server {
		return id.ServerTLS(frontALPN, false)
	}
	return id.ClientTLS(frontALPN, nil)
}

// ---- The serving host's side ----

// frontDesk is what a serving host knows of its front end.
type frontDesk struct {
	mu     sync.Mutex
	guest  *frontGuest
	lent   uint64 // names the offer in force to the login code; see offer
	logins int
	relays map[*frontRelay]struct{}
}

// frontGuest is an attached front end.
type frontGuest struct {
	h    *Host
	link *frontLink
	tr   *quic.Transport
	tls  *tls.Config
	// atConsole, if set, reports whether the front end's user is still
	// the one at the computer (Windows: the console session's).
	atConsole func() bool

	mu       sync.Mutex
	offer    frontOffer
	lent     uint64 // the desk's number for offer; 0 without one
	codes    map[uint64]chan bool
	nextCode uint64
}

// frontRelay is a client whose session the front end serves.
type frontRelay struct {
	client, inner *quic.Conn
	since         time.Time
}

// serveFront accepts front ends until ctx ends. Not being able to listen
// costs only the front end: the desktop app then says, as before, that
// another host serves the computer.
func (h *Host) serveFront(ctx context.Context) {
	ln, err := listenFront(h.dir)
	if err != nil {
		h.log.Warn("no front channel: the desktop app cannot add its temporary password to this host's ID", "err", err)
		return
	}
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	var wg sync.WaitGroup
	defer wg.Wait()
	backoff := 5 * time.Millisecond
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			h.log.Warn("front channel: accept failed; retrying", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, time.Second)
			continue
		}
		backoff = 5 * time.Millisecond
		wg.Go(func() { h.attachFront(ctx, c) })
	}
}

// attachFront serves one front end until it leaves. The newest front end is
// the one in force: the app that was started last is the one its user looks
// at.
func (h *Host) attachFront(ctx context.Context, c net.Conn) {
	conf, err := frontTLS(false)
	if err != nil {
		c.Close()
		return
	}
	link := newFrontLink(c)
	g := &frontGuest{h: h, link: link, tls: conf, tr: &quic.Transport{Conn: frontPackets{link}}, codes: map[uint64]chan bool{}}
	if a, ok := c.(interface{ atConsole() bool }); ok {
		g.atConsole = a.atConsole
	}
	stop := context.AfterFunc(ctx, link.close)
	defer stop()

	d := &h.desk
	d.mu.Lock()
	old := d.guest
	d.guest = g
	d.mu.Unlock()
	if old != nil {
		old.leave()
	}
	h.log.Info("front end attached")
	err = link.read(g.onCtl)
	d.mu.Lock()
	if d.guest == g {
		d.guest = nil
	}
	d.mu.Unlock()
	g.leave()
	h.log.Info("front end left", "reason", err)
}

// leave ends the front end's channel and, with it, the sessions it serves.
func (g *frontGuest) leave() {
	g.mu.Lock()
	g.offer, g.lent = frontOffer{}, 0
	g.mu.Unlock()
	g.link.close()
	g.tr.Close()
}

func (g *frontGuest) onCtl(m frontMsg) {
	switch {
	case m.Offer != nil:
		g.link.send(frontMsg{Lent: g.take(*m.Offer)})
	case m.Code != nil:
		g.mu.Lock()
		ch := g.codes[m.Code.N]
		g.mu.Unlock()
		if ch != nil {
			select {
			case ch <- m.Code.OK:
			default:
			}
		}
	}
}

// take records an offer and says whether its password is accepted now.
func (g *frontGuest) take(o frontOffer) *frontLent {
	h := g.h
	lent := &frontLent{ID: h.ID()}
	o.Password = auth.NormalizePassword(o.Password)
	o.Wait = int(min(max(time.Duration(o.Wait)*time.Second, 5*time.Second), frontWaitMax) / time.Second)
	switch {
	case o.Password == "":
		// Taken back.
	case o.Gen == 0:
		o.Password, lent.Reason = "", "the offer names no generation"
	case auth.CheckPassword(o.Password) != nil:
		o.Password, lent.Reason = "", "the password is too short or too long"
	default:
		lent.OK = true
		if _, alt := h.passwords(); alt != "" {
			// Kept all the same: it is accepted once the host's
			// second password goes.
			lent.OK, lent.Reason = false, "this host accepts two passwords of its own (a one-time password next to its fixed one)"
		}
	}
	d := &h.desk
	d.mu.Lock()
	g.mu.Lock()
	g.offer, g.lent = o, 0
	if o.Password != "" && d.guest == g {
		d.lent++
		g.lent = d.lent
	}
	g.mu.Unlock()
	d.mu.Unlock()
	return lent
}

// guestPassword is the auth.Server's Guest hook: the front end's password,
// while a front end is attached and its user is the one at the computer.
func (h *Host) guestPassword() *auth.GuestPassword {
	d := &h.desk
	d.mu.Lock()
	g := d.guest
	d.mu.Unlock()
	if g == nil || g.atConsole != nil && !g.atConsole() {
		return nil
	}
	g.mu.Lock()
	o, lent := g.offer, g.lent
	g.mu.Unlock()
	if o.Password == "" || lent == 0 {
		return nil
	}
	return &auth.GuestPassword{Password: o.Password, Gen: lent, TOTP: frontTOTP{g, o.TOTP}}
}

// frontTOTP is the front end's two-step check, as the host's login code
// sees it: the front end has the secret and checks the code.
type frontTOTP struct {
	g  *frontGuest
	on bool
}

func (t frontTOTP) Required() bool { return t.on }

func (t frontTOTP) Check(code string) bool {
	g := t.g
	if len(code) > 32 {
		return false
	}
	ch := make(chan bool, 1)
	g.mu.Lock()
	g.nextCode++
	n := g.nextCode
	g.codes[n] = ch
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.codes, n)
		g.mu.Unlock()
	}()
	if g.link.send(frontMsg{Code: &frontCode{N: n, Code: code}}) != nil {
		return false
	}
	tm := time.NewTimer(frontCodeWait)
	defer tm.Stop()
	select {
	case ok := <-ch:
		return ok
	case <-tm.C:
	case <-g.link.done:
	}
	return false
}

// handOver gives a client that proved the front end's password to the front
// end, and waits for its verdict. On a yes the caller welcomes the client
// and then runs the relay.
func (h *Host) handOver(ctx context.Context, q *quic.Conn, st *quic.Stream, remote netip.AddrPort, res *auth.Result, announce func() error) (*frontRelay, error) {
	fields := []string{"from", remote.String(), "identity", auth.Fingerprint(res.ClientKey), "device", res.ClientName}
	refuse := func(code auth.Code, why string) (*frontRelay, error) {
		h.log.Info("login with the front end's password refused", "from", remote, "reason", why)
		h.audit.add("front-login", append(fields, "result", "refused", "reason", why)...)
		return nil, &auth.Error{Code: code}
	}
	d := &h.desk
	d.mu.Lock()
	g := d.guest
	var o frontOffer
	if g != nil {
		g.mu.Lock()
		if g.lent == res.Guest {
			o = g.offer
		}
		g.mu.Unlock()
	}
	busy := d.logins >= maxFrontLogins || len(d.relays) >= maxFrontRelays
	if o.Password != "" && !busy {
		d.logins++
	}
	d.mu.Unlock()
	if o.Password == "" {
		// Replaced or taken back since the client proved it.
		return refuse(auth.CodeAuthFailed, "the password was replaced meanwhile")
	}
	if busy {
		return refuse(auth.CodeBusy, "too many clients of the front end")
	}
	defer func() {
		d.mu.Lock()
		d.logins--
		d.mu.Unlock()
	}()

	wait := time.Duration(o.Wait) * time.Second
	st.SetDeadline(time.Now().Add(wait + frontHelloWait + loginTimeout))
	// The client waits for a person now, whatever the front end's policy:
	// the host does not know it.
	if err := announce(); err != nil {
		return nil, err
	}
	wctx, cancel := context.WithTimeout(ctx, wait+frontHelloWait)
	defer cancel()
	// The client going away ends the wait, and so does the front end.
	defer context.AfterFunc(q.Context(), cancel)()
	inner, err := g.tr.Dial(wctx, frontAddr{}, g.tls, frontQUIC())
	if err != nil {
		return refuse(auth.CodeDenied, "the front end did not answer")
	}
	s, err := inner.OpenStreamSync(wctx)
	if err == nil {
		defer context.AfterFunc(wctx, func() { s.CancelRead(0) })()
		err = wire.WriteJSON(s, frontLogin{Key: res.ClientKey, Name: res.ClientName, From: remote.String(),
			Path: h.pathOf(remote, wsdgram.IsBridge(q.LocalAddr())), Gen: o.Gen, TOTP: res.TOTP})
	}
	var v frontVerdict
	if err == nil {
		err = wire.ReadJSONLimit(s, &v, 1024)
	}
	if err != nil || !v.OK {
		inner.CloseWithError(0, "")
		code, why := auth.CodeDenied, "refused by the front end"
		switch {
		case err != nil && q.Context().Err() != nil:
			why = "the client went away"
		case err != nil:
			why = "the front end did not answer"
		case v.Code == string(auth.CodeAuthFailed):
			code, why = auth.CodeAuthFailed, "the password was replaced meanwhile"
		case v.Code == string(auth.CodeBusy):
			code, why = auth.CodeBusy, "the front end is busy"
		}
		return refuse(code, why)
	}
	s.Close()
	r := &frontRelay{client: q, inner: inner, since: time.Now()}
	d.mu.Lock()
	if d.relays == nil {
		d.relays = map[*frontRelay]struct{}{}
	}
	d.relays[r] = struct{}{}
	d.mu.Unlock()
	h.log.Info("client handed to the front end", "from", remote, "identity", auth.Fingerprint(res.ClientKey))
	h.audit.add("front-login", append(fields, "result", "accepted")...)
	return r, nil
}

// dropRelay forgets a relay whose client never heard that it was in.
func (h *Host) dropRelay(r *frontRelay) {
	r.inner.CloseWithError(0, "")
	h.desk.mu.Lock()
	delete(h.desk.relays, r)
	h.desk.mu.Unlock()
}

// relay copies streams between a client and the front end that serves it
// until one of the two connections ends, and then ends the other with the
// same words.
func (h *Host) relay(ctx context.Context, r *frontRelay, remote netip.AddrPort) {
	defer func() {
		h.desk.mu.Lock()
		delete(h.desk.relays, r)
		h.desk.mu.Unlock()
		h.log.Info("front end's session closed", "from", remote, "duration", time.Since(r.since).Round(time.Second))
		h.audit.add("front-session-end", "from", remote.String(), "duration", time.Since(r.since).Round(time.Second).String())
	}()
	var wg sync.WaitGroup
	wg.Go(func() { relayStreams(r.client, r.inner, &wg) })
	wg.Go(func() { relayStreams(r.inner, r.client, &wg) })
	select {
	case <-r.client.Context().Done():
		code, reason := closeWords(r.client, "")
		r.inner.CloseWithError(code, reason)
	case <-r.inner.Context().Done():
		// Without words of its own, the front end is gone: its app was
		// closed, or stopped taking connections.
		code, reason := closeWords(r.inner, "host shutting down")
		r.client.CloseWithError(code, reason)
	case <-ctx.Done():
		r.client.CloseWithError(closeNormal, "host shutting down")
		r.inner.CloseWithError(closeNormal, "host shutting down")
	}
	wg.Wait()
}

// closeWords returns what the other end said when it closed q, or code 0
// and fallback when q ended any other way.
func closeWords(q *quic.Conn, fallback string) (quic.ApplicationErrorCode, string) {
	if e, ok := errors.AsType[*quic.ApplicationError](context.Cause(q.Context())); ok && e.Remote {
		return e.ErrorCode, e.ErrorMessage
	}
	return closeNormal, fallback
}

// relayStreams passes on the streams the peer of from opens.
func relayStreams(from, to *quic.Conn, wg *sync.WaitGroup) {
	for {
		s, err := from.AcceptStream(from.Context())
		if err != nil {
			return
		}
		// In the order they came: quic-go hands streams out in the order
		// of their numbers.
		d, err := to.OpenStreamSync(to.Context())
		if err != nil {
			s.CancelRead(1)
			s.CancelWrite(1)
			return
		}
		wg.Go(func() { relayHalf(d, s) })
		wg.Go(func() { relayHalf(s, d) })
	}
}

// relayHalf copies one direction of a stream, and passes on how it ends: a
// clean end as one, a reset or a refusal to read with its code.
func relayHalf(dst, src *quic.Stream) {
	// The reader beyond dst gave the stream up: the writer beyond src
	// learns it now, not at its next write. A handler that only waits to
	// hear that its client is gone would wait for good.
	defer context.AfterFunc(dst.Context(), func() {
		if e, ok := errors.AsType[*quic.StreamError](context.Cause(dst.Context())); ok && e.Remote {
			src.CancelRead(e.ErrorCode)
		}
	})()
	buf := make([]byte, 32<<10)
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				src.CancelRead(streamCode(werr))
				return
			}
		}
		if rerr == io.EOF {
			dst.Close()
			return
		}
		if rerr != nil {
			dst.CancelWrite(streamCode(rerr))
			return
		}
	}
}

func streamCode(err error) quic.StreamErrorCode {
	if e, ok := errors.AsType[*quic.StreamError](err); ok {
		return e.ErrorCode
	}
	return 1
}

// endRelays ends every session the front end serves.
func (h *Host) endRelays(reason string) int {
	h.desk.mu.Lock()
	var all []*frontRelay
	for r := range h.desk.relays {
		all = append(all, r)
	}
	h.desk.mu.Unlock()
	for _, r := range all {
		r.client.CloseWithError(closeNormal, reason)
	}
	return len(all)
}

// ---- The front end's side ----

// FrontState is how a front end (Config.FrontOf) stands with the host that
// serves the computer.
type FrontState struct {
	// Attached: the serving host accepts this host's temporary password
	// on its ID.
	Attached bool
	// ID is the serving host's ID, when it said one.
	ID string
	// Reason says why the password is not accepted, when the serving host
	// gave one. Empty while the serving host cannot be reached (it is not
	// running, or it is a version without a front channel).
	Reason string
}

// Front reports how this front end stands. The zero value for a host that
// is not one.
func (h *Host) Front() FrontState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.frontState
}

func (h *Host) setFront(s FrontState) {
	h.mu.Lock()
	changed := h.frontState != s
	h.frontState = s
	h.mu.Unlock()
	if changed {
		h.notify()
	}
}

// frontLoop keeps the front end attached to the serving host for as long as
// the host runs.
func (h *Host) frontLoop(ctx context.Context) {
	for {
		err := h.frontAttach(ctx)
		h.setFront(FrontState{})
		if ctx.Err() != nil {
			return
		}
		h.log.Debug("front end: not attached", "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(frontRetry):
		}
	}
}

// frontAttach attaches to the serving host and serves what it hands over
// until the channel ends.
func (h *Host) frontAttach(ctx context.Context) error {
	c, err := dialFront(h.cfg.FrontOf)
	if err != nil {
		return err
	}
	link := newFrontLink(c)
	defer link.close()
	defer context.AfterFunc(ctx, link.close)()
	conf, err := frontTLS(true)
	if err != nil {
		return err
	}
	tr := &quic.Transport{Conn: frontPackets{link}}
	defer tr.Close()
	ln, err := tr.Listen(conf, frontQUIC())
	if err != nil {
		return err
	}
	defer ln.Close()

	var wg sync.WaitGroup
	defer wg.Wait()
	readErr := make(chan error, 1)
	wg.Go(func() {
		readErr <- link.read(func(m frontMsg) {
			switch {
			case m.Lent != nil:
				h.setFront(FrontState{Attached: m.Lent.OK, ID: m.Lent.ID, Reason: m.Lent.Reason})
			case m.Code != nil:
				// The code is spent here if it is right: this host
				// has the secret.
				n, code := m.Code.N, m.Code.Code
				go func() {
					ok := h.auth.TOTP != nil && h.auth.TOTP.Check(code)
					link.send(frontMsg{Code: &frontCode{N: n, OK: ok}})
				}()
			}
		})
	})
	wg.Go(func() { h.frontOffers(link) })
	wg.Go(func() {
		for {
			q, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			wg.Go(func() { h.serveHandedOver(ctx, q) })
		}
	})
	select {
	case err = <-readErr:
	case <-ctx.Done():
		err = ctx.Err()
	}
	link.close()
	ln.Close()
	tr.Close()
	return err
}

// frontOffers keeps the serving host's copy of this host's password
// current: it offers the password when attached and again whenever it, or
// the two-step check, changes. It is the password a client would log in
// with here (the temporary one, or the one the owner set for this run).
func (h *Host) frontOffers(link *frontLink) {
	var last frontOffer
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		pw, gen := h.primaryPassword()
		o := frontOffer{Password: pw, TOTP: h.auth.TOTP != nil && h.auth.TOTP.Required(),
			Wait: int((askTimeout(h.cfg) + DefaultAskTimeout) / time.Second)}
		h.mu.Lock()
		if h.offered.gen == 0 || pw != last.Password || gen != h.offered.passGen {
			// Another password: another number, by which a client
			// handed over later is known to have proven this one.
			h.offered.gen++
			h.offered.passGen = gen
		}
		o.Gen = h.offered.gen
		h.mu.Unlock()
		if o != last {
			if link.send(frontMsg{Offer: &o}) != nil {
				return
			}
			last = o
		}
		select {
		case <-link.done:
			return
		case <-h.frontWake:
		case <-t.C: // the two-step check is a file: nothing says when it changes
		}
	}
}

// serveHandedOver serves one client the serving host hands over: the
// question to the person at the computer, the admission and the session, as
// for a client that logged in here.
func (h *Host) serveHandedOver(ctx context.Context, q *quic.Conn) {
	defer q.CloseWithError(closeNormal, "")
	hctx, cancel := context.WithTimeout(ctx, frontHelloWait)
	s, err := q.AcceptStream(hctx)
	cancel()
	if err != nil {
		return
	}
	s.SetReadDeadline(time.Now().Add(frontHelloWait))
	var m frontLogin
	if err := wire.ReadJSONLimit(s, &m, 4096); err != nil || len(m.Key) != ed25519.PublicKeySize {
		return
	}
	s.SetReadDeadline(time.Time{})
	remote, _ := netip.ParseAddrPort(m.From)
	res := &auth.Result{Kind: auth.KindPassword, ClientKey: ed25519.PublicKey(m.Key), ClientName: auth.CleanText(m.Name, 4*auth.MaxTokenName), TOTP: m.TOTP}
	refuse := func(err error) {
		code := auth.CodeDenied
		if e, ok := errors.AsType[*auth.Error](err); ok {
			code = e.Code
		}
		h.log.Warn("login rejected", "from", remote, "reason", code)
		h.audit.addRefused(sourceKey(remote), "login", "result", "refused", "reason", string(code), "from", remote.String(), "identity", auth.Fingerprint(res.ClientKey))
		wire.WriteJSON(s, frontVerdict{Code: string(code)})
		s.Close()
		// The serving host hangs up when it has read the verdict.
		select {
		case <-q.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}
	// The password the client proved is the one offered last, or it is
	// none any more. admit checks once more that it is still in force.
	h.mu.Lock()
	offered := h.offered
	h.mu.Unlock()
	if m.Gen == 0 || m.Gen != offered.gen {
		refuse(&auth.Error{Code: auth.CodeAuthFailed})
		return
	}
	res.PasswordGen = offered.passGen
	if !m.TOTP && h.auth.TOTP != nil && h.auth.TOTP.Required() {
		// The two-step check was switched on a moment ago, and the
		// serving host has not heard yet: it asked this client for no
		// code. The client's next try is asked.
		refuse(&auth.Error{Code: auth.CodeAuthFailed})
		return
	}
	var limit map[perm.Feature]bool
	if h.policy().needsApproval(res) {
		d, err := h.ask(ctx, q.Context().Done(), res, remote)
		if err != nil {
			refuse(err)
			return
		}
		if d.limited {
			limit = featureSet(d.features)
		}
	}
	sess, err := h.admit(peer.QUICStreamMux(q), cleanPath(m.Path), remote, res, limit)
	if err != nil {
		refuse(err)
		return
	}
	if err := wire.WriteJSON(s, frontVerdict{OK: true}); err != nil {
		h.dropSession(sess)
		return
	}
	s.Close()
	h.serveSession(sess, nil)
}

// cleanPath is the path the serving host named (Session.Path), if it is one
// of the names there are.
func cleanPath(p string) string {
	switch p {
	case "lan", "direct", "punched", "tailnet", "relayed", "relayed (websocket)":
		return p
	}
	return "relayed"
}
