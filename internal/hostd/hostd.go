// Package hostd is the controlled side of RemoHop: the daemon behind
// `remohop host`. It owns the machine's identity, keeps it registered with the
// rendezvous server, answers hole-punch introductions, authenticates
// incoming P2P connections and hands each authenticated one to the session
// layer with peer.HostServices.
//
// It also owns two small services every host offers, with their client
// APIs: "pair" (mint a pairing token so the client can come back without
// the password) and "ping" (round-trip probe over the session).
package hostd

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/account"
	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/grant"
	"github.com/readori/RemoHop/internal/lan"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/portmap"
	"github.com/readori/RemoHop/internal/quic-go"
	"github.com/readori/RemoHop/internal/signal"
	"github.com/readori/RemoHop/internal/tailnet"
	"github.com/readori/RemoHop/internal/wsdgram"
)

const (
	// helloTimeout is how long a new connection has to send its login
	// hello. A client sends it the moment the connection is up, so two
	// seconds is slack for a slow link, not time to think. A connection
	// over a long path has longer: see loginWaits.
	helloTimeout = 2 * time.Second
	// loginTimeout bounds the rest of the login once the hello is in:
	// queueing behind other logins from the same source, the reply and
	// the client's confirmation.
	loginTimeout = 5 * time.Second
	// helloRounds and loginRounds are the two waits in round trips of the
	// connection, for a path on which that is more, and helloTimeoutMax
	// and loginTimeoutMax the most they come to.
	helloRounds, helloTimeoutMax = 10, 8 * time.Second
	loginRounds, loginTimeoutMax = 12, 12 * time.Second
	// versionLinger is how long a client refused for its version (one
	// that does not know the two-step check) has to read the refusal
	// before the host closes the connection.
	versionLinger = 2 * time.Second
	// maxLingers bounds the connections lingering that way at once; past
	// it, a refused connection is closed at once (its client may then say
	// only "incompatible version").
	maxLingers = 8
	// preAuthStreamWindow and preAuthConnWindow are the flow-control
	// windows a connection starts with. Until a client has logged in,
	// nothing reads its streams except the login handshake, so this is
	// the most a stranger can make the host buffer per connection (and
	// the gate bounds how many such connections exist). After login the
	// windows grow to the session layer's maximums as data flows.
	preAuthStreamWindow = 256 << 10
	preAuthConnWindow   = 512 << 10
	// handshakeBurst and handshakeEvery are the budget of QUIC handshakes
	// accepted from addresses that have not proven they can receive at
	// that address. Beyond it, clients must complete a Retry round trip
	// first, which makes floods of spoofed packets cheap to shed.
	handshakeBurst = 64
	handshakeEvery = 50 * time.Millisecond
	// revokeCheck is how often live sessions are checked against the
	// token store, so `remohop host revoke` also ends sessions in progress.
	revokeCheck = 5 * time.Second
)

// Application error codes on P2P connections closed by the host.
const (
	closeNormal quic.ApplicationErrorCode = 0
	// closeAuth: the login was refused; the reason text is closeReason's.
	closeAuth quic.ApplicationErrorCode = 0x100
	// closeBusy: closed to make room before the client sent its hello.
	closeBusy quic.ApplicationErrorCode = 0x101
)

// Config configures a Host.
type Config struct {
	// Dir holds the identity key, pairing tokens and the status file.
	// Empty means the remohop config directory.
	Dir string
	// Signal is the rendezvous server ("host[:port]"). Empty runs without
	// one: the host is then reachable only by direct address.
	Signal        string
	SignalOptions signal.Options
	// Listen is the UDP address to bind, default ":0".
	Listen string
	// Password fixes the login password for this run. Empty means the
	// fixed password from the config file, if any, and otherwise only the
	// generated temporary one.
	Password string
	// AskTimeout is how long a login waits for the owner's approval when
	// the "ask" setting is on. Default DefaultAskTimeout.
	AskTimeout time.Duration
	// OnApproval is called (from other goroutines) for each login that
	// starts waiting for approval; answer with Host.Decide.
	OnApproval func(Approval)
	// Control makes Run serve the local control socket in Dir, which
	// `remohop host approve`, `remohop host otp` and `remohop status` talk to.
	Control bool
	// NoPairing refuses requests to mint pairing tokens.
	NoPairing bool
	// Services is what authenticated clients may open; nil means
	// peer.HostServices.
	Services *peer.Registry
	// Logger receives connection and rendezvous events; nil discards them.
	Logger *slog.Logger
	// Limiter tunes brute-force protection; the zero value is the default
	// policy.
	Limiter auth.LimiterConfig
	// Overrides tighten the config file's access settings for this run;
	// nil leaves them as they are.
	Overrides *Overrides
	// NoPortMap keeps the host from asking the router to forward its UDP
	// port (internal/portmap), as the portmap setting and REMOHOP_PORTMAP=0
	// do. A host without a rendezvous server, or on a PacketConn, never
	// asks.
	NoPortMap bool
	// NoLANDiscovery keeps the host from answering discovery on the local
	// network (internal/lan), as the lan-discovery setting and
	// REMOHOP_LAN_DISCOVERY=0 do. A host on a PacketConn, or bound to a
	// loopback or IPv6 address, never answers.
	NoLANDiscovery bool
	// Restarter restarts the computer when a controller asks (restart.go);
	// nil means the system's. RestartDelay is how long after its answer
	// (default DefaultRestartDelay). OnRestart, if set, is called once a
	// restart is accepted, before the delay runs: the desktop app shows a
	// notice with it.
	Restarter    Restarter
	RestartDelay time.Duration
	OnRestart    func(RestartNotice)
	// OnNotice, if set, is told of what a session does that the people at
	// the computer should know while it goes on (notice.go): a viewer
	// talking through its speakers. The desktop app shows it from its
	// tray. It must not block.
	OnNotice func(Notice)
	// BootID, if set, replaces the name of the computer's boot that
	// clients compare to tell that it restarted (PingInfo.Boot). Tests
	// that stand a new host in for a restarted one set it.
	BootID string

	// Front makes the host lend its ID to a front end (front.go): the
	// desktop app of the person at the computer attaches over a local
	// channel, and clients that prove the app's temporary password are
	// handed to the app to ask about and to serve. `remohop host` sets it,
	// and so the service does.
	Front bool
	// FrontOf, if set, makes this host the front end of the host that
	// serves the computer from that config directory. It has no socket
	// and no ID: it serves the clients the serving host hands over, with
	// its own policy, question and services (Front reports how it
	// stands). Signal, Listen, Control and PacketConn are ignored.
	FrontOf string

	// PacketConn, if set, is used instead of opening a socket on Listen,
	// and Locals replaces interface enumeration. Tests on a virtual
	// network use both. Mapped, if set, replaces the router port mapping
	// as the source of the address offered for a forwarded port (see
	// nat.Socket.Mapped); tests give the address of a forward they set up.
	PacketConn net.PacketConn
	Locals     func() []netip.Addr
	Mapped     func() netip.AddrPort
	// ListenSpare, if set, opens the spare sockets of hard-NAT punching
	// (see nat.Socket.ListenSpare) instead of the default, which a host
	// on a PacketConn does not have. Tests on a virtual network set it.
	ListenSpare func() (net.PacketConn, error)
}

// Host is a running (or ready to run) host daemon.
type Host struct {
	cfg      Config
	log      *slog.Logger
	dir      string
	identity *auth.Identity
	tokens   *auth.TokenStore
	sock     *nat.Socket
	ln       *quic.Listener
	// The websocket bridge, when the rendezvous server has one and UDP
	// to it may be blocked: a second socket with its own listener, on
	// which relayed clients arrive while the host is registered through
	// the bridge. Nil otherwise.
	wc       *wsdgram.Conn
	wsSock   *nat.Socket
	wsLn     *quic.Listener
	onBridge atomic.Int32 // connections that came through the bridge and are still open (udpAgain)
	auth     *auth.Server
	fixed    atomic.Pointer[string] // fixed password given for this run (SetFixedPassword), normalised; nil or "" for none
	policies policyCache
	audit    *auditLog
	restarts *restarts
	bootID   string // names the computer's boot for clients (newBootID)
	// The router port mapping, while Run runs (see startPortmap), and the
	// public address the rendezvous server last saw the socket at. Read
	// by the socket's Mapped hook, which must not take mu.
	portmap   atomic.Pointer[portmap.Mapper]
	reflexive atomic.Pointer[netip.AddrPort]
	// mappingFn replaces the Mapper's Mapping in tests; nil in production.
	mappingFn func() (portmap.Mapping, bool)

	registered chan struct{} // closed on first successful registration
	started    time.Time

	// What a spare socket that hard-NAT punching found the path on is
	// served with (serveSpare): the main listener's configuration, and
	// the context of Run while it runs (nil before and after). spares
	// are the goroutines serving them.
	tlsConf  *tls.Config
	quicConf *quic.Config
	budget   *budget
	spareMu  sync.Mutex
	spareCtx context.Context
	spares   sync.WaitGroup

	mu           sync.Mutex
	temp         string // generated temporary password
	tempGen      uint64 // its generation: bumped whenever temp is replaced
	approvals    []*Approval
	nextApproval int
	relays       map[netip.AddrPort]relayed // relay addresses bound for clients
	offers       map[string]introduction    // nonces of recent introductions
	id           string
	online       bool
	viaWS        bool           // registered through the websocket bridge
	sigc         *signal.Client // the registered rendezvous connection, while online
	nextSig      *registration  // a registration over UDP to go on with (udpAgain)
	natType      nat.Type
	sessions     map[*Session]struct{}
	gate         *gate
	// lingers bounds the connections refused for an old version that wait
	// for their client to read why (serveConn).
	lingers  chan struct{}
	onChange func()
	record   func() // set by StartExclusive: rewrites the status file
	// The front end (front.go): desk is the serving host's side;
	// frontState, frontWake and offered are a front end's own. offered
	// names the password it offered last (gen, never 0 once it offered
	// one) and that password's own generation (passGen: 0 for a fixed
	// password); both guarded by mu.
	desk        frontDesk
	frontState  FrontState
	frontWake   chan struct{}
	offered     struct{ gen, passGen uint64 }
	nextSession int
	// Grants (see grants.go).
	grants        grantCache
	authorized    rulesCache // authorizer grants (authorizer.go)
	nextRecording int
}

// Session is one authenticated client connection, as seen by host-side
// service handlers.
type Session struct {
	// Auth says how the client authenticated and who it is.
	Auth *auth.Result
	// Remote is the client's address on the P2P path.
	Remote  netip.AddrPort
	Started time.Time

	host *Host
	conn *peer.Conn
	id   int // see Session.ID
	// tokenID is the pairing token the session depends on ("" for a
	// password login and for a restart pairing, which its login used up);
	// guarded by host.mu.
	tokenID string
	// restartPairing: the session logged in with a restart pairing
	// (restart.go). It may not pair, nor get another restart pairing.
	restartPairing bool
	// used records the features the session has opened streams for;
	// guarded by host.mu.
	used map[perm.Feature]bool
	// grant is the grant the session stands on ("" for full access);
	// approved remembers its owner's approvals of actions (grants.go).
	grant    string
	approved actionApprovals
	// authz is the authorizer whose grant the session stands on (nil: the
	// grant, if any, is one its owner issued).
	authz *Authorizer
	// path is how the client reaches the host (see Path); guarded by
	// host.mu.
	path string
	// limit, if not nil, is the only features the session may use (on top
	// of the host's policy): what its owner allowed this one client (see
	// Host.DecideWith); guarded by host.mu.
	limit map[perm.Feature]bool
	// asking is set while the session's request for more access waits
	// for the owner, and denied when the owner last refused one; guarded
	// by host.mu.
	asking bool
	denied time.Time
	// quiet: see SessionStatus.Quiet.
	quiet atomic.Bool
}

// Quiet reports whether the client has had nothing going on for a while
// and would connect again by itself (SessionStatus.Quiet).
func (s *Session) Quiet() bool { return s.quiet.Load() }

// Variables for tests: how long a session is without a stream before it is
// quiet, and how often the host looks.
var (
	quietAfter = time.Minute
	quietCheck = time.Second
)

// watchQuiet keeps the session's quiet mark until it ends. Someone who
// logged in with a password is never quiet: they may have to ask again.
func (h *Host) watchQuiet(s *Session, after, every time.Duration) {
	if s.Auth.Kind == auth.KindPassword {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-s.conn.Done():
			return
		case <-t.C:
		}
		if q := s.conn.Quiet() >= after; q != s.quiet.Load() {
			s.quiet.Store(q)
			h.notify()
		}
	}
}

// fields returns the audit fields naming the session, followed by more.
func (s *Session) fields(more ...string) []string {
	f := []string{"from", s.Remote.String(), "identity", auth.Fingerprint(s.Auth.ClientKey),
		"name", s.Auth.TokenName, "auth", string(s.Auth.Kind)}
	if s.grant != "" {
		f = append(f, "grant", s.grant)
	}
	return append(f, more...)
}

// Path is how the client reaches the host now: "lan", "direct", "punched",
// "tailnet", "relayed" or "relayed (websocket)". A relayed session that the
// client moves to a direct path (internal/dial does when one becomes
// possible) changes from "relayed" to the kind of that path.
func (s *Session) Path() string {
	s.host.mu.Lock()
	defer s.host.mu.Unlock()
	return s.path
}

func (s *Session) setTokenID(id string) {
	s.host.mu.Lock()
	defer s.host.mu.Unlock()
	if s.tokenID != "" {
		s.tokenID = id
	}
}

func (s *Session) currentTokenID() string {
	s.host.mu.Lock()
	defer s.host.mu.Unlock()
	return s.tokenID
}

type sessionKey struct{}

// SessionOf returns the host-side session behind c, or nil if c is not a
// connection accepted by a Host (for example a client-side connection).
func SessionOf(c *peer.Conn) *Session {
	v, _ := c.Value(sessionKey{})
	s, _ := v.(*Session)
	return s
}

// New prepares a host: loads or creates the identity, picks the password,
// binds the socket and starts listening. Call Run to serve.
func New(cfg Config) (*Host, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Services == nil {
		cfg.Services = peer.HostServices
	}
	// A stream ends when its feature is withdrawn (revoke.go).
	cfg.Services = cfg.Services.Wrapped(guardStream)
	dir := cfg.Dir
	if dir == "" {
		var err error
		if dir, err = config.Dir(); err != nil {
			return nil, err
		}
	}
	if cfg.FrontOf != "" {
		// A front end is reached through the host it attaches to, and
		// through nothing else.
		cfg.Signal, cfg.Listen, cfg.Control, cfg.Front = "", "", false, false
		cfg.PacketConn = newNoSocket()
		// Nor does it pair: a pairing is redeemed where the client
		// logs in, at the serving host, which would not know it.
		cfg.NoPairing = true
	}
	h := &Host{
		cfg:        cfg,
		log:        cfg.Logger,
		dir:        dir,
		tokens:     auth.OpenTokenStore(filepath.Join(dir, auth.TokensFile)),
		registered: make(chan struct{}),
		started:    time.Now(),
		relays:     map[netip.AddrPort]relayed{},
		offers:     map[string]introduction{},
		natType:    nat.TypeUnknown,
		sessions:   map[*Session]struct{}{},
		gate:       newGate(),
		restarts:   newRestarts(cfg),
		lingers:    make(chan struct{}, maxLingers),
		frontWake:  make(chan struct{}, 1),
	}
	var err error
	if h.identity, err = auth.LoadIdentity(dir); err != nil {
		return nil, fmt.Errorf("identity: %w", err)
	}
	h.bootID = cfg.BootID
	if h.bootID == "" {
		h.bootID = newBootID(h.identity.Public())
	}
	h.audit = &auditLog{path: filepath.Join(dir, AuditFile)}
	// Restart pairings that expired while the host was down (the computer
	// restarted, and nobody came back) go before anyone can log in.
	if err := h.tokens.PruneExpired(); err != nil {
		h.log.Warn("could not remove expired restart pairings", "err", err)
	}
	if cfg.Password != "" {
		fixed := auth.NormalizePassword(cfg.Password)
		if err := auth.CheckPassword(fixed); err != nil {
			return nil, err
		}
		h.fixed.Store(&fixed)
	}
	if h.temp, err = auth.GeneratePassword(); err != nil {
		return nil, err
	}
	h.tempGen = 1
	h.auth = &auth.Server{
		PasswordGen: h.primaryPassword,
		AltPassword: func() string { _, alt := h.passwords(); return alt },
		Tokens:      h.tokens,
		Limiter:     auth.NewLimiter(cfg.Limiter),
		HostID:      h.ID,
		// Password logins give a code as well while the owner has the
		// two-step check on (docs/design/host-totp.md).
		TOTP: auth.OpenTOTPStore(dir),
	}
	if cfg.Front {
		h.auth.Guest = h.guestPassword
	}
	h.auth.ScopedKey = h.scopedKey

	sockOpts := nat.SocketOptions{StatelessResetKey: h.resetKey()}
	if cfg.PacketConn != nil {
		h.sock, err = nat.NewSocketWith(cfg.PacketConn, sockOpts)
	} else {
		h.sock, err = nat.ListenWith(cfg.Listen, sockOpts)
	}
	if err != nil {
		return nil, err
	}
	if cfg.Locals != nil {
		h.sock.Locals = cfg.Locals
	}
	h.sock.Mapped = h.mappedAddr
	if cfg.Mapped != nil {
		h.sock.Mapped = cfg.Mapped
	}
	tlsConf, err := h.identity.ServerTLS(peer.ALPN, true)
	if err != nil {
		h.sock.Close()
		return nil, err
	}
	quicConf := peer.QUICConfig()
	quicConf.InitialStreamReceiveWindow = preAuthStreamWindow
	quicConf.InitialConnectionReceiveWindow = preAuthConnWindow
	budget := newBudget(handshakeBurst, handshakeEvery)
	h.sock.Transport().VerifySourceAddress = func(net.Addr) bool { return !budget.take() }
	if h.ln, err = h.sock.Transport().Listen(tlsConf, quicConf); err != nil {
		h.sock.Close()
		return nil, err
	}
	// Hard-NAT punching (internal/nat, hard.go): the host serves QUIC on
	// a spare socket a punch found the path on, as on its own.
	h.tlsConf, h.quicConf, h.budget = tlsConf, quicConf, budget
	if cfg.ListenSpare != nil {
		h.sock.ListenSpare = cfg.ListenSpare
	}
	h.sock.ServeSpare = h.serveSpare
	if cfg.Signal != "" && cfg.SignalOptions.UseWS() {
		// Nothing is sent until the bridge is needed.
		if err := h.openBridge(tlsConf, quicConf, budget); err != nil {
			h.ln.Close()
			h.sock.Close()
			return nil, err
		}
	}
	return h, nil
}

func (h *Host) openBridge(tlsConf *tls.Config, quicConf *quic.Config, budget *budget) error {
	var err error
	if h.wc, err = h.cfg.SignalOptions.NewBridge(h.log); err != nil {
		return err
	}
	if h.wsSock, err = nat.NewSocketWith(h.wc, nat.SocketOptions{StatelessResetKey: h.resetKey()}); err != nil {
		h.wc.Close()
		return err
	}
	h.wsSock.Transport().VerifySourceAddress = func(net.Addr) bool { return !budget.take() }
	if h.wsLn, err = h.wsSock.Transport().Listen(tlsConf, quicConf); err != nil {
		h.wsSock.Close()
		return err
	}
	return nil
}

// resetKey derives the QUIC stateless reset key of the host's sockets from
// its identity: an Ed25519 signature is deterministic, so a restarted host
// has the same key and its resets are recognised by the clients of its
// previous run, and only the holder of the identity key can make it.
func (h *Host) resetKey() *quic.StatelessResetKey {
	k := quic.StatelessResetKey(sha256.Sum256(h.identity.Sign([]byte("remohop host stateless reset key v1"))))
	return &k
}

// ID is the host's 9-digit ID, or "" before the first registration.
func (h *Host) ID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.id
}

// Registered is closed once the host has registered with the rendezvous
// server for the first time.
func (h *Host) Registered() <-chan struct{} { return h.registered }

// fixedPassword is the fixed password in force: the one given for this run,
// else the one in the config file.
func (h *Host) fixedPassword() string {
	if p := h.fixed.Load(); p != nil && *p != "" {
		return *p
	}
	return h.policy().fixed
}

// SetFixedPassword changes the password given for this run (Config.Password)
// while the host runs: the owner chose their own password in a front end, or
// went back to the temporary one (""). Sessions already open stay; logins
// from now on need the new password.
func (h *Host) SetFixedPassword(pw string) error {
	pw = auth.NormalizePassword(pw)
	if pw != "" {
		if err := auth.CheckPassword(pw); err != nil {
			return err
		}
	}
	h.fixed.Store(&pw)
	h.notify()
	return nil
}

// passwords returns the password(s) accepted right now. The temporary
// password is accepted when there is no fixed one, or when one-time
// passwords are on; a fixed password is accepted whenever it is set.
func (h *Host) passwords() (primary, alt string) {
	fixed := h.fixedPassword()
	if fixed != "" && !h.policy().otp {
		return fixed, ""
	}
	h.mu.Lock()
	temp := h.temp
	h.mu.Unlock()
	return temp, fixed
}

// primaryPassword is the auth.Server's PasswordGen hook: passwords' primary
// password, with the temporary password's generation if that is what it
// is, or 0 for the fixed password.
func (h *Host) primaryPassword() (string, uint64) {
	fixed := h.fixedPassword()
	if fixed != "" && !h.policy().otp {
		return fixed, 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.temp, h.tempGen
}

// Password is a password clients can log in with now, in canonical form:
// the temporary one if it is accepted, else the fixed one.
func (h *Host) Password() string {
	pw, _ := h.passwords()
	return pw
}

// PasswordMode names what Password is: "temporary" (one per run of the
// host), "one-time" (replaced after every login), "fixed", or
// "fixed+one-time".
func (h *Host) PasswordMode() string {
	fixed, otp := h.fixedPassword() != "", h.policy().otp
	switch {
	case fixed && otp:
		return "fixed+one-time"
	case fixed:
		return "fixed"
	case otp:
		return "one-time"
	}
	return "temporary"
}

// TempPassword returns the temporary password if one is accepted (formatted
// for display), and the password mode.
func (h *Host) TempPassword() (password, mode string) {
	mode = h.PasswordMode()
	if mode == "fixed" {
		return "", mode
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return auth.FormatPassword(h.temp), mode
}

// RotatePassword replaces the temporary password.
func (h *Host) RotatePassword() error {
	pw, err := auth.GeneratePassword()
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.temp = pw
	h.tempGen++
	h.mu.Unlock()
	h.notify()
	return nil
}

// SetTempPassword replaces the temporary password with pw, given in the
// internal form or the displayed form ("abcd-efgh"). An empty or malformed
// pw is an error and leaves the current password in place. Setting the
// password it already has changes nothing, so a login proving it meanwhile
// still succeeds.
func (h *Host) SetTempPassword(pw string) error {
	pw = auth.NormalizePassword(pw)
	if pw == "" {
		return errors.New("hostd: empty password")
	}
	if err := auth.CheckPassword(pw); err != nil {
		return err
	}
	h.mu.Lock()
	if h.temp == pw {
		h.mu.Unlock()
		return nil
	}
	h.temp = pw
	h.tempGen++
	h.mu.Unlock()
	h.notify()
	return nil
}

// PublicKey is the host's identity key.
func (h *Host) PublicKey() ed25519.PublicKey { return h.identity.Public() }

// Addr is the UDP address the host listens on.
func (h *Host) Addr() net.Addr { return h.sock.LocalAddr() }

// DirectAddrs lists the addresses at which the host can be dialled
// directly (`remohop ADDR:PORT ...`) by machines that can route to them.
func (h *Host) DirectAddrs() []netip.AddrPort { return h.sock.Candidates() }

// Tokens is the host's pairing-token store.
func (h *Host) Tokens() *auth.TokenStore { return h.tokens }

// Sessions returns the sessions currently open.
func (h *Host) Sessions() []*Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*Session, 0, len(h.sessions))
	for s := range h.sessions {
		out = append(out, s)
	}
	return out
}

// Run serves until ctx is cancelled, then closes every session and the
// socket. A Host cannot be restarted.
func (h *Host) Run(ctx context.Context) error {
	// No grant reaches into the config directory: it holds the grants
	// file, the tokens, the identity and the temporary password (see
	// grant.Protect). The process's own config directory is protected
	// too when the host was given another one: the CLI of the host's user
	// acts on it.
	defer grant.Protect(h.dir)()
	if d, err := config.Dir(); err == nil && d != h.dir {
		defer grant.Protect(d)()
	}
	if pm := h.startPortmap(); pm != nil {
		defer pm.Close() // deletes the mapping
	}
	// A restart a controller asked for runs on ctx: stopping the host drops
	// it, and Run returns only once its goroutine has.
	h.restarts.begin(ctx)
	defer h.restarts.end()
	var wg sync.WaitGroup
	if h.lanCapable() {
		wg.Go(func() { lan.Serve(ctx, h.lanInfo, h.log) })
	}
	if h.cfg.Signal != "" {
		wg.Go(func() { h.signalLoop(ctx) })
	}
	wg.Go(func() { h.revocationLoop(ctx) })
	if h.cfg.FrontOf == "" {
		// The host's account (remohop login): report in, keep account-trusted keys current.
		wg.Go(func() { account.RunHost(ctx, h.dir, h.log) })
		h.startExtensions(ctx, &wg)
	} else {
		// A front end is no host of its own: the account and the
		// extensions are the serving host's business. It may share
		// that host's directory.
		wg.Go(func() { h.frontLoop(ctx) })
	}
	if h.cfg.Control {
		wg.Go(func() { h.serveControl(ctx) })
	}
	if h.cfg.Front {
		wg.Go(func() { h.serveFront(ctx) })
	}

	h.spareMu.Lock()
	h.spareCtx = ctx
	h.spareMu.Unlock()
	var conns sync.WaitGroup
	if h.wsLn != nil {
		wg.Go(func() {
			for {
				q, err := h.wsLn.Accept(ctx)
				if err != nil {
					return
				}
				h.onBridge.Add(1)
				conns.Go(func() {
					defer h.onBridge.Add(-1)
					h.serveConn(ctx, q)
				})
			}
		})
	}
	for {
		q, err := h.ln.Accept(ctx)
		if err != nil {
			break
		}
		conns.Go(func() { h.serveConn(ctx, q) })
	}

	// Shutdown. Sessions are told why; handlers see their contexts end.
	h.ln.Close()
	if h.wsLn != nil {
		h.wsLn.Close()
	}
	defer h.audit.close()
	for _, s := range h.Sessions() {
		s.conn.CloseWithReason("host shutting down")
	}
	conns.Wait()
	h.spareMu.Lock()
	h.spareCtx = nil
	h.spareMu.Unlock()
	h.spares.Wait()
	wg.Wait()
	if h.wsSock != nil {
		h.wsSock.Close()
	}
	err := h.sock.Close()
	if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// startPortmap asks the router to forward the host's UDP port, so that
// clients whose NAT defeats hole punching can still reach it directly
// (internal/portmap). It runs in the background; the mapped address is
// offered to clients (Candidates, through mappedAddr) once the router has
// agreed. Not when turned off, not for a host without a rendezvous server
// (it is reached by address, normally on its LAN, and nothing would offer
// the mapped address), and not for a socket the caller handed in or one
// bound to loopback.
func (h *Host) startPortmap() *portmap.Mapper {
	if h.cfg.NoPortMap || h.cfg.Signal == "" || h.cfg.PacketConn != nil || !portmap.Allowed(h.dir) {
		return nil
	}
	ua, ok := h.sock.LocalAddr().(*net.UDPAddr)
	if !ok || ua.Port <= 0 || ua.Port > 65535 {
		return nil
	}
	if ip := ua.AddrPort().Addr().Unmap(); ip.IsLoopback() || (!ip.IsUnspecified() && !ip.Is4()) {
		return nil
	}
	pm := portmap.Start(portmap.Config{Port: uint16(ua.Port), Logger: h.log, OnChange: h.notify})
	h.portmap.Store(pm)
	return pm
}

// lanCapable reports whether the host can be found on the local network
// (internal/lan): it accepts direct connections there. Not when turned off
// for this run, not on a socket the caller handed in, and not when bound to
// a loopback address or to an IPv6 one (discovery offers IPv4 addresses).
// The lan-discovery setting is read at each question (lanInfo).
func (h *Host) lanCapable() bool {
	if h.cfg.NoLANDiscovery || h.cfg.PacketConn != nil {
		return false
	}
	ua, ok := h.sock.LocalAddr().(*net.UDPAddr)
	if !ok || ua.Port <= 0 || ua.Port > 65535 {
		return false
	}
	ip := ua.AddrPort().Addr().Unmap()
	return !ip.IsLoopback() && (ip.IsUnspecified() || ip.Is4())
}

// lanInfo is what the host tells the local network about itself, and
// whether its owner lets it answer now. Nothing in it is secret.
func (h *Host) lanInfo() (lan.Info, bool) {
	p := h.policy()
	if !p.lan {
		return lan.Info{}, false
	}
	ua := h.sock.LocalAddr().(*net.UDPAddr)
	name := p.name
	if name == "" {
		host, _ := os.Hostname()
		name = auth.CleanText(host, auth.MaxTokenName)
	}
	return lan.Info{Name: name, ID: h.ID(), Fingerprint: auth.Fingerprint(h.PublicKey()),
		Port: uint16(ua.Port), Addr: ua.AddrPort().Addr()}, true
}

// mappedAddr is the socket's Mapped hook: the public address the router
// forwards to the host's port, unless the rendezvous server sees the host
// at another public IPv4 address. Then the router is behind another NAT
// (carrier-grade NAT, most likely), its "public" address reaches nobody,
// and offering it would only cost the client a candidate.
func (h *Host) mappedAddr() netip.AddrPort {
	pm := h.portmap.Load()
	if pm == nil {
		return netip.AddrPort{}
	}
	m, ok := pm.Mapping()
	if !ok {
		return netip.AddrPort{}
	}
	return offerMapped(m.External, h.reflexive.Load())
}

// offerMapped is mappedAddr's rule: the router's public address and port,
// unless the server saw the host (reflexive, nil before the first
// registration) at another public IPv4 address.
func offerMapped(external netip.AddrPort, reflexive *netip.AddrPort) netip.AddrPort {
	if reflexive != nil && reflexive.Addr().Is4() && reflexive.Addr() != external.Addr() {
		return netip.AddrPort{}
	}
	return external
}

func (h *Host) notify() {
	h.mu.Lock()
	fn, record := h.onChange, h.record
	h.mu.Unlock()
	select {
	case h.frontWake <- struct{}{}: // a front end's password may have changed
	default:
	}
	if record != nil {
		record()
	}
	if fn != nil {
		fn()
	}
}

// signalLoop keeps the host registered for as long as it runs. Losing the
// rendezvous server never affects sessions already established: they are
// separate QUIC connections that merely share the socket.
func (h *Host) signalLoop(ctx context.Context) {
	const minBackoff, maxBackoff = time.Second, time.Minute
	backoff := minBackoff
	// next is a registration made while the last one was served: over
	// UDP, by a host that was registered through the bridge (udpAgain).
	var next *registration
	for ctx.Err() == nil {
		wasOnline, err := h.signalOnce(ctx, next)
		h.mu.Lock()
		next, h.nextSig = h.nextSig, nil
		h.mu.Unlock()
		if ctx.Err() != nil {
			if next != nil {
				next.c.Close()
			}
			return
		}
		if wasOnline {
			backoff = minBackoff
		}
		if next != nil {
			continue // it is registered already: nothing to wait for
		}
		wait := retryWait(backoff, err)
		h.log.Warn("not connected to the rendezvous server; retrying", "server", h.cfg.Signal, "in", wait.Round(100*time.Millisecond), "err", err)
		if e, ok := errors.AsType[*signal.Error](err); ok && e.RetryAfter > 0 {
			// The server asked for the wait: no network change shortens it.
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
		} else if h.waitForNetwork(ctx, wait) {
			h.log.Info("the network changed; trying the rendezvous server again")
			backoff = minBackoff
			continue
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// networkCheckEvery is how often a host that waits to register looks
// whether its network changed. A variable for tests.
var networkCheckEvery = 2 * time.Second

// waitForNetwork waits for d, or until this machine's addresses change,
// and reports whether they did. A host that starts with the computer, or
// wakes with it, is often there before the network is; its attempts fail
// and grow apart, up to a minute, and it would stay offline for that long
// with a network that works.
func (h *Host) waitForNetwork(ctx context.Context, d time.Duration) (changed bool) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	tick := time.NewTicker(networkCheckEvery)
	defer tick.Stop()
	before := signal.NetworkPrint(h.sock.Locals())
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		case <-tick.C:
			if now := signal.NetworkPrint(h.sock.Locals()); now != before && now != "" {
				return true
			}
		}
	}
}

// retryWait is how long to wait before the next attempt to reach the
// rendezvous server: the current backoff, or longer if the server asked for
// that, plus jitter so hosts that lost the server together do not all come
// back in the same instant. What the server asks for is honoured only up
// to signal.MaxRetryAfter, whatever it says and whoever is speaking in its
// name: staying reachable must not depend on a rendezvous server's word.
func retryWait(backoff time.Duration, err error) time.Duration {
	wait := backoff
	if e, ok := errors.AsType[*signal.Error](err); ok && e.RetryAfter > wait {
		wait = min(e.RetryAfter, signal.MaxRetryAfter)
	}
	return wait + time.Duration(rand.Int64N(int64(wait)/4+1))
}

// dialSignal connects to the rendezvous server: over UDP from the host's
// socket and, if that is blocked (or the transport says so), through the
// websocket bridge. It returns the client and the socket it runs on.
func (h *Host) dialSignal(ctx context.Context) (*signal.Client, *nat.Socket, error) {
	const full = 15 * time.Second
	opts := h.cfg.SignalOptions
	var udpErr error
	if opts.UseUDP() {
		// Over UDP, unless UDP stays silent while the bridge answers
		// (signal.DialOrBridge); the bridge is the host's own, h.wc.
		if h.wc == nil {
			opts.WS = ""
		}
		c, wc, err := signal.DialOrBridge(ctx, h.sock, h.cfg.Signal, opts, full, h.wc, h.log)
		if wc == nil {
			return c, h.sock, err
		}
		udpErr = err
		h.log.Debug("rendezvous server not reachable over UDP; going through its websocket bridge", "err", err)
	}
	if h.wc == nil {
		return nil, nil, errors.New("no websocket bridge configured")
	}
	dctx, cancel := context.WithTimeout(ctx, full)
	defer cancel()
	c, err := signal.DialBridge(dctx, h.wsSock, h.wc, opts)
	if err != nil && udpErr != nil {
		err = fmt.Errorf("over UDP: %v; %w", udpErr, err)
	}
	return c, h.wsSock, err
}

// registration is a rendezvous connection the host is registered on.
type registration struct {
	c       *signal.Client
	sock    *nat.Socket // the socket c runs on
	reg     *signal.Registration
	natType nat.Type
}

// register puts the host online through c, which runs on sock.
func (h *Host) register(ctx context.Context, c *signal.Client, sock *nat.Socket) (*registration, error) {
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// The NAT is measured while connecting, and the result is in hand
	// before registering makes us reachable: every answer to an offer
	// carries it, and it must not be taken while a punch is in progress.
	// A measurement that got no answer does not erase an earlier one.
	natType := c.NATType()
	c.OnRelay = func(nonce []byte, relay netip.AddrPort) error { return h.onRelay(sock, nonce, relay) }
	reg, err := c.Register(dctx, h.identity)
	if err != nil {
		return nil, err
	}
	return &registration{c: c, sock: sock, reg: reg, natType: natType}, nil
}

// signalOnce runs one rendezvous connection from dial to disconnect, or,
// given a registration that is in place already (udpAgain), from there.
func (h *Host) signalOnce(ctx context.Context, r *registration) (wasOnline bool, err error) {
	moved := r != nil
	if r == nil {
		c, sock, err := h.dialSignal(ctx)
		if err != nil {
			return false, err
		}
		if r, err = h.register(ctx, c, sock); err != nil {
			c.Close()
			return false, err
		}
	}
	c, reg, natType := r.c, r.reg, r.natType
	defer c.Close()
	bridged := c.Bridged()

	h.mu.Lock()
	first := h.id == ""
	changed := h.id != reg.ID
	h.id, h.online, h.viaWS, h.sigc = reg.ID, true, bridged, c
	if natType != nat.TypeUnknown {
		h.natType = natType
	}
	h.mu.Unlock()
	h.log.Debug("NAT type", "type", natType)
	if first {
		close(h.registered)
	}
	if !bridged {
		r := reg.Reflexive
		h.reflexive.Store(&r)
	}
	if pm := h.portmap.Load(); pm != nil {
		if m, ok := pm.Mapping(); ok && !bridged && reg.Reflexive.Addr().Is4() && m.External.Addr() != reg.Reflexive.Addr() {
			h.log.Debug("router port mapping not offered: the router's public address is not the one the rendezvous server sees (another NAT in front of it?)",
				"router", m.External.Addr(), "public_addr", reg.Reflexive.Addr())
		}
		if !first {
			// Registering again: the network may have changed, or the
			// machine woken from sleep. Check the mapping now.
			pm.Refresh()
		}
	}
	if bridged {
		h.log.Info("registered with the rendezvous server through its websocket bridge (UDP to it is blocked; clients will come through the relay)",
			"id", signal.FormatID(reg.ID), "bridge", h.wc.URL())
	} else {
		// The first time, the banner of `remohop host` (or the app)
		// shows the ID already; later ones (a new network, a wake from
		// sleep) are news.
		level := slog.LevelInfo
		if first {
			level = slog.LevelDebug
		}
		h.log.Log(ctx, level, "registered with the rendezvous server", "id", signal.FormatID(reg.ID), "server", h.cfg.Signal, "public_addr", reg.Reflexive)
	}
	if prev := noteID(h.dir, h.cfg.Signal, reg.ID); prev != "" {
		h.log.Warn("the rendezvous server assigned a different ID", "id", signal.FormatID(reg.ID), "previous", signal.FormatID(prev))
		h.audit.add("id-changed", "server", h.cfg.Signal, "id", reg.ID, "previous", prev)
	} else if changed && !first {
		h.log.Warn("the rendezvous server assigned a different ID", "id", signal.FormatID(reg.ID))
	}
	h.notify()
	defer func() {
		h.mu.Lock()
		// Not offline if the registration has only moved (udpAgain): the
		// next one is in place, and says so in a moment.
		moving := h.nextSig != nil
		if !moving {
			h.online, h.viaWS, h.sigc = false, false, nil
		}
		h.mu.Unlock()
		if !moving {
			h.notify()
		}
	}()
	// What runs beside this registration, and ends with it.
	sctx, stop := context.WithCancel(ctx)
	var beside sync.WaitGroup
	defer func() {
		stop()
		beside.Wait()
	}()
	switch {
	case bridged && h.cfg.SignalOptions.UseUDP():
		beside.Go(func() { h.udpAgain(ctx, sctx, c) })
	case moved && h.wc != nil:
		beside.Go(func() { h.keepBridgeClosed(sctx) })
	}

	err = c.ServeOffers(ctx, func(o signal.Offer) signal.Answer { return h.onOffer(o, bridged) })
	if err == nil || ctx.Err() == nil {
		if cause := c.Err(); cause != nil {
			err = cause
		}
	}
	return true, err
}

// A host that registered through the websocket bridge used to stay there
// until that connection ended, which can be days: every client came
// through the relay, over TCP, and none had a direct path. UDP need not be
// blocked for a host to end up on the bridge. It is enough that the
// handshake's packets were lost when the host registered, or that the
// network was not ready (a VPN that came up a moment later, a router that
// had just restarted). So a bridged host looks again: after udpAgainFirst
// and then at growing intervals up to udpAgainMax, it dials the rendezvous
// server over UDP beside the registration it has. Where UDP is blocked
// that costs a few packets that get no answer.
//
// When the dial succeeds the host registers on it. The server puts the
// new registration in the place of the old one, so the host is online
// throughout, and clients connect directly from then on. A connection that
// runs through the bridge would end with it, so the host moves only while
// the bridge is quiet (bridgeQuiet), and closes the websocket once it has
// (keepBridgeClosed).
var (
	udpAgainFirst = 30 * time.Second
	udpAgainMax   = 10 * time.Minute
	// udpAgainQuiet is how long ago the last introduction must be: the
	// client of a later one may still be on its way through the bridge.
	udpAgainQuiet = 30 * time.Second
	// udpAgainDial is how long the dial over UDP may take. Nobody waits
	// for it, so it has longer than a dial that someone does.
	udpAgainDial = 10 * time.Second
)

// udpAgain moves a host that is registered through the bridge, on bridged,
// to UDP when UDP reaches the rendezvous server after all. It waits and
// dials for as long as serving lasts (the bridged registration); once a
// connection over UDP is there, registering on it is seen through within
// ctx, because the server may already have made it the host's own.
func (h *Host) udpAgain(ctx, serving context.Context, bridged *signal.Client) {
	wait := udpAgainFirst
	for {
		t := time.NewTimer(wait + time.Duration(rand.Int64N(int64(wait)/4+1)))
		select {
		case <-serving.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if !h.bridgeQuiet() {
			wait = udpAgainFirst // soon again: it need only fall quiet
			continue
		}
		r, err := h.registerOverUDP(ctx, serving)
		if err != nil {
			if serving.Err() != nil {
				return
			}
			wait = min(wait*2, udpAgainMax)
			h.log.Debug("looked whether UDP reaches the rendezvous server by now; staying on its websocket bridge", "err", err, "again_in", wait)
			continue
		}
		h.mu.Lock()
		h.nextSig = r
		h.mu.Unlock()
		h.log.Info("UDP reaches the rendezvous server after all: registered over it, and clients connect directly again instead of through the relay",
			"server", h.cfg.Signal, "public_addr", r.reg.Reflexive)
		// The server has closed it already; this is for us not to wait
		// until that is heard of.
		bridged.Close()
		return
	}
}

var errBridgeInUse = errors.New("a client is connecting through the websocket bridge")

// registerOverUDP dials the rendezvous server from the host's own socket
// and registers there, unless the bridge is in use by then.
func (h *Host) registerOverUDP(ctx, serving context.Context) (*registration, error) {
	opts := h.cfg.SignalOptions
	opts.WS = "" // UDP or not at all
	dctx, cancel := context.WithTimeout(serving, udpAgainDial)
	defer cancel()
	c, err := signal.Dial(dctx, h.sock, h.cfg.Signal, opts)
	if err != nil {
		return nil, err
	}
	if !h.bridgeQuiet() {
		c.Close()
		return nil, errBridgeInUse
	}
	r, err := h.register(ctx, c, h.sock)
	if err != nil {
		c.Close()
		return nil, err
	}
	return r, nil
}

// bridgeQuiet reports whether nobody is connected through the websocket
// bridge or about to be: no connection that came through it is open, and
// the host has answered no introduction for udpAgainQuiet.
func (h *Host) bridgeQuiet() bool {
	if h.onBridge.Load() != 0 {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, in := range h.offers {
		if time.Since(in.at) < udpAgainQuiet {
			return false
		}
	}
	return true
}

// keepBridgeClosed closes the websocket of the bridge, which a host that
// has moved to UDP would keep open for nothing, once nobody uses it (a
// client that was introduced as the host moved may). A last packet of a
// connection that ran through the bridge opens the websocket anew, since
// writing to it does, so this looks a few more times before it is done.
// The bridge stays usable: registering through it another time opens it.
func (h *Host) keepBridgeClosed(ctx context.Context) {
	for closed := 0; closed < 4; {
		switch {
		case !h.bridgeQuiet():
			closed = 0
		case h.wc.Connected():
			h.wc.Disconnect()
			closed = 0
		default:
			closed++
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(udpAgainQuiet / 2):
		}
	}
}

// onRelay attaches the host to a relay the rendezvous server opened for a
// client whose punch failed. Only for an introduction this host answered
// moments ago, and only if its owner has not turned relaying off. Being
// attached grants the relay nothing: whoever arrives through it must log in
// like anybody else, over a TLS connection the relay cannot be party to.
func (h *Host) onRelay(sock *nat.Socket, nonce []byte, relay netip.AddrPort) error {
	h.mu.Lock()
	in, known := h.offers[string(nonce)]
	delete(h.offers, string(nonce))
	h.mu.Unlock()
	if !known || time.Since(in.at) > time.Minute {
		return errors.New("no such introduction")
	}
	if !signal.RelayAllowed(h.dir) {
		h.log.Info("refused a relayed connection (relay is off)", "relay", relay)
		return errors.New("relay is off")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := sock.BindRelay(ctx, relay, nonce, nat.RoleHost); err != nil {
		return err
	}
	h.noteRelay(relay, in.client)
	h.log.Info("no direct path to a client; accepting it through a relay of the rendezvous server", "relay", relay, "client", in.client)
	return nil
}

// introduction is an offer the host answered: when, and the client's
// public address as the rendezvous server saw it (invalid if it said
// none).
type introduction struct {
	at     time.Time
	client netip.Addr
}

// relayed is a relay address bound for one client: since when, and that
// client's public address (from its introduction).
type relayed struct {
	at     time.Time
	client netip.Addr
}

// noteRelay records that connections from relay come from client.
func (h *Host) noteRelay(relay netip.AddrPort, client netip.Addr) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for addr, r := range h.relays {
		if time.Since(r.at) > 24*time.Hour {
			delete(h.relays, addr)
		}
	}
	h.relays[relay] = relayed{at: time.Now(), client: client}
}

// loginSource is the address a connection from remote counts as for the
// login limits (auth.Limiter, the login gate) and refusal summaries. A
// relayed connection arrives from the rendezvous server's relay, which
// every relayed (and websocket-bridged) client shares: it counts as the
// client the relay was bound for, so that one stranger's failed guesses
// do not lock out every relayed login. Without such a record it is the
// address the connection comes from.
func (h *Host) loginSource(remote netip.AddrPort) netip.AddrPort {
	h.mu.Lock()
	r, ok := h.relays[remote]
	h.mu.Unlock()
	if ok && r.client.IsValid() {
		return netip.AddrPortFrom(r.client.Unmap().WithZone(""), 0)
	}
	return remote
}

// predictRefreshTime bounds how long an offer waits for the port prediction
// to be brought up to date (nat.Socket.RefreshPrediction); without an
// answer by then the old one is used.
const predictRefreshTime = 300 * time.Millisecond

// onOffer reacts to an introduction: start punching towards the client and
// tell it where we are. bridged says we are registered through the
// websocket bridge; then, as when the client is, nothing can be punched
// and the client comes through the relay.
func (h *Host) onOffer(o signal.Offer, bridged bool) signal.Answer {
	start := time.Now()
	// The session expires on its own; the client's QUIC connection, if
	// the punch works, simply shows up at the listener.
	punch := !bridged && !o.Peer.Bridged
	hard := false // we take part in hard-NAT punching for this one
	if punch {
		jointPeer := o.Peer.NAT == nat.TypeSymmetric && o.Peer.Prediction.Valid() && o.Peer.HardNAT
		if _, ok := h.sock.Prediction(); ok && (o.Peer.NAT == nat.TypeCone || o.Peer.NAT == nat.TypeNone || jointPeer) {
			// The client will probe the ports our symmetric NAT is
			// predicted to use next (or, behind a symmetric NAT of its
			// own that is predictable too, one of them: see
			// internal/nat, joint.go). The measurement may be hours old;
			// bring it up to date first (a round trip to the server at
			// most), before the punch itself takes the next port.
			ctx, cancel := context.WithTimeout(context.Background(), predictRefreshTime)
			h.sock.RefreshPrediction(ctx)
			cancel()
		}
		sess, err := h.sock.PunchWith(nat.PunchConfig{Nonce: o.Nonce, Role: nat.RoleHost, Remote: o.Peer.Candidates(),
			Lifetime: nat.DefaultPunchTime + 5*time.Second, Predicted: o.Peer.Prediction,
			PeerNAT: o.Peer.NAT, PeerHard: o.Peer.HardNAT, Observed: o.Peer.Reflexive})
		if err != nil {
			h.log.Warn("declined a connection request", "from", o.Peer.Reflexive, "err", err)
			return signal.Answer{Decline: "host is busy"}
		}
		// Not if the punch could not take part after all: too many
		// at once, or no spares to be had (see internal/nat, hard.go).
		hard = sess.Hard()
	}
	h.mu.Lock()
	natType := h.natType
	for k, in := range h.offers {
		if time.Since(in.at) > time.Minute {
			delete(h.offers, k)
		}
	}
	h.offers[string(o.Nonce)] = introduction{at: time.Now(), client: o.Peer.Reflexive.Addr()}
	h.mu.Unlock()
	h.log.Debug("connection request", "from", o.Peer.Reflexive, "client_nat", o.Peer.NAT, "client_hard_nat", o.Peer.HardNAT, "hard_nat", hard,
		"client_bridged", o.Peer.Bridged, "bridged", bridged, "answer_after", time.Since(start).Round(time.Millisecond).String())
	if !punch {
		return signal.Answer{NAT: natType}
	}
	return signal.Answer{Local: h.sock.Candidates(), NAT: natType, HardNAT: hard}
}

// spareIdle is how long a spare socket that hard-NAT punching found the
// path on waits for a connection: first, and again after the last one on
// it has ended (a client that logs in again after a wrong password dials
// the same path once more).
const spareIdle = 15 * time.Second

// serveSpare is the socket's ServeSpare: it serves QUIC on the spare pc as
// on the host's own socket, until no connection has run on it for
// spareIdle, then closes it. A spare taken over for a path the client did
// not use is closed after spareIdle.
func (h *Host) serveSpare(pc net.PacketConn) (*nat.Socket, error) {
	h.spareMu.Lock()
	defer h.spareMu.Unlock()
	ctx := h.spareCtx
	if ctx == nil {
		return nil, errors.New("host is not running")
	}
	sock, err := nat.NewSocketWith(pc, nat.SocketOptions{StatelessResetKey: h.resetKey()})
	if err != nil {
		return nil, err
	}
	sock.Transport().VerifySourceAddress = func(net.Addr) bool { return !h.budget.take() }
	ln, err := sock.Transport().Listen(h.tlsConf, h.quicConf)
	if err != nil {
		sock.Close()
		return nil, err
	}
	// Under spareMu, so that Run's shutdown, which waits for these,
	// never waits while one is being added.
	h.spares.Go(func() {
		lctx, stop := context.WithCancel(ctx)
		defer stop()
		var mu sync.Mutex
		active := 0
		idle := time.AfterFunc(spareIdle, stop)
		var conns sync.WaitGroup
		for {
			q, err := ln.Accept(lctx)
			if err != nil {
				break
			}
			mu.Lock()
			active++
			idle.Stop()
			mu.Unlock()
			conns.Go(func() {
				h.serveConn(ctx, q)
				mu.Lock()
				if active--; active == 0 {
					idle.Reset(spareIdle)
				}
				mu.Unlock()
			})
		}
		idle.Stop()
		conns.Wait()
		ln.Close()
		sock.Close()
	})
	return sock, nil
}

func (h *Host) serveConn(ctx context.Context, q *quic.Conn) {
	remote := netip.AddrPort{}
	if ua, ok := q.RemoteAddr().(*net.UDPAddr); ok {
		ap := ua.AddrPort()
		remote = netip.AddrPortFrom(ap.Addr().Unmap().WithZone(""), ap.Port())
	}
	// Relayed clients count as themselves, not as the relay (loginSource).
	source := h.loginSource(remote)
	slot := h.gate.enter(source.Addr(), func() { q.CloseWithError(closeBusy, "too many pending logins") })
	sess, relay, err := h.authenticate(ctx, q, remote, source.Addr(), slot)
	if err != nil {
		// Close first, then free the slot: whatever the connection holds
		// stays accounted for until it is really gone. The refusal is in
		// the close reason as well as in the reply on the stream, so the
		// client learns why even though we do not wait for the stream to
		// drain.
		if e, ok := errors.AsType[*auth.Error](err); ok {
			h.log.Warn("login rejected", "from", remote, "reason", e.Code)
			h.audit.addRefused(sourceKey(source), "login", "result", "refused", "reason", string(e.Code), "from", remote.String(), "identity", peerFingerprint(q))
			if auth.NeedsTOTPUpdate(e) {
				// The close reason carries no detail, and a client that
				// sees the close before the refusal on the stream would
				// say only "incompatible version". Give it a moment to
				// read the refusal (it says why: an update is needed for
				// the two-step check) and hang up itself. The refusal
				// costs its sender nothing (it comes before any guess),
				// so the wait must not hold a login slot, and only a few
				// connections wait at a time.
				select {
				case h.lingers <- struct{}{}:
					h.gate.leave(slot)
					select {
					case <-q.Context().Done():
					case <-time.After(versionLinger):
					case <-ctx.Done():
					}
					<-h.lingers
				default:
				}
			}
			q.CloseWithError(closeAuth, closeReason(e))
		} else {
			// A connection that goes away before saying anything is
			// normal: the client raced several paths and kept another.
			h.log.Debug("connection ended before login", "from", remote, "err", err)
			reason := ""
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
				// A client that is still there waited for a login that
				// was lost on the way. It is told so: a close without a
				// word sends its user looking for a fault on the host.
				reason = loginLateReason
			}
			q.CloseWithError(closeNormal, reason)
		}
		h.gate.leave(slot)
		return
	}
	h.gate.leave(slot)
	if relay != nil {
		// The front end's client: it is welcomed, and the front end
		// serves it.
		h.relay(ctx, relay, remote)
		return
	}
	h.serveSession(sess, q)
}

// serveSession serves an admitted session until it ends. q is the client's
// connection, or nil for a session another host relays here (front.go).
//
// The session was set up and admitted (admit) before the client was
// welcomed; only now does it serve the streams the client opens.
func (h *Host) serveSession(sess *Session, q *quic.Conn) {
	remote := sess.Remote
	res, conn, label := sess.Auth, sess.conn, sess.conn.RemoteID()
	path := sess.Path()
	h.log.Info("session opened", "client", label, "identity", auth.Fingerprint(res.ClientKey), "from", remote, "auth", res.Kind, "path", path)
	loginFields := []string{"result", "accepted", "path", path}
	if res.TOTP {
		// That a two-step code was given, never the code.
		loginFields = append(loginFields, "totp", "yes")
	}
	h.audit.add("login", sess.fields(loginFields...)...)
	// Who is connected is part of the status (Status.Clients): the status
	// file follows it, and so does whoever shows it (the desktop app says
	// from it that this computer is being controlled).
	h.notify()
	if testHookSessionBuilt != nil {
		testHookSessionBuilt()
	}
	conn.Start()
	if path == "relayed" && q != nil {
		go h.followMove(sess, q)
	}
	go h.watchQuiet(sess, quietAfter, quietCheck)

	<-conn.Done()

	h.dropSession(sess)
	h.notify()
	h.log.Info("session closed", "client", label, "from", remote, "duration", time.Since(sess.Started).Round(time.Second), "reason", endReason(conn))
	h.audit.add("session-end", sess.fields("duration", time.Since(sess.Started).Round(time.Second).String())...)
	// Handlers undo what they set up once the session is gone (a USB
	// device goes back to its driver). Run waits for this goroutine, so
	// a host that is stopping does not exit under them.
	if !conn.WaitHandlers(handlerCleanup) {
		h.log.Warn("service handlers still running after the session closed", "client", label)
	}
}

// endReason says why a session ended, for the log: in the client's words
// if it hung up, else what became of the connection.
func endReason(c *peer.Conn) string {
	if reason, ok := peer.ClosedByPeer(c); ok {
		return "client: " + auth.CleanText(reason, 100)
	}
	if err := context.Cause(c.Context()); err != nil {
		return auth.CleanText(err.Error(), 200)
	}
	return ""
}

// admit is the final step of a login, after the credential has checked out
// and the owner has approved, and before the client is welcomed. It sets the
// session up completely (identity, grant guard or the mark of full access)
// on a connection that serves nothing yet, and then, in one step under
// h.mu, makes the last checks and registers the session:
//
//   - a granted session's grant is still active and still the one its
//     credential was issued for, and has a session to spare;
//   - a pairing token still exists;
//   - the password a password login proved is still the one in force, and
//     a one-time password is spent here, so that of several logins racing
//     with it exactly one gets in.
//
// A login refused here never serves a stream and is not recorded as
// accepted. On success the caller starts the connection once the client has
// been welcomed, or drops the session if that fails.
//
// m carries the session's streams: the client's own connection, or the hop
// to the host that relays a client to this one (front.go). path is how the
// client reaches the computer (Session.Path).
func (h *Host) admit(m peer.Mux, path string, remote netip.AddrPort, res *auth.Result, limit map[perm.Feature]bool) (*Session, error) {
	sess := &Session{Auth: res, Remote: remote, Started: time.Now(), host: h, tokenID: res.TokenID, grant: res.Grant, limit: limit,
		used: map[perm.Feature]bool{}, path: path}
	if a := authorizerFor(res.Scope); a != nil {
		// Admitted by an authorizer: the session stands on the grant it
		// gives this key, checked again below and at every use.
		g, _, ok := a.Grant(h, res.ClientKey)
		if !ok || !usableGrant(g) {
			h.log.Info("login refused at admission", "from", remote, "reason", "access through "+a.Name+" was withdrawn")
			return nil, &auth.Error{Code: auth.CodeDenied}
		}
		sess.authz, sess.grant = a, g.Name
	}
	label := "key " + auth.Fingerprint(res.ClientKey)
	if res.TokenName != "" {
		label = res.TokenName
	}
	conn := peer.New(m, peer.Options{Role: peer.RoleHost, RemoteID: label, Services: h.cfg.Services, Authorize: sess.authorize})
	sess.conn = conn
	conn.SetValue(sessionKey{}, sess)
	if sess.grant != "" {
		grant.Attach(conn, sessionGuard{sess})
	} else {
		grant.AttachFull(conn)
	}

	denied := func(err error) (*Session, error) {
		h.log.Info("login refused at admission", "from", remote, "reason", err)
		if sess.grant != "" {
			h.audit.addRefused(grantKey(sess.grant, res.ClientKey), "grant-refused", "from", remote.String(), "identity", auth.Fingerprint(res.ClientKey), "grant", sess.grant, "reason", err.Error())
		}
		return nil, &auth.Error{Code: auth.CodeDenied}
	}
	maxSessions := 0
	if sess.grant != "" {
		e, err := h.grantOf(sess.grant, res.TokenID, sess.authz, res.ClientKey)
		if err != nil {
			return denied(err)
		}
		maxSessions = e.g.MaxSessions
	}
	if res.Kind == auth.KindToken {
		// A restart pairing is used up here: of logins racing with it,
		// exactly one gets in, and nothing of it is left to depend on.
		restart, err := h.tokens.Use(res.TokenID, res.ClientKey)
		if err != nil {
			return nil, &auth.Error{Code: auth.CodeUnknownToken}
		}
		if restart {
			sess.tokenID, sess.restartPairing = "", true
			h.audit.add("restart-pairing-used", sess.fields()...)
		}
	}
	otp := h.policy().otp
	var next string
	if res.Kind == auth.KindPassword && res.PasswordGen != 0 && otp {
		var err error
		if next, err = auth.GeneratePassword(); err != nil {
			h.log.Error("could not replace the one-time password", "err", err)
			return nil, &auth.Error{Code: auth.CodeBusy}
		}
	}

	h.mu.Lock()
	if sess.grant != "" {
		if err := h.grantFullLocked(sess.grant, sess.authz, res.ClientKey, maxSessions); err != nil {
			h.mu.Unlock()
			return denied(err)
		}
	}
	if res.Kind == auth.KindPassword && res.PasswordGen != 0 {
		if res.PasswordGen != h.tempGen {
			// Replaced since the client proved it: spent by a login
			// that got here first, or changed by the owner.
			h.mu.Unlock()
			return nil, &auth.Error{Code: auth.CodeAuthFailed}
		}
		if next != "" {
			// One-time: spent by this login.
			h.temp = next
			h.tempGen++
		}
	}
	h.nextSession++
	sess.id = h.nextSession
	h.sessions[sess] = struct{}{}
	h.mu.Unlock()
	if next != "" {
		h.notify()
	}
	return sess, nil
}

// movedPoll is how often a relayed session's connection is checked for
// having moved to a direct path. A variable for tests.
var movedPoll = time.Second

// followMove notices when the client moves a relayed session to a direct
// path (QUIC connection migration: the client validates the new path, then
// switches to it, and quic-go follows on this side by itself) and updates
// the session's Path. The connection's remote address is the relay's until
// the switch; after it, the client's address on the new path.
func (h *Host) followMove(sess *Session, q *quic.Conn) {
	t := time.NewTicker(movedPoll)
	defer t.Stop()
	for {
		select {
		case <-q.Context().Done():
			return
		case <-t.C:
		}
		ua, ok := q.RemoteAddr().(*net.UDPAddr)
		if !ok {
			return
		}
		ap := ua.AddrPort()
		now := netip.AddrPortFrom(ap.Addr().Unmap().WithZone(""), ap.Port())
		if now == sess.Remote {
			continue
		}
		path := h.pathOf(now, false)
		if path == "relayed" {
			continue // onto another relay: not a move this side tracks
		}
		h.mu.Lock()
		sess.path = path
		h.mu.Unlock()
		h.log.Info("relayed session moved to a direct path after "+time.Since(sess.Started).Round(time.Second).String(),
			"client", sess.conn.RemoteID(), "from", now, "path", path)
		h.audit.add("path-change", sess.fields("path", path, "now-from", now.String())...)
		h.notify()
		return
	}
}

// dropSession removes a session from the live ones.
func (h *Host) dropSession(s *Session) {
	h.mu.Lock()
	delete(h.sessions, s)
	h.mu.Unlock()
}

// testHookSessionBuilt, set only by tests, runs in serveConn once a
// session's connection exists and before the session is ready to serve.
var testHookSessionBuilt func()

// handlerCleanup bounds how long a closed session's service handlers may
// take to clean up before the host stops waiting for them.
const handlerCleanup = 15 * time.Second

func peerFingerprint(q *quic.Conn) string {
	if key, err := auth.PeerKey(q.ConnectionState().TLS); err == nil {
		return auth.Fingerprint(key)
	}
	return ""
}

// pathOf classifies how a client at remote reaches this host.
func (h *Host) pathOf(remote netip.AddrPort, bridged bool) string {
	if bridged {
		// Arrived on the bridge socket: only relays are reachable there.
		return "relayed (websocket)"
	}
	ip := remote.Addr()
	h.mu.Lock()
	natType := h.natType
	_, relayed := h.relays[remote]
	h.mu.Unlock()
	switch {
	case relayed:
		return "relayed"
	case tailnet.InRange(ip) && len(tailnet.LocalAddrs()) > 0:
		return "tailnet" // both on a tailnet; see internal/tailnet
	case ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast():
		return "lan"
	case natType == nat.TypeNone:
		return "direct"
	}
	return "punched"
}

// closeReason encodes a login refusal for the QUIC close frame:
// "code" or "code:retry-after-milliseconds".
func closeReason(e *auth.Error) string {
	if e.RetryAfter > 0 {
		return string(e.Code) + ":" + strconv.FormatInt(e.RetryAfter.Milliseconds(), 10)
	}
	return string(e.Code)
}

// LoginRefusal recovers the reason a host closed a connection during login
// from the error a client got on it, or returns nil if the error is
// something else. A host refuses on the login stream and in the close
// frame; whichever the client sees first tells it the same thing. Like
// everything a host says before it has authenticated, the reason is taken
// from a fixed vocabulary and its retry time is clamped.
func LoginRefusal(err error) *auth.Error {
	ae, ok := errors.AsType[*quic.ApplicationError](err)
	if !ok || !ae.Remote {
		return nil
	}
	switch ae.ErrorCode {
	case closeBusy:
		return &auth.Error{Code: auth.CodeBusy}
	case closeAuth:
	default:
		return nil
	}
	code, retry, _ := strings.Cut(ae.ErrorMessage, ":")
	e := &auth.Error{}
	switch c := auth.Code(code); c {
	case auth.CodeAuthFailed, auth.CodeUnknownToken, auth.CodeUnknownKey, auth.CodeDenied, auth.CodeNoPassword, auth.CodeWrongHost, auth.CodeBusy, auth.CodeBadVersion,
		auth.CodeTOTPFailed, auth.CodeTOTPRequired:
		e.Code = c
	case auth.CodeLockedOut:
		e.Code = c
		ms, _ := strconv.ParseInt(retry, 10, 64)
		e.RetryAfter = time.Duration(min(max(ms, 0), auth.MaxRetryAfter.Milliseconds())) * time.Millisecond
	default:
		e.Code = auth.CodeProtocol
	}
	return e
}

// loginLateReason is what a client is told whose login did not arrive
// within the waits (loginWaits).
const loginLateReason = "the login did not arrive in time (is the network losing packets?)"

// LoginLate reports whether err, which a client got on a connection, is
// the host closing it because the login did not arrive within the host's
// waits: the host was there, and the login's messages or its answers were
// lost on the way. Nothing was decided about the credential.
func LoginLate(err error) bool {
	ae, ok := errors.AsType[*quic.ApplicationError](err)
	return ok && ae.Remote && ae.ErrorCode == closeNormal && ae.ErrorMessage == loginLateReason
}

// loginWaits is how long a connection whose round trip is rtt has to send
// its login hello, and then to finish the login.
//
// The two waits are slack for packets that get lost, and what a lost
// packet costs is the path's to say: QUIC sends it again after about three
// round trips, and after twice as long if that one is lost too. Two
// seconds are plenty where a round trip takes 50 ms. Through a relay on
// another continent it takes 600 ms and more, and there a hello that was
// lost once arrived as the two seconds ran out, or after them: with one
// packet in twenty lost, 3 of 43 relayed logins ended with the host
// hanging up on a client that had done nothing wrong (measured, 150 ms
// each way between the machines and the relay). So on a long path the
// waits are counted in round trips: ten for the hello, which is its first
// sending lost twice, and twelve for the rest.
//
// A longer wait gives nobody more room. What bounds connections that have
// not logged in is the gate (gate.go), which closes the oldest waiting one
// when a bound is reached, however long that one might still have had.
func loginWaits(rtt time.Duration) (hello, login time.Duration) {
	rtt = max(rtt, 0)
	hello = min(max(time.Duration(helloFloor.Load()), helloRounds*rtt), helloTimeoutMax)
	login = min(max(loginTimeout, loginRounds*rtt), loginTimeoutMax)
	return hello, login
}

// helloFloor is helloTimeout, in nanoseconds so that a test can change it.
var helloFloor atomic.Int64

func init() { helloFloor.Store(int64(helloTimeout)) }

// SetHelloTimeoutForTest sets the wait for a login's hello on a near path
// (helloTimeout), for tests of a client whose login is lost on the way;
// restore sets it back.
func SetHelloTimeoutForTest(d time.Duration) (restore func()) {
	old := helloFloor.Swap(int64(d))
	return func() { helloFloor.Store(old) }
}

// authenticate runs the login handshake on the connection's first stream
// and returns the session it admitted (see admit), set up but not started.
//
// src is the address the login counts as for the limits (loginSource).
func (h *Host) authenticate(ctx context.Context, q *quic.Conn, remote netip.AddrPort, src netip.Addr, slot *pending) (*Session, *frontRelay, error) {
	// The round trip is the handshake's: measured by now, and before
	// anything the client does on purpose can change it.
	helloWait, loginWait := loginWaits(q.ConnectionStats().SmoothedRTT)
	hctx, cancel := context.WithTimeout(ctx, helloWait)
	defer cancel()
	st, err := q.AcceptStream(hctx)
	if err != nil {
		return nil, nil, err
	}
	defer st.Close()
	st.SetDeadline(time.Now().Add(helloWait))
	hello, err := h.auth.ReadHello(st)
	if err != nil {
		return nil, nil, err
	}
	if !h.gate.promote(slot, hello.Kind()) {
		busy := &auth.Error{Code: auth.CodeBusy}
		auth.Reject(st, busy)
		return nil, nil, busy
	}

	binding, err := auth.HostBinding(q.ConnectionState().TLS, h.identity.Public())
	if err != nil {
		return nil, nil, err
	}
	lctx, cancel := context.WithTimeout(ctx, loginWait)
	defer cancel()
	st.SetDeadline(time.Now().Add(loginWait))
	var sess *Session
	var relay *frontRelay
	var limit map[perm.Feature]bool
	approve := func(res *auth.Result, announce func() error) error {
		if res.Guest != 0 {
			// The front end's password: its client, to ask about and
			// to serve (front.go). Like a client that waits for
			// approval, it has proven a credential and leaves the
			// login gate.
			h.gate.leave(slot)
			var err error
			relay, err = h.handOver(ctx, q, st, remote, res, announce)
			return err
		}
		if res.Grant != "" {
			if err := h.grantLogin(res); err != nil {
				h.log.Info("grant login refused", "from", remote, "grant", res.Grant, "reason", err)
				h.audit.addRefused(grantKey(res.Grant, res.ClientKey), "grant-refused", "from", remote.String(), "identity", auth.Fingerprint(res.ClientKey), "grant", res.Grant, "reason", err.Error())
				return err
			}
		}
		if h.policy().needsApproval(res) {
			// The client has proven its credential: it is no stranger any
			// more, and its wait is bounded by the approval timeout and
			// maxApprovals rather than by the login gate.
			h.gate.leave(slot)
			// As long as the longest wait (ExtendApproval) plus a moment
			// to say the answer: the configured AskTimeout is 0 for the
			// default.
			st.SetDeadline(time.Now().Add(askTimeout(h.cfg) + DefaultAskTimeout + loginWait))
			if err := announce(); err != nil {
				return err
			}
			d, err := h.ask(ctx, q.Context().Done(), res, remote)
			if err != nil {
				return err
			}
			if d.limited {
				limit = featureSet(d.features)
			}
		}
		var err error
		sess, err = h.admit(peer.QUICMux(q), h.pathOf(remote, wsdgram.IsBridge(q.LocalAddr())), remote, res, limit)
		return err
	}
	res, err := h.auth.Complete(lctx, st, hello, binding, src, approve)
	if err != nil {
		if sess != nil {
			// Admitted, but the client never heard: it is not in.
			h.dropSession(sess)
		}
		if relay != nil {
			h.dropRelay(relay)
		}
		return nil, nil, err
	}
	if relay != nil {
		return nil, relay, nil
	}
	if sess == nil || sess.Auth != res {
		return nil, nil, errors.New("login completed without admission")
	}
	return sess, nil, nil
}

// revocationLoop ends sessions whose pairing token has been revoked.
func (h *Host) revocationLoop(ctx context.Context) {
	t := time.NewTicker(revokeCheck)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		// Restart pairings that were never used go when they expire.
		if err := h.tokens.PruneExpired(); err != nil {
			h.log.Warn("could not remove expired restart pairings", "err", err)
		}
		for _, s := range h.Sessions() {
			id := s.currentTokenID()
			if id == "" {
				continue
			}
			if ok, err := h.tokens.Exists(id); err == nil && !ok {
				h.log.Info("closing session of a revoked pairing", "client", s.Auth.TokenName, "from", s.Remote)
				s.conn.CloseWithReason(ReasonPairingRevoked)
			}
		}
		// Grants expire, and are revoked or suspended from other
		// processes; their sessions end within one tick.
		h.enforceGrants()
		h.audit.flush()
	}
}

// budget is a token bucket.
type budget struct {
	mu     sync.Mutex
	tokens float64
	burst  float64
	every  time.Duration
	at     time.Time
}

func newBudget(burst int, every time.Duration) *budget {
	return &budget{tokens: float64(burst), burst: float64(burst), every: every, at: time.Now()}
}

func (b *budget) take() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	b.tokens = min(b.burst, b.tokens+float64(now.Sub(b.at))/float64(b.every))
	b.at = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
