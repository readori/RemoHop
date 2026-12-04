package web

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/signal"
)

// DialRequest is what the gateway asks of its dial seam.
type DialRequest struct {
	// Target is an ID, alias or host:port as the user typed it.
	Target string
	// Password is the host's password, typed in the page. Empty means
	// "use the pairing saved on this gateway", if any.
	Password string
	// Notify receives progress notices ("waiting for approval ...").
	Notify func(string)
	// Pairing, if set, is a pairing held in memory to log in with (the
	// gateway makes one before a restart, restart.go).
	Pairing *hostd.Pairing
}

// DialFunc connects to a host. The default calls dial.Dial.
type DialFunc func(ctx context.Context, req DialRequest) (*peer.Conn, error)

// PairFunc asks the host on conn for a pairing token and saves it on the
// gateway. The default is the same flow as `remohop <ID> pair`.
type PairFunc func(ctx context.Context, conn *peer.Conn, name string) error

// PeerInfo is a saved peer as shown in the page (never its token).
type PeerInfo struct {
	Target   string `json:"target"`
	Alias    string `json:"alias,omitempty"`
	Paired   bool   `json:"paired"`
	KeyLogin bool   `json:"key_login,omitempty"`
	// SavedPassword: the user asked to remember the login and the host
	// does not pair, so its password is saved on this gateway.
	SavedPassword bool `json:"saved_password,omitempty"`
	// LastSeen is when this device last logged in to the host (or saw it
	// online), if it ever did.
	LastSeen *time.Time `json:"last_seen,omitempty"`
}

func (s *Server) defaultDial(ctx context.Context, req DialRequest) (*peer.Conn, error) {
	return dial.Dial(ctx, req.Target, dial.Options{
		Password: req.Password,
		Pairing:  req.Pairing,
		Notify:   req.Notify,
		Dir:      s.cfg.ConfigDir,
		// Never prompt: there is no terminal, the page is the prompt.
	})
}

func (s *Server) defaultPair(ctx context.Context, conn *peer.Conn, name string) error {
	info := dial.InfoOf(conn)
	if info == nil {
		return errors.New("this connection was not established by remohop and cannot be paired")
	}
	if name == "" {
		name, _ = os.Hostname()
		name = "web gateway " + name
	}
	p, err := hostd.Pair(ctx, conn, hostd.PairRequest{Name: name})
	if err != nil {
		return err
	}
	return dial.SavePairing(info, p, "", s.cfg.ConfigDir)
}

func (s *Server) defaultPeers() ([]PeerInfo, error) {
	st, err := dial.OpenStore(s.cfg.ConfigDir)
	if err != nil {
		return nil, err
	}
	ps, err := st.List()
	if err != nil {
		return nil, err
	}
	out := make([]PeerInfo, 0, len(ps))
	for _, p := range ps {
		out = append(out, PeerInfo{Target: p.Target, Alias: p.Alias, Paired: p.Paired(), KeyLogin: p.KeyLogin,
			SavedPassword: p.SavedPassword(), LastSeen: p.LastSeen})
	}
	return out, nil
}

// connInfo describes a live host session to the page.
type connInfo struct {
	Key         string `json:"key"`    // handle used by every other call
	Target      string `json:"target"` // the canonical target
	Path        string `json:"path"`   // lan, direct, punched, relayed (or unknown)
	Relayed     bool   `json:"relayed"`
	Auth        string `json:"auth,omitempty"`
	NewHost     bool   `json:"new_host,omitempty"`
	Fingerprint string `json:"host_fingerprint,omitempty"`
	Paired      bool   `json:"paired,omitempty"`
	Remote      string `json:"remote,omitempty"`
	// State is "connected", or in persistent mode (see keep.go)
	// "reconnecting", "waiting_approval" (the host asks its owner again)
	// or "failed" (it cannot be re-established; Error says why). The page
	// shows anything but connected as a passing state, and a failure as
	// the end of the session.
	State string    `json:"state,omitempty"`
	Error *apiError `json:"error,omitempty"`
	// Retries counts the attempts of the current reconnection, and
	// Reconnects the times the session was re-established: a page that
	// sees it change re-opens what it showed.
	Retries    int `json:"retries,omitempty"`
	Reconnects int `json:"reconnects,omitempty"`
	// RestartElapsed is the seconds since the user had the host restart,
	// while the state is "restarting" (or "waiting_approval" on the way
	// back): the page counts from it.
	RestartElapsed int `json:"restart_elapsed,omitempty"`
}

func describe(conn *peer.Conn, typed string) connInfo {
	ci := connInfo{Key: typed, Target: typed, Path: "unknown", State: stateConnected}
	if info := dial.InfoOf(conn); info != nil {
		if info.Target != "" {
			ci.Key, ci.Target = info.Target, info.Target
		}
		ci.Path = string(info.Path)
		ci.Relayed = info.Path == dial.PathRelayed
		ci.Auth = string(info.Auth)
		ci.NewHost = info.NewHost
		if len(info.HostKey) > 0 {
			ci.Fingerprint = auth.Fingerprint(info.HostKey)
		}
		ci.Remote = info.Remote.String()
	}
	return ci
}

// apiError is the JSON error of every API call.
type apiError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, e *apiError) {
	writeJSON(w, e.Status, map[string]any{"error": e})
}

// classify turns any error from a dial or a service call into a stable code
// and text for the page. Text that came from the host is passed through
// Sanitize but otherwise kept verbatim, so a host's refusal reads as the
// host wrote it.
func classify(err error) *apiError {
	if ae, ok := errors.AsType[*apiError](err); ok {
		return ae
	}
	msg := cli.Sanitize(err.Error())
	mk := func(status int, code string) *apiError { return &apiError{Status: status, Code: code, Message: msg} }
	if re, ok := errors.AsType[*peer.RemoteError](err); ok {
		e := mk(http.StatusForbidden, "host_refused")
		e.Message = cli.Sanitize(re.Message)
		if strings.Contains(re.Message, "switched off") {
			e.Code = "feature_off"
		}
		return e
	}
	switch auth.CodeOf(err) {
	case auth.CodeAuthFailed:
		return mk(http.StatusUnauthorized, "bad_password")
	case auth.CodeLockedOut:
		return mk(http.StatusTooManyRequests, "host_locked_out")
	case auth.CodeDenied:
		return mk(http.StatusForbidden, "denied")
	case auth.CodeBusy:
		return mk(http.StatusServiceUnavailable, "host_busy")
	case auth.CodeUnknownToken:
		return mk(http.StatusUnauthorized, "pairing_rejected")
	case auth.CodeUnknownKey:
		return mk(http.StatusUnauthorized, "key_rejected")
	case auth.CodeNoPassword:
		return mk(http.StatusForbidden, "password_login_disabled")
	case auth.CodeTOTPFailed:
		return mk(http.StatusUnauthorized, "totp_failed")
	case auth.CodeTOTPRequired:
		return mk(http.StatusUnauthorized, "totp_required")
	}
	switch signal.CodeOf(err) {
	case signal.CodeUnknownID:
		return mk(http.StatusNotFound, "unknown_id")
	case signal.CodeOffline:
		return mk(http.StatusBadGateway, "host_offline")
	case signal.CodeNoAnswer, signal.CodeDeclined:
		return mk(http.StatusBadGateway, "host_unreachable")
	case signal.CodeRateLimited:
		return mk(http.StatusTooManyRequests, "rendezvous_rate_limited")
	case signal.CodeIsHost: // the rendezvous setting names a host
		return mk(http.StatusBadGateway, "signal_is_host")
	case signal.CodeWrongProtocol:
		return mk(http.StatusBadGateway, "signal_wrong_protocol")
	}
	switch {
	case errors.Is(err, dial.ErrSavedPasswordRejected):
		return mk(http.StatusUnauthorized, "saved_password_rejected")
	case errors.Is(err, dial.ErrNoCredential):
		return mk(http.StatusUnauthorized, "password_required")
	case errors.Is(err, dial.ErrHostKeyChanged):
		return mk(http.StatusConflict, "host_key_changed")
	case errors.Is(err, nat.ErrNoPath):
		return mk(http.StatusBadGateway, "no_path")
	case errors.Is(err, context.DeadlineExceeded):
		return mk(http.StatusGatewayTimeout, "timeout")
	case errors.Is(err, context.Canceled):
		return mk(http.StatusBadGateway, "canceled")
	case errors.Is(err, syscall.EISDIR), errors.Is(err, syscall.ENOTDIR):
		return mk(http.StatusBadRequest, "not_a_file")
	case errors.Is(err, syscall.ENOTEMPTY):
		return mk(http.StatusConflict, "not_empty")
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return mk(http.StatusInsufficientStorage, "no_space")
	case errors.Is(err, fs.ErrNotExist):
		return mk(http.StatusNotFound, "not_found")
	case errors.Is(err, fs.ErrPermission):
		return mk(http.StatusForbidden, "permission_denied")
	case errors.Is(err, fs.ErrExist):
		return mk(http.StatusConflict, "exists")
	}
	return mk(http.StatusBadGateway, "remote_error")
}

// attempt is one dial in progress (or finished), polled by the page. Dials
// can take minutes when the host asks its owner for approval, so they are
// not tied to a request.
type attempt struct {
	id     string
	cancel context.CancelFunc
	target string // as normalized; see startConnect

	mu      sync.Mutex
	state   string // dialing, waiting_approval, totp_required, connected, failed, canceled
	notices []string
	// totp is the host's request for a two-step code while state is
	// totp_required; code receives the page's answer (connect/{id}/totp).
	totp *totpAsk
	code chan string
	// The dial's time budget (Config.DialTimeout) runs on timer, which
	// fires at deadline; it stands still while the page is asked for a
	// code (left is then what remains), since each wait for a code has
	// its own bound (totpWait).
	timer    *time.Timer
	deadline time.Time
	left     time.Duration
	err      *apiError
	conn     *connInfo
	pair     *pairOutcome
	done     time.Time
}

// pairOutcome is a pairing that did not work on a connection that did:
// Code is "pair_refused" when the host does not allow it (Reason says why:
// no_pairing, the host runs with --no-pairing, as quick support does; grant,
// the login came through a grant) and "pair_failed" otherwise. A refusal
// on a connect that asked to remember the login saves the typed password
// instead (OK, Code "password_saved"). The page
// says so in its own words; the session itself is fine, and the host stays
// one that needs its password.
type pairOutcome struct {
	OK      bool   `json:"ok"`
	Code    string `json:"code"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message"`
}

func pairFailure(err error) *pairOutcome {
	msg := cli.Sanitize(err.Error())
	p := &pairOutcome{Code: "pair_failed", Message: msg}
	switch {
	case strings.Contains(msg, "does not allow pairing"):
		p.Code, p.Reason = "pair_refused", "no_pairing"
	case strings.Contains(msg, "not allowed by grant"):
		p.Code, p.Reason = "pair_refused", "grant"
	case strings.Contains(msg, "not available on this connection"):
		p.Code, p.Reason = "pair_refused", "unavailable"
	}
	return p
}

// totpAsk is what the page is told while the dial waits for a two-step
// code: which code of the dial this is, and whether one was refused.
type totpAsk struct {
	N     int  `json:"n"`
	Retry bool `json:"retry,omitempty"`
}

// totpWait bounds how long a dial waits for the page to send a code; the
// host waits as long. A dial asks for up to three codes, so a connect can
// take DialTimeout for the network and the owner's approval, plus three
// such waits.
const totpWait = auth.DefaultTOTPWait

// pauseBudget stops the dial's time budget while the person types a code;
// resumeBudget lets it run on with what was left.
func (a *attempt) pauseBudget() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.timer != nil && a.left == 0 && a.timer.Stop() {
		a.left = max(time.Until(a.deadline), time.Millisecond)
	}
}

func (a *attempt) resumeBudget() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.timer != nil && a.left > 0 {
		a.deadline = time.Now().Add(a.left)
		a.timer.Reset(a.left)
		a.left = 0
	}
}

// askTOTP is the dial's two-step prompt (dial.WithTOTPPrompt): the attempt
// says totp_required until the page posts the code, the attempt is
// cancelled or totpWait passes.
func (a *attempt) askTOTP(ctx context.Context, req dial.TOTPRequest) (string, error) {
	a.mu.Lock()
	if !a.done.IsZero() {
		a.mu.Unlock()
		return "", nil
	}
	prev := a.state
	a.state, a.totp = "totp_required", &totpAsk{N: req.Attempt, Retry: req.Reason != ""}
	a.mu.Unlock()
	a.pauseBudget()
	defer a.resumeBudget()
	defer func() {
		a.mu.Lock()
		if a.state == "totp_required" {
			a.state = prev
		}
		a.totp = nil
		a.mu.Unlock()
	}()
	t := time.NewTimer(totpWait)
	defer t.Stop()
	select {
	case c := <-a.code:
		return c, nil
	case <-ctx.Done():
		return "", ctx.Err()
	case <-t.C:
		return "", nil
	}
}

// answerTOTP hands the page's code to a dial that waits for one.
func (a *attempt) answerTOTP(code string) bool {
	a.mu.Lock()
	waiting := a.state == "totp_required"
	a.mu.Unlock()
	if !waiting {
		return false
	}
	select {
	case a.code <- code:
		return true
	default:
		return false
	}
}

func (a *attempt) finished() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.done.IsZero()
}

func (a *attempt) doneAt() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.done
}

func (a *attempt) snapshot() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	m := map[string]any{"attempt": a.id, "state": a.state, "notices": append([]string(nil), a.notices...)}
	if a.err != nil {
		m["error"] = a.err
	}
	if a.conn != nil {
		m["conn"] = a.conn
	}
	if a.pair != nil {
		m["pair"] = a.pair
	}
	if a.totp != nil {
		m["totp"] = *a.totp
	}
	return m
}

func (a *attempt) notice(msg string) {
	msg = cli.Sanitize(msg)
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.notices) < 20 {
		a.notices = append(a.notices, msg)
	}
	if a.done.IsZero() && strings.Contains(msg, "approval") {
		a.state = "waiting_approval"
	}
}

func (a *attempt) finish(state string, err *apiError, ci *connInfo, now time.Time) {
	a.mu.Lock()
	a.state, a.err, a.conn, a.done = state, err, ci, now
	a.mu.Unlock()
}

type connectReq struct {
	Target   string `json:"target"`
	Password string `json:"password"`
	Pair     bool   `json:"pair"`
	PairName string `json:"pair_name"`
}

const maxAttempts = 4

// startConnect begins a dial for ws.
func (s *Server) startConnect(ws *webSession, req connectReq) (*attempt, *apiError) {
	target := cli.NormalizeTarget(strings.TrimSpace(req.Target))
	if target == "" || len(target) > 255 || strings.ContainsAny(target, "\x00\r\n") {
		return nil, &apiError{Status: http.StatusBadRequest, Code: "bad_target", Message: "enter a 9-digit ID, a saved name, or host:port"}
	}
	if s.cfg.NoSaved && req.Password == "" {
		return nil, &apiError{Status: http.StatusUnauthorized, Code: "password_required",
			Message: "this gateway does not use saved pairings: enter the host's password"}
	}
	if s.cfg.NoSaved && req.Pair {
		// A shared gateway must not collect durable credentials for
		// its users' hosts, nor leave a pairing on each host.
		return nil, &apiError{Status: http.StatusForbidden, Code: "pairing_disabled",
			Message: "this gateway does not pair (it was started with --no-saved)"}
	}
	release, aerr := s.reserve()
	if aerr != nil {
		return nil, aerr
	}
	// The dial is counted in s.wg, so that Close returns only once no dial
	// is running any more: one that finished after Close would otherwise
	// go on using what its caller has already torn down. Under s.mu, as in
	// adopt: Close cancels s.ctx before it takes s.mu.
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		release()
		return nil, &apiError{Status: http.StatusServiceUnavailable, Code: "closing", Message: "the gateway is stopping"}
	}
	s.wg.Add(1)
	s.mu.Unlock()
	ws.mu.Lock()
	// An attempt still running for the same host is superseded: it was
	// started by a page that is gone or gave up on it (the app's web view
	// was recreated while the host's owner was being asked), and left
	// running it would keep a second request on the owner's screen, from
	// the same device, that nobody waits for any more.
	running := 0
	var superseded []*attempt
	for _, a := range ws.attempts {
		if a.finished() {
			continue
		}
		if a.target == target {
			superseded = append(superseded, a)
			continue
		}
		running++
	}
	if ws.closed || running >= maxAttempts {
		ws.mu.Unlock()
		release()
		s.wg.Done()
		return nil, &apiError{Status: http.StatusTooManyRequests, Code: "busy", Message: "too many connections in progress"}
	}
	// The budget is a timer rather than a context deadline, so that it can
	// stand still while the page is asked for a code (pauseBudget).
	ctx, cancelCause := context.WithCancelCause(s.ctx)
	cancel := func() { cancelCause(context.Canceled) }
	a := &attempt{id: randToken(9), cancel: cancel, state: "dialing", target: target, code: make(chan string, 1),
		deadline: time.Now().Add(s.cfg.DialTimeout)}
	a.timer = time.AfterFunc(s.cfg.DialTimeout, func() { cancelCause(context.DeadlineExceeded) })
	ws.attempts[a.id] = a
	ws.mu.Unlock()
	for _, old := range superseded {
		s.log.Info("web: a new connect to the same host replaces one still in progress", "target", target)
		old.cancel()
	}

	password := req.Password
	req.Password = ""
	go func() {
		defer s.wg.Done()
		defer cancel()
		defer a.timer.Stop()
		// A host that asks for a two-step code gets it from the page. Only
		// this dial asks: a reconnection later has nobody to ask.
		dctx := dial.WithTOTPPrompt(ctx, a.askTOTP)
		conn, err := s.cfg.Dial(dctx, DialRequest{Target: target, Password: password, Notify: a.notice})
		// typed is kept until the pairing step: a host that refuses to
		// pair gets its password saved instead, when the user asked to
		// remember the login.
		typed := password
		defer func() { typed = "" }()
		if err != nil {
			release()
			switch context.Cause(ctx) {
			case context.Canceled:
				a.finish("canceled", &apiError{Status: 499, Code: "canceled", Message: "canceled"}, nil, s.now())
				return
			case context.DeadlineExceeded:
				// The dial saw a cancelled context; say it ran out of time.
				err = context.DeadlineExceeded
			}
			a.finish("failed", classify(err), nil, s.now())
			return
		}
		ci := describe(conn, target)
		if req.Pair {
			pctx, pcancel := context.WithTimeout(ctx, 30*time.Second)
			err := s.cfg.Pair(pctx, conn, req.PairName)
			pcancel()
			if err != nil {
				pf := pairFailure(err)
				if pf.Code == "pair_refused" && typed != "" && !s.cfg.NoSaved {
					if serr := s.cfg.SavePassword(ci.Target, typed); serr == nil {
						pf = &pairOutcome{OK: true, Code: "password_saved", Reason: pf.Reason,
							Message: "the host does not pair; its password is saved on this device"}
					} else {
						s.cfg.Logger.Warn("could not save the password", "target", ci.Target, "err", serr)
					}
				}
				if !pf.OK {
					// The session works; only the pairing failed. Say so.
					a.notice("pairing failed: " + err.Error())
				}
				a.mu.Lock()
				a.pair = pf
				a.mu.Unlock()
			} else {
				ci.Paired = true
				// The pairing logs in from now on: a password saved
				// before is not needed any more.
				_ = s.cfg.SavePassword(ci.Target, "")
			}
		}
		p := newPooled(ci.Key, conn, ci)
		// How to log in again: in persistent mode after any drop, in
		// every mode after the user had the host restart (restart.go).
		// The typed password, if it is still needed, stays in memory
		// with it for the session's life.
		p.relogin, p.kept = s.redialer(ctx, conn, DialRequest{Target: target, Password: password}, ci.Paired)
		if s.cfg.Persistent {
			p.redial = p.relogin
		}
		password = ""
		got, mine := s.adopt(ws, p, release)
		if !mine {
			conn.Close()
			release()
			if got == nil {
				a.finish("canceled", &apiError{Status: 499, Code: "canceled", Message: "the browser session ended"}, nil, s.now())
				return
			}
			ci = got.snapshot()
		}
		a.finish("connected", nil, &ci, s.now())
	}()
	return a, nil
}
