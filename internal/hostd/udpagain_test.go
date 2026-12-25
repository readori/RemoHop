package hostd_test

import (
	"context"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/signal"
	"github.com/readori/RemoHop/internal/wsdgram"
)

// wsSignal runs a rendezvous server with a relay on loopback UDP and its
// websocket bridge; it returns the UDP address and the bridge's URL.
func wsSignal(t *testing.T) (addr, url string) {
	t.Helper()
	srv, err := signal.NewServer(signal.Config{DataDir: t.TempDir(), Relay: &signal.RelayConfig{}})
	if err != nil {
		t.Fatal(err)
	}
	main, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	alt, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, main, alt) }()
	ts := httptest.NewServer(srv.WSHandler(signal.WSConfig{}))
	t.Cleanup(func() {
		ts.Close()
		cancel()
		<-done
		srv.Close()
	})
	return main.LocalAddr().String(), "ws" + strings.TrimPrefix(ts.URL, "http") + wsdgram.DefaultPath
}

// gatedUDP is a UDP socket behind a firewall that a test opens: it drops
// what is sent while the gate is shut, lets only small packets out (the
// NAT measurement's, not a handshake's) while it is ajar, and everything
// once it is open. slow holds back what an open gate lets out by that long
// (a time.Duration), and big is closed when the first packet of a
// handshake's size goes out through the open gate.
type gatedUDP struct {
	net.PacketConn
	gate atomic.Int32
	slow atomic.Int64
	big  chan struct{}
	once sync.Once
}

const (
	gateShut = iota
	gateAjar
	gateOpen
)

func newGatedUDP(t *testing.T) *gatedUDP {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return &gatedUDP{PacketConn: pc, big: make(chan struct{})}
}

func (g *gatedUDP) WriteTo(p []byte, a net.Addr) (int, error) {
	switch g.gate.Load() {
	case gateShut:
		return len(p), nil
	case gateAjar:
		if len(p) > 200 {
			return len(p), nil
		}
	}
	if len(p) > 1000 {
		g.once.Do(func() { close(g.big) })
	}
	if d := time.Duration(g.slow.Load()); d > 0 {
		b := append([]byte(nil), p...)
		time.AfterFunc(d, func() { g.PacketConn.WriteTo(b, a) })
		return len(p), nil
	}
	return g.PacketConn.WriteTo(p, a)
}

// bridgedHost starts a host whose UDP is blocked, so that it registers
// through the websocket bridge, with the waits of looking for UDP again
// cut short; quiet is how long the bridge must have been quiet for the
// host to leave it. offline reports whether the host has said since that
// it is not registered.
func bridgedHost(t *testing.T, quiet time.Duration) (h *hostd.Host, pc *gatedUDP, sig, url string, offline *atomic.Bool) {
	t.Helper()
	t.Cleanup(hostd.SetUDPAgainTiming(100*time.Millisecond, 300*time.Millisecond, quiet))
	old := signal.FallbackAfter
	signal.FallbackAfter = 300 * time.Millisecond
	t.Cleanup(func() { signal.FallbackAfter = old })

	sig, url = wsSignal(t)
	pc = newGatedUDP(t)
	h = startHost(t, hostd.Config{Signal: sig, SignalOptions: signal.Options{WS: url}, Password: "back-to-udp-test", PacketConn: pc})
	select {
	case <-h.Registered():
	case <-time.After(10 * time.Second):
		t.Fatal("the host did not register")
	}
	if st := h.Status(); st.Transport != "websocket" || !st.Online {
		t.Fatalf("the host registered over %q, online %v; want through the websocket bridge", st.Transport, st.Online)
	}
	offline = new(atomic.Bool)
	h.OnChange(func() {
		if !h.Status().Online {
			offline.Store(true)
		}
	})
	return h, pc, sig, url, offline
}

func waitTransport(t *testing.T, h *hostd.Host, want string) {
	t.Helper()
	// Long enough for a session whose end the host did not hear of (the
	// one packet that says so can be lost) to end by itself.
	deadline := time.Now().Add(30 * time.Second)
	for h.Status().Transport != want {
		if time.Now().After(deadline) {
			t.Fatalf("the host is registered over %q, want %q", h.Status().Transport, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A host that registered through the websocket bridge because UDP did not
// get through then (lost packets, a network that was not ready) does not
// stay there: when UDP works, it registers over UDP, without going offline
// in between and under the same ID, and clients connect directly again.
func TestBridgedHostMovesToUDP(t *testing.T) {
	h, pc, sig, url, offline := bridgedHost(t, 300*time.Millisecond)
	id := h.ID()
	if !hostd.BridgeConnected(h) {
		t.Fatal("the bridge's websocket is not open")
	}

	pc.gate.Store(gateOpen)
	waitTransport(t, h, "udp")
	if offline.Load() {
		t.Error("the host said it was offline while its registration moved")
	}
	if got := h.ID(); got != id {
		t.Errorf("the ID changed from %s to %s", id, got)
	}
	// The websocket is not kept open for nothing: it is closed, and stays
	// closed (the last packet of the connection that ran through it may
	// open it once more).
	deadline := time.Now().Add(10 * time.Second)
	var closedSince time.Time
	for closedSince.IsZero() || time.Since(closedSince) < time.Second {
		switch {
		case hostd.BridgeConnected(h):
			closedSince = time.Time{}
		case closedSince.IsZero():
			closedSince = time.Now()
		}
		if time.Now().After(deadline) {
			t.Fatal("the bridge's websocket is still open, or was opened again")
		}
		time.Sleep(10 * time.Millisecond)
	}

	conn, err := dial.Dial(testCtx(t), id, dial.Options{Signal: sig, SignalWS: url, Password: "back-to-udp-test", Dir: t.TempDir(), Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if info := dial.InfoOf(conn); info.Path == dial.PathRelayed {
		t.Errorf("the client's path is %q; the host is on UDP again and should be reached directly", info.Path)
	}
	if offline.Load() {
		t.Error("the host said it was offline")
	}
}

// A connection that runs through the bridge would end with it, so the host
// stays where it is while there is one, and moves when it is gone.
func TestBridgedHostStaysWhileTheBridgeIsInUse(t *testing.T) {
	h, pc, sig, url, offline := bridgedHost(t, 300*time.Millisecond)
	conn, err := dial.Dial(testCtx(t), h.ID(), dial.Options{Signal: sig, SignalWS: url, Password: "back-to-udp-test", Dir: t.TempDir(), Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if info := dial.InfoOf(conn); info.Path != dial.PathRelayed {
		t.Fatalf("the client's path to a bridged host is %q", info.Path)
	}

	pc.gate.Store(gateOpen)
	// Many times the wait between two looks.
	time.Sleep(1500 * time.Millisecond)
	if tr := h.Status().Transport; tr != "websocket" {
		t.Fatalf("the host moved to %q with a session running through the bridge", tr)
	}
	// The session is alive: a request on it is answered.
	if _, err := hostd.Pair(testCtx(t), conn, hostd.PairRequest{Name: "still-here"}); err != nil {
		t.Fatalf("a request on the session through the bridge: %v", err)
	}

	conn.Close()
	waitTransport(t, h, "udp")
	if offline.Load() {
		t.Error("the host said it was offline")
	}
}

// A client that has just been introduced may be on its way through the
// bridge, with no connection to show for it yet: the host waits until the
// introduction is old enough.
func TestBridgedHostWaitsForAnIntroducedClient(t *testing.T) {
	const quiet = 2 * time.Second
	h, pc, sig, _, offline := bridgedHost(t, quiet)
	sock, err := nat.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	sock.Locals = noLocals
	c, err := signal.Dial(testCtx(t), sock, sig, signal.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Connect(testCtx(t), h.ID(), nil, nat.TypeUnknown); err != nil {
		t.Fatalf("introduction: %v", err)
	}
	introduced := time.Now()

	pc.gate.Store(gateOpen)
	time.Sleep(quiet / 2)
	if tr := h.Status().Transport; tr != "websocket" {
		t.Fatalf("the host moved to %q %v after it answered an introduction", tr, time.Since(introduced).Round(10*time.Millisecond))
	}
	waitTransport(t, h, "udp")
	if since := time.Since(introduced); since < quiet {
		t.Errorf("the host moved %v after the introduction, want not before %v", since.Round(10*time.Millisecond), quiet)
	}
	if offline.Load() {
		t.Error("the host said it was offline")
	}
}

// A client that is introduced while the host is trying UDP again is not
// left behind either: once the rendezvous server has answered over UDP, the
// host looks at the bridge a second time, and stays when it is in use.
func TestBridgedHostStaysWhenAClientComesWhileItTriesUDP(t *testing.T) {
	const quiet = 4 * time.Second
	h, pc, sig, _, offline := bridgedHost(t, quiet)
	sock, err := nat.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	sock.Locals = noLocals
	c, err := signal.Dial(testCtx(t), sock, sig, signal.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// UDP gets out now, slowly: the host's handshake with the server takes
	// long enough for a client to be introduced in the middle of it.
	pc.slow.Store(int64(600 * time.Millisecond))
	pc.gate.Store(gateOpen)
	select {
	case <-pc.big:
	case <-time.After(15 * time.Second):
		t.Fatal("the host did not try UDP again")
	}
	if _, err := c.Connect(testCtx(t), h.ID(), nil, nat.TypeUnknown); err != nil {
		t.Fatalf("introduction: %v", err)
	}
	introduced := time.Now()
	for time.Since(introduced) < quiet-500*time.Millisecond {
		if tr := h.Status().Transport; tr != "websocket" {
			t.Fatalf("the host moved to %q %v after it answered an introduction that came while it was trying UDP",
				tr, time.Since(introduced).Round(10*time.Millisecond))
		}
		time.Sleep(20 * time.Millisecond)
	}
	waitTransport(t, h, "udp")
	if offline.Load() {
		t.Error("the host said it was offline")
	}
}

// Small packets that get out do not make UDP usable: where a handshake
// does not get through (a firewall that stops QUIC), the host keeps the
// registration it has, and does not give it up to try.
func TestBridgedHostStaysWhereTheHandshakeIsStopped(t *testing.T) {
	h, pc, sig, url, offline := bridgedHost(t, 300*time.Millisecond)
	pc.gate.Store(gateAjar)
	time.Sleep(1500 * time.Millisecond)
	if st := h.Status(); st.Transport != "websocket" || !st.Online {
		t.Fatalf("the host is registered over %q, online %v; want through the bridge still", st.Transport, st.Online)
	}
	if offline.Load() {
		t.Error("the host said it was offline")
	}
	if !hostd.BridgeConnected(h) {
		t.Error("the bridge's websocket was closed")
	}
	// And it is reachable there.
	conn, err := dial.Dial(testCtx(t), h.ID(), dial.Options{Signal: sig, SignalWS: url, Password: "back-to-udp-test", Dir: t.TempDir(), Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}
