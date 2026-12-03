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
)

// Restarting the host's computer (docs/design/restart-reconnect.md).
//
// POST /api/v1/restart {c} asks the host; on success the session's state
// becomes "restarting", the gateway closes the old connection (the host is
// about to go) and keep() waits for the host to come back: the first login
// 20 seconds after the request, then every 10 to 15 seconds, for at most 10
// minutes, then "failed" with code restart_timeout. It logs in with the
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
		return &apiError{Status: status, Code: "restart_" + e.Code, Message: cli.Sanitize(e.Message)}
	}
	return classify(err)
}

// restartView is what the page learns from a query or a restart.
type restartView struct {
	OK         bool   `json:"ok,omitempty"`
	Supported  bool   `json:"supported"`
	Unattended bool   `json:"unattended"`
	DelayMS    int    `json:"delay_ms,omitempty"`
	Code       string `json:"code,omitempty"`
	Message    string `json:"message,omitempty"`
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
	v := restartView{Supported: in.Supported, Unattended: in.Unattended}
	if !in.Supported {
		v.Code, v.Message = "restart_"+in.Code, cli.Sanitize(in.Error)
	}
	if p.relogin == nil {
		v.Supported, v.Code, v.Message = false, "restart_no_relogin", "this session cannot log in again by itself"
	}
	writeJSON(w, http.StatusOK, v)
}

// handleRestart asks the host to restart its computer and waits for it to
// come back.
func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request, ws *webSession) {
	var req struct {
		C string `json:"c"`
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
		writeErr(w, &apiError{Status: http.StatusConflict, Code: "restart_no_relogin",
			Message: "this session cannot log in again by itself, so it would not come back after a restart"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	conn := p.current()
	in, err := hostd.Restart(ctx, conn)
	if err != nil {
		writeErr(w, restartErr(err))
		return
	}
	p.beginRestart(time.Now())
	s.log.Info("web: the host is restarting its computer; waiting for it to come back", "target", p.key)
	// The host goes in a few seconds; waiting for QUIC to notice would
	// only delay the first attempt. keep() sees the state and waits.
	conn.CloseWithReason("the host is restarting")
	writeJSON(w, http.StatusOK, restartView{OK: true, Supported: true, Unattended: in.Unattended, DelayMS: in.DelayMS})
}

// beginRestart puts the session into the restarting state.
func (p *pooled) beginRestart(now time.Time) {
	p.cmu.Lock()
	defer p.cmu.Unlock()
	p.restartStart, p.restarted = now, true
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
	sched := s.restartTiming()
	deadline := start.Add(sched.limit)
	oldKey := p.snapshot().Fingerprint
	next := start.Add(sched.first)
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
			return fail(&apiError{Status: http.StatusGatewayTimeout, Code: "restart_timeout",
				Message: "the host did not come back within " + sched.limit.String() + " of the restart"}, try-1)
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
			p.install(conn)
			p.cmu.Lock()
			p.restartStart = time.Time{}
			p.cmu.Unlock()
			s.log.Info("web: the host is back from its restart", "target", p.key, "attempts", try,
				"after", time.Since(start).Round(time.Second))
			return true
		}
		ae := classify(err)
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
