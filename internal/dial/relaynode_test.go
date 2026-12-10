package dial

import (
	"context"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nat/vnet"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/signal"
)

// Addresses of the relay node tests: the rendezvous server is far from both
// peers, the node near both, as when two peers in one country use a server
// on another continent.
const (
	nodeIP         = "198.51.100.50"
	nodeClientIP   = "203.0.113.10"
	nodeHostIP     = "203.0.113.20"
	nodeServerFar  = 60 * time.Millisecond // one way, each peer to the server
	nodeNear       = 5 * time.Millisecond  // one way, each peer to the node
	nodeServerNode = 70 * time.Millisecond // one way, server to node
)

// nodeWorld is a virtual internet with a rendezvous server (that relays,
// unless rc says nodes only) and, if withNode, one relay node.
type nodeWorld struct {
	*vnetWorld
	srv      *signal.Server
	stopNode func()
}

func newNodeWorld(t *testing.T, rc signal.RelayConfig, withNode bool) *nodeWorld {
	t.Helper()
	w := &nodeWorld{vnetWorld: &vnetWorld{t: t, net: vnet.New()}}
	w.net.SetPathLatency(nodeClientIP, "198.51.100.1", nodeServerFar)
	w.net.SetPathLatency(nodeHostIP, "198.51.100.1", nodeServerFar)
	w.net.SetPathLatency(nodeClientIP, nodeIP, nodeNear)
	w.net.SetPathLatency(nodeHostIP, nodeIP, nodeNear)
	w.net.SetPathLatency("198.51.100.1", nodeIP, nodeServerNode)
	server := w.net.Host("198.51.100.1")
	nodeID, err := auth.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	list := filepath.Join(t.TempDir(), "relay-nodes")
	os.WriteFile(list, []byte(auth.EncodeKey(nodeID.Public())+" near\n"), 0o600)
	rc.Listen = func() (net.PacketConn, error) { return server.Listen(0) }
	rc.NodesFile = list
	srv, err := signal.NewServer(signal.Config{DataDir: t.TempDir(), Relay: &rc})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, server.MustListen(21116), server.MustListen(21117)) }()
	t.Cleanup(func() { cancel(); <-done; srv.Close() })
	w.srv = srv
	w.stopNode = func() {}
	if withNode {
		h := w.net.Host(nodeIP)
		nctx, stop := context.WithCancel(context.Background())
		ndone := make(chan struct{})
		go func() {
			defer close(ndone)
			signal.RunNode(nctx, signal.NodeConfig{Server: vnetSignal, Pin: srv.PublicKey(), Identity: nodeID, Conn: h.MustListen(21116),
				Listen: func() (net.PacketConn, error) { return h.Listen(0) }})
		}()
		w.stopNode = func() { stop(); <-ndone }
		t.Cleanup(w.stopNode)
		waitFor(t, func() bool { return srv.NodesUp() == 1 })
	}
	return w
}

// relayOnlyPair is a host and a client behind symmetric NATs with random
// ports, which only a relay connects; both have spares, so both measure
// their round trips to the relay nodes.
func (w *nodeWorld) relayOnlyPair() (*hostd.Host, Options) {
	t := w.t
	hb := w.net.NAT(nodeHostIP, vnet.Symmetric)
	hb.SetRandomPorts(true)
	hh := hb.Host("10.0.0.20")
	host := startHost(t, hostd.Config{Signal: vnetSignal, PacketConn: hh.MustListen(0), ListenSpare: listenOn(hh),
		Locals: func() []netip.Addr { return []netip.Addr{hh.Addr()} }})
	cb := w.net.NAT(nodeClientIP, vnet.Symmetric)
	cb.SetRandomPorts(true)
	ch := cb.Host("192.168.1.10")
	opts := Options{Signal: vnetSignal, Password: host.Password(), Dir: t.TempDir(), Listen: listenOn(ch),
		Locals: func() []netip.Addr { return []netip.Addr{ch.Addr()} }}
	return host, opts
}

// onlyTo drops what is sent to any but the allowed addresses: UDP between
// the peers is blocked, to the rendezvous server and its relay node not.
type onlyTo struct {
	net.PacketConn
	allowed []netip.Addr
}

func (c onlyTo) WriteTo(p []byte, addr net.Addr) (int, error) {
	if ua, ok := addr.(*net.UDPAddr); ok && !slices.Contains(c.allowed, ua.AddrPort().Addr().Unmap()) {
		return len(p), nil
	}
	return c.PacketConn.WriteTo(p, addr)
}

// echoRTT is the median round trip of a small message on an echo stream.
func echoRTT(t *testing.T, conn *peer.Conn) time.Duration {
	t.Helper()
	s, err := conn.Open(testCtx(t), echoService, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	buf := make([]byte, 16)
	var rtts []time.Duration
	for range 7 {
		start := time.Now()
		if _, err := s.Write(buf); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(s, buf); err != nil {
			t.Fatal(err)
		}
		rtts = append(rtts, time.Since(start))
	}
	slices.Sort(rtts)
	return rtts[len(rtts)/2]
}

// A relayed session goes through the node nearest to both peers, end to
// end, and is the same authenticated session as on any other path; the
// server counts what the node relayed. Its round trip is the node's, not
// the far server's.
func TestRelayThroughNode(t *testing.T) {
	w := newNodeWorld(t, signal.RelayConfig{}, true)
	host, opts := w.relayOnlyPair()
	var notices []string
	opts.Notify = func(msg string) { notices = append(notices, msg) }
	conn, err := Dial(testCtx(t), host.ID(), opts)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	info := InfoOf(conn)
	if info.Path != PathRelayed || info.Remote.Addr() != netip.MustParseAddr(nodeIP) {
		conn.Close()
		t.Fatalf("path %s through %s, want relayed through the node", info.Path, info.Remote)
	}
	if len(notices) == 0 || !strings.Contains(notices[len(notices)-1], "relay node") {
		t.Errorf("notices: %q", notices)
	}
	echo(t, conn)
	st := host.Status()
	if len(st.Clients) != 1 || st.Clients[0].Path != "relayed" || st.Clients[0].Auth != auth.KindPassword {
		t.Fatalf("host status: %+v", st.Clients)
	}
	nodeRTT := echoRTT(t, conn)
	// 150 kB each way, counted on the server once the session ends.
	s, err := conn.Open(testCtx(t), echoService, nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() { s.Write(make([]byte, 150_000)); s.CloseWrite() }()
	if n, _ := io.Copy(io.Discard, s); n != 150_000 {
		t.Fatalf("echoed %d bytes", n)
	}
	conn.Close()
	waitFor(t, func() bool { return w.srv.RelayedBytes() > 300_000 })

	// The same pair, the node gone: the server's own relay, which is far.
	w.stopNode()
	waitFor(t, func() bool { return w.srv.NodesUp() == 0 })
	conn, err = Dial(testCtx(t), host.ID(), opts)
	if err != nil {
		t.Fatalf("dial without the node: %v", err)
	}
	defer conn.Close()
	if r := InfoOf(conn).Remote.Addr(); r != netip.MustParseAddr("198.51.100.1") {
		t.Fatalf("relayed through %s without the node, want the server", r)
	}
	serverRTT := echoRTT(t, conn)
	t.Logf("round trip through the near node %s, through the far server %s", nodeRTT.Round(time.Millisecond), serverRTT.Round(time.Millisecond))
	// 4 × 5 ms against 4 × 60 ms one way.
	if nodeRTT > serverRTT/3 {
		t.Fatalf("round trip through the node %s, through the server %s: the node is not nearer", nodeRTT, serverRTT)
	}
}

// The relay's limits hold for sessions on a node: the per-address cap,
// and the monthly budget, which counts what the node relayed.
func TestRelayNodeLimits(t *testing.T) {
	t.Run("per address", func(t *testing.T) {
		w := newNodeWorld(t, signal.RelayConfig{NodesOnly: true, PerSource: 1}, true)
		host, opts := w.relayOnlyPair()
		a, err := Dial(testCtx(t), host.ID(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		if InfoOf(a).Remote.Addr() != netip.MustParseAddr(nodeIP) {
			t.Fatalf("relayed through %s", InfoOf(a).Remote)
		}
		if _, err := Dial(testCtx(t), host.ID(), opts); err == nil || !strings.Contains(err.Error(), "already has 1 relayed") {
			t.Fatalf("second session: %v", err)
		}
	})
	t.Run("budget", func(t *testing.T) {
		w := newNodeWorld(t, signal.RelayConfig{NodesOnly: true, MonthlyBytes: 200_000}, true)
		host, opts := w.relayOnlyPair()
		a, err := Dial(testCtx(t), host.ID(), opts)
		if err != nil {
			t.Fatal(err)
		}
		s, err := a.Open(testCtx(t), echoService, nil)
		if err != nil {
			t.Fatal(err)
		}
		go func() { s.Write(make([]byte, 150_000)); s.CloseWrite() }()
		io.Copy(io.Discard, s)
		a.Close()
		waitFor(t, func() bool { return w.srv.RelayedBytes() > 300_000 })
		if _, err := Dial(testCtx(t), host.ID(), opts); err == nil || !strings.Contains(err.Error(), "budget") {
			t.Fatalf("over the budget: %v", err)
		}
	})
}
