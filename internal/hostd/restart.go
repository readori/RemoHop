package hostd

import (
	"context"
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
	RestartFailed       = "failed"        // anything else
)

// RestartError is a refused or failed restart: Code is one of the Restart*
// codes, Message the host's own words (English, cleaned).
type RestartError struct {
	Code    string
	Message string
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
	// before trying: nil, or a *RestartError (not_permitted, unsupported).
	Check() error
	// Unattended reports whether the host starts again with the computer,
	// without anyone logging in: it runs as a system service.
	Unattended() bool
	// Restart asks the system to restart the computer now.
	Restart() error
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
	Unattended bool   `json:"unattended"`
	Code       string `json:"code,omitempty"`
	Error      string `json:"error,omitempty"`
}

type restartRequest struct {
	Op string `json:"op"` // query | restart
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

// info answers a query.
func (rs *restarts) info() RestartInfo {
	in := RestartInfo{Supported: true, Unattended: rs.r.Unattended()}
	if err := rs.r.Check(); err != nil {
		in.Supported = false
		in.Code, in.Error = codeOf(err), err.Error()
		if e, ok := errors.AsType[*RestartError](err); ok {
			in.Error = e.Message
		}
	}
	return in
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
// done gets Restart's result; it is not called when ctx ends first.
func (rs *restarts) schedule(ctx context.Context, done func(error)) {
	go func() {
		defer rs.unreserve()
		t := time.NewTimer(rs.delay)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		done(rs.r.Restart())
	}()
}

// refusingRestarter is the default in test binaries.
type refusingRestarter struct{}

func (refusingRestarter) Unattended() bool { return false }

func (refusingRestarter) Check() error {
	return &RestartError{Code: RestartUnsupported, Message: "a test binary never restarts the computer (set Config.Restarter)"}
}

func (refusingRestarter) Restart() error { return refusingRestarter{}.Check() }

func serveRestart(_ context.Context, c *peer.Conn, s peer.Stream, raw json.RawMessage) error {
	sess := SessionOf(c)
	refuse := func(code, msg string) error {
		wire.WriteJSON(s, RestartInfo{Code: code, Error: msg})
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
		return wire.WriteJSON(s, rs.info())
	case "restart":
	default:
		return refuse(RestartFailed, "unknown request")
	}
	in := rs.info()
	if !in.Supported {
		sess.host.audit.add("restart-refused", sess.fields("code", in.Code)...)
		return wire.WriteJSON(s, in)
	}
	ctx, ok := rs.reserve()
	if !ok {
		return refuse(RestartBusy, "a restart is already under way")
	}
	at := time.Now().Add(rs.delay)
	who := sess.who()
	sess.host.audit.add("restart", sess.fields("delay", rs.delay.String())...)
	sess.host.log.Info("restart requested; restarting the computer shortly", "client", who,
		"identity", auth.Fingerprint(sess.Auth.ClientKey), "from", sess.Remote, "in", rs.delay)
	in.OK, in.DelayMS = true, int(rs.delay/time.Millisecond)
	// Answer first: the restart is scheduled only once the answer is on
	// its way, and not at all when it could not be sent.
	if err := wire.WriteJSON(s, in); err != nil {
		rs.unreserve()
		sess.host.log.Warn("restart: the answer could not be sent; not restarting", "err", err)
		return err
	}
	if rs.onNotice != nil {
		rs.onNotice(RestartNotice{Who: who, At: at})
	}
	h := sess.host
	fields := sess.fields()
	rs.schedule(ctx, func(err error) {
		if err != nil {
			h.log.Error("restart failed", "err", err)
			h.audit.add("restart-failed", append(fields, "code", codeOf(err), "error", err.Error())...)
			return
		}
		h.log.Info("restarting the computer")
	})
	return nil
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
	return restartCall(ctx, c, "query")
}

// Restart asks the host on c to restart its computer. On success the host
// restarts it DelayMS after answering. A refusal is a *RestartError.
func Restart(ctx context.Context, c *peer.Conn) (*RestartInfo, error) {
	in, err := restartCall(ctx, c, "restart")
	if err != nil {
		return in, err
	}
	if !in.OK {
		return in, &RestartError{Code: RestartFailed, Message: "the host did not confirm the restart"}
	}
	return in, nil
}

func restartCall(ctx context.Context, c *peer.Conn, op string) (*RestartInfo, error) {
	s, err := c.Open(ctx, ServiceRestart, restartRequest{Op: op})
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
	if in.Code != "" && !in.OK {
		switch in.Code {
		case RestartNoControl, RestartNotPermitted, RestartUnsupported, RestartBusy:
		default:
			in.Code = RestartFailed
		}
		if op == "restart" || in.Code == RestartNoControl {
			return &in, &RestartError{Code: in.Code, Message: in.Error}
		}
	}
	return &in, nil
}
