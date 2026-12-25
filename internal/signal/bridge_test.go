package signal

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/wsdgram"
)

// raceTiming shortens the waits of DialOrBridge for a test.
func raceTiming(t *testing.T, head, grace, fallback time.Duration) {
	t.Helper()
	oh, og, of := BridgeHeadStart, MinUDPGrace, FallbackAfter
	BridgeHeadStart, MinUDPGrace, FallbackAfter = head, grace, fallback
	t.Cleanup(func() { BridgeHeadStart, MinUDPGrace, FallbackAfter = oh, og, of })
}

// countingBridge is a websocket bridge in front of w's server that counts
// the connections it gets.
func countingBridge(t *testing.T, w *wsWorld) (url string, opened *atomic.Int32) {
	t.Helper()
	opened = new(atomic.Int32)
	h := w.srv.WSHandler(WSConfig{})
	ts := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		opened.Add(1)
		h.ServeHTTP(rw, r)
	}))
	t.Cleanup(ts.Close)
	return "ws" + strings.TrimPrefix(ts.URL, "http") + wsdgram.DefaultPath, opened
}

func blackholeSocket(t *testing.T) *nat.Socket {
	t.Helper()
	sock, err := nat.NewSocket(newBlackhole())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sock.Close() })
	return sock
}

// Where UDP is blocked the bridge is found to work while UDP is still being
// waited for, and the dial goes there after the grace instead of after the
// whole fallback time.
func TestDialOrBridgeDoesNotWaitOutUDP(t *testing.T) {
	ctx := testCtx(t)
	w := newWSWorld(t, &RelayConfig{}, WSConfig{})
	url, opened := countingBridge(t, w)
	raceTiming(t, 50*time.Millisecond, 400*time.Millisecond, 8*time.Second)

	start := time.Now()
	c, wc, err := DialOrBridge(ctx, blackholeSocket(t), w.main, Options{WS: url}, time.Minute, nil, nil)
	took := time.Since(start)
	if c != nil || wc == nil || err == nil {
		t.Fatalf("DialOrBridge through a black hole = %v, %v, %v; want the bridge and UDP's error", c, wc, err)
	}
	defer wc.Close()
	if !wc.Connected() {
		t.Error("the bridge was handed over unconnected")
	}
	if took < 350*time.Millisecond || took > 3*time.Second {
		t.Errorf("went to the bridge after %v, want after the grace of 400 ms and long before the fallback time of 8 s", took)
	}
	if n := opened.Load(); n != 1 {
		t.Errorf("%d websocket connections, want 1", n)
	}
	// The bridge that was handed over is the one the dial goes on with.
	sock, err := nat.NewSocket(wc)
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	bc, err := DialBridge(ctx, sock, wc, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	if !bc.Bridged() || opened.Load() != 1 {
		t.Errorf("bridged = %v with %d websocket connections", bc.Bridged(), opened.Load())
	}
}

// Where UDP works nothing touches the bridge: the rendezvous handshake is
// over before the head start is.
func TestDialOrBridgePrefersUDP(t *testing.T) {
	ctx := testCtx(t)
	w := newWSWorld(t, &RelayConfig{}, WSConfig{})
	url, opened := countingBridge(t, w)
	raceTiming(t, 2*time.Second, 3*time.Second, 8*time.Second)

	c, wc, err := DialOrBridge(ctx, w.udpSocket(), w.main, Options{WS: url}, time.Minute, nil, nil)
	if err != nil || c == nil || wc != nil {
		t.Fatalf("DialOrBridge = %v, %v, %v; want a client over UDP", c, wc, err)
	}
	defer c.Close()
	if c.Bridged() || opened.Load() != 0 {
		t.Errorf("bridged = %v, %d websocket connections; want UDP and none", c.Bridged(), opened.Load())
	}
}

// UDP that answers late, but within the grace, still wins over a bridge
// that is up: a session through the bridge is relayed for its whole life.
func TestDialOrBridgeGivesUDPItsGrace(t *testing.T) {
	ctx := testCtx(t)
	w := newWSWorld(t, &RelayConfig{}, WSConfig{})
	url, opened := countingBridge(t, w)
	raceTiming(t, 20*time.Millisecond, 3*time.Second, 8*time.Second)

	// A socket whose first 300 ms of packets are lost.
	uc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sock, err := nat.NewSocket(&lateConn{PacketConn: uc, from: time.Now().Add(300 * time.Millisecond)})
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	sock.Locals = func() []netip.Addr { return nil }
	c, wc, err := DialOrBridge(ctx, sock, w.main, Options{WS: url}, time.Minute, nil, nil)
	if err != nil || c == nil || wc != nil {
		t.Fatalf("DialOrBridge = %v, %v, %v; want a client over UDP", c, wc, err)
	}
	defer c.Close()
	if opened.Load() != 1 {
		t.Errorf("%d websocket connections; the bridge should have been tried alongside", opened.Load())
	}
}

// lateConn drops what is written before from; if over is set, only the
// packets longer than that, which leaves the reflect requests of the NAT
// measurement (40 bytes) and takes the handshake's.
type lateConn struct {
	net.PacketConn
	from time.Time
	over int
}

func (l *lateConn) WriteTo(p []byte, a net.Addr) (int, error) {
	if time.Now().Before(l.from) && len(p) > l.over {
		return len(p), nil
	}
	return l.PacketConn.WriteTo(p, a)
}

// handshakeLateSocket is a UDP socket whose reflect requests get through
// from the start and whose larger packets, the handshake's, do from from.
func handshakeLateSocket(t *testing.T, from time.Time) *nat.Socket {
	t.Helper()
	uc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sock, err := nat.NewSocket(&lateConn{PacketConn: uc, from: from, over: 200})
	if err != nil {
		uc.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { sock.Close() })
	sock.Locals = func() []netip.Addr { return nil }
	return sock
}

// A handshake that loses its first packets takes longer than the grace,
// and the bridge is up meanwhile. The server has answered the NAT
// measurement over UDP, though, so UDP is not blocked: the dial waits for
// the handshake and does not go to the bridge, where every session would
// be relayed over TCP.
func TestDialOrBridgeWaitsForUDPThatAnswers(t *testing.T) {
	ctx := testCtx(t)
	w := newWSWorld(t, &RelayConfig{}, WSConfig{})
	url, opened := countingBridge(t, w)
	raceTiming(t, 20*time.Millisecond, 300*time.Millisecond, 8*time.Second)

	// The handshake's packets of 0, 0.2 and 0.6 s are lost; the ones of
	// 1.4 s arrive, long after the grace.
	start := time.Now()
	sock := handshakeLateSocket(t, start.Add(900*time.Millisecond))
	c, wc, err := DialOrBridge(ctx, sock, w.main, Options{WS: url}, time.Minute, nil, nil)
	took := time.Since(start)
	if err != nil || c == nil || wc != nil {
		if wc != nil {
			wc.Close()
		}
		t.Fatalf("DialOrBridge = %v, %v, %v after %v; want a client over UDP", c, wc, err, took.Round(time.Millisecond))
	}
	defer c.Close()
	if c.Bridged() {
		t.Error("the client is bridged")
	}
	if took < 900*time.Millisecond || took > 4*time.Second {
		t.Errorf("connected after %v, want once the handshake got through at about 1.4 s", took.Round(time.Millisecond))
	}
	if opened.Load() != 1 {
		t.Errorf("%d websocket connections; the bridge should have been tried alongside, once", opened.Load())
	}
	if sock.ReflectAnswers() == 0 {
		t.Error("no reflect answer was counted")
	}
}

// Small packets that get through do not make a handshake: where they are
// all that does (a firewall that stops QUIC), the dial still goes to the
// bridge, when UDP's whole time is over.
func TestDialOrBridgeGivesUpAHandshakeThatNeverComes(t *testing.T) {
	ctx := testCtx(t)
	w := newWSWorld(t, &RelayConfig{}, WSConfig{})
	url, _ := countingBridge(t, w)
	raceTiming(t, 20*time.Millisecond, 300*time.Millisecond, 1500*time.Millisecond)

	start := time.Now()
	sock := handshakeLateSocket(t, start.Add(time.Hour))
	c, wc, err := DialOrBridge(ctx, sock, w.main, Options{WS: url}, time.Minute, nil, nil)
	took := time.Since(start)
	if c != nil || wc == nil || err == nil {
		if c != nil {
			c.Close()
		}
		t.Fatalf("DialOrBridge = %v, %v, %v; want the bridge and UDP's error", c, wc, err)
	}
	defer wc.Close()
	if !wc.Connected() {
		t.Error("the bridge was handed over unconnected")
	}
	if took < 1400*time.Millisecond || took > 4*time.Second {
		t.Errorf("went to the bridge after %v, want when the fallback time of 1.5 s was over", took.Round(time.Millisecond))
	}
	if sock.ReflectAnswers() == 0 {
		t.Error("no reflect answer was counted: the test did not test what it says")
	}
}

// A bridge that was only guessed and is not there leaves UDP its whole
// time, and the error is UDP's.
func TestDialOrBridgeGuessedBridgeMissing(t *testing.T) {
	ctx := testCtx(t)
	raceTiming(t, 20*time.Millisecond, 100*time.Millisecond, 700*time.Millisecond)
	// A closed TCP port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "ws://" + ln.Addr().String() + wsdgram.DefaultPath
	ln.Close()

	start := time.Now()
	c, wc, err := DialOrBridge(ctx, blackholeSocket(t), "127.0.0.1:9", Options{WS: dead, WSFound: BridgeGuessed}, time.Minute, nil, nil)
	if c != nil || wc != nil || err == nil {
		t.Fatalf("DialOrBridge = %v, %v, %v; want an error", c, wc, err)
	}
	if took := time.Since(start); took < 600*time.Millisecond {
		t.Errorf("gave up after %v; UDP should have had the whole fallback time of 700 ms", took)
	}
	if msg := err.Error(); !strings.Contains(msg, "unreachable") || !strings.Contains(msg, "nor was a websocket bridge found at "+dead) || strings.HasPrefix(msg, "rendezvous server's websocket bridge") {
		t.Errorf("error does not lead with UDP's failure and mention the guess: %v", err)
	}
	// A configured bridge that fails is the headline.
	_, _, err = DialOrBridge(ctx, blackholeSocket(t), "127.0.0.1:9", Options{WS: dead}, time.Minute, nil, nil)
	if err == nil || !strings.HasPrefix(err.Error(), "rendezvous server's websocket bridge") || !strings.Contains(err.Error(), "over UDP") {
		t.Errorf("configured bridge down: %v", err)
	}
}

// A caller's own bridge that was connected alongside and then not needed is
// not left open.
func TestDialOrBridgeDisconnectsUnusedBridge(t *testing.T) {
	ctx := testCtx(t)
	w := newWSWorld(t, &RelayConfig{}, WSConfig{})
	raceTiming(t, 0, 3*time.Second, 8*time.Second)
	own, _ := w.bridge(nil)

	uc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sock, err := nat.NewSocket(&lateConn{PacketConn: uc, from: time.Now().Add(400 * time.Millisecond)})
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	sock.Locals = func() []netip.Addr { return nil }
	c, wc, err := DialOrBridge(ctx, sock, w.main, Options{WS: w.url}, time.Minute, own, nil)
	if err != nil || c == nil || wc != nil {
		t.Fatalf("DialOrBridge = %v, %v, %v; want a client over UDP", c, wc, err)
	}
	defer c.Close()
	deadline := time.Now().Add(2 * time.Second)
	for own.Connected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if own.Connected() {
		t.Fatal("the unused bridge was left connected")
	}
	// It is still good for the day it is needed.
	if err := own.Connect(ctx); err != nil || !own.Connected() {
		t.Fatalf("connecting the bridge again: %v", err)
	}
}

// A server started with --ws-url tells every peer where its bridge is; a
// peer remembers it per server and finds it when nothing is configured.
func TestServerAnnouncesBridge(t *testing.T) {
	ctx := testCtx(t)
	w := newWSWorld(t, &RelayConfig{}, WSConfig{})
	const announced = "wss://bridge.example.org/remohop/v1/udp"
	w.srv.AnnounceBridge(announced)

	hostDir, cliDir := t.TempDir(), t.TempDir()
	hc, err := Dial(ctx, w.udpSocket(), w.main, Options{HintDir: hostDir})
	if err != nil {
		t.Fatal(err)
	}
	defer hc.Close()
	reg, err := hc.Register(ctx, newIdentity(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := AnnouncedBridge(hostDir, w.main); got != announced {
		t.Fatalf("a registered host remembers %q, want %q", got, announced)
	}
	go hc.ServeOffers(ctx, func(Offer) Answer { return Answer{} })

	cc, err := Dial(ctx, w.udpSocket(), w.main, Options{HintDir: cliDir})
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	if _, err := cc.Connect(ctx, reg.ID, nil, nat.TypeUnknown); err != nil {
		t.Fatal(err)
	}
	if got := AnnouncedBridge(cliDir, w.main); got != announced {
		t.Fatalf("a client that was introduced remembers %q, want %q", got, announced)
	}
	// It is what a machine with only the server's address configured uses.
	var o Options
	findBridge(&o, cliDir, w.main)
	if o.WS != announced || o.WSFound != BridgeAnnounced {
		t.Fatalf("findBridge = %+v", o)
	}
	// Per server: another one is not offered this one's bridge.
	if got := AnnouncedBridge(cliDir, "other.example.net:21116"); got != "" {
		t.Fatalf("bridge of another server: %q", got)
	}

	// A server that no longer announces one is believed.
	w.srv.AnnounceBridge("")
	if _, err := cc.Connect(ctx, reg.ID, nil, nat.TypeUnknown); err != nil {
		t.Fatal(err)
	}
	if got := AnnouncedBridge(cliDir, w.main); got != "" {
		t.Fatalf("still remembers %q after the server stopped announcing", got)
	}
	// Through the bridge nothing is noted: the server has no name there.
	w.srv.AnnounceBridge(announced)
	wc, bsock := w.bridge(nil)
	bc, err := DialBridge(ctx, bsock, wc, Options{HintDir: cliDir})
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	if _, err := bc.Connect(ctx, reg.ID, nil, nat.TypeUnknown); err != nil {
		t.Fatal(err)
	}
	if got := AnnouncedBridge(cliDir, wc.ServerAddr().String()); got != "" {
		t.Fatalf("noted a bridge for the bridge's placeholder address: %q", got)
	}
}

func TestCheckWSURL(t *testing.T) {
	for _, c := range []struct {
		url, listen, path, want string
		ok                      bool
	}{
		{"", "", "", "", true},
		{"wss://Relay.Example.com", ":8080", "", "wss://relay.example.com/remohop/v1/udp", true},
		{"wss://relay.example.com/remohop/v1/udp", ":8080", "/remohop/v1/udp", "wss://relay.example.com/remohop/v1/udp", true},
		{"wss://relay.example.com", "", "", "", false},                // no bridge to announce
		{"wss://relay.example.com", ":8080", "/elsewhere", "", false}, // not where peers would look
		{"wss://relay.example.com/elsewhere", ":8080", "", "", false}, // not a path a peer accepts
		{"ws://relay.example.com", ":8080", "", "", false},            // not TLS
		{"https://relay.example.com", ":8080", "", "", false},         // not a websocket URL
		{"wss://relay.example.com/?token=1", ":8080", "", "", false},  // a query
		{"wss://u:p@relay.example.com", ":8080", "", "", false},       // credentials
	} {
		got, err := checkWSURL(c.url, c.listen, c.path)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("checkWSURL(%q, %q, %q) = %q, %v; want %q, ok=%v", c.url, c.listen, c.path, got, err, c.want, c.ok)
		}
	}
	for host, want := range map[string]string{
		"signal.example.com":  "wss://signal.example.com/remohop/v1/udp",
		"Signal.Example.COM.": "wss://signal.example.com/remohop/v1/udp",
		"203.0.113.7":         "",
		"2001:db8::1":         "",
		"":                    "",
	} {
		if got := wsdgram.ForHost(host); got != want {
			t.Errorf("ForHost(%q) = %q, want %q", host, got, want)
		}
	}
}
