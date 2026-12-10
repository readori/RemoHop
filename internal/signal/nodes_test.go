package signal

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/nat/vnet"
)

// nodeNet is a virtual internet with a rendezvous server that may relay
// through relay nodes.
type nodeNet struct {
	*testNet
	nodesFile string
}

// newNodeNet starts a server with rc (its Listen and NodesFile are set
// here) whose node list names allowed.
func newNodeNet(t *testing.T, rc RelayConfig, allowed ...*auth.Identity) *nodeNet {
	t.Helper()
	shortNodeTimings(t)
	tn := &testNet{t: t, net: vnet.New(), dir: t.TempDir()}
	host := tn.net.Host("198.51.100.1")
	nn := &nodeNet{testNet: tn, nodesFile: filepath.Join(t.TempDir(), "relay-nodes")}
	nn.writeNodes(allowed...)
	rc.Listen = func() (net.PacketConn, error) { return host.Listen(0) }
	rc.NodesFile = nn.nodesFile
	srv, err := NewServer(Config{DataDir: tn.dir, Relay: &rc})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, host.MustListen(21116), host.MustListen(21117)) }()
	tn.srv = srv
	t.Cleanup(func() { cancel(); <-done; srv.Close() })
	return nn
}

func shortNodeTimings(t *testing.T) {
	ack, rep := nodeAckTimeout.Load(), nodeReportEvery.Load()
	nodeAckTimeout.Store(int64(500 * time.Millisecond))
	nodeReportEvery.Store(int64(100 * time.Millisecond))
	t.Cleanup(func() { nodeAckTimeout.Store(ack); nodeReportEvery.Store(rep) })
}

func (nn *nodeNet) writeNodes(ids ...*auth.Identity) {
	var b strings.Builder
	b.WriteString("# relay nodes\n")
	for i, id := range ids {
		b.WriteString(auth.EncodeKey(id.Public()) + "  node-" + string(rune('a'+i)) + "\n")
	}
	if err := os.WriteFile(nn.nodesFile, []byte(b.String()), 0o600); err != nil {
		nn.t.Fatal(err)
	}
}

// startNode runs a relay node with id on the public address ip and returns
// a channel of its state changes and a function that stops it.
func (nn *nodeNet) startNode(ip string, id *auth.Identity) (<-chan error, func()) {
	nn.t.Helper()
	h := nn.net.Host(ip)
	return nn.runNode(NodeConfig{Identity: id, Conn: h.MustListen(21116), Listen: func() (net.PacketConn, error) { return h.Listen(0) }})
}

// runNode runs a relay node of the server with cfg, as startNode does.
func (nn *nodeNet) runNode(cfg NodeConfig) (<-chan error, func()) {
	states := make(chan error, 16)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	cfg.Server, cfg.Pin = serverAddr, nn.srv.PublicKey()
	cfg.OnState = func(err error) {
		select {
		case states <- err:
		default:
		}
	}
	go func() {
		defer close(done)
		RunNode(ctx, cfg)
	}()
	var once bool
	stop := func() {
		if !once {
			once = true
			cancel()
			<-done
		}
	}
	nn.t.Cleanup(stop)
	return states, stop
}

func waitState(t *testing.T, states <-chan error) error {
	t.Helper()
	select {
	case err := <-states:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the relay node never reported a state")
		return nil
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// spareSocket is tn.socket with spares, so that its Client measures the
// round trips to relay nodes.
func (tn *testNet) spareSocket(h *vnet.Host) *nat.Socket {
	sock := tn.socket(h)
	sock.ListenSpare = func() (net.PacketConn, error) { return h.Listen(0) }
	return sock
}

// A node with a listed key is admitted, one with another key is refused,
// and a node taken off the list is sent away.
func TestNodeRegistration(t *testing.T) {
	good, bad := newIdentity(t), newIdentity(t)
	nn := newNodeNet(t, RelayConfig{}, good)

	states, _ := nn.startNode("198.51.100.20", good)
	if err := waitState(t, states); err != nil {
		t.Fatalf("listed node: %v", err)
	}
	waitUntil(t, "the node to be up", func() bool { return nn.srv.NodesUp() == 1 })

	badStates, stopBad := nn.startNode("198.51.100.21", bad)
	if err := waitState(t, badStates); !errors.Is(err, ErrNodeRefused) {
		t.Fatalf("unlisted node: %v, want refused", err)
	}
	stopBad()
	if n := nn.srv.NodesUp(); n != 1 {
		t.Fatalf("%d nodes up, want 1", n)
	}

	// A node does not get to pin another server.
	other := newIdentity(t)
	h := nn.net.Host("198.51.100.22")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	tr := &quic.Transport{Conn: h.MustListen(21116)}
	defer tr.Close()
	cfg := NodeConfig{Server: serverAddr, Pin: other.Public(), Identity: good, Conn: h.MustListen(0)}
	cfg.defaults()
	if _, err := runNodeOnce(ctx, tr, &cfg, nil); err == nil || !errors.Is(err, ErrPinMismatch) && !strings.Contains(err.Error(), "pinned") {
		t.Fatalf("node with the wrong pin: %v", err)
	}

	// Off the list: disconnected.
	nn.writeNodes(bad)
	if err := nn.srv.ReloadRelayNodes(true); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the node to be sent away", func() bool { return nn.srv.NodesUp() == 0 })
}

// rawNode registers id as a relay node on a bare QUIC connection and
// returns it, so that a test can play a node that misbehaves.
func rawNode(t *testing.T, tn *testNet, ip string, id *auth.Identity) *quic.Conn {
	t.Helper()
	sock := tn.socket(tn.net.Host(ip))
	tlsConf := &tls.Config{InsecureSkipVerify: true, NextProtos: []string{ALPN}}
	q, err := sock.Transport().Dial(testCtx(t), net.UDPAddrFromAddrPort(netip.MustParseAddrPort(serverAddr)), tlsConf,
		&quic.Config{KeepAlivePeriod: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.CloseWithError(0, "") })
	cfg := &NodeConfig{Identity: id, MaxSessions: 4}
	if _, err := nodeHello(testCtx(t), q, cfg); err != nil {
		t.Fatalf("hello: %v", err)
	}
	return q
}

// A node's connection carries node requests only, and only a node's
// connection may report usage.
func TestNodeConnectionIsNodeOnly(t *testing.T) {
	id := newIdentity(t)
	nn := newNodeNet(t, RelayConfig{}, id)
	q := rawNode(t, nn.testNet, "198.51.100.20", id)
	for _, req := range []request{
		{T: "register", V: protoVersion, Key: id.Public()},
		{T: "connect", V: protoVersion, ID: "123456789"},
		{T: "relay", V: protoVersion, Nonce: make([]byte, nat.NonceSize)},
		{T: "node", V: protoVersion, Key: id.Public()},
	} {
		st, err := q.OpenStreamSync(testCtx(t))
		if err != nil {
			t.Fatal(err)
		}
		writeMsg(st, req)
		var resp response
		if err := readMsg(st, &resp); err != nil || resp.OK || resp.Code != CodeBadRequest {
			t.Errorf("%s from a node: %+v, %v", req.T, resp, err)
		}
		st.Close()
	}
	// A client cannot report usage.
	_, st := rawStream(t, nn.testNet, nn.net.Host("192.0.2.9"))
	writeMsg(st, request{T: "node-usage", V: protoVersion})
	var resp response
	if err := readMsg(st, &resp); err != nil || resp.OK {
		t.Errorf("usage from a client: %+v, %v", resp, err)
	}
}

// relayPair registers a host and introduces a client to it, both on
// sockets with spares, so that both measure the nodes.
type relayPair struct {
	hostSock, clientSock *nat.Socket
	hc, cc               *Client
	in                   *Introduction
	relayed              chan netip.AddrPort
}

// pairOpts: oldHost and oldClient play peers that predate relay nodes;
// noMeasure gives them no spares to measure from.
type pairOpts struct{ oldHost, oldClient, noMeasure bool }

func newRelayPair(t *testing.T, tn *testNet, hostIP, clientIP string, o pairOpts) *relayPair {
	t.Helper()
	ctx := testCtx(t)
	p := &relayPair{relayed: make(chan netip.AddrPort, 4)}
	sock := tn.spareSocket
	if o.noMeasure {
		sock = tn.socket
	}
	oldHost, oldClient := o.oldHost, o.oldClient
	p.hostSock = sock(tn.net.Host(hostIP))
	p.hc = tn.dial(p.hostSock, Options{})
	p.hc.oldPeer = oldHost
	reg, err := p.hc.Register(ctx, newIdentity(t))
	if err != nil {
		t.Fatal(err)
	}
	p.hc.OnRelay = func(nonce []byte, relay netip.AddrPort) error {
		p.relayed <- relay
		return p.hostSock.BindRelay(ctx, relay, nonce, nat.RoleHost)
	}
	go p.hc.ServeOffers(ctx, func(Offer) Answer { return Answer{} })
	// The host's first measurement, as a host that registered a while ago
	// has.
	if !o.noMeasure {
		waitUntil(t, "the host's measurement", func() bool { return len(p.hc.nodeRTTReport(ctx, false)) == len(p.hc.nodes.current) })
	}
	p.clientSock = sock(tn.net.Host(clientIP))
	p.cc = tn.dial(p.clientSock, Options{})
	p.cc.oldPeer = oldClient
	if p.in, err = p.cc.Connect(ctx, reg.ID, nil, nat.TypeUnknown); err != nil {
		t.Fatal(err)
	}
	return p
}

// relay asks for the relay and checks that both peers were given the
// same one, and can bind to it.
func (p *relayPair) relay(t *testing.T) (netip.AddrPort, error) {
	t.Helper()
	ctx := testCtx(t)
	relay, err := p.cc.Relay(ctx, p.in.Nonce)
	if err != nil {
		return relay, err
	}
	if got := <-p.relayed; got != relay {
		t.Fatalf("client was given %s, host %s", relay, got)
	}
	if err := p.clientSock.BindRelay(ctx, relay, p.in.Nonce, nat.RoleClient); err != nil {
		t.Fatalf("client bind: %v", err)
	}
	return relay, nil
}

var serverIP = netip.MustParseAddr("198.51.100.1")

// The server relays through the node with the smallest sum of the two
// peers' round trips when it is nearer than the server, and through
// itself otherwise; a node nobody can reach is not used.
func TestNodeChoice(t *testing.T) {
	near, far := newIdentity(t), newIdentity(t)
	nn := newNodeNet(t, RelayConfig{}, near, far)
	const hostIP, clientIP, nearIP, farIP = "192.0.2.20", "192.0.2.10", "198.51.100.30", "198.51.100.40"
	nn.net.SetPathLatency(hostIP, "198.51.100.1", 60*time.Millisecond)
	nn.net.SetPathLatency(clientIP, "198.51.100.1", 60*time.Millisecond)
	nn.net.SetPathLatency(hostIP, nearIP, 5*time.Millisecond)
	nn.net.SetPathLatency(clientIP, nearIP, 5*time.Millisecond)
	nn.net.SetPathLatency(hostIP, farIP, 100*time.Millisecond)
	nn.net.SetPathLatency(clientIP, farIP, 5*time.Millisecond)
	for _, n := range []struct {
		ip string
		id *auth.Identity
	}{{nearIP, near}, {farIP, far}} {
		states, _ := nn.startNode(n.ip, n.id)
		if err := waitState(t, states); err != nil {
			t.Fatal(err)
		}
	}
	waitUntil(t, "both nodes", func() bool { return nn.srv.NodesUp() == 2 })

	t.Run("nearest", func(t *testing.T) {
		p := newRelayPair(t, nn.testNet, hostIP, clientIP, pairOpts{})
		if len(p.cc.nodes.current) != 2 {
			t.Fatalf("introduction lists %d nodes, want 2", len(p.cc.nodes.current))
		}
		relay, err := p.relay(t)
		if err != nil {
			t.Fatal(err)
		}
		if relay.Addr() != netip.MustParseAddr(nearIP) {
			t.Fatalf("relayed through %s, want the near node", relay.Addr())
		}
	})

	t.Run("reports about unknown nodes are ignored", func(t *testing.T) {
		p := newRelayPair(t, nn.testNet, hostIP, clientIP, pairOpts{})
		// The client claims a node the server never listed is next door,
		// and that the far node is too; only the latter counts.
		bogus := netip.MustParseAddrPort("203.0.113.99:21116")
		p.cc.nodeRTTReport(testCtx(t), true)
		n := &p.cc.nodes
		n.mu.Lock()
		n.current = append(n.current, bogus)
		n.rtt[bogus] = rttSample{d: time.Millisecond, at: time.Now()}
		n.mu.Unlock()
		relay, err := p.relay(t)
		if err != nil {
			t.Fatal(err)
		}
		if relay.Addr() != netip.MustParseAddr(nearIP) {
			t.Fatalf("relayed through %s, want the near node", relay.Addr())
		}
	})

	for _, tc := range []struct {
		name            string
		oldHost, oldCli bool
	}{{"old client", false, true}, {"old host", true, false}, {"both old", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			p := newRelayPair(t, nn.testNet, hostIP, clientIP, pairOpts{oldHost: tc.oldHost, oldClient: tc.oldCli})
			relay, err := p.relay(t)
			if err != nil {
				t.Fatal(err)
			}
			if relay.Addr() != serverIP {
				t.Fatalf("relayed through %s, want the server's own relay", relay.Addr())
			}
		})
	}
}

// The server's own relay wins when it is as near as any node.
func TestNodeChoiceServerNearest(t *testing.T) {
	id := newIdentity(t)
	nn := newNodeNet(t, RelayConfig{}, id)
	const hostIP, clientIP, nodeIP = "192.0.2.20", "192.0.2.10", "198.51.100.30"
	nn.net.SetPathLatency(hostIP, "198.51.100.1", 10*time.Millisecond)
	nn.net.SetPathLatency(clientIP, "198.51.100.1", 10*time.Millisecond)
	nn.net.SetPathLatency(hostIP, nodeIP, 40*time.Millisecond)
	nn.net.SetPathLatency(clientIP, nodeIP, 40*time.Millisecond)
	states, _ := nn.startNode(nodeIP, id)
	if err := waitState(t, states); err != nil {
		t.Fatal(err)
	}
	p := newRelayPair(t, nn.testNet, hostIP, clientIP, pairOpts{})
	relay, err := p.relay(t)
	if err != nil {
		t.Fatal(err)
	}
	if relay.Addr() != serverIP {
		t.Fatalf("relayed through %s, want the server", relay.Addr())
	}
}

// A node that is gone, or that does not answer, is passed over for the
// server's own relay; with nodes only, for the next node.
func TestNodeFallback(t *testing.T) {
	const hostIP, clientIP = "192.0.2.20", "192.0.2.10"
	t.Run("down", func(t *testing.T) {
		id := newIdentity(t)
		nn := newNodeNet(t, RelayConfig{}, id)
		states, stop := nn.startNode("198.51.100.30", id)
		if err := waitState(t, states); err != nil {
			t.Fatal(err)
		}
		p := newRelayPair(t, nn.testNet, hostIP, clientIP, pairOpts{})
		stop()
		waitUntil(t, "the node to be gone", func() bool { return nn.srv.NodesUp() == 0 })
		relay, err := p.relay(t)
		if err != nil {
			t.Fatal(err)
		}
		if relay.Addr() != serverIP {
			t.Fatalf("relayed through %s, want the server", relay.Addr())
		}
	})
	t.Run("silent", func(t *testing.T) {
		silent, good := newIdentity(t), newIdentity(t)
		nn := newNodeNet(t, RelayConfig{NodesOnly: true}, silent, good)
		// The silent node is listed first (by name), and with no round
		// trips measured it is tried first.
		rawNode(t, nn.testNet, "198.51.100.30", silent)
		states, _ := nn.startNode("198.51.100.40", good)
		if err := waitState(t, states); err != nil {
			t.Fatal(err)
		}
		p := newRelayPair(t, nn.testNet, hostIP, clientIP, pairOpts{noMeasure: true})
		start := time.Now()
		relay, err := p.relay(t)
		if err != nil {
			t.Fatal(err)
		}
		if relay.Addr() != netip.MustParseAddr("198.51.100.40") {
			t.Fatalf("relayed through %s, want the node that answers", relay.Addr())
		}
		if took := time.Since(start); took < time.Duration(nodeAckTimeout.Load()) {
			t.Fatalf("took %s: the silent node was not tried first", took)
		}
	})
	t.Run("nodes only, old peers", func(t *testing.T) {
		id := newIdentity(t)
		nn := newNodeNet(t, RelayConfig{NodesOnly: true}, id)
		states, _ := nn.startNode("198.51.100.30", id)
		if err := waitState(t, states); err != nil {
			t.Fatal(err)
		}
		p := newRelayPair(t, nn.testNet, hostIP, clientIP, pairOpts{oldClient: true})
		if p.in.RelayOffered {
			t.Fatal("a server that relays through nodes only offered its relay to a client that cannot use them")
		}
		if _, err := p.relay(t); CodeOf(err) != CodeNoRelay {
			t.Fatalf("relay for an old client: %v", err)
		}
	})
}

// Usage a node reports counts towards the server's budget, bounded by the
// session's rate; the per-address cap and the deny list apply to sessions
// on nodes as on the server's own relay.
func TestNodePolicy(t *testing.T) {
	const hostIP, clientIP = "192.0.2.20", "192.0.2.10"
	id := newIdentity(t)
	deny := filepath.Join(t.TempDir(), "deny")
	os.WriteFile(deny, []byte("192.0.2.66\n"), 0o600)
	nn := newNodeNet(t, RelayConfig{NodesOnly: true, PerSource: 1, Rate: 10_000, DenyFile: deny}, id)
	q := rawNode(t, nn.testNet, "198.51.100.30", id)
	// The raw node takes every session it is given, and reports what the
	// test says.
	sids := make(chan []byte, 4)
	go func() {
		for {
			st, err := q.AcceptStream(context.Background())
			if err != nil {
				return
			}
			var req request
			readMsg(st, &req)
			sids <- req.SID
			writeMsg(st, response{OK: true, RelayPort: 40000})
			st.Close()
		}
	}()
	report := func(u ...nodeUsage) {
		t.Helper()
		st, err := q.OpenStreamSync(testCtx(t))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		writeMsg(st, request{T: "node-usage", V: protoVersion})
		writeMsgN(st, nodeUsageReport{Usage: u}, maxNodeMsg)
		var resp response
		if err := readMsg(st, &resp); err != nil || !resp.OK {
			t.Fatalf("usage report: %+v, %v", resp, err)
		}
	}
	hostSock := nn.spareSocket(nn.net.Host(hostIP))
	hc := nn.dial(hostSock, Options{})
	reg, err := hc.Register(testCtx(t), newIdentity(t))
	if err != nil {
		t.Fatal(err)
	}
	hc.OnRelay = func([]byte, netip.AddrPort) error { return nil }
	go hc.ServeOffers(testCtx(t), func(Offer) Answer { return Answer{} })
	ask := func(ip string) (netip.AddrPort, error) {
		cc := nn.dial(nn.spareSocket(nn.net.Host(ip)), Options{})
		in, err := cc.Connect(testCtx(t), reg.ID, nil, nat.TypeUnknown)
		if err != nil {
			t.Fatal(err)
		}
		return cc.Relay(testCtx(t), in.Nonce)
	}
	relay, err := ask(clientIP)
	if err != nil || relay != netip.MustParseAddrPort("198.51.100.30:40000") {
		t.Fatalf("first session: %s, %v", relay, err)
	}
	sid := <-sids
	// The same address again: over its cap, whoever relays.
	if _, err := ask(clientIP); err == nil || !strings.Contains(err.Error(), "already has 1 relayed") {
		t.Fatalf("second session from one address: %v", err)
	}
	if _, err := ask("192.0.2.66"); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("session for a denied address: %v", err)
	}
	// Usage counts, but no more than the rate allows: a node claiming a
	// gigabyte after a moment is held to about a megabyte.
	report(nodeUsage{SID: sid, Bytes: 5000})
	if got := nn.srv.RelayedBytes(); got != 5000 {
		t.Fatalf("relayed bytes %d, want 5000", got)
	}
	report(nodeUsage{SID: sid, Bytes: 1 << 30}, nodeUsage{SID: []byte("unknown!"), Bytes: 1 << 30})
	if got := nn.srv.RelayedBytes(); got > 2<<20 {
		t.Fatalf("relayed bytes %d: a node's claim was not bounded", got)
	}
	// The end frees the address's slot.
	report(nodeUsage{SID: sid, Bytes: 1 << 30, End: true})
	if _, err := ask(clientIP); err != nil {
		t.Fatalf("after the first session ended: %v", err)
	}
}

func TestOrderRelays(t *testing.T) {
	const nm, un = rttNotMeasured, rttUnreachable
	for _, tc := range []struct {
		name    string
		own     bool
		selfSum int
		nodes   []relayCand
		want    []int
	}{
		{"no nodes", true, 100, nil, []int{-1}},
		{"nearest first", true, 400, []relayCand{{c: 50, h: 50}, {c: 5, h: 10}, {c: 100, h: 400}}, []int{1, 0, -1, 2}},
		{"server nearest", true, 20, []relayCand{{c: 5, h: 10}}, []int{-1, 0}},
		{"within the margin", true, 30, []relayCand{{c: 12, h: 14}}, []int{-1, 0}},
		{"server round trip unknown", true, -1, []relayCand{{c: 5, h: 10}}, []int{-1, 0}},
		{"nobody measured", true, 100, []relayCand{{c: nm, h: nm, load: 3}, {c: nm, h: nm, load: 1}}, []int{-1, 1, 0}},
		{"one side measured", false, -1, []relayCand{{c: nm, h: 30}, {c: nm, h: 20}, {c: nm, h: un}}, []int{1, 0, 2}},
		{"unreachable last", false, -1, []relayCand{{c: un, h: 1}, {c: 50, h: 50}, {c: nm, h: nm}}, []int{1, 2, 0}},
		{"ties by load", false, -1, []relayCand{{c: 10, h: 10, load: 5}, {c: 10, h: 10, load: 2}}, []int{1, 0}},
		{"nodes only, none", false, -1, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := orderRelays(tc.own, tc.selfSum, tc.nodes); !slices.Equal(got, tc.want) {
				t.Fatalf("order %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParseRTTs(t *testing.T) {
	var in []NodeRTT
	for i := range 20 {
		in = append(in, NodeRTT{Node: netip.AddrPortFrom(netip.AddrFrom4([4]byte{198, 51, 100, byte(i)}), 21116).String(), MS: i * 1000})
	}
	in = append([]NodeRTT{{Node: "not an address", MS: 1}, {Node: "198.51.100.0:21116", MS: 99}}, in...)
	got := parseRTTs(in)
	if len(got) != maxNodes {
		t.Fatalf("%d entries kept, want %d", len(got), maxNodes)
	}
	if got[netip.MustParseAddrPort("198.51.100.0:21116")] != 99 {
		t.Fatal("a repeated node did not keep its first report")
	}
	for a, ms := range got {
		if ms < 0 || ms > maxRTTms {
			t.Fatalf("%s: %d ms", a, ms)
		}
	}
	if parseRTTs(nil) != nil {
		t.Fatal("no report is not nil")
	}
}

func TestParseNodeList(t *testing.T) {
	a, b := newIdentity(t), newIdentity(t)
	l, err := parseNodeList([]byte("# nodes\n" + auth.EncodeKey(a.Public()) + " tokyo # comment\n\n" + auth.EncodeKey(b.Public()) + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := l.name(a.Public()); !ok || n != "tokyo" {
		t.Fatalf("name %q, %v", n, ok)
	}
	if _, ok := l.name(b.Public()); !ok {
		t.Fatal("a node without a name is not listed")
	}
	l, err = parseNodeList([]byte(auth.EncodeKey(a.Public()) + " tokyo 203.0.113.7\n" + auth.EncodeKey(b.Public()) + " osaka [2001:db8::7]:40000\n"))
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := l.pinned([32]byte(a.Public())); !ok || a != netip.MustParseAddrPort("203.0.113.7:0") {
		t.Fatalf("pinned %s, %v", a, ok)
	}
	if a, ok := l.pinned([32]byte(b.Public())); !ok || a != netip.MustParseAddrPort("[2001:db8::7]:40000") {
		t.Fatalf("pinned %s, %v", a, ok)
	}
	key := auth.EncodeKey(a.Public())
	for _, bad := range []string{"not-a-key", key + " a/b", key + " bad/name", key + " a b c", key + " a 0.0.0.0", key + " a 224.0.0.1",
		key + " a 203.0.113.7:0", key + " a host.example", key + " a fe80::1%eth0"} {
		if _, err := parseNodeList([]byte(bad)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// A peer takes a relay only on the server's address or on an address of
// a node the server listed on this connection.
func TestRelayAddressMustBeListed(t *testing.T) {
	c := &Client{server: netip.MustParseAddrPort("198.51.100.1:21116")}
	c.nodes.known = []netip.AddrPort{netip.MustParseAddrPort("198.51.100.30:21116")}
	for _, tc := range []struct {
		addr string
		port int
		ok   bool
	}{
		{"", 40000, true},
		{"", 0, false},
		{"198.51.100.30:40001", 0, true},
		{"198.51.100.1:40001", 0, true},
		{"203.0.113.5:40001", 0, false},
		{"198.51.100.30:0", 0, false},
		{"garbage", 0, false},
	} {
		if _, ok := c.relayAt(tc.addr, tc.port); ok != tc.ok {
			t.Errorf("relayAt(%q, %d) = %v, want %v", tc.addr, tc.port, ok, tc.ok)
		}
	}
}

// `remohop signal --relay-node` on loopback: a node takes its own flags
// only, prints its key, and connects to a server that lists it.
func TestRelayNodeCommand(t *testing.T) {
	t.Setenv("REMOHOP_CONFIG_DIR", t.TempDir())
	ctx := context.Background()
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--relay-node", "--relay"}, "not for a relay node"},
		{[]string{"--relay-node", "--data", t.TempDir()}, "--upstream"},
		{[]string{"--upstream", "x.example"}, "for a relay node"},
		{[]string{"--relay-nodes-only"}, "needs --relay-nodes"},
		{[]string{"--relay-nodes", "/nonexistent"}, "need --relay"},
	} {
		if code, _, errOut := runSignalCmd(t, ctx, tc.args...); code != cli.ExitUsage || !strings.Contains(errOut, tc.want) {
			t.Errorf("%v: exit %d, %q; want a usage error mentioning %q", tc.args, code, errOut, tc.want)
		}
	}
	if code, out, _ := runSignalCmd(t, ctx, "--relay-node", "--print-firewall", "--relay-ports", "40000-40099"); code != cli.ExitOK || !strings.Contains(out, "40000") {
		t.Errorf("--print-firewall: exit %d, %q", code, out)
	}

	nodeDir := t.TempDir()
	code, out, _ := runSignalCmd(t, ctx, "--relay-node", "--show-key", "--data", nodeDir)
	key := ""
	for _, line := range strings.Split(out, "\n") {
		if k, ok := strings.CutPrefix(line, "relay node key: "); ok {
			key = k
		}
	}
	if code != cli.ExitOK || key == "" {
		t.Fatalf("--show-key: exit %d, no key line", code)
	}
	list := filepath.Join(t.TempDir(), "nodes")
	if err := os.WriteFile(list, []byte(key+" here\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	srvOut, nodeOut := &syncBuffer{}, &syncBuffer{}
	done := make(chan int, 2)
	go func() {
		env := &cli.Env{Stdout: srvOut, Stderr: srvOut, Stdin: strings.NewReader("")}
		done <- runSignal(sctx, env, []string{"--listen", "127.0.0.1:0", "--alt", "off", "--data", t.TempDir(), "--relay",
			"--relay-nodes", list})
	}()
	var addr, pin string
	waitUntil(t, "the server's address and key", func() bool {
		for _, line := range strings.Split(srvOut.String(), "\n") {
			if rest, ok := strings.CutPrefix(line, "rendezvous server listening on "); ok {
				addr = strings.Fields(rest)[0]
			}
			if k, ok := strings.CutPrefix(line, "server key: "); ok {
				pin = k
			}
		}
		return addr != "" && pin != ""
	})
	if !strings.Contains(srvOut.String(), "relay nodes listed in") {
		t.Error("the startup line does not mention the node list")
	}
	go func() {
		env := &cli.Env{Stdout: nodeOut, Stderr: nodeOut, Stdin: strings.NewReader("")}
		done <- runSignal(sctx, env, []string{"--relay-node", "--upstream", addr, "--upstream-pin", pin,
			"--listen", "127.0.0.1:0", "--data", nodeDir, "--relay-max", "4"})
	}()
	waitUntil(t, "the node to connect", func() bool {
		return strings.Contains(nodeOut.String(), "connected to the rendezvous server")
	})
	waitUntil(t, "the server to see the node", func() bool { return strings.Contains(srvOut.String(), "relay node up") })
	cancel()
	for range 2 {
		if code := <-done; code != cli.ExitOK {
			t.Errorf("exit %d", code)
		}
	}
}

// A node behind a 1:1 NAT names its public address (--public-addr): the
// server tells peers that address once it has reached the node there, and
// peers relay through it. An address where the node does not answer is
// not used, and one the --relay-nodes list pins wins over the node's.
func TestNodePublicAddr(t *testing.T) {
	const hostIP, clientIP, natIP = "192.0.2.20", "192.0.2.10", "198.51.100.60"
	behindNAT := func(nn *nodeNet, id *auth.Identity, named string) (<-chan error, func()) {
		b := nn.net.NAT(natIP, vnet.PortRestrictedCone)
		h := b.Host("10.9.0.2")
		conn := h.MustListen(21116)
		b.Forward(21116, netip.MustParseAddrPort("10.9.0.2:21116"))
		cfg := NodeConfig{Identity: id, Conn: conn, Listen: func() (net.PacketConn, error) {
			c, err := h.Listen(0)
			if err == nil {
				// The NAT forwards the relay ports as they are.
				port := c.LocalAddr().(*net.UDPAddr).Port
				b.Forward(uint16(port), netip.AddrPortFrom(h.Addr(), uint16(port)))
			}
			return c, err
		}}
		if named != "" {
			cfg.PublicAddr, _ = parseNodeAddr(named)
		}
		return nn.runNode(cfg)
	}
	listed := func(nn *nodeNet) []string {
		waitUntil(t, "a node", func() bool { return nn.srv.NodesUp() == 1 })
		return nn.srv.nodeAddrs()
	}

	t.Run("named", func(t *testing.T) {
		id := newIdentity(t)
		nn := newNodeNet(t, RelayConfig{NodesOnly: true}, id)
		states, _ := behindNAT(nn, id, natIP)
		if err := waitState(t, states); err != nil {
			t.Fatal(err)
		}
		if got := listed(nn); !slices.Equal(got, []string{natIP + ":21116"}) {
			t.Fatalf("nodes listed to peers: %v", got)
		}
		p := newRelayPair(t, nn.testNet, hostIP, clientIP, pairOpts{})
		relay, err := p.relay(t)
		if err != nil {
			t.Fatal(err)
		}
		if relay.Addr() != netip.MustParseAddr(natIP) {
			t.Fatalf("relayed through %s, want the node's public address", relay)
		}
	})

	t.Run("not reachable there", func(t *testing.T) {
		id := newIdentity(t)
		nn := newNodeNet(t, RelayConfig{}, id)
		h := nn.net.Host("198.51.100.30")
		states, _ := nn.runNode(NodeConfig{Identity: id, Conn: h.MustListen(21116), PublicAddr: netip.MustParseAddrPort("203.0.113.99:21116"),
			Listen: func() (net.PacketConn, error) { return h.Listen(0) }})
		if err := waitState(t, states); err != nil {
			t.Fatal(err)
		}
		if got := listed(nn); !slices.Equal(got, []string{"198.51.100.30:21116"}) {
			t.Fatalf("nodes listed to peers: %v, want where the node connects from", got)
		}
	})

	t.Run("pinned", func(t *testing.T) {
		id := newIdentity(t)
		nn := newNodeNet(t, RelayConfig{}, id)
		pin := func(addr string) {
			line := auth.EncodeKey(id.Public()) + "  pinned  " + addr + "\n"
			if err := os.WriteFile(nn.nodesFile, []byte(line), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := nn.srv.ReloadRelayNodes(true); err != nil {
				t.Fatal(err)
			}
		}
		pin("198.51.100.77")
		states, _ := behindNAT(nn, id, natIP+":21116")
		if err := waitState(t, states); err != nil {
			t.Fatal(err)
		}
		// The list wins, without a probe: the operator said so.
		if got := listed(nn); !slices.Equal(got, []string{"198.51.100.77:21116"}) {
			t.Fatalf("nodes listed to peers: %v, want the pinned address", got)
		}
		// Another address in the list: the node connects again under it.
		pin(natIP + ":21116")
		waitUntil(t, "the node under its new address", func() bool {
			got := nn.srv.nodeAddrs()
			return len(got) == 1 && got[0] == natIP+":21116"
		})
	})
}
