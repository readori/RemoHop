package web

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
)

// Restarting the host's computer (docs/design/restart-reconnect.md).
//
// POST /api/v1/restart {c} asks the host; on success the session's state
// becomes "restarting", the gateway closes the old connection (the host is
// about to go) and keep() waits for the host to come back: the first login
// 20 seconds after the request, then every 10 to 15 seconds, for at most 10
// minutes, then "failed" with code restart_timeout (restart_timeout_attended
// for a host that runs in a user's session and was not heard from). It logs in with the
// session's relogin, the same way persistent mode reconnects, and that
// works outside persistent mode too, for this session only.

const stateRestarting = "restarting"

// restartTiming is the schedule of the logins after a restart. The zero
// value is the default; tests shorten it.
type restartTiming struct {
	first  time.Duration // the first attempt, after the request
	every  time.Duration // then every every..every+jitter
	jitter time.Duration
	limit  time.Duration // give up this long after the request
}

func (s *Server) restartTiming() restartTiming {
	t := s.cfg.restartTiming
	if t.first <= 0 {
		t.first = 20 * time.Second
	}
	if t.every <= 0 {
		t.every = 10 * time.Second
	}
	if t.jitter <= 0 {
		t.jitter = 5 * time.Second
	}
	if t.limit <= 0 {
		t.limit = 10 * time.Minute
	}
	return t
}

var errRestarting = &apiError{Status: http.StatusServiceUnavailable, Code: "restarting",
	Message: "the host's computer is restarting; the session comes back when it is up again"}

// restartErr turns a refused restart into the page's code: restart_ and
// the host's code (no_control, not_permitted, unsupported, busy, failed).
// The message is the host's, for the log and for English pages; the page
// shows its own words for the code.
func restartErr(err error) *apiError {
	if e, ok := errors.AsType[*hostd.RestartError](err); ok {
		status := http.StatusConflict
		if e.Code == hostd.RestartNoControl || e.Code == hostd.RestartNotPermitted {
			status = http.StatusForbidden
		}
		return &apiError{Status: status, Code: restartCode(e.Code, e.Hint), Message: cli.Sanitize(e.Message)}
	}
	return classify(err)
}

// restartCode is the page's code for a host's restart code and hint:
// restart_not_permitted_polkit, say, which the page explains in its own
// words, with what to do about it.
func restartCode(code, hint string) string {
	if hint != "" {
		return "restart_" + code + "_" + hint
	}
	return "restart_" + code
}

// restartView is what the page learns from a query or a restart.
// Relogin: the session logs in again by itself after the restart (with its
// pairing or key, a fixed password, or a pairing the gateway makes for
// it); false when the host's temporary password, which changes, is all it
// has. Force: open applications will be closed without saving.
type restartView struct {
	OK         bool   `json:"ok,omitempty"`
	Supported  bool   `json:"supported"`
	Unattended bool   `json:"unattended"`
	Relogin    bool   `json:"relogin"`
	Force      bool   `json:"force,omitempty"`
	DelayMS    int    `json:"delay_ms,omitempty"`
	Code       string `json:"code,omitempty"`
	Message    string `json:"message,omitempty"`
}

// willRelogin reports whether p logs in again after the restart the host
// described: its login lasts, or the gateway can pair it first (its own
// login; the apps' Redial pairs by itself whenever the host lets it).
func (p *pooled) willRelogin(in *hostd.RestartInfo) bool {
	return in.Relogin || in.Pairable
}

// handleRestartInfo answers the console's question before it asks the
// user to confirm: can this host restart, and will it come back by itself?
func (s *Server) handleRestartInfo(w http.ResponseWriter, r *http.Request, ws *webSession) {
	p, release, ok := s.conn(w, ws, r.URL.Query().Get("c"))
	if !ok {
		return
	}
	defer release()
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	in, err := hostd.QueryRestart(ctx, p.current())
	if err != nil {
		writeErr(w, restartErr(err))
		return
	}
	v := restartView{Supported: in.Supported, Unattended: in.Unattended, Force: in.Force, Relogin: p.willRelogin(in)}
	if !in.Supported {
		v.Code, v.Message = restartCode(in.Code, in.Hint), cli.Sanitize(in.Error)
	}
	if p.relogin == nil {
		v.Supported, v.Code, v.Message = false, "restart_cannot_relogin", "this session cannot log in again by itself"
	}
	writeJSON(w, http.StatusOK, v)
}

// handleRestart asks the host to restart its computer and waits for it to
// come back.
func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request, ws *webSession) {
	var req struct {
		C string `json:"c"`
		// Force: the user agreed that open applications may close
		// without saving (the dialog said so).
		Force bool `json:"force"`
	}
	if aerr := readJSON(w, r, &req, 4096); aerr != nil {
		writeErr(w, aerr)
		return
	}
	p, release, ok := s.conn(w, ws, req.C)
	if !ok {
		return
	}
	defer release()
	if p.relogin == nil {
		writeErr(w, &apiError{Status: http.StatusConflict, Code: "restart_cannot_relogin",
			Message: "this session cannot log in again by itself, so it would not come back after a restart"})
		return
	}
	// Not cancelled with the request: once the host has accepted, the
	// session must wait for it even if the browser went away meanwhile.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	defer cancel()
	conn := p.current()
	q, err := hostd.QueryRestart(ctx, conn)
	if err != nil {
		writeErr(w, restartErr(err))
		return
	}
	relogin := q.Relogin
	if !relogin && q.Pairable {
		// The temporary password the session logged in with is replaced
		// when the host starts: pair now, in memory only, and log in
		// with the pairing afterwards. The host does not ask its owner
		// for this: the session already may control it.
		relogin = p.pairForRestart(ctx, conn, s)
	}
	in, err := hostd.Restart(ctx, conn, req.Force)
	if err != nil {
		writeErr(w, restartErr(err))
		return
	}
	p.beginRestart(time.Now(), in, relogin)
	s.log.Info("web: the host is restarting its computer; waiting for it to come back", "target", p.key)
	// The host goes in a few seconds; waiting for QUIC to notice would
	// only delay the first attempt. keep() sees the state and waits.
	conn.CloseWithReason("the host is restarting")
	writeJSON(w, http.StatusOK, restartView{OK: true, Supported: true, Unattended: in.Unattended, Relogin: relogin,
		Force: in.Force, DelayMS: in.DelayMS})
}

// pairForRestart asks the host for a restart pairing (one login after the
// restart, not a paired device) and keeps it, in memory, as how the
// session logs in from now on; false when it could not.
func (p *pooled) pairForRestart(ctx context.Context, conn *peer.Conn, s *Server) bool {
	if p.kept == nil {
		return true // the apps' Redial paired already where the host allows it
	}
	pairing, err := hostd.PairForRestart(ctx, conn)
	if err != nil {
		s.log.Info("web: the host did not pair for the restart; its new password will be needed", "target", p.key, "err", err)
		return false
	}
	p.kept.usePairing(pairing)
	return true
}

// restartWait is what the session waits for after its restart: the boot
// the host was on, the restart's ID (in the host's outcome), and whether
// it can log in again by itself.
type restartWait struct {
	boot, id string
	relogin  bool
	// unattended: the host said it starts again with the computer (a
	// system service); otherwise it runs in a user's session and starts
	// only once someone signs in.
	unattended bool
}

// beginRestart puts the session into the restarting state.
func (p *pooled) beginRestart(now time.Time, in *hostd.RestartInfo, relogin bool) {
	p.cmu.Lock()
	defer p.cmu.Unlock()
	p.restartStart, p.restarted = now, true
	p.restartFor = restartWait{boot: in.Boot, id: in.ID, relogin: relogin, unattended: in.Unattended}
	p.info.State, p.info.Error, p.info.Retries = stateRestarting, nil, 0
}

// restarting reports when the restart the session waits for was asked;
// zero when it waits for none.
func (p *pooled) restarting() time.Time {
	p.cmu.Lock()
	defer p.cmu.Unlock()
	return p.restartStart
}

// awaitRestart logs in to the host again once it is back from a restart;
// false when it did not come back in time, could not be logged in to, or
// the session was ended meanwhile.
func (s *Server) awaitRestart(p *pooled) bool {
	start := p.restarting()
	p.cmu.Lock()
	want := p.restartFor
	p.cmu.Unlock()
	sched := s.restartTiming()
	deadline := start.Add(sched.limit)
	oldKey := p.snapshot().Fingerprint
	next := start.Add(sched.first)
	// answered: the host answered a login since the restart (on its old
	// boot: it has not restarted yet).
	answered := false
	fail := func(ae *apiError, try int) bool {
		// The session will not log in again by itself: its password, if
		// it kept one, goes now, not only when the user closes it.
		p.forgetLogin()
		p.cmu.Lock()
		p.restartStart = time.Time{}
		p.info.State, p.info.Error, p.info.Retries = stateFailed, ae, try
		p.cmu.Unlock()
		s.log.Info("web: the host did not come back from its restart", "target", p.key, "code", ae.Code)
		return false
	}
	for try := 1; ; try++ {
		if next.After(deadline) {
			next = deadline
		}
		t := time.NewTimer(time.Until(next))
	wait:
		for {
			select {
			case <-t.C:
				break wait
			case <-p.kick:
				// The app is back in the foreground: try now, but not
				// before the first attempt is due (the host may still be
				// going down).
				if time.Since(start) >= sched.first {
					t.Stop()
					break wait
				}
			case <-p.stopped:
				t.Stop()
				return false
			case <-s.ctx.Done():
				t.Stop()
				return false
			}
		}
		if !time.Now().Before(deadline) {
			return fail(restartTimeout(sched.limit, want, answered), try-1)
		}
		ctx, cancel := context.WithDeadline(s.ctx, deadline)
		if s.cfg.DialTimeout > 0 && time.Until(deadline) > s.cfg.DialTimeout {
			cancel()
			ctx, cancel = context.WithTimeout(s.ctx, s.cfg.DialTimeout)
		}
		go func() {
			select {
			case <-p.stopped:
				cancel()
			case <-ctx.Done():
			}
		}()
		conn, err := p.relogin(ctx, func(msg string) {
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
			// The dial path checks the host's key against the one it
			// knows; check it here too, for a session whose credential
			// does not pin it.
			if got := describe(conn, p.key).Fingerprint; oldKey != "" && got != oldKey {
				conn.Close()
				return fail(&apiError{Status: http.StatusConflict, Code: "host_key_changed",
					Message: "the host came back with a different identity (" + got + ", was " + oldKey + ")"}, try)
			}
			// Back means restarted: the same boot is the host before its
			// restart (still under way, held up, or failed).
			back, ae := s.restartedOn(conn, want)
			if ae != nil {
				conn.Close()
				return fail(ae, try)
			}
			if !back {
				answered = true
				conn.Close()
				p.setState(stateRestarting, &apiError{Code: "restart_pending", Message: "the host answered, but has not restarted yet"}, try)
				next = time.Now().Add(sched.every + rand.N(sched.jitter+1))
				continue
			}
			p.install(conn)
			p.cmu.Lock()
			p.restartStart = time.Time{}
			p.cmu.Unlock()
			s.log.Info("web: the host is back from its restart", "target", p.key, "attempts", try,
				"after", time.Since(start).Round(time.Second))
			return true
		}
		ae := classify(err)
		if !want.relogin && (ae.Code == "bad_password" || ae.Code == "password_required" || ae.Code == "saved_password_rejected") {
			// The host is back, with a new temporary password. A
			// password saved for it on this device ("remember this
			// computer" on a host that does not pair) was that old
			// one: drop it, so the host list says a password is needed.
			s.forgetSavedPassword(p.snapshot().Target)
			return fail(&apiError{Status: http.StatusUnauthorized, Code: "restart_no_relogin",
				Message: "the host is back, but it has a new password since it restarted; connect with the new one"}, try)
		}
		if permanent(err, ae) {
			return fail(ae, try)
		}
		p.setState(stateRestarting, ae, try)
		wait := sched.every + rand.N(sched.jitter+1)
		if w := retryWait(sched.every, err); w > sched.every+sched.jitter {
			wait = w // a lockout or a rate limit asks for longer
		}
		next = time.Now().Add(wait)
	}
}

// restartTimeout is the error of a restart the host did not come back
// from within limit. A host that runs in a user's session (not unattended)
// and never answered since starts again only once someone signs in on the
// computer: restart_timeout_attended says so, and that installed as a
// service it comes back by itself. A host that answered on its old boot
// did not restart at all, and an unattended one should have come back:
// restart_timeout.
func restartTimeout(limit time.Duration, want restartWait, answered bool) *apiError {
	if !want.unattended && !answered {
		return &apiError{Status: http.StatusGatewayTimeout, Code: "restart_timeout_attended",
			Message: "the host did not come back within " + limit.String() + " of the restart: it runs in a user's session, " +
				"so it starts again only once someone signs in on the computer; installed as a service (unattended access), it comes back by itself"}
	}
	return &apiError{Status: http.StatusGatewayTimeout, Code: "restart_timeout",
		Message: "the host did not come back within " + limit.String() + " of the restart"}
}

// restartedOn reports whether the host behind conn restarted since the
// restart want describes: its boot ID changed. On the same boot, the
// host's outcome for this restart, if it failed, ends the wait with its
// reason.
func (s *Server) restartedOn(conn *peer.Conn, want restartWait) (bool, *apiError) {
	if want.boot == "" {
		return true, nil // nothing to compare with
	}
	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	r, err := hostd.Ping(ctx, conn, hostd.PingOptions{Count: 1})
	if err != nil {
		return false, nil // asked again at the next attempt
	}
	if r.Info.Boot != want.boot {
		return true, nil
	}
	if o := r.Info.Restart; o != nil && want.id != "" && o.ID == want.id {
		return false, &apiError{Status: http.StatusConflict, Code: restartCode(o.Code, o.Hint),
			Message: "the computer did not restart: " + cli.Sanitize(o.Error)}
	}
	return false, nil
}

// forgetSavedPassword removes the password saved on this device for
// target, if there is one: the host has a new one since it restarted.
func (s *Server) forgetSavedPassword(target string) {
	if s.cfg.NoSaved || target == "" {
		return
	}
	if pw, err := s.cfg.Password(target); err != nil || pw == "" {
		return
	}
	if err := s.cfg.SavePassword(target, ""); err != nil {
		s.log.Warn("web: could not remove the saved password of a host that restarted", "target", target, "err", err)
		return
	}
	s.log.Info("web: removed the saved password of a host that has a new one since it restarted", "target", target)
}
