package signal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/sysproxy"
	"github.com/readori/RemoHop/internal/wsdgram"
)

// Transports: how a peer reaches the rendezvous server.
const (
	// TransportAuto tries UDP and, if that gets no answer within
	// FallbackAfter and a websocket bridge is configured, the bridge.
	TransportAuto = "auto"
	TransportUDP  = "udp"
	TransportWS   = "ws"
)

// FallbackAfter is how long a UDP attempt may take at most before auto
// falls back to the websocket bridge. A rendezvous handshake normally
// completes in one or two round trips.
var FallbackAfter = 4 * time.Second

// A network without UDP used to cost every first dial the whole of
// FallbackAfter: the bridge was tried only once UDP had been given up. Now
// the two overlap (DialOrBridge). UDP runs alone for BridgeHeadStart, long
// enough that a network where it works never opens a websocket; then the
// bridge is connected alongside. A bridge that is up while UDP is still
// silent shows that the server is there and UDP is what does not get
// through, and UDP then has until udpGrace is over: at least
// MinUDPGrace from the start, and longer on a slow network, which shows in
// how long the bridge itself took (a websocket through TCP and TLS needs
// three round trips or more, the UDP handshake one). The bridge is only
// second best, since a session through it is relayed for its whole life,
// so UDP keeps the benefit of the doubt for that long and no longer.
//
// # A path that is slow is not a path that is blocked
//
// The grace is a guess at how long UDP can take where it works, and a path
// that loses packets beats it. The handshake's first flight is two packets
// that both have to arrive, sent again after 0.2, 0.6, 1.4 and 3 s; each
// sending needs a round trip to be answered, and with the first two or
// three lost the grace is over. Such a dial went to the bridge and stayed
// there: a client for the minutes it remembers that UDP did not work
// (wshint.go), a host for as long as its registration lasted, and every
// session meanwhile was relayed over TCP. So the grace ends UDP's wait
// only where UDP has shown nothing at all. The NAT measurement that runs
// beside the handshake asks the server with small packets, seven times in
// the first second (nat.Socket, reflectSent). One answer says that UDP
// gets there and back, and the handshake then keeps all of FallbackAfter.
// On a network that blocks UDP no answer comes and nothing changes; on one
// that lets small packets through and stops the handshake, the first dial
// takes FallbackAfter, and the ones after it go by what that one found.
//
// Variables for tests.
var (
	BridgeHeadStart = 300 * time.Millisecond
	MinUDPGrace     = time.Second
)

// udpGrace is how long after the start of a dial UDP may still answer once
// the bridge has connected, which took took.
func udpGrace(took time.Duration) time.Duration {
	return min(max(MinUDPGrace, BridgeHeadStart+2*took+400*time.Millisecond), FallbackAfter)
}

// Config keys for the websocket bridge.
const (
	SettingWS               = "signal-ws"
	SettingWSAccessID       = "signal-ws-access-id"
	SettingWSAccessSecretFn = "signal-ws-access-secret-file"
	SettingTransport        = "signal-transport"
)

// DefaultWS is the websocket bridge of the build-time default server
// (internal/dial.DefaultSignalWS); empty in source.
var DefaultWS string

func init() {
	config.RegisterSetting(config.Setting{
		Key: SettingWS,
		Help: "the rendezvous server's websocket bridge, wss://HOST[/PATH], used when UDP to the server is blocked " +
			"(only HTTPS gets out); see `remohop signal --help`",
		Validate: func(v string) error {
			_, err := wsdgram.ParseURL(v)
			return err
		},
	})
	config.RegisterSetting(config.Setting{
		Key:  SettingWSAccessID,
		Help: "Cloudflare Access service-token client ID for the websocket bridge (the secret goes in signal-ws-access-secret-file or REMOHOP_SIGNAL_WS_ACCESS_SECRET)",
		Validate: func(v string) error {
			if strings.ContainsAny(v, "\r\n\t ") || len(v) > 256 {
				return errors.New("malformed client ID")
			}
			return nil
		},
	})
	config.RegisterSetting(config.Setting{
		Key:  SettingWSAccessSecretFn,
		Help: "file holding the Cloudflare Access service-token client secret for the websocket bridge",
	})
	config.RegisterSetting(config.Setting{
		Key:     SettingTransport,
		Default: TransportAuto,
		Help:    "how to reach the rendezvous server: auto (UDP, else the websocket bridge), udp, or ws; REMOHOP_TRANSPORT overrides it",
		Validate: func(v string) error {
			_, err := parseTransport(v)
			return err
		},
	})
}

func parseTransport(v string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", TransportAuto:
		return TransportAuto, nil
	case TransportUDP:
		return TransportUDP, nil
	case TransportWS, "websocket", "wss":
		return TransportWS, nil
	}
	return "", fmt.Errorf("transport %q: use auto, udp or ws", v)
}

// bridgeSettings fills the websocket fields of opts from the environment
// and settings. useConfigWS says whether the configured signal-ws belongs
// to the server being used (it does not when --signal names another one).
func bridgeSettings(opts *Options, settings map[string]string, useConfigWS bool, defaultWS, addr string) error {
	mode := os.Getenv("REMOHOP_TRANSPORT")
	if mode == "" {
		mode = settings[SettingTransport]
	}
	var err error
	if opts.Transport, err = parseTransport(mode); err != nil {
		return fmt.Errorf("REMOHOP_TRANSPORT/%s: %w", SettingTransport, err)
	}
	switch {
	case os.Getenv("REMOHOP_SIGNAL_WS") != "":
		opts.WS = os.Getenv("REMOHOP_SIGNAL_WS")
	case useConfigWS && settings[SettingWS] != "":
		opts.WS = settings[SettingWS]
	case useConfigWS:
		opts.WS = defaultWS
	}
	if opts.WS == "" {
		// None configured for this server: the one it announced, or
		// the conventional place (bridge.go).
		dir, _ := config.Dir()
		findBridge(opts, dir, addr)
	}
	if opts.WS == "" {
		if opts.Transport == TransportWS {
			return errors.New("transport ws needs the server's websocket bridge: `remohop config set signal-ws wss://HOST/remohop/v1/udp` (or REMOHOP_SIGNAL_WS)")
		}
		return nil
	}
	u, err := wsdgram.ParseURL(opts.WS)
	if err != nil {
		return err
	}
	if opts.WSFound != "" {
		// The access token belongs to the bridge that was configured
		// with it, and goes nowhere else.
		return nil
	}
	id := os.Getenv("REMOHOP_SIGNAL_WS_ACCESS_ID")
	if id == "" {
		id = settings[SettingWSAccessID]
	}
	secret := os.Getenv("REMOHOP_SIGNAL_WS_ACCESS_SECRET")
	if secret == "" && settings[SettingWSAccessSecretFn] != "" {
		b, err := os.ReadFile(settings[SettingWSAccessSecretFn])
		if err != nil {
			return fmt.Errorf("%s: %w", SettingWSAccessSecretFn, err)
		}
		secret = strings.TrimSpace(string(b))
	}
	switch {
	case id != "" && secret == "":
		return errors.New("signal-ws-access-id is set but there is no secret: put it in a file named by signal-ws-access-secret-file, or in REMOHOP_SIGNAL_WS_ACCESS_SECRET")
	case id == "" && secret != "":
		return errors.New("a websocket access secret is set but no signal-ws-access-id")
	case id != "":
		if strings.ContainsAny(secret, "\r\n") || strings.ContainsAny(id, "\r\n") {
			return errors.New("malformed websocket access token")
		}
		if u.Scheme != "wss" {
			return errors.New("a websocket access token is only sent over wss://, not " + u.Scheme + "://")
		}
		opts.WSHeader = http.Header{"Cf-Access-Client-Id": {id}, "Cf-Access-Client-Secret": {secret}}
	}
	return nil
}

// UseUDP reports whether UDP is to be tried.
func (o Options) UseUDP() bool { return o.WS == "" || o.Transport != TransportWS }

// UseWS reports whether the websocket bridge is to be used, at once or as
// the fallback.
func (o Options) UseWS() bool { return o.WS != "" && o.Transport != TransportUDP }

// UDPWait is how long a UDP attempt may take, out of full: FallbackAfter
// when the bridge is the fallback.
func (o Options) UDPWait(full time.Duration) time.Duration {
	if o.UseWS() {
		return min(full, FallbackAfter)
	}
	return full
}

// NewBridge prepares the client end of the websocket bridge (it connects
// on first use), through the proxy the environment, the proxy setting or
// the system's settings name for it (internal/sysproxy).
func (o Options) NewBridge(log *slog.Logger) (*wsdgram.Conn, error) {
	return wsdgram.New(wsdgram.Options{URL: o.WS, Header: o.WSHeader, Logger: log, Proxy: sysproxy.ForURL})
}

// Display names the server for messages: addr, or the bridge when there
// is no UDP address.
func Display(addr string, o Options) string {
	if addr == "" {
		if u, err := wsdgram.ParseURL(o.WS); err == nil {
			return u.String()
		}
	}
	return addr
}

// DialBridge connects to the rendezvous server through its websocket
// bridge, from sock, a socket made on wc.
func DialBridge(ctx context.Context, sock *nat.Socket, wc *wsdgram.Conn, opts Options) (*Client, error) {
	if err := wc.Connect(ctx); err != nil {
		return nil, fmt.Errorf("rendezvous server's websocket bridge %s unreachable: %w", wc.URL(), err)
	}
	return Dial(ctx, sock, wc.ServerAddr().String(), opts)
}

// DialOrBridge dials the rendezvous server over UDP from sock, as Dial
// does, for at most full, and where a bridge may be used (opts.UseWS)
// finds out alongside whether to go through it instead (see
// BridgeHeadStart). It returns exactly one of:
//
//   - a client, over UDP;
//   - a bridge that is connected, with the reason UDP was given up: the
//     caller dials through it (DialBridge on a socket made on it) and owns
//     it. It is bridge if one was passed in, else one made here;
//   - an error: UDP failed and there is no bridge to go to. For a bridge
//     that was only guessed (Options.WSFound) the error is UDP's own.
//
// bridge, if not nil, is the caller's own bridge to use (a host keeps one
// for its life); it is connected but never closed here.
func DialOrBridge(ctx context.Context, sock *nat.Socket, addr string, opts Options, full time.Duration, bridge *wsdgram.Conn, log *slog.Logger) (*Client, *wsdgram.Conn, error) {
	debug := func(msg string, args ...any) {
		if log != nil {
			log.Debug(msg, args...)
		}
	}
	uctx, ucancel := context.WithTimeout(ctx, opts.UDPWait(full))
	defer ucancel()
	if !opts.UseWS() {
		c, err := Dial(uctx, sock, addr, opts)
		return c, nil, err
	}
	type dialed struct {
		c   *Client
		err error
	}
	start := time.Now()
	answered := sock.ReflectAnswers()
	udpCh := make(chan dialed, 1)
	go func() {
		c, err := Dial(uctx, sock, addr, opts)
		udpCh <- dialed{c, err}
	}()

	// The bridge: connected alongside once UDP has been silent for
	// BridgeHeadStart, or at once when UDP has already failed.
	wc, own := bridge, false
	bctx, bcancel := context.WithCancel(ctx)
	defer bcancel()
	var bridgeCh chan error
	var bridgeErr error
	var bridgeStart time.Time
	startBridge := func() {
		bridgeCh, bridgeStart = make(chan error, 1), time.Now()
		if wc == nil {
			var err error
			if wc, err = opts.NewBridge(log); err != nil {
				wc = nil
				bridgeCh <- err
				return
			}
			own = true
		}
		go func(wc *wsdgram.Conn) { bridgeCh <- wc.Connect(bctx) }(wc)
	}
	// drop gives the bridge up: UDP made it, or nothing did.
	drop := func() {
		bcancel()
		switch {
		case wc == nil || bridgeStart.IsZero():
		case own:
			wc.Close()
		default:
			wc.Disconnect() // the caller's: not left open for nothing
		}
	}
	bridgeUp := false
	head := time.NewTimer(BridgeHeadStart)
	defer head.Stop()
	var grace <-chan time.Time
	var udpErr error
	udpDone := false
	for {
		select {
		case <-head.C:
			if bridgeCh == nil && !udpDone {
				startBridge()
			}
		case err := <-bridgeCh:
			bridgeCh = nil
			if err != nil {
				bridgeErr = err
				debug("the rendezvous server's websocket bridge did not connect", "url", opts.WS, "found", opts.WSFound, "err", err)
				if udpDone {
					drop()
					return nil, nil, bridgeFailure(opts, udpErr, err)
				}
				continue // UDP has the rest of its time
			}
			bridgeUp = true
			if udpDone {
				return nil, wc, udpErr
			}
			wait := udpGrace(time.Since(bridgeStart)) - time.Since(start)
			t := time.NewTimer(max(wait, 0))
			defer t.Stop()
			grace = t.C
		case <-grace:
			grace = nil
			if sock.ReflectAnswers() != answered {
				// The server has answered over UDP: the NAT measurement
				// that runs beside the handshake got through and back.
				// UDP is not blocked here, the handshake is slow or lost
				// its packets, and it keeps the time it has (see
				// "A path that is slow is not a path that is blocked").
				debug("the rendezvous server answers over UDP, though the handshake has not finished; still waiting for it and not going to the websocket bridge",
					"after", time.Since(start).Round(time.Millisecond).String())
				continue
			}
			// The bridge answers and UDP does not: stop waiting for it.
			ucancel()
		case r := <-udpCh:
			if r.err == nil {
				drop()
				return r.c, nil, nil
			}
			udpDone, udpErr = true, r.err
			if ctx.Err() != nil || IsWrongServer(r.err) {
				drop()
				return nil, nil, r.err
			}
			if bridgeUp {
				debug("rendezvous server not reachable over UDP while its websocket bridge is; using the bridge",
					"after", time.Since(start).Round(time.Millisecond).String(), "err", r.err)
				return nil, wc, r.err
			}
			if bridgeErr != nil {
				drop()
				return nil, nil, bridgeFailure(opts, r.err, bridgeErr)
			}
			if bridgeCh == nil {
				startBridge()
			}
		case <-ctx.Done():
			drop()
			return nil, nil, ctx.Err()
		}
	}
}

// bridgeFailure is the error of a dial that got through neither way. A
// bridge that was only guessed need not exist, so its failure is a detail
// of UDP's; a configured or announced one that fails is the news.
func bridgeFailure(opts Options, udpErr, bridgeErr error) error {
	if opts.WSFound == BridgeGuessed {
		return fmt.Errorf("%w (nor was a websocket bridge found at %s: %v)", udpErr, opts.WS, bridgeErr)
	}
	return fmt.Errorf("rendezvous server's websocket bridge %s unreachable: %w (over UDP: %v)", Display("", opts), bridgeErr, udpErr)
}

// Connect dials the rendezvous server as opts say: over UDP from a socket
// that newUDP opens and, when that is not possible or gets no answer and
// a bridge is configured or found, through the bridge (DialOrBridge). It
// returns the client and the socket it runs on; the caller closes both,
// the client first.
func Connect(ctx context.Context, addr string, opts Options, newUDP func() (*nat.Socket, error), log *slog.Logger) (*Client, *nat.Socket, error) {
	var udpErr error
	var locals []netip.Addr // of the UDP socket, for the UDP-blocked hint
	var wc *wsdgram.Conn
	if opts.UseUDP() && addr != "" {
		sock, err := newUDP()
		if err != nil {
			return nil, nil, err
		}
		locals = sock.Locals()
		if opts.UseWS() && UDPBlocked(opts.HintDir, addr, locals) {
			sock.Close()
			udpErr = errors.New("UDP to it was blocked from this network moments ago")
			if log != nil {
				log.Debug("rendezvous server was not reachable over UDP from this network moments ago; going to its websocket bridge")
			}
		} else {
			var c *Client
			c, wc, err = DialOrBridge(ctx, sock, addr, opts, time.Hour, nil, log)
			if c != nil {
				return c, sock, nil
			}
			sock.Close()
			if wc == nil {
				return nil, nil, err
			}
			udpErr = err
		}
	}
	if !opts.UseWS() {
		return nil, nil, ErrNotConfigured
	}
	if wc == nil {
		var err error
		if wc, err = opts.NewBridge(log); err != nil {
			return nil, nil, err
		}
	}
	sock, err := nat.NewSocket(wc)
	if err != nil {
		wc.Close()
		return nil, nil, err
	}
	c, err := DialBridge(ctx, sock, wc, opts)
	if err != nil {
		sock.Close()
		SetUDPBlocked(opts.HintDir, addr, locals, false) // perhaps UDP works again
		if udpErr != nil {
			return nil, nil, fmt.Errorf("%v; %w", udpErr, err)
		}
		return nil, nil, err
	}
	if udpErr != nil {
		SetUDPBlocked(opts.HintDir, addr, locals, true)
	}
	return c, sock, nil
}
