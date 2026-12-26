// Package dial is the controlling side of connection establishment: it
// turns a target (9-digit ID, saved alias or host:port) into an
// authenticated *peer.Conn.
//
// For an ID that means: open the shared UDP socket, ask the rendezvous
// server for an introduction, punch through the NATs, establish QUIC on the
// first path that works and run the login handshake. For an address the
// rendezvous and punching steps are skipped; the login is the same.
//
// The package also owns the client's saved peers (pinned host keys, pairing
// tokens, aliases) and the commands around them: pair, peers, ping, config.
package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/account"
	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/quic-go"
	"github.com/readori/RemoHop/internal/signal"
	"github.com/readori/RemoHop/internal/tailnet"
	"github.com/readori/RemoHop/internal/wsdgram"
)

// DefaultSignal and DefaultSignalPin name the rendezvous server (and
// optionally its public key) used when the user has configured none. They
// are empty in source and meant to be set by whoever builds a distribution
// with its own server:
//
//	go build -ldflags "-X github.com/readori/RemoHop/internal/dial.DefaultSignal=rendezvous.example.net:21116" ./cmd/remohop
//
// With nothing set and nothing configured, dialling an ID fails with
// instructions instead of contacting a host the user never chose.
//
// DefaultSignalWS adds the server's websocket bridge (`remohop signal
// --ws-listen`), for machines where only HTTPS gets out.
var (
	DefaultSignal    string
	DefaultSignalPin string
	DefaultSignalWS  string
)

func init() {
	// The host daemon resolves its rendezvous server through the same
	// defaults; it cannot import this package, so hand them over.
	if DefaultSignal != "" {
		signal.DefaultAddr, signal.DefaultPin, signal.DefaultWS = DefaultSignal, DefaultSignalPin, DefaultSignalWS
	}
	cli.Dialer = func(ctx context.Context, env *cli.Env) (*peer.Conn, error) {
		opts := OptionsFromEnv(env)
		if err := rendezvousFirst(env.Target, opts); err != nil {
			return nil, err
		}
		return Dial(ctx, env.Target, opts)
	}
}

// authTimeout bounds each step of the login handshake that waits on the
// host (the person's own waits, for a code or for approval, have theirs);
// a variable so that tests can shorten it.
var authTimeout = 15 * time.Second

const (
	signalTimeout = 10 * time.Second
	// maxPrompts is how many times an interactive user may mistype.
	maxPrompts = 3
	// approvalWait is how long a login waits once the host has said it is
	// asking its owner; the host gives up first, by default after 30 s.
	approvalWait = 3 * time.Minute
	// maxBusyRetries is how often a login the host had no room for is
	// tried again before giving up.
	maxBusyRetries = 3
	// maxLateRetries is how often a login that was lost on the way is
	// tried again: one whose credential the host accepted, but whose last
	// messages were lost (errLateConfirm), or one that never got as far
	// (errLoginLost).
	maxLateRetries = 2
)

// directTimeout bounds the QUIC handshake with a host dialled by address.
// A variable so tests need not wait it out.
var directTimeout = 10 * time.Second

// PromptRequest describes a password prompt.
type PromptRequest struct {
	// Target is the host as the user named it, formatted for display.
	Target string
	// Attempt counts prompts for this dial, starting at 1.
	Attempt int
	// Reason says why a prompt is needed again ("wrong password", ...);
	// empty on the first one.
	Reason string
}

// Options configures Dial. The zero value dials with saved credentials
// only, using the rendezvous server from the config file.
type Options struct {
	// Signal overrides the rendezvous server ("host[:port]").
	Signal string
	// Password is the host's password. When set it is the only credential
	// tried.
	Password string
	// Pairing is a pairing token held in memory and not saved (the phone
	// apps get one to log in again after a dropped connection). When set
	// it is tried before the saved credentials; a host that no longer
	// accepts it leaves the saved pairing alone.
	Pairing *hostd.Pairing
	// Prompt asks a human for the password when no other credential
	// works. Nil means never ask: the dial fails with an explanation
	// instead, which is what non-interactive callers want.
	Prompt func(ctx context.Context, req PromptRequest) (string, error)
	// TOTP asks a human for the code of the host's two-step check, when a
	// host asks for one after the password (docs/design/host-totp.md).
	// Nil means the prompt set with WithTOTPPrompt on the dial's context,
	// if any; with neither, such a host refuses the login
	// (auth.CodeTOTPRequired).
	TOTP func(ctx context.Context, req TOTPRequest) (string, error)
	// TOTPCode is a code given up front (--totp); it is sent only if the
	// host asks, and only once. Then TOTP is asked, if the code was wrong.
	TOTPCode string
	// Notify, if set, receives one-line notices about a dial in progress
	// that a person would want to see ("waiting for approval on the
	// host", "connected through a relay").
	Notify func(msg string)
	// Dir is the config directory holding the identity key and saved
	// peers; empty means the default.
	Dir string
	// Logger receives progress at debug level; nil means slog.Default().
	Logger *slog.Logger
	// NoRelay refuses a relayed connection even if the rendezvous server
	// offers one. The "relay" setting and REMOHOP_RELAY=0 do the same.
	NoRelay bool
	// NoUpgrade keeps a relayed session on the relay for its whole life
	// instead of moving it to a direct path once one works (upgrade.go).
	// REMOHOP_RELAY_UPGRADE=0 does the same.
	NoUpgrade bool
	// PunchTime overrides how long hole punching may take.
	PunchTime time.Duration
	// SignalWS overrides the rendezvous server's websocket bridge URL and
	// Transport the way it is reached (signal.TransportAuto, UDP or WS);
	// empty means the configuration (signal-ws, REMOHOP_TRANSPORT).
	SignalWS  string
	Transport string

	// PacketConn, if set, is used as the shared socket, and Locals
	// replaces interface enumeration. Tests on a virtual network use both.
	// Listen, if set, opens each socket a dial needs instead (a retried
	// punch needs a fresh one); PacketConn allows no retry.
	PacketConn net.PacketConn
	Listen     func() (net.PacketConn, error)
	Locals     func() []netip.Addr
}

// TOTPRequest describes a prompt for a two-step code.
type TOTPRequest struct {
	Target string // the host as the user named it
	// Attempt counts the codes asked for during this dial, from 1; Reason
	// says why the previous one did not work.
	Attempt int
	Reason  string
}

type totpPromptKey struct{}

// WithTOTPPrompt returns a context whose dials ask prompt for two-step
// codes, when their Options have no TOTP of their own. It lets a caller
// that does not build the Options itself (the web console, under the
// gateways of the phone apps) still answer a host that asks.
func WithTOTPPrompt(ctx context.Context, prompt func(ctx context.Context, req TOTPRequest) (string, error)) context.Context {
	return context.WithValue(ctx, totpPromptKey{}, prompt)
}

// TOTPPromptFrom returns the prompt WithTOTPPrompt put on ctx, or nil: for
// a dial seam that stands in for Dial (tests) and must answer the same way.
func TOTPPromptFrom(ctx context.Context) func(context.Context, TOTPRequest) (string, error) {
	return totpPromptOf(ctx)
}

func totpPromptOf(ctx context.Context) func(context.Context, TOTPRequest) (string, error) {
	p, _ := ctx.Value(totpPromptKey{}).(func(context.Context, TOTPRequest) (string, error))
	return p
}

// Path says how the session's packets travel.
type Path string

const (
	// PathLAN: straight to a private address the host listed for itself;
	// both machines are on the same network.
	PathLAN Path = "lan"
	// PathDirect: straight to an address given by the user, or to the
	// host's own public address, without a NAT mapping on the host side.
	PathDirect Path = "direct"
	// PathPunched: through NAT mappings opened by hole punching.
	PathPunched Path = "punched"
	// PathRelayed: no direct path exists; the rendezvous server passes
	// the (end-to-end encrypted) packets between the peers.
	PathRelayed Path = "relayed"
	// PathTailnet: to the host's address on a tailnet both machines are
	// on (Tailscale carries the packets; the session is still RemoHop's
	// own, end to end).
	PathTailnet Path = "tailnet"
)

// Transports, for Info.Transport.
const (
	TransportUDP       = "udp"
	TransportWebSocket = "websocket"
)

// Info describes an established session; see InfoOf.
type Info struct {
	// Target is the canonical target: the 9-digit ID or "host:port".
	Target string
	// Path is how the session reaches the host: directly in every case
	// but PathRelayed. A relayed session that moves to a direct path gets
	// a new Info (InfoOf returns it) with the new Path and Remote; an Info
	// itself never changes.
	Path Path
	// Transport is how this machine's packets travel: TransportUDP, or
	// TransportWebSocket through the rendezvous server's websocket bridge
	// (then Path is always PathRelayed).
	Transport string
	// Local and Remote are the UDP addresses of the session on this
	// machine and of the host as reached.
	Local, Remote netip.AddrPort
	// HostKey is the host's identity key.
	HostKey ed25519.PublicKey
	// Auth is the credential kind the session was authenticated with.
	Auth auth.Kind
	// NewHost is true when this was the first successful login to the
	// host and its key has just been pinned.
	NewHost bool
}

type infoKey struct{}

// InfoOf returns the establishment details of a session made by Dial, or
// nil for any other connection.
func InfoOf(c *peer.Conn) *Info {
	v, _ := c.Value(infoKey{})
	info, _ := v.(*Info)
	return info
}

// Reuse, if set, is asked for an existing session to the (canonical) target
// before a new one is established; returning false falls through to a
// normal dial. It is the seam for a local connection-sharing broker in the
// style of ssh's ControlMaster: the broker process keeps one session per
// host and hands short-lived commands a *peer.Conn that proxies streams to
// it over a local socket (peer.Mux exists for that), so they skip
// rendezvous, punching and login.
var Reuse func(ctx context.Context, target string) (*peer.Conn, bool)

// Dial establishes an authenticated session with target: a 9-digit ID
// (spaces and dashes allowed), an alias saved with `remohop <ID> pair --name` or
// `remohop peers alias`, or a direct "host:port".
//
// Credentials are tried in this order: opts.Password; the pairing token
// saved for the host; opts.Prompt. Closing the returned connection releases
// everything Dial opened.
//
// Errors wrap the layer that failed, so callers can classify them with
// signal.CodeOf (unknown ID, host offline), auth.CodeOf (wrong password,
// locked out), errors.Is(err, nat.ErrNoPath) (hole punching failed),
// errors.Is(err, ErrNoCredential) and errors.Is(err, ErrHostKeyChanged).
func Dial(ctx context.Context, target string, opts Options) (*peer.Conn, error) {
	d, err := newDialer(opts)
	if err != nil {
		return nil, err
	}
	t, err := d.resolve(target)
	if err != nil {
		return nil, err
	}
	if Reuse != nil {
		if c, ok := Reuse(ctx, t.canonical); ok {
			return c, nil
		}
	}
	conn, err := d.dial(ctx, t)
	d.hints.Wait() // what the dial learned is on disk before a short command exits
	return conn, err
}

// beforeHintWrite, when set (by tests), runs before each hint file is
// written.
var beforeHintWrite func()

// remember runs fn, which writes down something the dial has learned (that
// UDP is blocked here, that punching to this host fails: the hint files),
// beside the dial instead of in its way. A hint is written to disk with a
// sync, which on a busy disk can take seconds, and the places a dial
// learns these things are between the moment the connection to the host is
// up and the login's first message, which the host waits two seconds for
// and no longer: a slow disk there ended the login with "the host closed
// the connection". Dial waits for the writes before it returns.
func (d *dialer) remember(fn func()) {
	hook := beforeHintWrite
	d.hints.Go(func() {
		if hook != nil {
			hook()
		}
		fn()
	})
}

// explained is an error whose text is written for the user, wrapping the
// underlying error for errors.Is/As without repeating its wording.
type explained struct {
	msg string
	err error
}

func (e *explained) Error() string { return e.msg }
func (e *explained) Unwrap() error { return e.err }

func explain(err error, format string, args ...any) error {
	return &explained{msg: fmt.Sprintf(format, args...), err: err}
}

// testHookProven, if set, is called when the host's confirmation has
// checked out, before ours is sent: a test can lose it there.
var testHookProven func(st *quic.Stream)

// testHookLogin, if set, is called before a login's first message is
// sent: a test can hold it back there for as long as the host waits.
var testHookLogin func()

// errLoginLost is a login the host gave up waiting for before it had
// answered anything we got: our first message, or the host's answer to
// it, was lost on the way more often than the host's wait allows (a far
// path that loses packets; QUIC sends a lost packet again only after a
// few round trips, and then ever more slowly). The host was there to hang
// up, and nothing was decided about the credential.
type errLoginLost struct{ err error }

func (e *errLoginLost) Error() string {
	return "login was lost on the way: " + e.err.Error()
}

func (e *errLoginLost) Unwrap() error { return e.err }

// errLateConfirm is a login that failed after the host had proven that
// it knows our credential: the host missed our confirmation or gave up
// waiting for it. It does not unwrap to the host's refusal, so that it is
// never taken for a wrong credential.
type errLateConfirm struct{ err error }

func (e *errLateConfirm) Error() string {
	return "login did not complete after the host accepted the credential: " + e.err.Error()
}

// ErrBadTOTPCode is returned for a two-step code that is not 6 digits:
// given up front (Options.TOTPCode, --totp), or typed at the prompt until
// it gave up. Nothing was sent to the host for it.
var ErrBadTOTPCode = errors.New("a code from the authenticator app is 6 digits, like 123 456")

// ErrNoCredential is returned when Dial has no password, no saved pairing
// and no way to ask.
var ErrNoCredential = errors.New("no credential for this host")

// ErrSavedPasswordRejected comes with ErrNoCredential when the only
// credential was a saved password and the host rejected it (it has a new
// password); the saved one has been removed.
var ErrSavedPasswordRejected = errors.New("the saved password was rejected")

// ErrHostKeyChanged is returned when a host presents a different identity
// key than the one pinned at the first login.
var ErrHostKeyChanged = errors.New("host identity has changed")

type dialer struct {
	opts     Options
	log      *slog.Logger
	dir      string
	store    *Store
	identity *auth.Identity
	natType  nat.Type // first measurement on the dial's socket
	// punchRetried is set once a failed punch has been retried; there
	// is only one retry.
	punchRetried bool
	// usedPacketConn is set once Options.PacketConn has been turned into
	// a socket.
	usedPacketConn bool
	// onWS: the dial runs over the rendezvous server's websocket bridge,
	// on the socket made from wc.
	onWS bool
	wc   *wsdgram.Conn
	// warm is a bridge that is already connected (errUseWS), for the next
	// socket made on the bridge.
	warm *wsdgram.Conn
	// signalAddr and sopts are the rendezvous server, resolved once.
	signalAddr string
	sopts      signal.Options

	// connectStart is when the dial's first connect request went out, for
	// outcome reports (outcome.go); send sends them, and reports are those
	// still on their way.
	connectStart time.Time
	send         func(context.Context, *signal.Client, signal.Outcome) error

	// totpAsked counts the two-step codes asked for during this dial;
	// usedTOTPCode is set once Options.TOTPCode has been sent, and
	// totpReason says why the last code did not work.
	totpAsked    int
	usedTOTPCode bool
	totpReason   string

	// steps records when each step of the dial ended (timeline.go).
	steps *timeline

	// hints are the hint files being written (remember).
	hints     sync.WaitGroup
	reportsMu sync.Mutex
	reports   []chan struct{}
}

// errUseWS is what establish returns when the rendezvous server did not
// answer over UDP and its websocket bridge did: wc is that bridge,
// connected, for the dial to go on through.
type errUseWS struct {
	err error
	wc  *wsdgram.Conn
}

func (e *errUseWS) Error() string { return e.err.Error() }
func (e *errUseWS) Unwrap() error { return e.err }

// applyTransport puts the Options' transport overrides into sopts.
func (o Options) applyTransport(sopts *signal.Options) {
	if o.SignalWS != "" {
		sopts.WS = o.SignalWS
	}
	if o.Transport != "" {
		sopts.Transport = o.Transport
	}
}

// errRetryPunch is what establish returns when a punch failed in a way a
// second attempt is likely to fix; dial makes that attempt.
type errRetryPunch struct{ err error }

func (e *errRetryPunch) Error() string { return e.err.Error() }
func (e *errRetryPunch) Unwrap() error { return e.err }

// retryPunchTime bounds the second punch attempt. When priming works the
// punch succeeds within a second; the bound keeps the total time of a dial
// whose punch fails twice near what one long attempt used to take.
const retryPunchTime = 4 * time.Second

// beforePunch, when set (by tests), runs before each punch attempt
// (attempt counts from 1).
var beforePunch func(attempt int)

// newSocket opens the UDP socket a dial attempt runs on.
func (d *dialer) newSocket() (*nat.Socket, error) {
	var sock *nat.Socket
	var err error
	switch {
	case d.onWS:
		if d.wc, d.warm = d.warm, nil; d.wc == nil {
			d.wc, err = d.sopts.NewBridge(d.log)
		}
		if err == nil {
			if sock, err = nat.NewSocket(d.wc); err != nil {
				d.wc.Close()
			}
		}
		return sock, err
	case d.opts.Listen != nil:
		var pc net.PacketConn
		if pc, err = d.opts.Listen(); err == nil {
			sock, err = nat.NewSocket(pc)
		}
		if err == nil {
			sock.ListenSpare = d.opts.Listen // spares for hard-NAT punching (internal/nat, hard.go)
		}
	case d.opts.PacketConn != nil:
		if d.usedPacketConn {
			return nil, errors.New("dial: Options.PacketConn can serve one socket only")
		}
		d.usedPacketConn = true
		sock, err = nat.NewSocket(d.opts.PacketConn)
	default:
		sock, err = nat.Listen("")
	}
	if err != nil {
		return nil, err
	}
	if d.opts.Locals != nil {
		sock.Locals = d.opts.Locals
	}
	return sock, nil
}

// mayRetryPunch reports whether a punch that found no path is worth one
// more attempt: not already retried, a fresh socket can be had, and
// neither NAT is known to be symmetric. Punches between cone NATs fail
// only by losing a race (see "Who sends first" in internal/nat); with a
// symmetric NAT involved they fail every time.
func (d *dialer) mayRetryPunch(local, remote nat.Type) bool {
	return !d.punchRetried && (d.opts.Listen != nil || d.opts.PacketConn == nil) &&
		local != nat.TypeSymmetric && remote != nat.TypeSymmetric
}

func newDialer(opts Options) (*dialer, error) {
	if opts.TOTPCode != "" {
		code := auth.NormalizeTOTPCode(opts.TOTPCode)
		if code == "" {
			// Said now, not after a login that could only end in
			// "pass --totp CODE".
			return nil, fmt.Errorf("--totp: %w", ErrBadTOTPCode)
		}
		opts.TOTPCode = code
	}
	d := &dialer{opts: opts, log: opts.Logger, dir: opts.Dir, send: sendOutcome, steps: newTimeline()}
	if d.log == nil {
		d.log = slog.Default()
	}
	var err error
	if d.dir == "" {
		if d.dir, err = config.Dir(); err != nil {
			return nil, err
		}
	}
	if d.store, err = OpenStore(d.dir); err != nil {
		return nil, err
	}
	return d, nil
}

// target is a resolved dial target.
type target struct {
	canonical string // 9-digit ID or host:port
	id        string // set for rendezvous targets
	display   string // for messages
	saved     Peer   // zero if the host is not in the store
	// accountKey: the host is a device of this machine's account, its key
	// (in saved.HostKey) comes from the account's signed device list, and
	// a key login is worth trying in case its owner turned account-trust
	// on. pinFromAccount: that key is not in the store yet.
	accountKey     bool
	pinFromAccount bool
}

func (d *dialer) resolve(name string) (*target, error) {
	if name == "" {
		return nil, errors.New("no target given")
	}
	name = cli.NormalizeTarget(name)
	if !cli.IsID(name) {
		if p, ok, err := d.store.ByAlias(name); err != nil {
			return nil, err
		} else if ok {
			name = p.Target
		}
	}
	t := &target{canonical: name, display: name}
	if cli.IsID(name) {
		t.id = name
		t.display = signal.FormatID(name)
	} else if host, port, err := net.SplitHostPort(name); err != nil || host == "" || port == "" {
		return nil, fmt.Errorf("unknown target %q: expected a 9-digit ID, a saved alias (see `remohop peers`) or HOST:PORT", name)
	}
	var err error
	if t.saved, _, err = d.store.Get(t.canonical); err != nil {
		return nil, err
	}
	return t, nil
}

// credentials yields the credentials to try, in order, one per call.
type credentials struct {
	d        *dialer
	t        *target
	usedMem  bool
	lastMem  bool // the credential last returned is Options.Pairing
	usedPW   bool
	usedTok  bool
	usedKey  bool
	usedAcct bool
	usedSave bool
	lastSave bool // the credential last returned is the saved password
	prompts  int
	reason   string
}

// next returns the next credential to try, or an error when there is none
// left. prompted reports that it came from the user just now.
func (c *credentials) next(ctx context.Context) (cred auth.Credential, prompted bool, err error) {
	opts := &c.d.opts
	c.lastMem, c.lastSave = false, false
	if opts.Pairing != nil && !c.usedMem {
		c.usedMem, c.lastMem = true, true
		return auth.TokenCredential(opts.Pairing.TokenID, opts.Pairing.Token), false, nil
	}
	if opts.Password != "" {
		if c.usedPW {
			return cred, false, errors.New("no more credentials")
		}
		c.usedPW = true
		return auth.PasswordCredential(opts.Password), false, nil
	}
	if c.t.saved.Paired() && !c.usedTok {
		c.usedTok = true
		return auth.TokenCredential(c.t.saved.TokenID, c.t.saved.Token), false, nil
	}
	// The host's owner authorised this machine's key, and we hold the
	// host's key to check who answers: no secret needed.
	if c.t.saved.KeyLogin && c.t.saved.HostKey != "" && !c.usedKey {
		c.usedKey = true
		return auth.KeyCredential(), false, nil
	}
	// The host is a device of our account: it accepts our key if its
	// owner turned account-trust on. Its key is pinned from the account's
	// signed device list, so the key login cannot reach an impostor.
	if c.t.accountKey && c.t.saved.HostKey != "" && !c.usedAcct {
		c.usedAcct = true
		return auth.KeyCredential(), false, nil
	}
	// A password the user asked a gateway to remember (Peer.Password),
	// for the host whose key was pinned when it was saved.
	if c.t.saved.SavedPassword() && !c.usedSave {
		c.usedSave, c.lastSave = true, true
		return auth.PasswordCredential(c.t.saved.Password), false, nil
	}
	if opts.Prompt == nil {
		why := "no password given and no saved pairing"
		if c.usedSave {
			why = "the saved password no longer works (the host may have a new one) and no password was given"
		}
		if c.usedTok {
			why = "the saved pairing no longer works and no password was given"
		} else if c.usedKey {
			why = "the host does not accept this machine's key (any more) and no password was given"
		} else if c.usedAcct {
			why = "the host is a device of your account but does not accept the account's devices " +
				"(its owner has not run `remohop config account-trust on` there, or this device is no longer in the account) " +
				"and no password was given"
		}
		err := fmt.Errorf("%w (%s): %s; pass --password PW, set REMOHOP_PASSWORD, "+
			"or run `remohop %s pair` once from a terminal to stop needing one",
			ErrNoCredential, c.t.display, why, c.t.canonical)
		if c.usedSave {
			err = fmt.Errorf("%w: %w", ErrSavedPasswordRejected, err)
		}
		return cred, false, err
	}
	if c.prompts >= maxPrompts {
		return cred, false, errors.New("no more credentials")
	}
	c.prompts++
	pw, err := opts.Prompt(ctx, PromptRequest{Target: c.t.display, Attempt: c.prompts, Reason: c.reason})
	if err != nil {
		return cred, false, err
	}
	if auth.NormalizePassword(pw) == "" {
		return cred, false, errors.New("empty password")
	}
	return auth.PasswordCredential(pw), true, nil
}

// route is an established way to reach the host: redial opens another QUIC
// connection over it without going through rendezvous again.
type route struct {
	remote netip.AddrPort
	path   Path
	nonce  []byte // of the relay session, for releasing it
	// outcome is the path's kind for the outcome report (a signal.Path...
	// value), win what the punch found for a punched route.
	outcome string
	win     nat.Punched
}

func (d *dialer) dial(ctx context.Context, t *target) (_ *peer.Conn, err error) {
	if d.identity, err = auth.LoadIdentity(d.dir); err != nil {
		return nil, fmt.Errorf("identity: %w", err)
	}
	d.accountPin(ctx, t)
	creds := &credentials{d: d, t: t}
	// Ask for the password before touching the network when it is certain
	// to be needed: a half-open connection would time out on the host
	// while the user types.
	cred, prompted, err := creds.next(ctx)
	if err != nil {
		return nil, err
	}
	if t.id != "" {
		if d.signalAddr, d.sopts, err = signal.Resolve(d.opts.Signal); err != nil {
			return nil, err
		}
		d.opts.applyTransport(&d.sopts)
		d.sopts.HintDir = d.dir
		d.onWS = d.sopts.UseWS() && (!d.sopts.UseUDP() || d.signalAddr == "")
	}
	// UDP to the rendezvous server got no answer from this network moments
	// ago and the bridge did: straight to the bridge (signal.UDPBlocked).
	var locals []netip.Addr
	hintedWS := false
	if t.id != "" && !d.onWS && d.sopts.UseWS() {
		if d.opts.Locals != nil {
			locals = d.opts.Locals()
		} else {
			locals = nat.InterfaceAddrs()
		}
		if signal.UDPBlocked(d.dir, d.signalAddr, locals) {
			d.log.Debug("rendezvous server was not reachable over UDP from this network moments ago; going to its websocket bridge")
			d.onWS, hintedWS = true, true
		}
	}

	sock, err := d.newSocket()
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			// Once an outcome report on it is done (outcome.go).
			d.closeSocket(sock)
		}
	}()

	q, rt, err := d.establish(ctx, sock, t)
	if useWS, isWS := errors.AsType[*errUseWS](err); isWS {
		// UDP to the rendezvous server is blocked and its websocket
		// bridge answers: go through the bridge instead, which can only
		// end in a relayed session.
		d.log.Debug("rendezvous server not reachable over UDP; going through its websocket bridge", "bridge", useWS.wc.URL(), "err", useWS.err)
		d.closeSocket(sock)
		d.onWS, d.warm = true, useWS.wc
		if sock, err = d.newSocket(); err != nil {
			return nil, err
		}
		q, rt, err = d.establish(ctx, sock, t)
		if err != nil && ctx.Err() == nil {
			err = fmt.Errorf("%w (over UDP: %v)", err, useWS.err)
		}
		if err == nil || signal.CodeOf(err) != "" {
			// The bridge reached the server: remember that UDP did not.
			d.remember(func() { signal.SetUDPBlocked(d.dir, d.signalAddr, locals, true) })
		}
	} else if hintedWS && err != nil && ctx.Err() == nil && signal.CodeOf(err) == "" {
		// The bridge did not help this time; next time UDP is tried again.
		d.remember(func() { signal.SetUDPBlocked(d.dir, d.signalAddr, locals, false) })
	}
	if retry, isRetry := errors.AsType[*errRetryPunch](err); isRetry {
		// The punch lost a race it can win on a second try. The second
		// try runs on a fresh socket, so neither NAT holds state from the
		// first one for it, and on a fresh introduction, so the host
		// primes its NAT again.
		d.log.Debug("hole punching failed although both NATs look punchable; trying once more", "target", t.canonical, "err", retry.err)
		d.closeSocket(sock)
		if sock, err = d.newSocket(); err != nil {
			return nil, err
		}
		d.punchRetried = true
		q, rt, err = d.establish(ctx, sock, t)
	}
	if err != nil {
		return nil, err
	}
	d.steps.mark(stepQUIC)
	sock = d.onSpare(sock, rt)
	busy, lateRetries := 0, 0
	for {
		loginStart := time.Now()
		info, err := d.login(ctx, q, t, cred)
		if err == nil {
			info.Path, info.Remote = rt.path, rt.remote
			info.Transport = TransportUDP
			if d.onWS && t.id != "" {
				info.Transport = TransportWebSocket
			}
			if la, isUDP := q.LocalAddr().(*net.UDPAddr); isUDP {
				ap := la.AddrPort()
				info.Local = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
			}
			d.steps.mark(stepLogin)
			d.log.Debug("session established", "target", t.canonical, "path", info.Path, "remote", info.Remote, "auth", info.Auth,
				"login", time.Since(loginStart).Round(time.Millisecond).String())
			d.steps.log(d.log, t.canonical)
			// A relay session is released when the session ends, so the
			// relay frees it at once: synchronously on Close (before the
			// process may exit), and when the host ends it. Which relay
			// session that is, if any, can change while the session lasts
			// (upgrade.go, keeper.go): lp knows.
			lp := &livePath{relayed: rt.path == PathRelayed && rt.nonce != nil, relay: rt.remote, nonce: rt.nonce, relaySock: sock,
				sock: sock, dialled: rt.remote}
			release := lp.release
			conn := peer.NewConn(peer.QUICClientMux(q), peer.Options{Role: peer.RoleClient, RemoteID: t.canonical, OnClose: release})
			d.markSeen(t)
			conn.SetValue(infoKey{}, info)
			if t.id != "" && !d.onWS {
				// While the session is relayed, keep looking for a direct
				// path (upgrade.go): from the start if it began on the
				// relay, and again whenever the keeper has had to move it
				// there.
				var upgrading atomic.Bool
				upgrade := func() {
					if !upgrading.CompareAndSwap(false, true) {
						return
					}
					u := &upgrader{d: d, t: t, sock: lp.socket(), q: q, conn: conn, lp: lp, release: release, start: time.Now(), timing: currentTiming()}
					if testHookUpgrader != nil {
						testHookUpgrader(u)
					}
					if d.opts.NoUpgrade || !upgradesAllowed() {
						upgrading.Store(false)
						return
					}
					go func() {
						defer upgrading.Store(false)
						u.run()
					}()
				}
				if rt.path == PathRelayed {
					upgrade()
				}
				// And when the path dies under the session, repair it
				// (keeper.go).
				if !d.opts.NoUpgrade && keeperAllowed() {
					k := &keeper{d: d, t: t, q: q, conn: conn, lp: lp, upgrade: upgrade, timing: currentKeeperTiming()}
					go k.run()
				}
			}
			// The socket lives exactly as long as the session, and so do
			// the spares an upgrade moved it to. A relay session is
			// released first, so the relay frees it at once.
			context.AfterFunc(conn.Context(), func() {
				release()
				sock.Close()
				lp.closeOwned()
			})
			ok = true
			return conn, nil
		}
		q.CloseWithError(0, "")

		late, isLate := errors.AsType[*errLateConfirm](err)
		lost, isLost := errors.AsType[*errLoginLost](err)
		if isLate || isLost {
			// The login's messages were lost: its last ones, after the
			// host had accepted the credential, or all of them. Try it
			// again on a new connection rather than call the credential
			// wrong (and forget a saved password), or give up on a host
			// that is there.
			if lateRetries >= maxLateRetries {
				if isLost {
					return nil, explain(lost.err, "login to %s did not get through: the network lost it %d times running "+
						"(the host answers, but the path to it is losing packets); try again", t.display, 1+maxLateRetries)
				}
				return nil, explain(late.err, "login to %s did not complete: the network lost its last messages "+
					"(the password or pairing was accepted); try again", t.display)
			}
			lateRetries++
			if isLost {
				d.log.Debug("login lost on the way; logging in again", "target", t.canonical, "err", lost.err)
			} else {
				d.log.Debug("login confirmation lost; logging in again", "target", t.canonical, "err", late.err)
			}
			if q, err = d.redial(ctx, sock, t, &rt); err != nil {
				return nil, err
			}
			sock = d.onSpare(sock, rt)
			continue
		}

		// Decide whether another credential is worth a new connection.
		code := auth.CodeOf(err)
		switch {
		case cred.Kind == auth.KindPassword && creds.lastSave && code == auth.CodeAuthFailed:
			// The host has another password now (quick support and the
			// desktop app make a new one at every start): forget it, so
			// the user is asked rather than refused again and again.
			d.log.Debug("saved password rejected", "target", t.canonical)
			d.dropPassword(t)
			creds.reason = "the saved password is no longer accepted"
		case cred.Kind == auth.KindToken && creds.lastMem && (code == auth.CodeUnknownToken || code == auth.CodeAuthFailed):
			d.log.Debug("in-memory pairing rejected", "target", t.canonical, "code", code)
			creds.reason = "the pairing held for this session is no longer accepted"
		case cred.Kind == auth.KindToken && (code == auth.CodeUnknownToken || code == auth.CodeAuthFailed):
			d.log.Debug("saved pairing rejected", "target", t.canonical, "code", code)
			if code == auth.CodeUnknownToken && t.saved.HostKey != "" {
				// Revoked on the host: the token is dead weight. (A
				// failed confirmation is left alone; it may be an
				// interception attempt rather than a stale token.)
				// Only a host whose key is pinned is taken at its word.
				// A grant that was redeemed and not used yet has no
				// pinned key, and whoever answered at the host's
				// address could make this machine throw the grant away
				// by saying it did not know it (audit, 2026-12).
				d.dropToken(t)
			}
			creds.reason = "the saved pairing is no longer accepted"
		case cred.Kind == auth.KindKey && code == auth.CodeUnknownKey && creds.usedAcct:
			creds.reason = "the host is a device of your account but does not accept the account's devices " +
				"(account-trust is off there, or this device is no longer in the account)"
		case cred.Kind == auth.KindKey && code == auth.CodeUnknownKey:
			creds.reason = "the host does not accept this machine's key"
		case prompted && code == auth.CodeAuthFailed:
			creds.reason = "wrong password"
		case code == auth.CodeTOTPFailed && d.canAskTOTP(ctx):
			// The password was right: ask for a new code and log in
			// with the same password again.
			d.totpReason = "that code was wrong or already used; wait for the next one"
			if q, err = d.redial(ctx, sock, t, &rt); err != nil {
				return nil, err
			}
			sock = d.onSpare(sock, rt)
			continue
		case code == auth.CodeBusy && busy < maxBusyRetries:
			// The host had no room for this login just now (other
			// logins in progress, or it shed connections under load).
			// Nothing was tried; come back with the same credential.
			busy++
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(busy) * 300 * time.Millisecond):
			}
			if q, err = d.redial(ctx, sock, t, &rt); err != nil {
				return nil, err
			}
			sock = d.onSpare(sock, rt)
			continue
		default:
			return nil, d.loginError(t, cred, err)
		}
		next, nextPrompted, nerr := creds.next(ctx)
		if nerr != nil {
			if errors.Is(nerr, ErrNoCredential) || ctx.Err() != nil {
				return nil, nerr
			}
			return nil, d.loginError(t, cred, err)
		}
		cred, prompted = next, nextPrompted
		if q, err = d.redial(ctx, sock, t, &rt); err != nil {
			return nil, err
		}
		sock = d.onSpare(sock, rt)
	}
}

// onSpare returns the socket the session runs on from now on: sock, or
// the spare socket the punch found its path on (internal/nat, hard.go). A
// session that moves to a spare is done with the socket it began on once
// that socket's outcome report is (closeSocket).
func (d *dialer) onSpare(sock *nat.Socket, rt route) *nat.Socket {
	spare := rt.win.Socket
	if spare == nil || spare == sock {
		return sock
	}
	spare.Locals = sock.Locals
	d.log.Debug("the punch found its path on a spare socket; the session runs on it", "local", spare.LocalAddr(), "remote", rt.remote)
	d.closeSocket(sock)
	return spare
}

// accountPin looks the host up in this machine's account, when nothing
// else would log in to it without a password. A device of the account has
// its identity key in the account's signed device list: that key is
// pinned for the login (better than trusting it on first use), and a key
// login is tried first.
func (d *dialer) accountPin(ctx context.Context, t *target) {
	if t.id == "" || t.saved.Paired() || t.saved.KeyLogin || d.opts.Password != "" {
		return
	}
	key, ok := account.HostKey(ctx, account.Options{Dir: d.dir, Logger: d.log}, t.id, true)
	if !ok {
		return
	}
	enc := auth.EncodeKey(key)
	switch t.saved.HostKey {
	case "":
		t.saved.HostKey, t.pinFromAccount = enc, true
	case enc:
	default:
		// The key pinned at an earlier login wins; a mismatch is
		// reported by the login as a changed host key.
		return
	}
	t.accountKey = true
}

// markSeen records that the host was just found online, for hosts this
// machine already knows (a first login has just pinned it, or it was saved
// before); it never creates an entry by itself.
func (d *dialer) markSeen(t *target) {
	if t.saved.HostKey == "" {
		return
	}
	now := time.Now().UTC().Truncate(time.Second)
	d.store.Update(t.canonical, func(p *Peer) error {
		p.LastSeen = &now
		return nil
	})
}

func (d *dialer) notify(msg string) {
	if d.opts.Notify != nil {
		d.opts.Notify(msg)
	}
}

func (d *dialer) clientTLS() (*tls.Config, error) { return d.identity.ClientTLS(peer.ALPN, nil) }

// establish finds a path to the host and returns the first QUIC connection
// over it.
func (d *dialer) establish(ctx context.Context, sock *nat.Socket, t *target) (_ *quic.Conn, found route, err error) {
	tlsConf, err := d.clientTLS()
	if err != nil {
		return nil, route{}, err
	}
	if t.id == "" {
		dctx, cancel := context.WithTimeout(ctx, directTimeout)
		defer cancel()
		ua, err := nat.ResolveUDP(dctx, sock.LocalAddr(), t.canonical)
		if err != nil {
			if ctx.Err() != nil {
				return nil, route{}, ctx.Err()
			}
			return nil, route{}, fmt.Errorf("cannot resolve %s: %w", t.canonical, err)
		}
		q, err := sock.Transport().Dial(dctx, ua, tlsConf, peer.QUICConfig())
		if err != nil {
			if ctx.Err() != nil {
				return nil, route{}, ctx.Err()
			}
			_, hs := errors.AsType[*quic.HandshakeTimeoutError](err)
			_, idle := errors.AsType[*quic.IdleTimeoutError](err)
			if hs || idle || errors.Is(err, context.DeadlineExceeded) {
				// Silence: say what to check rather than QUIC's words for it.
				return nil, route{}, explain(err, "no remohop host answered at %s. Check the address and port, that RemoHop "+
					"is running there, and that its firewall lets that UDP port in", t.canonical)
			}
			return nil, route{}, fmt.Errorf("no remohop host answered at %s: %w", t.canonical, err)
		}
		ap := ua.AddrPort()
		return q, route{remote: netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), path: PathDirect}, nil
	}

	addr, sopts := d.signalAddr, d.sopts
	if !d.onWS {
		tailnet.Warm() // asked after the introduction; see there
	}
	sctx, cancel := context.WithTimeout(ctx, signalTimeout)
	defer cancel()
	var sc *signal.Client
	if d.onWS {
		sc, err = signal.DialBridge(sctx, sock, d.wc, sopts)
		addr = signal.Display(addr, sopts)
	} else {
		// Over UDP, unless UDP stays silent while the server's websocket
		// bridge answers (signal.DialOrBridge).
		var wc *wsdgram.Conn
		if sc, wc, err = signal.DialOrBridge(sctx, sock, addr, sopts, signalTimeout, nil, d.log); wc != nil {
			return nil, route{}, &errUseWS{err, wc}
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, route{}, ctx.Err()
		}
		return nil, route{}, err
	}
	d.steps.mark(stepRendezvous)
	// The server's part ends with the introduction (and the relay, if one
	// is needed); it is not kept around for the session, only, in the
	// background, for the report of how the attempt ended (outcome.go).
	var intro *signal.Introduction
	defer func() { d.finishSignal(ctx, sc, intro, found, err) }()
	// Our NAT type was measured while the rendezvous connection came up.
	// It goes to the host with the request, decides how long punching is
	// worth trying, and explains a failure. Only the first measurement on
	// a socket counts: once the socket has punched, a NAT may answer
	// differently.
	if d.natType == "" || d.natType == nat.TypeUnknown {
		d.natType = sc.NATType()
		if d.natType == nat.TypeUnknown && !sc.Bridged() {
			// Costs natGrace on every dial and the fast path between two
			// symmetric NATs; usually a firewall in front of the server.
			d.log.Debug("could not measure this network's NAT: the rendezvous server's NAT-probe port did not answer " +
				"(its operator must open UDP on the port after the main one too, 21117 by default)")
		}
	}
	natType := d.natType
	d.steps.mark(stepNAT)
	if d.connectStart.IsZero() {
		d.connectStart = time.Now()
	}
	// A new session may take the hard-NAT way (internal/nat, hard.go);
	// only here, not for the keeper's or the upgrade's introductions.
	sc.OfferHardNAT = true
	ours := sock.Candidates()
	asked := time.Now()
	intro, err = sc.Connect(sctx, t.id, ours, natType)
	introRTT := time.Since(asked)
	if err != nil {
		intro = nil
		if ctx.Err() != nil {
			return nil, route{}, ctx.Err()
		}
		switch signal.CodeOf(err) {
		case signal.CodeUnknownID:
			return nil, route{}, explain(err, "no host with ID %s is known to the rendezvous server %s. Check the ID with the person "+
				"at that computer (their RemoHop window shows it, or `remohop status` there), and that both computers use the same server", t.display, addr)
		case signal.CodeOffline:
			return nil, route{}, explain(err, "host %s is offline: it is not connected to the rendezvous server %s. Check that RemoHop "+
				"is running there (`remohop host`, the desktop app or Quick Support) and that the computer is awake and online; "+
				"`remohop devices` shows when this machine last saw it", t.display, addr)
		case signal.CodeNoAnswer:
			return nil, route{}, explain(err, "host %s is registered with the rendezvous server but did not answer. Try again in a moment; "+
				"if it keeps happening, restart RemoHop on that computer", t.display)
		case signal.CodeDeclined:
			return nil, route{}, fmt.Errorf("host %s declined the connection: %w", t.display, err)
		}
		return nil, route{}, fmt.Errorf("rendezvous with %s failed: %w", t.display, err)
	}
	d.steps.mark(stepIntroduction)
	d.log.Debug("introduced", "target", t.canonical, "host_candidates", intro.Peer.Candidates(), "host_nat", intro.Peer.NAT, "host_port_step", intro.Peer.Prediction.Step, "host_hard_nat", intro.Peer.HardNAT, "nat", natType, "public_addr", intro.Reflexive,
		"bridged", sc.Bridged(), "host_bridged", intro.Peer.Bridged)
	if sc.Bridged() || intro.Peer.Bridged {
		// Through the websocket bridge (ours or the host's) no punch
		// can work: straight to the relay.
		side := "this machine reaches the rendezvous server only through its websocket bridge"
		if !sc.Bridged() {
			side = "host " + t.display + " reaches the rendezvous server only through its websocket bridge"
		}
		switch {
		case !intro.RelayOffered:
			return nil, route{}, fmt.Errorf("could not connect to %s: %s, and the server does not relay", t.display, side)
		case d.opts.NoRelay || !signal.RelayAllowed(d.opts.Dir):
			return nil, route{}, fmt.Errorf("could not connect to %s: %s, which needs the relay, but relaying is turned off on this machine", t.display, side)
		}
		d.steps.mark(stepRelayStart)
		q, relay, err := d.viaRelay(ctx, sock, sc, intro.Nonce, tlsConf)
		if err != nil {
			if ctx.Err() != nil {
				return nil, route{}, ctx.Err()
			}
			return nil, route{}, fmt.Errorf("could not connect to %s through the rendezvous server's relay (%s): %w", t.display, side, err)
		}
		how := "over its websocket bridge"
		if !sc.Bridged() {
			how = "(the host is on its websocket bridge)"
		}
		d.notify("connected to " + t.display + " through the rendezvous server's relay " + how + " (still end-to-end encrypted, but slower)")
		return q, route{remote: relay, path: PathRelayed, nonce: intro.Nonce, outcome: signal.PathBridged}, nil
	}

	// Both machines on the same tailnet: the host's tailnet address is a
	// direct path through any NAT. It is one more candidate, preferred
	// over punched paths and tried before the relay; the session over it
	// is authenticated and encrypted exactly as over any other path.
	prefer := tailnet.Prefer(ctx, intro.Peer.Candidates())
	if prefer != nil {
		d.log.Debug("the host offers an address on this machine's tailnet; preferring it", "target", t.canonical)
	}

	// Punching to this host failed moments ago from these same addresses
	// (the relay hint): the relay is set up at once, alongside the punch,
	// rather than after it. The punch still runs, so a direct path that
	// works now wins (directGrace) instead of the hint pinning the session
	// to the relay for its whole life.
	hinted := prefer == nil && !d.punchRetried && intro.RelayOffered && !d.opts.NoRelay && signal.RelayAllowed(d.opts.Dir) &&
		relayHinted(d.dir, t.canonical, intro.Reflexive, intro.Peer.Reflexive)

	// Between two machines behind the same NAT the outcome does not
	// depend on a race (it is the LAN path, or hairpinning, or nothing), so
	// a second attempt would only cost time.
	sameNAT := intro.Reflexive.IsValid() && intro.Reflexive.Addr() == intro.Peer.Reflexive.Addr()
	retryable := d.mayRetryPunch(natType, intro.Peer.NAT) && !sameNAT && !hinted
	relayOK := intro.RelayOffered && !d.opts.NoRelay && signal.RelayAllowed(d.opts.Dir)
	// Port prediction (see internal/nat, predict.go): the host probes our
	// predicted ports if we are the symmetric side, we probe its ports if
	// it is.
	_, ownPred := sock.Prediction()
	predicted := nat.UsesPrediction(natType, intro.Peer.NAT, ownPred, intro.Peer.Prediction.Valid())
	// Hard-NAT punching (internal/nat, hard.go): one side's symmetric NAT
	// picks random ports, the other is a cone, and both take part.
	hard := nat.UsesHardNAT(natType, intro.Peer.NAT, ownPred, intro.Peer.Prediction.Valid(), intro.Peer.HardNAT)
	// Two symmetric NATs that both hand out their ports in sequence, and
	// both sides take part (internal/nat, joint.go): the host answers with
	// the hint only if we offered it and its punch took part.
	joint := nat.UsesJointPrediction(natType, intro.Peer.NAT, ownPred, intro.Peer.Prediction.Valid(), intro.Peer.HardNAT)
	explainNoPath := func() string {
		switch {
		case hard:
			return nat.ExplainHard(natType, intro.Peer.NAT)
		case joint:
			return nat.ExplainJoint(natType, intro.Peer.NAT)
		}
		return nat.Explain(natType, intro.Peer.NAT, predicted)
	}
	punchTime := d.opts.PunchTime
	if punchTime == 0 {
		punchTime = nat.PunchTime(natType, intro.Peer.NAT, predicted || joint)
		if prefer != nil {
			// The tailnet path does not depend on the NATs; give it
			// time to answer even where punching is hopeless.
			punchTime = max(punchTime, tailnetPunchTime)
		}
		if retryable {
			// A second attempt follows a failure: a punch that works does
			// so within the first round trips, so this one need not run
			// its full time first.
			punchTime = min(punchTime, firstPunchTime)
		}
	}
	attempt := 1
	if d.punchRetried {
		attempt = 2
		punchTime = min(punchTime, retryPunchTime)
	}
	if beforePunch != nil {
		beforePunch(attempt)
	}
	cfg := nat.ConnectConfig{
		Nonce:     intro.Nonce,
		Remote:    intro.Peer.Candidates(),
		TLS:       tlsConf,
		QUIC:      peer.QUICConfig(),
		PunchTime: punchTime,
		Prefer:    prefer,
		Predicted: intro.Peer.Prediction,
		PeerNAT:   intro.Peer.NAT,
		PeerHard:  intro.Peer.HardNAT,
		Observed:  intro.Peer.Reflexive,
		Logger:    d.log,
		OnPath:    func() { d.steps.mark(stepPath) },
	}
	if eagerHandshake(natType, intro.Peer.NAT) && prefer == nil && !sameNAT {
		// The QUIC handshake goes out with the first probe rather than
		// after its answer (nat.ConnectConfig.Eager): a round trip less,
		// which over a long way is most of what the punch takes.
		cfg.Eager = intro.Peer.Reflexive
	}
	var q *quic.Conn
	var win nat.Punched
	if relayOK {
		// A relay to fall back on: start it alongside the punch if no
		// path has answered soon, rather than after the punch (and a
		// retry) has given up. Between two cone NATs whose punch cannot
		// work this took a dial from 6.2 s to 2.0 s at 40 ms round trip.
		// The punch keeps running, and a direct path that answers wins
		// (directGrace). Only if the relay fails too is the punch
		// retried. How soon depends on the pair (relaywait.go): at once
		// with a hint (punching failed moments ago) or between two
		// symmetric NATs that cannot both be predicted, which no punch
		// gets through.
		wait, why := relayWait(punchOutlook{
			local: natType, remote: intro.Peer.NAT,
			predicted: predicted, hard: hard, joint: joint,
			direct:  offersDirect(intro.Peer, ours),
			sameNAT: sameNAT, tailnet: prefer != nil, hinted: hinted,
			rtt: introRTT,
		})
		d.log.Debug("the relay is set up alongside the punch if no path has answered by then", "after", wait.String(), "because", why,
			"introduction_rtt", introRTT.Round(time.Millisecond).String())
		var rt route
		q, rt, err = d.punchOrRelay(ctx, sock, sc, intro, tlsConf, cfg, wait)
		if err == nil && rt.path == PathRelayed {
			if hinted {
				d.notify("connected to " + t.display + " through " + relayName(sc, rt.remote) + ": hole punching to it failed minutes ago " +
					"from the same networks and did not answer now either (still end-to-end encrypted, but slower)")
			} else {
				d.notify("no direct path to " + t.display + ": connected through " + relayName(sc, rt.remote) + " (still end-to-end encrypted, but slower)")
			}
			d.remember(func() { setRelayHint(d.dir, t.canonical, intro.Reflexive, intro.Peer.Reflexive, true) })
			return q, rt, nil
		}
		win = rt.win
	} else {
		q, win, err = sock.Connect(ctx, cfg)
	}
	if err != nil {
		if !errors.Is(err, nat.ErrNoPath) {
			return nil, route{}, err
		}
		noPath := fmt.Errorf("could not connect to %s: %s: %w", t.display, explainNoPath(), err)
		if ctx.Err() == nil && retryable {
			return nil, route{}, &errRetryPunch{noPath}
		}
		if re, raced := errors.AsType[*relayRaceError](err); raced {
			// The relay was tried alongside the punch and failed too.
			return nil, route{}, fmt.Errorf("%w; the relay could not be used either: %v", noPath, re.relayErr)
		}
		// No direct path. A relay is used only now, only if the server's
		// operator offers one and neither side has turned it down.
		switch {
		case !intro.RelayOffered:
			return nil, route{}, noPath
		case d.opts.NoRelay || !signal.RelayAllowed(d.opts.Dir):
			return nil, route{}, fmt.Errorf("%w (the rendezvous server offers a relay, but relaying is turned off on this machine)", noPath)
		}
		d.steps.mark(stepRelayStart)
		q, relay, rerr := d.viaRelay(ctx, sock, sc, intro.Nonce, tlsConf)
		if rerr != nil {
			if ctx.Err() != nil {
				return nil, route{}, ctx.Err()
			}
			return nil, route{}, fmt.Errorf("%w; the relay could not be used either: %v", noPath, rerr)
		}
		d.notify("no direct path to " + t.display + ": connected through " + relayName(sc, relay) + " (still end-to-end encrypted, but slower)")
		d.remember(func() { setRelayHint(d.dir, t.canonical, intro.Reflexive, intro.Peer.Reflexive, true) })
		return q, relayed(relay, intro.Nonce), nil
	}
	d.remember(func() { setRelayHint(d.dir, t.canonical, intro.Reflexive, intro.Peer.Reflexive, false) })
	remote := win.Remote
	path := classify(remote, intro.Peer)
	if prefer != nil && prefer(remote) {
		path = PathTailnet
	}
	return q, route{remote: remote, path: path, outcome: outcomePath(path, win, intro.Peer), win: win}, nil
}

// eagerHandshake reports whether the QUIC handshake is worth starting with
// the first probe, to the host's address as the server saw it: between two
// NATs that use that one mapping for every destination (or none at all),
// where the plain punch works and the first probe that gets in is followed
// in by the handshake. A symmetric NAT on either side answers from, or is
// reached at, another port, which only the punch finds.
func eagerHandshake(local, remote nat.Type) bool {
	plain := func(t nat.Type) bool { return t == nat.TypeCone || t == nat.TypeNone }
	return plain(local) && plain(remote)
}

// tailnetPunchTime is the least time a punch gets when the host offers a
// tailnet address: Tailscale may first carry the probes through its own
// relays while it sets up a direct path.
const tailnetPunchTime = 3 * time.Second

// firstPunchTime bounds a punch attempt that a second one will follow if it
// fails (see mayRetryPunch).
const firstPunchTime = 4 * time.Second

// directGrace is how long an established relay waits for a direct
// handshake that is already under way. (How long the punch runs alone
// before the relay is set up is relayWait's to say.) A variable for tests.
var directGrace = 3 * time.Second

// relayRaceError is a punch that found no path while a relay set up
// alongside it failed as well.
type relayRaceError struct{ punchErr, relayErr error }

func (e *relayRaceError) Error() string { return e.punchErr.Error() }
func (e *relayRaceError) Unwrap() error { return e.punchErr }

// punchOrRelay punches as cfg says and, if no path has answered after wait,
// sets up a relay session alongside. The direct path is preferred: it wins
// whenever its handshake finishes first, and a relay that is ready while a
// direct handshake is under way waits up to directGrace for it. The loser is
// closed (and a relay session released). The route says which won.
func (d *dialer) punchOrRelay(ctx context.Context, sock *nat.Socket, sc *signal.Client, intro *signal.Introduction,
	tlsConf *tls.Config, cfg nat.ConnectConfig, wait time.Duration) (*quic.Conn, route, error) {
	type punchResult struct {
		q   *quic.Conn
		win nat.Punched
		err error
	}
	type relayResult struct {
		q     *quic.Conn
		relay netip.AddrPort
		err   error
	}
	pctx, pcancel := context.WithCancel(ctx)
	defer pcancel()
	rctx, rcancel := context.WithCancel(ctx)
	defer rcancel()

	answered := make(chan struct{})
	var answeredOnce sync.Once
	onPath := cfg.OnPath
	cfg.OnPath = func() {
		if onPath != nil {
			onPath()
		}
		answeredOnce.Do(func() { close(answered) })
	}
	punchCh := make(chan punchResult, 1)
	go func() {
		q, win, err := sock.Connect(pctx, cfg)
		punchCh <- punchResult{q, win, err}
	}()

	var relayCh chan relayResult
	startRelay := func() {
		d.steps.mark(stepRelayStart)
		relayCh = make(chan relayResult, 1)
		go func() {
			q, relay, err := d.viaRelay(rctx, sock, sc, intro.Nonce, tlsConf)
			if err == nil {
				d.steps.mark(stepRelay)
			}
			relayCh <- relayResult{q, relay, err}
		}()
	}
	// dropRelay closes a relayed connection that lost, and frees its slot.
	dropRelay := func(r relayResult) {
		if r.q != nil {
			r.q.CloseWithError(0, "a direct path won")
		}
		if r.relay.IsValid() {
			sock.ReleaseRelay(r.relay, intro.Nonce, nat.RoleClient)
		}
	}
	// Whatever is still running when we return is cancelled and, should it
	// have finished regardless, closed.
	punchPending, relayPending := true, false
	defer func() {
		pcancel()
		rcancel()
		if punchPending {
			go func() {
				if r := <-punchCh; r.err == nil {
					r.q.CloseWithError(0, "the relay won")
					if r.win.Socket != nil {
						r.win.Socket.Close() // a spare the punch found its path on
					}
				}
			}()
		}
		if relayPending {
			ch := relayCh
			go func() { dropRelay(<-ch) }()
		}
	}()

	start := time.Now()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	var grace <-chan time.Time
	var ready *relayResult // relay up, waiting out directGrace
	var relayErr error
	for {
		select {
		case <-timer.C:
			select {
			case <-answered:
				// A direct path is being set up; the relay only if it fails.
				continue
			default:
			}
			d.log.Debug("no path has answered yet; setting up the relay alongside the punch", "after", time.Since(start).Round(time.Millisecond).String())
			startRelay()
			relayPending = true
		case r := <-punchCh:
			punchPending = false
			if r.err == nil {
				if ready != nil {
					dropRelay(*ready)
				}
				return r.q, route{remote: r.win.Remote, path: classify(r.win.Remote, intro.Peer), win: r.win}, nil
			}
			if ready != nil {
				return ready.q, relayed(ready.relay, intro.Nonce), nil
			}
			if !errors.Is(r.err, nat.ErrNoPath) || ctx.Err() != nil {
				return nil, route{}, r.err
			}
			if relayErr != nil {
				return nil, route{}, &relayRaceError{r.err, relayErr}
			}
			if !relayPending {
				// The punch gave up before the relay was due (two
				// symmetric NATs give up within a second): the caller
				// falls back to the relay as before.
				return nil, route{}, r.err
			}
			// The relay is on its way; wait for it.
			rr := <-relayCh
			relayPending = false
			if rr.err != nil {
				dropRelay(rr)
				return nil, route{}, &relayRaceError{r.err, rr.err}
			}
			return rr.q, relayed(rr.relay, intro.Nonce), nil
		case rr := <-relayCh:
			relayPending, relayCh = false, nil
			if rr.err != nil {
				dropRelay(rr)
				if ctx.Err() != nil {
					return nil, route{}, ctx.Err()
				}
				d.log.Debug("the relay could not be set up; the punch goes on", "err", rr.err)
				relayErr = rr.err
				continue
			}
			select {
			case <-answered:
				// Direct is under way: prefer it if it finishes soon.
				ready = &rr
				t := time.NewTimer(directGrace)
				defer t.Stop()
				grace = t.C
				continue
			default:
			}
			d.log.Debug("the relay is ready and no path has answered; using the relay", "after", time.Since(start).Round(time.Millisecond).String())
			return rr.q, relayed(rr.relay, intro.Nonce), nil
		case <-grace:
			return ready.q, relayed(ready.relay, intro.Nonce), nil
		case <-ctx.Done():
			if ready != nil {
				dropRelay(*ready)
			}
			return nil, route{}, ctx.Err()
		}
	}
}

// relayName says, for a notice, whose relay is at relay: the rendezvous
// server's own, or one of its relay nodes elsewhere (signal, nodes.go).
func relayName(sc *signal.Client, relay netip.AddrPort) string {
	if relay.Addr() == sc.Server().Addr() {
		return "the rendezvous server's relay"
	}
	return "a relay node of the rendezvous server (" + relay.Addr().String() + ")"
}

// relayed is the route of a relay session that won.
func relayed(relay netip.AddrPort, nonce []byte) route {
	return route{remote: relay, path: PathRelayed, nonce: nonce, outcome: signal.PathRelayed}
}

// viaRelay connects to the host through a relay session of the rendezvous
// server, on the server or on one of its relay nodes. The connection is the same QUIC and the login that follows the
// same as on a direct path; the relay is only where the packets go.
func (d *dialer) viaRelay(ctx context.Context, sock *nat.Socket, sc *signal.Client, nonce []byte, tlsConf *tls.Config) (*quic.Conn, netip.AddrPort, error) {
	rctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	relay, err := sc.RelayAs(rctx, nonce, d.accountIdentity(sc))
	if err != nil {
		return nil, netip.AddrPort{}, err
	}
	// From here on the relay is returned with an error too, so that the
	// caller can release the session.
	//
	// The QUIC handshake goes out right behind the first bind rather than
	// after the relay's acknowledgement, which saves a round trip to the
	// server: the host is bound already (the server answers only once it
	// is), and the bind arrives first on the same path.
	bctx, stopBind := context.WithCancel(rctx)
	defer stopBind()
	bound := sock.StartBindRelay(bctx, relay, nonce, nat.RoleClient)
	qctx, stopDial := context.WithCancel(rctx)
	defer stopDial()
	type dialResult struct {
		q   *quic.Conn
		err error
	}
	dialled := make(chan dialResult, 1)
	go func() {
		q, err := sock.Transport().Dial(qctx, net.UDPAddrFromAddrPort(relay), tlsConf, peer.QUICConfig())
		dialled <- dialResult{q, err}
	}()
	for {
		select {
		case err := <-bound:
			bound = nil
			if err != nil {
				// The relay never took us: that is the error to report.
				stopDial()
				if r := <-dialled; r.err == nil {
					r.q.CloseWithError(0, "")
				}
				return nil, relay, err
			}
		case r := <-dialled:
			if r.err != nil {
				select {
				case err := <-bound: // nil once it has been received
					if err != nil {
						return nil, relay, err
					}
				default:
				}
				return nil, relay, fmt.Errorf("no answer from the host through the relay: %w", r.err)
			}
			// The handshake came through the relay, so it has us bound
			// whether or not its acknowledgement arrived.
			return r.q, relay, nil
		}
	}
}

// accountIdentity is the identity to prove in a relay request: only when
// this device is a member of an account on exactly this server (by its
// pinned key), where it may earn a better relay tier. Otherwise the relay
// request stays anonymous.
func (d *dialer) accountIdentity(sc *signal.Client) *auth.Identity {
	st, err := account.Load(d.dir)
	if err != nil || st.Status != account.StatusMember || st.ServerKey == "" || st.ServerKey != auth.EncodeKey(sc.ServerKey()) {
		return nil
	}
	return d.identity
}

// classify names the kind of path a winning candidate represents.
func classify(remote netip.AddrPort, host signal.Peer) Path {
	listed := false
	for _, l := range host.Local {
		listed = listed || l == remote
	}
	switch ip := remote.Addr(); {
	case listed && (ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()):
		return PathLAN
	case listed:
		// A public address on one of the host's own interfaces.
		return PathDirect
	case ip.IsLoopback():
		return PathLAN
	default:
		return PathPunched
	}
}

// redial opens another QUIC connection to the host for a further login
// attempt. The path found earlier normally still works; if it has gone
// stale (the user took a while to type), the whole establishment is redone.
func (d *dialer) redial(ctx context.Context, sock *nat.Socket, t *target, rt *route) (*quic.Conn, error) {
	tlsConf, err := d.clientTLS()
	if err != nil {
		return nil, err
	}
	qctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	q, err := sock.Transport().Dial(qctx, net.UDPAddrFromAddrPort(rt.remote), tlsConf, peer.QUICConfig())
	cancel()
	if err == nil {
		return q, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	d.connectStart = time.Time{} // a new attempt, timed on its own
	q, fresh, err := d.establish(ctx, sock, t)
	if err != nil {
		return nil, err
	}
	*rt = fresh
	return q, nil
}

// login authenticates one QUIC connection with one credential.
func (d *dialer) login(ctx context.Context, q *quic.Conn, t *target, cred auth.Credential) (*Info, error) {
	cs := q.ConnectionState().TLS
	binding, err := auth.ClientBinding(cs, d.identity.Public())
	if err != nil {
		return nil, err
	}
	// Check the pin before saying anything: a host that is not the one we
	// know gets no handshake message from us at all.
	pinned := t.saved.HostKey != ""
	if pinned {
		want, err := auth.DecodeKey(t.saved.HostKey)
		if err != nil {
			return nil, fmt.Errorf("saved key for %s is corrupt (run `remohop peers forget %s`): %w", t.display, t.canonical, err)
		}
		if !want.Equal(binding.HostKey) {
			return nil, fmt.Errorf("%w: %s now presents key %s but %s was pinned on first login. "+
				"Someone may be impersonating the host. If the host was reinstalled, run `remohop peers forget %s` and connect again",
				ErrHostKeyChanged, t.display, auth.Fingerprint(binding.HostKey), auth.Fingerprint(want), t.canonical)
		}
	}

	actx, cancel := context.WithTimeout(ctx, authTimeout)
	defer cancel()
	st, err := q.OpenStreamSync(actx)
	if err != nil {
		return nil, connError(q, err)
	}
	defer st.Close()
	defer st.CancelRead(0)
	st.SetDeadline(time.Now().Add(authTimeout))
	stop := context.AfterFunc(ctx, func() { st.CancelRead(0); st.CancelWrite(0) })
	defer stop()
	if cred.Kind == auth.KindKey && !pinned {
		// Unreachable through credentials.next, and essential: without a
		// pin a key login would authenticate us to anybody.
		return nil, errors.New("key login needs the host's key to be known first (`remohop peers trust`)")
	}
	name := hostd.DeviceName()
	// proven: the host's confirmation checked out, so our credential is
	// right. asked: someone was asked something on the way (the owner to
	// approve, the user for a code), which a new connection would ask
	// again.
	var proven, asked bool
	hopts := auth.ClientOptions{Name: name, OnProven: func() {
		proven = true
		if testHookProven != nil {
			testHookProven(st)
		}
	}, OnWait: func() {
		asked = true
		st.SetDeadline(time.Now().Add(approvalWait))
		d.notify(waitingNote(name, d.identity))
	}, TOTP: func() (string, error) {
		// The host has proven it knows the password: it asks for the
		// code and waits while the person types it.
		asked = true
		st.SetDeadline(time.Now().Add(auth.DefaultTOTPWait))
		// Once the code is typed, the host has authTimeout from then to
		// answer: time.Now() in a closure, evaluated on return (a plain
		// deferred call would take it now, before the person typed).
		defer func() { st.SetDeadline(time.Now().Add(authTimeout)) }()
		return d.totpCode(ctx, t)
	}}
	if testHookLogin != nil {
		testHookLogin()
	}
	if err := auth.ClientHandshakeWith(st, binding, cred, t.id, hopts); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// The host hung up on a login it had waited for in vain. (The
		// stream can report the close before the connection does.)
		gaveUp := hostd.LoginLate(err) || hostd.LoginLate(context.Cause(q.Context()))
		if auth.CodeOf(err) == "" {
			err = connError(q, err)
		}
		if gaveUp && !proven && !asked && auth.CodeOf(err) == "" {
			return nil, &errLoginLost{err: err}
		}
		if code := auth.CodeOf(err); proven && !asked && (code == "" || code == auth.CodeAuthFailed) {
			// The host proved it knows our credential, then refused or
			// went away: it lost our confirmation or gave up waiting for
			// it (a lossy link), which is no wrong password.
			return nil, &errLateConfirm{err: err}
		}
		return nil, err
	}

	info := &Info{Target: t.canonical, HostKey: binding.HostKey, Auth: cred.Kind}
	if t.pinFromAccount {
		// The account vouched for this key and the host has now logged
		// us in with it: keep it as the pin.
		t.pinFromAccount = false
		if err := d.store.Update(t.canonical, func(p *Peer) error {
			if p.HostKey == "" {
				p.HostKey = t.saved.HostKey
			}
			return nil
		}); err != nil {
			d.log.Warn("could not save the host's key", "err", err)
		}
	}
	if !pinned {
		// Trust on first use: the host just proved it knows the
		// credential on this very TLS connection, so this key is the
		// host's. From now on a different key is refused before login.
		info.NewHost = true
		key := auth.EncodeKey(binding.HostKey)
		if err := d.store.Update(t.canonical, func(p *Peer) error {
			if p.HostKey == "" {
				p.HostKey = key
			}
			return nil
		}); err != nil {
			d.log.Warn("could not save the host's key", "err", err)
		} else {
			t.saved.HostKey = key
		}
	}
	return info, nil
}

// connError prefers the reason the host closed the connection with over a
// bare stream error. A refusal arrives both as a reply on the login stream
// and in the close frame; when the close wins the race, this recovers it.
// waitingNote is the line shown while the host's owner is asked: how this
// machine appears in their prompt, so that they can be told what to look for.
func waitingNote(name string, id *auth.Identity) string {
	if id == nil {
		return "waiting for approval on the host…"
	}
	if name == "" {
		return fmt.Sprintf("waiting for approval on the host… It shows this machine's key as %s.", auth.Fingerprint(id.Public()))
	}
	return fmt.Sprintf("waiting for approval on the host… It shows this machine as %q, key %s.", name, auth.Fingerprint(id.Public()))
}

func connError(q *quic.Conn, err error) error {
	if e := hostd.LoginRefusal(err); e != nil {
		return e
	}
	cause := context.Cause(q.Context())
	if e := hostd.LoginRefusal(cause); e != nil {
		return e
	}
	// The stream can report the close before the connection's context
	// does, so look in both.
	for _, e := range []error{err, cause} {
		if ae, ok := errors.AsType[*quic.ApplicationError](e); ok && ae.Remote {
			// Text chosen by a host that has not authenticated.
			if why := auth.CleanText(ae.ErrorMessage, 120); why != "" {
				return fmt.Errorf("the host closed the connection: %s", why)
			}
			return errors.New("the host closed the connection")
		}
	}
	for _, e := range []error{err, cause} {
		if _, ok := errors.AsType[*quic.IdleTimeoutError](e); ok {
			// QUIC's own text is "timeout: no recent network activity".
			return &explained{msg: "the connection to the host went silent: one of the two networks dropped or " +
				"changed; try again", err: e}
		}
	}
	if cause != nil {
		return cause
	}
	return err
}

func (d *dialer) dropToken(t *target) {
	t.saved.TokenID, t.saved.Token = "", nil
	err := d.store.Update(t.canonical, func(p *Peer) error {
		p.TokenID, p.Token, p.PairedAt, p.Grant = "", nil, nil, false
		return nil
	})
	if err != nil {
		d.log.Warn("could not remove the rejected pairing", "err", err)
	}
}

func (d *dialer) dropPassword(t *target) {
	t.saved.Password = ""
	if err := d.store.SetPassword(t.canonical, ""); err != nil {
		d.log.Warn("could not remove the rejected password", "err", err)
	}
}

// totpCode is the answer to a host that asks for a two-step code: the code
// given up front, else what the prompt returns; "" when there is nobody to
// ask.
func (d *dialer) totpCode(ctx context.Context, t *target) (string, error) {
	if d.opts.TOTPCode != "" && !d.usedTOTPCode {
		d.usedTOTPCode = true
		return d.opts.TOTPCode, nil
	}
	prompt := d.opts.TOTP
	if prompt == nil {
		prompt = totpPromptOf(ctx)
	}
	typos := 0
	for prompt != nil && d.totpAsked < maxPrompts {
		d.totpAsked++
		code, err := prompt(ctx, TOTPRequest{Target: t.display, Attempt: d.totpAsked, Reason: d.totpReason})
		if err != nil || code == "" || auth.NormalizeTOTPCode(code) != "" {
			return code, err
		}
		// A typo is not worth a guess at the host: ask again.
		typos++
		d.totpReason = "a code is 6 digits"
	}
	if typos > 0 {
		return "", ErrBadTOTPCode
	}
	return "", nil
}

// canAskTOTP reports whether another code could be asked for.
func (d *dialer) canAskTOTP(ctx context.Context) bool {
	return (d.opts.TOTP != nil || totpPromptOf(ctx) != nil) && d.totpAsked < maxPrompts
}

// loginError words a final login failure for the user.
func (d *dialer) loginError(t *target, cred auth.Credential, err error) error {
	if errors.Is(err, ErrHostKeyChanged) {
		return err
	}
	if errors.Is(err, context.Canceled) {
		// Ctrl+C at a prompt, or the caller gave up: plain words, not
		// "context canceled".
		return explain(err, "login to %s canceled", t.display)
	}
	switch auth.CodeOf(err) {
	case auth.CodeAuthFailed:
		if cred.Kind == auth.KindToken {
			return explain(err, "login to %s failed: the saved pairing was not accepted "+
				"(re-pair with `remohop --password PW %s pair`, or the connection is being intercepted)", t.display, t.canonical)
		}
		return explain(err, "login to %s failed: wrong password (or the connection is being intercepted)", t.display)
	case auth.CodeLockedOut:
		return fmt.Errorf("login to %s refused: %w", t.display, err)
	case auth.CodeBusy:
		return fmt.Errorf("login to %s did not get through: %w", t.display, err)
	case auth.CodeDenied:
		if cred.Kind == auth.KindToken {
			return explain(err, "login to %s refused: the connection was not approved at the host (denied, or nobody answered in time), "+
				"or the grant this machine redeemed has expired, been revoked or suspended, or has all its sessions in use", t.display)
		}
		return explain(err, "login to %s refused: the connection was not approved at the host (denied, or nobody answered in time)", t.display)
	case auth.CodeUnknownKey:
		if t.accountKey {
			return explain(err, "login to %s failed: it is a device of your account, but it does not accept the account's devices; "+
				"its owner can run `remohop config account-trust on` there, or log in with its password", t.display)
		}
		return explain(err, "login to %s failed: the host has not authorised this machine's key; "+
			"its owner can with `remohop host authorize \"$(remohop key export)\"`", t.display)
	case auth.CodeUnknownToken:
		return explain(err, "login to %s failed: the host no longer accepts the saved pairing; "+
			"connect with the password and run `remohop %s pair` again", t.display, t.canonical)
	case auth.CodeTOTPFailed:
		return explain(err, "login to %s failed: the password was right, but the code from the authenticator app "+
			"was wrong or already used (each code works once; check the phone's clock)", t.display)
	case auth.CodeTOTPRequired:
		return explain(err, "login to %s needs a 6-digit code from the authenticator app after the password: "+
			"pass --totp CODE (or REMOHOP_TOTP), or run the command in a terminal to be asked; "+
			"a paired device logs in without one (`remohop %s pair`)", t.display, t.canonical)
	}
	return fmt.Errorf("login to %s failed: %w", t.display, err)
}
