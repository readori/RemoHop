package hostd

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/wire"
)

// ServiceRestart restarts the host's computer (docs/design/restart-reconnect.md).
// It is in the input feature: only a session that may control the host may
// ask.
const ServiceRestart = "restart"

// DefaultRestartDelay is how long after its answer the host restarts the
// computer, so that the answer reaches the controller first.
const DefaultRestartDelay = 5 * time.Second

// RestartPairingLife is how long a restart pairing (PairForRestart) is
// valid: the controller's 10-minute wait for the computer to come back,
// plus the delay before the restart and a margin for clocks.
const RestartPairingLife = 11 * time.Minute

func init() {
	perm.Register(ServiceRestart, perm.Input)
	peer.Handle(ServiceRestart, serveRestart)
}

// Restart error codes, as the client reports them (RestartError.Code).
const (
	RestartNoControl    = "no_control"    // the session may not control the host
	RestartNotPermitted = "not_permitted" // the host's account may not restart the computer
	RestartUnsupported  = "unsupported"   // not on this system, or an older host
	RestartBusy         = "busy"          // a restart is already scheduled
	RestartChanged      = "changed"       // the computer locked or unlocked since the controller confirmed
	RestartFailed       = "failed"        // anything else
)

// Hints name what an owner can do about not_permitted, so that the page can
// say it in its own words (RestartError.Hint).
const (
	HintPolkit     = "polkit"     // Linux: a polkit rule must allow this user to reboot
	HintAutomation = "automation" // macOS: allow RemoHop to control System Events
	HintPrivilege  = "privilege"  // Windows: the account lacks the shutdown privilege
)

// RestartError is a refused or failed restart: Code is one of the Restart*
// codes, Message the host's own words (English, cleaned), Hint one of the
// Hint* names or empty.
type RestartError struct {
	Code    string
	Message string
	Hint    string
}

func (e *RestartError) Error() string {
	if e.Message == "" {
		return "restart: " + e.Code
	}
	return "restart: " + e.Message
}

// Restarter restarts the computer a host runs on. The system's is used
// unless Config.Restarter sets another; tests always set a fake, so that
// no test can restart a machine.
type Restarter interface {
	// Check reports whether Restart can work here, as far as can be known
	// before trying, and how it would go: a *RestartError (not_permitted,
	// unsupported) when it cannot. ctx bounds what it asks the system.
	Check(ctx context.Context) (RestartPlan, error)
	// Unattended reports whether the host starts again with the computer,
	// without anyone logging in: it runs as a system service.
	Unattended() bool
	// Restart asks the system to restart the computer now, as plan (from
	// Check, confirmed by the controller) says. ctx bounds a program that
	// may wait for a person (a macOS permission prompt); the restart
	// itself is not cancelled with it.
	Restart(ctx context.Context, plan RestartPlan) error
}

// RestartPlan is how a restart would go, for the controller to confirm.
type RestartPlan struct {
	// Force: open applications are closed without saving (Windows, when
	// the session is locked: nobody can answer them, and Windows refuses
	// a gentle restart then).
	Force bool
}

// RestartOutcome is how the host's last restart went when it did not
// happen: the controller, logged in again to the same boot, learns why.
type RestartOutcome struct {
	ID    string `json:"id"`
	Code  string `json:"code"`
	Error string `json:"error,omitempty"`
	Hint  string `json:"hint,omitempty"`
}

// RestartNotice is what Config.OnRestart learns of a restart the host has
// accepted: who asked, and when the restart starts.
type RestartNotice struct {
	Who string
	At  time.Time
}

// RestartInfo is the host's answer to a restart request or query.
type RestartInfo struct {
	// OK: the restart is scheduled (restart requests only), DelayMS from
	// the answer.
	OK      bool `json:"ok,omitempty"`
	DelayMS int  `json:"delay_ms,omitempty"`
	// Supported: this host can restart its computer as it runs now; when
	// false, Code and Error say why.
	Supported bool `json:"supported"`
	// Unattended: the host comes back with the computer by itself (a
	// system service). False: someone must log in and start the app.
	Unattended bool `json:"unattended"`
	// Force: open applications will be closed without saving.
	Force bool `json:"force,omitempty"`
	// Relogin: this session's login still works after the restart (a
	// pairing, a key, a fixed password). False for the temporary or
	// one-time password, which the host replaces when it starts, and for a
	// restart pairing, which its login used up. Pairable: the host would
	// give this session a restart pairing now (PairForRestart), so that it
	// can log in again, once, after the restart.
	Relogin  bool `json:"relogin"`
	Pairable bool `json:"pairable,omitempty"`
	// Boot names the computer's current boot: it changes when the computer
	// has restarted (PingInfo.Boot). ID names this restart, as the host's
	// last restart outcome does (PingInfo.Restart).
	Boot  string `json:"boot,omitempty"`
	ID    string `json:"id,omitempty"`
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
	Hint  string `json:"hint,omitempty"`
}

type restartRequest struct {
	Op string `json:"op"` // query | restart | pair
	// Force: the controller agreed that open applications may be closed
	// without saving (it saw RestartInfo.Force).
	Force bool `json:"force,omitempty"`
}

// restarts is a Host's restart machinery: what restarts the computer, how
// long after the answer, and the one restart that may be pending. It is
// set when the Host is built (no package-level state), and the pending
// restart runs on the context Run was given, so it never outlives the
// host.
type restarts struct {
	r        Restarter
	delay    time.Duration
	onNotice func(RestartNotice)

	mu      sync.Mutex
	ctx     context.Context // Run's, while it runs
	cancel  context.CancelFunc
	pending bool
	last    *RestartOutcome // the last restart that did not happen
	wg      sync.WaitGroup
}

func newRestarts(cfg Config) *restarts {
	r := cfg.Restarter
	switch {
	case r != nil:
	case testing.Testing():
		// A test that forgot its fake must not restart the machine it
		// runs on.
		r = refusingRestarter{}
	default:
		r = systemRestarter()
	}
	d := cfg.RestartDelay
	if d <= 0 {
		d = DefaultRestartDelay
	}
	return &restarts{r: r, delay: d, onNotice: cfg.OnRestart}
}

// begin binds the pending restart to Run's context; end drops a restart
// still waiting for its delay and waits for its goroutine (at once unless
// Restart itself is running), however Run ends.
func (rs *restarts) begin(ctx context.Context) {
	rs.mu.Lock()
	rs.ctx, rs.cancel = context.WithCancel(ctx)
	rs.mu.Unlock()
}

func (rs *restarts) end() {
	rs.mu.Lock()
	if rs.cancel != nil {
		rs.cancel()
	}
	rs.mu.Unlock()
	rs.wg.Wait()
	rs.mu.Lock()
	rs.ctx, rs.cancel = nil, nil
	rs.mu.Unlock()
}

// info answers a query from session s.
func (rs *restarts) info(ctx context.Context, s *Session) RestartInfo {
	in := RestartInfo{Supported: true, Unattended: rs.r.Unattended(), Boot: s.host.bootID,
		Relogin: !s.restartPairing && (s.Auth.Kind != auth.KindPassword || s.Auth.PasswordGen == 0)}
	in.Pairable = s.restartPairable()
	plan, err := rs.r.Check(ctx)
	if err != nil {
		in.Supported = false
		in.Code, in.Error, in.Hint = codeOf(err), err.Error(), ""
		if e, ok := errors.AsType[*RestartError](err); ok {
			in.Error, in.Hint = e.Message, e.Hint
		}
		return in
	}
	in.Force = plan.Force
	return in
}

// outcome records a restart that did not happen, for PingInfo.
func (rs *restarts) outcome(id string, err error) {
	o := &RestartOutcome{ID: id, Code: codeOf(err), Error: err.Error()}
	if e, ok := errors.AsType[*RestartError](err); ok {
		o.Error, o.Hint = e.Message, e.Hint
	}
	rs.mu.Lock()
	rs.last = o
	rs.mu.Unlock()
}

// lastOutcome is the last restart that did not happen, if any.
func (rs *restarts) lastOutcome() *RestartOutcome {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.last == nil {
		return nil
	}
	o := *rs.last
	return &o
}

func codeOf(err error) string {
	if e, ok := errors.AsType[*RestartError](err); ok && e.Code != "" {
		return e.Code
	}
	return RestartFailed
}

// reserve marks a restart pending; false when one already is or the host
// is not running. A reservation is ended by schedule's goroutine or by
// unreserve. It is counted in wg under mu, before end can cancel ctx and
// wait, so end never misses it.
func (rs *restarts) reserve() (context.Context, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.pending || rs.ctx == nil || rs.ctx.Err() != nil {
		return nil, false
	}
	rs.pending = true
	rs.wg.Add(1)
	return rs.ctx, true
}

func (rs *restarts) unreserve() {
	rs.mu.Lock()
	rs.pending = false
	rs.mu.Unlock()
	rs.wg.Done()
}

// schedule restarts the computer after the delay, unless ctx ends first.
// done gets Restart's result; canceled is called instead when ctx ends
// first.
func (rs *restarts) schedule(ctx context.Context, plan RestartPlan, done func(error), canceled func()) {
	go func() {
		defer rs.unreserve()
		t := time.NewTimer(rs.delay)
		defer t.Stop()
		select {
		case <-ctx.Done():
			canceled()
			return
		case <-t.C:
		}
		done(rs.r.Restart(ctx, plan))
	}()
}

// refusingRestarter is the default in test binaries.
type refusingRestarter struct{}

func (refusingRestarter) Unattended() bool { return false }

var errTestBinary = &RestartError{Code: RestartUnsupported, Message: "a test binary never restarts the computer (set Config.Restarter)"}

func (refusingRestarter) Check(context.Context) (RestartPlan, error) {
	return RestartPlan{}, errTestBinary
}

func (refusingRestarter) Restart(context.Context, RestartPlan) error { return errTestBinary }

// newBootID names the computer's current boot for clients, without
// telling them when it was: a hash of the system's boot time (when this
// system says it) with the host's key. Elsewhere it names this run of the
// host process, which a restart of the computer replaces too.
func newBootID(hostKey []byte) string {
	h := sha256.New()
	h.Write([]byte("remohop boot\x00"))
	h.Write(hostKey)
	if b, ok := systemBoot(); ok {
		fmt.Fprintf(h, "boot %d", b.Unix()/bootGrain)
	} else {
		var nonce [16]byte
		rand.Read(nonce[:])
		fmt.Fprintf(h, "run %d %x", time.Now().UnixNano(), nonce)
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// bootGrain (seconds) absorbs the jitter of a boot time worked out from
// the uptime (Windows), so that two host processes of one boot agree.
const bootGrain = 30

// randomID names one restart.
func randomID() string {
	var b [9]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func serveRestart(sctx context.Context, c *peer.Conn, s peer.Stream, raw json.RawMessage) error {
	sess := SessionOf(c)
	refuse := func(code, msg string) error {
		wire.WriteJSON(s, RestartInfo{Code: code, Error: msg, Relogin: true})
		return errors.New(msg)
	}
	var req restartRequest
	if err := peer.DecodeReq(raw, &req); err != nil {
		return refuse(RestartFailed, "malformed request")
	}
	if sess == nil {
		return refuse(RestartUnsupported, "restart is not available on this connection")
	}
	// The stream was admitted for the input feature (authorize); ask again
	// as the desktop service does, so that the answer is the same as for
	// typing on this session now.
	if !Allowed(c, perm.Input) {
		return refuse(RestartNoControl, "this session may not control the host")
	}
	rs := sess.host.restarts
	switch req.Op {
	case "query":
		return wire.WriteJSON(s, rs.info(sctx, sess))
	case "pair":
		return serveRestartPairing(sess, s)
	case "restart":
	default:
		return refuse(RestartFailed, "unknown request")
	}
	in := rs.info(sctx, sess)
	if !in.Supported {
		sess.host.audit.add("restart-refused", sess.fields("code", in.Code)...)
		return wire.WriteJSON(s, in)
	}
	if in.Force && !req.Force {
		// The computer locked since the controller confirmed a gentle
		// restart: closing its applications needs their say.
		sess.host.audit.add("restart-refused", sess.fields("code", RestartChanged)...)
		return refuse(RestartChanged, "the computer is locked now, so a restart would close its applications without saving; ask again")
	}
	ctx, ok := rs.reserve()
	if !ok {
		return refuse(RestartBusy, "a restart is already under way")
	}
	h := sess.host
	at := time.Now().Add(rs.delay)
	who := sess.who()
	in.ID = randomID()
	fields := sess.fields("restart", in.ID)
	h.audit.add("restart", append(fields, "delay", rs.delay.String(), "force", fmt.Sprint(in.Force))...)
	h.log.Info("restart requested; restarting the computer shortly", "client", who,
		"identity", auth.Fingerprint(sess.Auth.ClientKey), "from", sess.Remote, "in", rs.delay, "force", in.Force)
	in.OK, in.DelayMS = true, int(rs.delay/time.Millisecond)
	// Answer first: the restart is scheduled only once the answer is on
	// its way, and not at all when it could not be sent.
	if err := wire.WriteJSON(s, in); err != nil {
		rs.unreserve()
		h.log.Warn("restart: the answer could not be sent; not restarting", "err", err)
		h.audit.add("restart-canceled", append(fields, "reason", "the answer could not be sent")...)
		return err
	}
	if rs.onNotice != nil {
		rs.onNotice(RestartNotice{Who: who, At: at})
	}
	rs.schedule(ctx, RestartPlan{Force: in.Force}, func(err error) {
		if err != nil {
			h.log.Error("restart failed", "err", err)
			h.audit.add("restart-failed", append(fields, "code", codeOf(err), "error", err.Error())...)
			rs.outcome(in.ID, err)
			return
		}
		h.log.Info("restarting the computer")
	}, func() {
		h.log.Info("restart: the host stopped before the restart was due; not restarting")
		h.audit.add("restart-canceled", append(fields, "reason", "the host stopped")...)
	})
	return nil
}

// restartPairable reports whether the session may get a restart pairing:
// it logged in with the temporary or one-time password (anything else
// logs in again as it is), on a host that pairs, without a grant or an
// authorizer's scope or a limit its owner chose for it (none of which a
// pairing would carry), and not with a restart pairing itself (one return
// per restart asked for).
func (s *Session) restartPairable() bool {
	return s.Auth.Kind == auth.KindPassword && s.Auth.PasswordGen != 0 && !s.restartPairing &&
		!s.host.cfg.NoPairing && s.grant == "" && s.Auth.Scope == "" && !s.hasLimit()
}

// restartPairingReply is the answer to a "pair" request.
type restartPairingReply struct {
	Pairing
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
}

// serveRestartPairing gives the session a restart pairing: a token that
// logs this client's key in once, within RestartPairingLife, so that it
// comes back after the restart although the temporary password it used
// changes. It is not a paired device: not listed, not lasting, and a
// login with it cannot pair (servePair) or get another one.
func serveRestartPairing(sess *Session, s peer.Stream) error {
	if !sess.restartPairable() {
		const msg = "this session does not get a restart pairing (its login lasts, or the host does not pair it)"
		wire.WriteJSON(s, restartPairingReply{Code: RestartUnsupported, Error: msg})
		return errors.New(msg)
	}
	h := sess.host
	tok, err := h.tokens.MintRestart(sess.Auth.ClientKey, RestartPairingLife)
	if err != nil {
		h.log.Error("restart pairing failed", "err", err)
		wire.WriteJSON(s, restartPairingReply{Code: RestartFailed, Error: "the host could not store the restart pairing"})
		return err
	}
	h.audit.add("restart-pairing-created", sess.fields("expires", tok.Expires.Format(time.RFC3339))...)
	return wire.WriteJSON(s, restartPairingReply{Pairing: Pairing{TokenID: tok.ID, Token: tok.Secret}})
}

// PairForRestart asks the host on c for a restart pairing (see
// serveRestartPairing), to log in with once after the restart. The caller
// keeps it in memory only.
func PairForRestart(ctx context.Context, c *peer.Conn) (*Pairing, error) {
	s, err := c.Open(ctx, ServiceRestart, restartRequest{Op: "pair"})
	if err != nil {
		return nil, err
	}
	defer s.Close()
	stop := context.AfterFunc(ctx, s.Reset)
	defer stop()
	var rep restartPairingReply
	if err := wire.ReadJSONLimit(s, &rep, 1024); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("restart pairing: %w", err)
	}
	if rep.Code != "" {
		return nil, &RestartError{Code: cleanCode(rep.Code), Message: auth.CleanText(rep.Error, maxRemoteText)}
	}
	if !isHex(rep.TokenID) || len(rep.TokenID) > 64 || len(rep.Token) != auth.TokenSize {
		return nil, errors.New("restart pairing: host returned a malformed token")
	}
	return &rep.Pairing, nil
}

// who names the session's client for people: the name it gave itself, its
// pairing's name, or its key's fingerprint.
func (s *Session) who() string {
	if n := auth.CleanText(s.Auth.ClientName, auth.MaxTokenName); n != "" {
		return n
	}
	if n := auth.CleanText(s.Auth.TokenName, auth.MaxTokenName); n != "" {
		return n
	}
	return auth.Fingerprint(s.Auth.ClientKey)
}

// QueryRestart asks the host on c whether it can restart its computer, and
// whether it would come back by itself.
func QueryRestart(ctx context.Context, c *peer.Conn) (*RestartInfo, error) {
	return restartCall(ctx, c, restartRequest{Op: "query"})
}

// Restart asks the host on c to restart its computer. allowForce says the
// user agreed that open applications may be closed without saving (the
// query said Force); without it a host that would force refuses with
// RestartChanged. On success the host restarts DelayMS after answering. A
// refusal is a *RestartError.
func Restart(ctx context.Context, c *peer.Conn, allowForce bool) (*RestartInfo, error) {
	in, err := restartCall(ctx, c, restartRequest{Op: "restart", Force: allowForce})
	if err != nil {
		return in, err
	}
	if !in.OK {
		return in, &RestartError{Code: RestartFailed, Message: "the host did not confirm the restart"}
	}
	return in, nil
}

func restartCall(ctx context.Context, c *peer.Conn, req restartRequest) (*RestartInfo, error) {
	op := req.Op
	s, err := c.Open(ctx, ServiceRestart, req)
	if err != nil {
		if e, ok := errors.AsType[*peer.RemoteError](err); ok {
			if e.Message == peer.ErrUnknownService {
				return nil, &RestartError{Code: RestartUnsupported, Message: "this host cannot restart its computer (update RemoHop on it)"}
			}
			// The host's permission check: input is off for this session.
			return nil, &RestartError{Code: RestartNoControl, Message: auth.CleanText(e.Message, maxRemoteText)}
		}
		return nil, err
	}
	defer s.Close()
	stop := context.AfterFunc(ctx, s.Reset)
	defer stop()
	var in RestartInfo
	if err := wire.ReadJSONLimit(s, &in, 4096); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("restart: %w", err)
	}
	in.Error = auth.CleanText(in.Error, 300)
	in.Hint = cleanHint(in.Hint)
	if in.Code != "" && !in.OK {
		in.Code = cleanCode(in.Code)
		if op == "restart" || in.Code == RestartNoControl {
			return &in, &RestartError{Code: in.Code, Message: in.Error, Hint: in.Hint}
		}
	}
	return &in, nil
}

// cleanCode and cleanHint hold what the host sends to the known names.
func cleanCode(c string) string {
	switch c {
	case RestartNoControl, RestartNotPermitted, RestartUnsupported, RestartBusy, RestartChanged:
		return c
	}
	return RestartFailed
}

func cleanHint(h string) string {
	switch h {
	case HintPolkit, HintAutomation, HintPrivilege:
		return h
	}
	return ""
}
