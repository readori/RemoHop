package web

import (
	"context"
	"errors"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/signal"
)

// Persistent sessions (Config.Persistent, the phone apps).
//
// On a phone a connection to a host drops for reasons that have nothing to
// do with the user: iOS suspends the app (its sockets go with it), the
// phone moves from Wi-Fi to cellular, a lift has no signal for a minute.
// The user expects the session to be there when they look again, until
// they press Disconnect. So in persistent mode:
//
//   - nothing is closed for being idle;
//   - when a session's connection ends and the user did not end it, the
//     session stays in the page's list with state "reconnecting" and the
//     gateway logs in to the host again (Redialer), with backoff from one
//     second up to 30 seconds, and at once when the app says the network
//     or the app's state changed (ReconnectNow, CheckSessions);
//   - while the host asks its owner to approve the new login the state is
//     "waiting_approval";
//   - a failure that another attempt cannot fix (the credential is
//     refused, the owner denied, the host's key changed) ends the attempts:
//     state "failed" with the reason, until the user disconnects or
//     connects again. A lockout is not such a failure: it expires, and
//     the next attempt waits for the time the host named;
//   - when someone at the host ended the session on purpose (its
//     Disconnect, hostd.OwnerEnded), there is no attempt at all: state
//     "failed" with code host_disconnected;
//   - the page re-opens its tab when the state is "connected" again: the
//     terminal re-attaches to the same shell session (the host keeps a
//     detached terminal), the file list reloads, the desktop restarts.
//
// How to log in again is the Redialer's business; see RedialFunc and
// internal/mobile. The default re-runs Dial with the password typed for
// this session, held in memory only.

const (
	stateConnected = "connected"
	stateReconnect = "reconnecting"
	stateApproval  = "waiting_approval"
	stateFailed    = "failed"

	reconnectMin = time.Second
	reconnectMax = 30 * time.Second
)

// Redialer logs in to the host of a persistent session again. notify gets
// the dial's progress notices, as DialRequest.Notify does.
type Redialer func(ctx context.Context, notify func(string)) (*peer.Conn, error)

// RedialFunc is asked, right after a connect, how to log in to the host
// again later without the user: conn is the new session, req the request
// that made it (with the password the user typed, if any). It may use conn
// (for example to ask the host for a pairing token to keep in memory). A
// nil Redialer or an error leaves the session without reconnection.
type RedialFunc func(ctx context.Context, conn *peer.Conn, req DialRequest) (Redialer, error)

// redialer returns how to reconnect a session that was just established.
// The default logs in with the request that made the session, which may
// hold the password typed for it: that is kept in a keptLogin, in memory
// only, which the session forgets when it ends or its restart wait gives
// up (pooled.forgetLogin).
func (s *Server) redialer(ctx context.Context, conn *peer.Conn, req DialRequest, paired bool) (Redialer, *keptLogin) {
	if s.cfg.Redial != nil {
		r, err := s.cfg.Redial(ctx, conn, req)
		if err != nil {
			s.log.Warn("web: this session will not reconnect by itself", "err", err)
			return nil, nil
		}
		return r, nil
	}
	if paired {
		req.Password = "" // the pairing saved just now logs in from here on
	}
	k := &keptLogin{dial: s.cfg.Dial, req: req}
	return k.redial, k
}

// keptLogin is how a session logs in again: the request that made it,
// with the password typed for it if any. It never leaves memory: it is not
// logged, saved or shown to the page.
type keptLogin struct {
	dial      DialFunc
	mu        sync.Mutex
	req       DialRequest
	forgotten bool
}

var errLoginForgotten = errors.New("this session no longer logs in by itself (it ended)")

func (k *keptLogin) redial(ctx context.Context, notify func(string)) (*peer.Conn, error) {
	k.mu.Lock()
	r, gone := k.req, k.forgotten
	k.mu.Unlock()
	if gone {
		return nil, errLoginForgotten
	}
	r.Notify = notify
	return k.dial(ctx, r)
}

// usePairing makes the session log in with a pairing from now on, in
// place of its password (which goes).
func (k *keptLogin) usePairing(p *hostd.Pairing) {
	k.mu.Lock()
	if !k.forgotten {
		k.req.Pairing, k.req.Password = p, ""
	}
	k.mu.Unlock()
}

// forget drops the request, and the password with it.
func (k *keptLogin) forget() {
	k.mu.Lock()
	k.req, k.forgotten = DialRequest{}, true
	k.mu.Unlock()
}

// holdsPassword reports whether a password is still kept. For tests.
func (k *keptLogin) holdsPassword() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.req.Password != ""
}

// permanent reports whether a failed reconnection is not worth repeating:
// the host refused the credential or the owner said no, rather than the
// network being in the way. A host that asks for a two-step code
// (totp_required, totp_failed) is one too: a reconnection has nobody to
// type the code, and every try would cost a full login at the host. A
// lockout (host_locked_out) is not: it ends by itself, and a phone that
// shares its address with someone guessing passwords must not end up
// disconnected for good.
func permanent(err error, ae *apiError) bool {
	switch ae.Code {
	case "bad_password", "denied", "pairing_rejected", "key_rejected", "password_login_disabled",
		"host_key_changed", "password_required", "host_refused", "feature_off", "unknown_id",
		"signal_is_host", "signal_wrong_protocol", "totp_required", "totp_failed":
		return true
	}
	switch auth.CodeOf(err) {
	case auth.CodeWrongHost, auth.CodeBadVersion, auth.CodeTOTPRequired, auth.CodeTOTPFailed:
		return true // the same answer every time, until someone changes something
	}
	return errors.Is(err, dial.ErrNoCredential)
}

// retryWait is how long to wait before the next reconnection attempt: the
// backoff, or what the host (lockout) or the rendezvous server (rate
// limit) asked for if that is longer (both are bounded where they are
// parsed), plus up to a quarter more at random, so that the sessions of
// many phones that lost the same host or network do not all come back in
// the same instant.
func retryWait(backoff time.Duration, err error) time.Duration {
	wait := backoff
	if e, ok := errors.AsType[*auth.Error](err); ok && e.RetryAfter > wait {
		wait = e.RetryAfter
	}
	if e, ok := errors.AsType[*signal.Error](err); ok && e.RetryAfter > wait {
		wait = e.RetryAfter
	}
	return wait + rand.N(wait/4+1)
}

// keep watches a session until it ends for good, reconnecting it in
// persistent mode. release frees its slot at the very end.
func (s *Server) keep(ws *webSession, p *pooled, release func()) {
	defer func() {
		release()
		s.forget(p)
		p.close()
		s.saveOpen() // the user ended it (nothing while the gateway closes)
	}()
	for {
		conn := p.current()
		select {
		case <-conn.Done():
		case <-p.stopped:
			return
		case <-s.ctx.Done():
			return
		}
		select {
		case <-p.stopped:
			return
		default:
		}
		if s.ctx.Err() != nil {
			return
		}
		if !p.restarting().IsZero() {
			// The user had the host restart: wait for it to come back,
			// in persistent mode or not (restart.go).
			if !s.awaitRestart(p) {
				s.saveOpen()
				select {
				case <-p.stopped:
				case <-s.ctx.Done():
				}
				return
			}
			continue
		}
		if p.redial == nil {
			return
		}
		if reason, ok := peer.ClosedByPeer(conn); ok && hostd.OwnerEnded(reason) {
			// Someone at the host pressed Disconnect: logging straight back
			// in (with the remembered pairing or the saved password) would
			// undo it. The session stays listed, saying so, until the user
			// closes it or connects again.
			p.setState(stateFailed, &apiError{Code: "host_disconnected", Message: "the host ended the session: " + reason}, 0)
			s.log.Info("web: the host ended the session; not reconnecting", "target", p.key, "reason", reason)
			s.saveOpen()
			select {
			case <-p.stopped:
			case <-s.ctx.Done():
			}
			return
		}
		if !s.reconnect(p) {
			// Failed for good: listed as failed until the user acts.
			s.saveOpen()
			select {
			case <-p.stopped:
			case <-s.ctx.Done():
			}
			return
		}
	}
}

// reconnect establishes p's connection again; false when that cannot work
// or the session was ended meanwhile.
func (s *Server) reconnect(p *pooled) bool {
	p.setState(stateReconnect, nil, 0)
	s.log.Info("web: a host session dropped; reconnecting", "target", p.key)
	wait := reconnectMin
	for try := 1; ; try++ {
		ctx, cancel := context.WithTimeout(s.ctx, s.cfg.DialTimeout)
		go func() { // the user ending the session cancels the attempt
			select {
			case <-p.stopped:
				cancel()
			case <-ctx.Done():
			}
		}()
		conn, err := p.redial(ctx, func(msg string) {
			if strings.Contains(msg, "approval") {
				p.setState(stateApproval, nil, try)
			}
		})
		cancel()
		select {
		case <-p.stopped:
			if conn != nil {
				conn.Close()
			}
			return false
		default:
		}
		if s.ctx.Err() != nil {
			if conn != nil {
				conn.Close()
			}
			return false
		}
		if err == nil {
			p.install(conn)
			s.log.Info("web: host session re-established", "target", p.key, "attempts", try)
			return true
		}
		ae := classify(err)
		if permanent(err, ae) {
			p.setState(stateFailed, ae, try)
			s.log.Info("web: host session cannot be re-established", "target", p.key, "code", ae.Code)
			return false
		}
		p.setState(stateReconnect, ae, try)
		t := time.NewTimer(retryWait(wait, err))
		select {
		case <-t.C:
		case <-p.kick:
			t.Stop()
		case <-p.stopped:
			t.Stop()
			return false
		case <-s.ctx.Done():
			t.Stop()
			return false
		}
		wait = min(wait*2, reconnectMax)
	}
}

// install makes conn the session's connection after a reconnection: the
// page's handle stays, the state is connected, and the file client of the
// old connection goes.
func (p *pooled) install(conn *peer.Conn) {
	ci := describe(conn, p.key)
	p.cmu.Lock()
	old := p.info
	ci.Key, ci.Target = old.Key, old.Target // the page's handle stays
	ci.Paired = old.Paired
	ci.NewHost = false
	ci.Reconnects = old.Reconnects + 1
	p.conn, p.info = conn, ci
	p.cmu.Unlock()
	p.fsMu.Lock()
	if p.fsc != nil {
		p.fsc.Close()
		p.fsc = nil
	}
	p.fsMu.Unlock()
}

func (p *pooled) setState(state string, err *apiError, retries int) {
	p.cmu.Lock()
	p.info.State, p.info.Error, p.info.Retries = state, err, retries
	p.cmu.Unlock()
}

// forget removes p from whichever browser session holds it.
func (s *Server) forget(p *pooled) {
	s.mu.Lock()
	all := make([]*webSession, 0, len(s.sessions))
	for _, ws := range s.sessions {
		all = append(all, ws)
	}
	s.mu.Unlock()
	for _, ws := range all {
		ws.mu.Lock()
		if ws.conns[p.key] == p {
			delete(ws.conns, p.key)
		}
		ws.mu.Unlock()
	}
}

// takeOver moves the host sessions of every other browser session to ws
// and drops those sessions: in persistent mode there is one user, and a
// page that starts a new browser session (its storage is gone, or the
// gateway moved to a new address) is that user. s.mu must be held.
func (s *Server) takeOver(ws *webSession) {
	for id, old := range s.sessions {
		if old == ws {
			continue
		}
		old.mu.Lock()
		for k, p := range old.conns {
			if ws.conns[k] == nil {
				ws.conns[k] = p
			} else {
				defer p.close()
			}
		}
		old.conns = map[string]*pooled{}
		old.closed = true
		atts := old.attempts
		old.attempts = map[string]*attempt{}
		old.mu.Unlock()
		for _, a := range atts {
			a.cancel()
		}
		delete(s.sessions, id)
	}
}

// allPooled returns every pooled session of the gateway.
func (s *Server) allPooled() []*pooled {
	s.mu.Lock()
	sessions := make([]*webSession, 0, len(s.sessions))
	for _, ws := range s.sessions {
		sessions = append(sessions, ws)
	}
	s.mu.Unlock()
	var out []*pooled
	for _, ws := range sessions {
		ws.mu.Lock()
		for _, p := range ws.conns {
			out = append(out, p)
		}
		ws.mu.Unlock()
	}
	return out
}

// ReconnectNow makes every session that is waiting to reconnect try at
// once (the app is back in the foreground, or the network changed).
func (s *Server) ReconnectNow() {
	for _, p := range s.allPooled() {
		select {
		case p.kick <- struct{}{}:
		default:
		}
	}
}

// checkTimeout bounds CheckSessions' ping of each session.
const checkTimeout = 3 * time.Second

// CheckSessions pings every connected session and closes the ones that do
// not answer within three seconds, so that they reconnect now rather than
// when QUIC's idle timeout notices (up to 20 seconds later); then it does
// what ReconnectNow does. The apps call it when they return to the
// foreground and when the network changes. It returns when the checks are
// done.
func (s *Server) CheckSessions() {
	var wg sync.WaitGroup
	for _, p := range s.allPooled() {
		if p.redial == nil || p.state() != stateConnected {
			continue
		}
		conn := p.current()
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(s.ctx, checkTimeout)
			defer cancel()
			before := received(conn)
			if _, err := hostd.Ping(ctx, conn, hostd.PingOptions{Count: 1}); err != nil && s.ctx.Err() == nil && !dead(conn) {
				if _, refused := errors.AsType[*peer.RemoteError](err); refused {
					return // it answered, just not to this
				}
				if after := received(conn); before >= 0 && after > before+20 {
					// Packets kept arriving while the ping waited (more
					// than a dying connection's retransmissions: a
					// desktop stream, a big download): the connection
					// works and the host is merely slow to open a
					// stream. Closing it would cost a reconnect and the
					// picture for nothing.
					s.log.Info("web: a host session is slow to answer but still receiving; keeping it", "target", p.key)
					return
				}
				s.log.Info("web: a host session does not answer; reconnecting", "target", p.key)
				conn.CloseWithReason("no answer to a liveness check")
			}
		}()
	}
	wg.Wait()
	s.ReconnectNow()
}

// received is how many packets the connection has received, or -1 when
// that is not known (not a QUIC connection).
func received(c *peer.Conn) int64 {
	q := peer.QUICConn(c)
	if q == nil {
		return -1
	}
	return int64(q.ConnectionStats().PacketsReceived)
}

// DropSessionsForTest closes the connection of every host session as a
// network outage would (the sessions themselves stay and, in persistent
// mode, reconnect). For tests of the reconnection.
func (s *Server) DropSessionsForTest() {
	for _, p := range s.allPooled() {
		if c := p.current(); c != nil {
			c.CloseWithReason("connection dropped by a test")
		}
	}
}

// Sessions lists every host session of the gateway (all browser sessions),
// as the page sees them.
func (s *Server) Sessions() []connInfo {
	out := []connInfo{}
	for _, p := range s.allPooled() {
		if p.listed() {
			out = append(out, p.snapshot())
		}
	}
	return out
}

// DisconnectTarget ends the host sessions to target (a canonical target:
// 9-digit ID or host:port), as when the user forgets that host.
func (s *Server) DisconnectTarget(target string) {
	s.disconnectWhere(func(p *pooled) bool { return p.snapshot().Target == target })
}

// DisconnectAll ends every host session, as the user's Disconnect does
// (the Android app's notification offers it).
func (s *Server) DisconnectAll() { s.disconnectWhere(func(*pooled) bool { return true }) }

func (s *Server) disconnectWhere(match func(*pooled) bool) {
	s.mu.Lock()
	sessions := make([]*webSession, 0, len(s.sessions))
	for _, ws := range s.sessions {
		sessions = append(sessions, ws)
	}
	s.mu.Unlock()
	for _, ws := range sessions {
		ws.mu.Lock()
		var keys []string
		for k, p := range ws.conns {
			if match(p) {
				keys = append(keys, k)
			}
		}
		ws.mu.Unlock()
		for _, k := range keys {
			ws.disconnect(k)
		}
	}
}
