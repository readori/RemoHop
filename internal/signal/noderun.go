package signal

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/quic-go"
)

// NodeConfig configures a relay node (RunNode; nodes.go has the protocol).
type NodeConfig struct {
	// Server is the rendezvous server, "host[:port]", and Pin its key,
	// which the node insists on: a node that would relay for whoever
	// answers in the server's name would lend its bandwidth to anybody.
	Server string
	Pin    ed25519.PublicKey
	// Identity is the node's key, which the server's --relay-nodes list
	// must name.
	Identity *auth.Identity
	// Conn is the node's UDP socket: its connection to the server comes
	// from it, and it answers reflect requests, so that the address the
	// server sees it at is the one peers measure their round trips to.
	Conn net.PacketConn
	// Listen opens the UDP socket of one relayed session, on the same
	// address as Conn. Default: an ephemeral port on all interfaces.
	Listen func() (net.PacketConn, error)
	// PublicAddr, if set, is where peers are to reach the node, for a
	// node behind a 1:1 NAT or with several addresses: the address its
	// reflect requests and relay ports are reachable at (a port of 0: the
	// port of Conn). The server uses it only if its list pins no other
	// address and it can reach the node there.
	PublicAddr netip.AddrPort
	// MaxSessions bounds concurrent sessions (default 64); Rate caps each
	// session in bytes per second (default 1,000,000) whatever the server
	// asks; TotalRate is the budget of all together (default 5,000,000).
	MaxSessions, Rate, TotalRate int
	// Logger receives operational events; nil discards them.
	Logger *slog.Logger
	// OnState, if set, is told each time the node is up with the server
	// (err nil) or has lost it or been refused (err says why).
	OnState func(err error)
}

func (c *NodeConfig) defaults() {
	if c.Listen == nil {
		c.Listen = func() (net.PacketConn, error) { return net.ListenPacket("udp", ":0") }
	}
	if c.MaxSessions <= 0 {
		c.MaxSessions = 64
	}
	c.MaxSessions = min(c.MaxSessions, maxNodeSessions)
	if c.Rate <= 0 {
		c.Rate = 1_000_000
	}
	if c.TotalRate <= 0 {
		c.TotalRate = 5_000_000
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
}

// Bounds on what a server may ask of a session's idle timeout.
const (
	minNodeIdle = 5 * time.Second
	maxNodeIdle = 10 * time.Minute
)

// ErrNodeRefused is a node the server does not take (its key is not
// listed); RunNode keeps trying, as the list may change.
var ErrNodeRefused = errors.New("the rendezvous server does not take this relay node")

// RunNode runs a relay node until ctx ends: it keeps a connection to its
// rendezvous server, reconnecting when it is lost, and serves the relay
// sessions the server hands it. Sessions outlive a lost connection by
// nodeGrace (nodes.go). It closes cfg.Conn before returning.
func RunNode(ctx context.Context, cfg NodeConfig) error {
	cfg.defaults()
	if len(cfg.Pin) != ed25519.PublicKeySize {
		return errors.New("a relay node needs the rendezvous server's key")
	}
	if cfg.Identity == nil {
		return errors.New("a relay node needs a key")
	}
	defer cfg.Conn.Close()
	tr := &quic.Transport{Conn: cfg.Conn}
	defer tr.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Peers measure their round trips to the node here.
	go nat.ServeReflectQUIC(ctx, tr, 0)
	st := newNodeState(ctx, &cfg)
	defer st.wg.Wait()
	defer cancel()
	backoff := time.Second
	for {
		up, err := runNodeOnce(ctx, tr, &cfg, st)
		if ctx.Err() != nil {
			return nil
		}
		st.lost()
		if up {
			backoff = time.Second
		}
		if cfg.OnState != nil {
			cfg.OnState(err)
		}
		wait := backoff
		if e, ok := errors.AsType[*Error](err); ok && e.RetryAfter > wait {
			wait = min(e.RetryAfter, MaxRetryAfter)
		}
		cfg.Logger.Warn("relay node: not connected to the rendezvous server; retrying", "server", cfg.Server, "in", wait, "err", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// runNodeOnce runs one connection to the server, from dial to loss.
func runNodeOnce(ctx context.Context, tr *quic.Transport, cfg *NodeConfig, nst *nodeState) (up bool, err error) {
	host, port, err := SplitAddr(cfg.Server)
	if err != nil {
		return false, err
	}
	ua, err := nat.ResolveUDP(ctx, cfg.Conn.LocalAddr(), net.JoinHostPort(host, port))
	if err != nil {
		return false, fmt.Errorf("rendezvous server %s: %w", cfg.Server, err)
	}
	tlsConf := &tls.Config{
		NextProtos:         []string{ALPN},
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // the key is checked below
		VerifyPeerCertificate: auth.VerifyPeerKey(func(key ed25519.PublicKey) error {
			if !cfg.Pin.Equal(key) {
				return fmt.Errorf("rendezvous server key %s does not match the pinned key: %w", auth.EncodeKey(key), ErrPinMismatch)
			}
			return nil
		}),
	}
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	q, err := tr.Dial(dctx, ua, tlsConf, &quic.Config{
		HandshakeIdleTimeout: 5 * time.Second,
		MaxIdleTimeout:       30 * time.Second,
		KeepAlivePeriod:      10 * time.Second,
		// The server hands each session over on a stream of its own.
		MaxIncomingStreams:    int64(cfg.MaxSessions) + 16,
		MaxIncomingUniStreams: -1,
		InitialPacketSize:     nat.InitialPacketSize,
	})
	if err != nil {
		return false, unreachable(cfg.Server, port, err)
	}
	defer q.CloseWithError(0, "")
	public, resume, err := nodeHello(dctx, q, cfg)
	if err != nil {
		return false, err
	}
	// Peers are told public: the address the server sees the node at, or
	// the one its list or --public-addr names. It must be reachable from
	// them, and the relay ports on the same address.
	cfg.Logger.Info("relay node: connected to the rendezvous server", "server", cfg.Server, "public_addr", public)
	if want := cfg.publicAddr(); want.IsValid() && public != want {
		cfg.Logger.Warn("relay node: the rendezvous server tells peers another address than --public-addr (its --relay-nodes list pins "+
			"one, it could not reach the node there, or it is older than --public-addr)", "public_addr", want, "told", public)
	}
	// Before anything else: the server takes back what it still holds of
	// this node's sessions, and the node ends the rest.
	if err := nst.resume(dctx, q, resume); err != nil {
		return true, err
	}
	if cfg.OnState != nil {
		cfg.OnState(nil)
	}
	n := &nodeRun{nodeState: nst, q: q}
	sctx, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stop()
	wg.Go(func() { n.report(sctx) })
	for {
		st, err := q.AcceptStream(sctx)
		if err != nil {
			if ctx.Err() != nil {
				return true, ctx.Err()
			}
			if cause := context.Cause(q.Context()); cause != nil {
				err = cause
			}
			return true, err
		}
		wg.Go(func() { n.serve(st) })
	}
}

// publicAddr is PublicAddr with its port, or the zero address.
func (c *NodeConfig) publicAddr() netip.AddrPort {
	a := c.PublicAddr
	if !a.IsValid() || a.Port() != 0 || c.Conn == nil {
		return a
	}
	if ua, ok := c.Conn.LocalAddr().(*net.UDPAddr); ok && ua.Port > 0 && ua.Port <= 65535 {
		return netip.AddrPortFrom(a.Addr(), uint16(ua.Port))
	}
	return netip.AddrPort{}
}

// nodeHello proves the node's key to the server. It returns the node's
// address as the server tells it to peers, and whether the server holds
// a node's sessions over a lost connection.
func nodeHello(ctx context.Context, q *quic.Conn, cfg *NodeConfig) (netip.AddrPort, bool, error) {
	var none netip.AddrPort
	st, err := q.OpenStreamSync(ctx)
	if err != nil {
		return none, false, err
	}
	defer st.Close()
	defer st.CancelRead(0)
	st.SetDeadline(time.Now().Add(requestTimeout))
	hello := request{T: "node", V: protoVersion, Key: cfg.Identity.Public(), MaxSessions: cfg.MaxSessions, Resume: true}
	if a := cfg.publicAddr(); a.IsValid() {
		hello.PublicAddr = a.String()
	}
	if err := writeMsg(st, hello); err != nil {
		return none, false, err
	}
	var ch response
	if err := readMsg(st, &ch); err != nil {
		return none, false, err
	}
	if err := ch.err(); err != nil {
		return none, false, err
	}
	if len(ch.Challenge) != challengeSize {
		return none, false, errors.New("signal: malformed challenge")
	}
	cs := q.ConnectionState().TLS
	exporter, err := cs.ExportKeyingMaterial(nodeExporterLabel, nil, 32)
	if err != nil {
		return none, false, err
	}
	if err := writeMsg(st, proof{Sig: cfg.Identity.Sign(nodeMessage(ch.Challenge, exporter))}); err != nil {
		return none, false, err
	}
	var resp response
	if err := readMsg(st, &resp); err != nil {
		return none, false, err
	}
	if err := resp.err(); err != nil {
		if CodeOf(err) == CodeNotAllowed {
			return none, false, fmt.Errorf("%w: its key %s is not in the server's --relay-nodes list", ErrNodeRefused, auth.EncodeKey(cfg.Identity.Public()))
		}
		return none, false, err
	}
	public, _ := parseAddr(resp.You)
	return public, resp.Resume, nil
}

// nodeState is what a relay node keeps from one connection to the server
// to the next: the sessions it serves, which outlive a lost connection by
// nodeGrace.
type nodeState struct {
	ctx    context.Context // the node's; its sessions end with it
	cfg    *NodeConfig
	budget *nat.ByteBudget
	wg     sync.WaitGroup // the sessions
	kick   chan struct{}  // a session ended: report now

	mu       sync.Mutex
	sessions map[[nodeSIDSize]byte]*nodeRunSession
	grace    *time.Timer // running while the sessions wait for the server
}

type nodeRunSession struct {
	bytes atomic.Int64
	ended atomic.Bool
	stop  context.CancelFunc
}

func newNodeState(ctx context.Context, cfg *NodeConfig) *nodeState {
	return &nodeState{ctx: ctx, cfg: cfg, budget: nat.NewByteBudget(cfg.TotalRate),
		sessions: map[[nodeSIDSize]byte]*nodeRunSession{}, kick: make(chan struct{}, 1)}
}

// lost is told that the connection to the server is lost: the sessions
// go on for nodeGrace from the first loss, for the server to take them
// back once the node is connected again, and end after that.
func (st *nodeState) lost() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.grace != nil || len(st.sessions) == 0 {
		return
	}
	grace := time.Duration(nodeGrace.Load())
	st.cfg.Logger.Info("relay node: its sessions go on while it reconnects", "sessions", len(st.sessions), "for", grace)
	var t *time.Timer
	t = time.AfterFunc(grace, func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.grace != t {
			return
		}
		st.grace = nil
		st.cfg.Logger.Warn("relay node: not back with the rendezvous server in time; its sessions end", "sessions", len(st.sessions))
		for _, sess := range st.sessions {
			sess.stop()
		}
	})
	st.grace = t
}

// resume tells a server that holds sessions over a lost connection
// (server) which ones this node still serves, and ends those the server
// does not take back; with a server that does not, it ends them all. It
// is sent on every new connection, so that a server that still holds
// sessions of a node that restarted lets them go at once.
func (st *nodeState) resume(ctx context.Context, q *quic.Conn, server bool) error {
	st.mu.Lock()
	var report []nodeUsage
	reported := map[[nodeSIDSize]byte]bool{} // and whether it had ended
	for sid, sess := range st.sessions {
		u := nodeUsage{SID: sid[:], Bytes: sess.bytes.Load(), End: sess.ended.Load()}
		report = append(report, u)
		reported[sid] = u.End
	}
	st.mu.Unlock()
	kept := map[[nodeSIDSize]byte]bool{}
	if server {
		for first := true; first || len(report) > 0; first = false {
			part := report[:min(len(report), maxNodeUsage)]
			report = report[len(part):]
			got, err := st.sendResume(ctx, q, part, len(report) == 0)
			if err != nil {
				return err
			}
			for _, sid := range got {
				if len(sid) == nodeSIDSize {
					kept[[nodeSIDSize]byte(sid)] = true
				}
			}
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	var ended int
	for sid, sess := range st.sessions {
		end, ok := reported[sid]
		switch {
		case !ok:
			// Not there when the report was made.
		case kept[sid]:
			if end {
				delete(st.sessions, sid) // the server has its last count
			}
		default:
			// The server does not know it (any more): nobody counts it.
			sess.stop()
			ended++
			if end {
				delete(st.sessions, sid)
			}
		}
	}
	if st.grace != nil {
		st.grace.Stop()
		st.grace = nil
	}
	if len(kept) > 0 || ended > 0 {
		st.cfg.Logger.Info("relay node: the rendezvous server took its sessions back", "sessions", len(kept), "ended", ended)
	}
	return nil
}

func (st *nodeState) sendResume(ctx context.Context, q *quic.Conn, usage []nodeUsage, last bool) ([][]byte, error) {
	s, err := q.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	defer s.CancelRead(0)
	s.SetDeadline(time.Now().Add(requestTimeout))
	if err := writeMsg(s, request{T: "node-resume", V: protoVersion}); err != nil {
		return nil, err
	}
	if err := writeMsgN(s, nodeUsageReport{Usage: usage, Last: last}, maxNodeMsg); err != nil {
		return nil, err
	}
	var resp response
	if err := readMsg(s, &resp); err != nil {
		return nil, err
	}
	if err := resp.err(); err != nil {
		return nil, err
	}
	return resp.Kept, nil
}

// nodeRun is one connection of a node to its server.
type nodeRun struct {
	*nodeState
	q *quic.Conn
}

// serve answers one request of the server: a session to relay.
func (n *nodeRun) serve(st *quic.Stream) {
	defer st.Close()
	defer st.CancelRead(0)
	st.SetDeadline(time.Now().Add(requestTimeout))
	var req request
	if err := readMsg(st, &req); err != nil {
		return
	}
	fail := func(code, msg string) { writeMsg(st, response{Code: code, Error: msg}) }
	if req.T != "node-relay" || req.V != protoVersion {
		fail(CodeBadRequest, "unknown request")
		return
	}
	if len(req.SID) != nodeSIDSize || len(req.RelayKey) != nat.RelayKeySize || req.Rate <= 0 {
		fail(CodeBadRequest, "malformed session")
		return
	}
	sid := [nodeSIDSize]byte(req.SID)
	ctx, stop := context.WithCancel(n.ctx)
	sess := &nodeRunSession{stop: stop}
	n.mu.Lock()
	switch {
	case len(n.sessions) >= n.cfg.MaxSessions:
		n.mu.Unlock()
		stop()
		fail(CodeFull, "this relay node is full")
		return
	case n.sessions[sid] != nil:
		n.mu.Unlock()
		stop()
		fail(CodeBadRequest, "duplicate session")
		return
	}
	n.sessions[sid] = sess
	n.mu.Unlock()
	pc, err := n.cfg.Listen()
	if err != nil {
		n.drop(sid)
		code := CodeNoRelay
		if errors.Is(err, ErrRelayPortsFull) {
			code = CodeFull
		}
		n.cfg.Logger.Warn("relay node: cannot open a socket for a session", "err", err)
		fail(code, "the relay node cannot open a socket")
		return
	}
	port := 0
	if ua, ok := pc.LocalAddr().(*net.UDPAddr); ok {
		port = ua.Port
	}
	if port <= 0 || port > 65535 {
		pc.Close()
		n.drop(sid)
		fail(CodeNoRelay, "the relay node cannot open a socket")
		return
	}
	idle := min(max(time.Duration(req.IdleMS)*time.Millisecond, minNodeIdle), maxNodeIdle)
	limits := nat.RelayLimits{Rate: min(req.Rate, n.cfg.Rate), Global: n.budget, Idle: idle,
		Meter: func(b int) { sess.bytes.Add(int64(b)) }}
	key := req.RelayKey
	n.wg.Go(func() {
		defer stop()
		start := time.Now()
		stats := nat.ServeRelayKey(ctx, pc, key, limits)
		sess.ended.Store(true)
		n.cfg.Logger.Info("relay node: session ended", "duration", time.Since(start).Round(time.Second), "bytes", stats.Bytes,
			"delayed_packets", stats.Delayed, "dropped_packets", stats.Dropped)
		select {
		case n.kick <- struct{}{}:
		default:
		}
	})
	n.cfg.Logger.Info("relay node: session started", "port", port, "kbps", limits.Rate/125)
	writeMsg(st, response{OK: true, RelayPort: port})
}

func (n *nodeRun) drop(sid [nodeSIDSize]byte) {
	n.mu.Lock()
	if sess := n.sessions[sid]; sess != nil {
		sess.stop()
		delete(n.sessions, sid)
	}
	n.mu.Unlock()
}

// report sends the server the sessions' usage every nodeReportEvery, and
// at once when a session ends, until ctx ends.
func (n *nodeRun) report(ctx context.Context) {
	t := time.NewTicker(time.Duration(nodeReportEvery.Load()))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-n.kick:
		}
		n.mu.Lock()
		var all []nodeUsage
		var ended [][nodeSIDSize]byte
		for sid, sess := range n.sessions {
			u := nodeUsage{SID: sid[:], Bytes: sess.bytes.Load(), End: sess.ended.Load()}
			if u.End {
				ended = append(ended, sid)
			}
			all = append(all, u)
		}
		n.mu.Unlock()
		sent := true
		for len(all) > 0 {
			part := all[:min(len(all), maxNodeUsage)]
			all = all[len(part):]
			if err := n.sendUsage(ctx, part); err != nil {
				sent = false
				break
			}
		}
		if sent {
			// Ended sessions are forgotten once the server knows.
			n.mu.Lock()
			for _, sid := range ended {
				delete(n.sessions, sid)
			}
			n.mu.Unlock()
		}
	}
}

func (n *nodeRun) sendUsage(ctx context.Context, usage []nodeUsage) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	st, err := n.q.OpenStreamSync(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	defer st.CancelRead(0)
	st.SetDeadline(time.Now().Add(requestTimeout))
	if err := writeMsg(st, request{T: "node-usage", V: protoVersion}); err != nil {
		return err
	}
	if err := writeMsgN(st, nodeUsageReport{Usage: usage}, maxNodeMsg); err != nil {
		return err
	}
	var resp response
	if err := readMsg(st, &resp); err != nil {
		return err
	}
	return resp.err()
}
