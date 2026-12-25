package nat_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/nat/vnet"
)

// Connect's log lines the tests of the eager handshake count.
const (
	logEager   = "punch: QUIC handshake started with the first probe"
	logStarted = "punch: QUIC handshake started"
	logAnother = "punch: QUIC handshake not finished; starting another"
)

// logLines keeps the messages Connect logs.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) Enabled(context.Context, slog.Level) bool { return true }
func (l *logLines) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *logLines) WithGroup(string) slog.Handler            { return l }
func (l *logLines) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	l.lines = append(l.lines, r.Message)
	l.mu.Unlock()
	return nil
}

func (l *logLines) count(msg string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, m := range l.lines {
		if m == msg {
			n++
		}
	}
	return n
}

// eagerConnect runs both sides of a punch between two cone NATs, the
// client's QUIC handshake going out with its first probe if eager is
// valid, and checks that the connection carries data. It returns how long
// Connect took, the path, and what Connect logged.
func eagerConnect(t *testing.T, client, host *peer, eager netip.AddrPort, punchTime time.Duration) (time.Duration, nat.Punched, *logLines, error) {
	t.Helper()
	nonce := newNonce()
	hs, err := host.sock.PunchWith(nat.PunchConfig{Nonce: nonce, Role: nat.RoleHost, Remote: client.candidates,
		Lifetime: punchTime + time.Second, PeerNAT: client.natType, Observed: client.reflexive})
	if err != nil {
		t.Fatal(err)
	}
	defer hs.Close()
	id, _ := auth.NewIdentity()
	tlsConf, err := id.ClientTLS(testALPN, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	logged := &logLines{}
	start := time.Now()
	q, path, err := client.sock.Connect(ctx, nat.ConnectConfig{
		Nonce:     nonce,
		Remote:    host.candidates,
		TLS:       tlsConf,
		QUIC:      quicConf(),
		PunchTime: punchTime,
		PeerNAT:   host.natType,
		Observed:  host.reflexive,
		Eager:     eager,
		Logger:    slog.New(logged),
	})
	took := time.Since(start)
	if err != nil {
		return took, nat.Punched{}, logged, err
	}
	defer q.CloseWithError(0, "done")
	if path.Socket != nil {
		t.Fatalf("a punch between cones moved to a spare socket")
	}
	s, err := q.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	msg := []byte("with the first probe")
	if _, err := s.Write(msg); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if got, err := io.ReadAll(s); err != nil || string(got) != string(msg) {
		t.Fatalf("echo = %q, %v", got, err)
	}
	if ra, _ := netip.ParseAddrPort(q.RemoteAddr().String()); ra != path.Remote {
		t.Fatalf("Connect reported path %s but the connection runs to %s", path.Remote, q.RemoteAddr())
	}
	return took, path, logged, nil
}

// Between two cone NATs the QUIC handshake goes out with the first probe
// (ConnectConfig.Eager), and the connection is up a round trip sooner than
// when it waits for the probe's answer: after one round trip instead of
// two. One handshake is made, not two.
func TestEagerHandshakeSavesARoundTrip(t *testing.T) {
	const oneWay = 150 * time.Millisecond
	for _, kind := range []vnet.NATKind{vnet.FullCone, vnet.RestrictedCone, vnet.PortRestrictedCone, vnet.ConntrackCone} {
		pair := func() (*peer, *peer) {
			w := newWorld(t)
			client := w.behind("203.0.113.10", "192.168.1.10", kind)
			host := w.behind("203.0.113.20", "10.0.0.20", kind)
			serve(t, host)
			w.net.SetLatency(oneWay)
			return client, host
		}
		client, host := pair()
		plain, _, logged, err := eagerConnect(t, client, host, netip.AddrPort{}, 5*time.Second)
		if err != nil {
			t.Fatalf("%v, without: %v", kind, err)
		}
		if plain < 4*oneWay-20*time.Millisecond {
			t.Fatalf("%v: a punch and a handshake took %s, less than two round trips of %s", kind, plain, 2*oneWay)
		}
		if n := logged.count(logEager); n != 0 {
			t.Errorf("%v: %d eager handshakes without ConnectConfig.Eager", kind, n)
		}

		client, host = pair()
		took, path, logged, err := eagerConnect(t, client, host, host.reflexive, 5*time.Second)
		if err != nil {
			t.Fatalf("%v, eager: %v", kind, err)
		}
		if path.Remote != host.reflexive {
			t.Errorf("%v: path %s, want the host's reflexive address %s", kind, path.Remote, host.reflexive)
		}
		t.Logf("%v: connected in %s with the eager handshake, %s without", kind, took.Round(time.Millisecond), plain.Round(time.Millisecond))
		// One round trip, and half of another as the margin of a busy
		// machine: well under the two it took without.
		if took > 3*oneWay {
			t.Errorf("%v: with the handshake sent with the first probe, connecting took %s; want about one round trip (%s)", kind, took, 2*oneWay)
		}
		if took > plain-oneWay {
			t.Errorf("%v: %s with the eager handshake, %s without: not a round trip sooner", kind, took, plain)
		}
		if e, s, a := logged.count(logEager), logged.count(logStarted), logged.count(logAnother); e != 1 || s != 0 || a != 0 {
			t.Errorf("%v: %d eager handshakes, %d started on an answer, %d more: want 1, 0, 0", kind, e, s, a)
		}
	}
}

// The eager handshake's first packets do not get through (lost on the way,
// or the host's NAT was not open for them yet). The path's answer starts
// another handshake a moment later, as it would have started the first one
// without the eager one, so the connection is up about when it would have
// been: not after the seconds a lost first packet costs QUIC.
func TestEagerHandshakeFirstPacketsLost(t *testing.T) {
	const oneWay = 150 * time.Millisecond
	w := newWorld(t)
	client := w.behind("203.0.113.10", "192.168.1.10", vnet.PortRestrictedCone)
	host := w.behind("203.0.113.20", "10.0.0.20", vnet.PortRestrictedCone)
	serve(t, host)
	w.net.SetLatency(oneWay)
	// What the client sends of a handshake in the first quarter of a
	// second is lost: the eager one's first packets and their first repeat
	// (QUIC repeats them after 0.2 s, then after 0.4 s more). A probe is
	// a tenth of their size, and passes.
	start := time.Now()
	w.net.SetDrop(func(src, dst netip.AddrPort, data []byte) bool {
		return src.Addr() == client.reflexive.Addr() && dst == host.reflexive && len(data) >= 1000 &&
			time.Since(start) < 250*time.Millisecond
	})
	took, path, logged, err := eagerConnect(t, client, host, host.reflexive, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if path.Remote != host.reflexive {
		t.Errorf("path %s, want the host's reflexive address %s", path.Remote, host.reflexive)
	}
	t.Logf("connected in %s", took.Round(time.Millisecond))
	// Without the eager handshake: two round trips (600 ms). Here: the
	// answer after one, a moment's grace, and the second handshake's
	// round trip. The eager one's next repeat would be done at 900 ms.
	if took > 5*oneWay+50*time.Millisecond {
		t.Errorf("connecting took %s after the eager handshake's first packets were lost; want about two round trips (%s)", took, 4*oneWay)
	}
	if n := logged.count(logAnother); n == 0 {
		t.Errorf("no second handshake was started when the path answered and the eager one had not finished")
	}
}

// The eager handshake goes to an address that never answers, and the punch
// finds another path, or none. Connect finds the other path as it would
// have without, and a punch that fails is over when the punch time is, not
// when the eager handshake has timed out.
func TestEagerHandshakeToASilentAddress(t *testing.T) {
	const oneWay = 50 * time.Millisecond
	silent := netip.MustParseAddrPort("203.0.113.99:40000")

	t.Run("another path", func(t *testing.T) {
		w := newWorld(t)
		client := w.behind("203.0.113.10", "192.168.1.10", vnet.PortRestrictedCone)
		host := w.behind("203.0.113.20", "10.0.0.20", vnet.PortRestrictedCone)
		serve(t, host)
		w.net.SetLatency(oneWay)
		took, path, logged, err := eagerConnect(t, client, host, silent, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if path.Remote != host.reflexive {
			t.Errorf("path %s, want the host's reflexive address %s", path.Remote, host.reflexive)
		}
		if took > 4*oneWay+300*time.Millisecond {
			t.Errorf("connecting took %s beside an eager handshake to a silent address; want about two round trips (%s)", took, 4*oneWay)
		}
		if n := logged.count(logStarted); n != 1 {
			t.Errorf("%d handshakes started on a path's answer, want 1", n)
		}
	})

	t.Run("no path", func(t *testing.T) {
		w := newWorld(t)
		client := w.behind("203.0.113.10", "192.168.1.10", vnet.PortRestrictedCone)
		host := w.behind("203.0.113.20", "10.0.0.20", vnet.PortRestrictedCone)
		serve(t, host)
		w.net.SetLatency(oneWay)
		// Nothing gets from one to the other.
		w.net.SetDrop(func(src, dst netip.AddrPort, _ []byte) bool {
			c, h := client.reflexive.Addr(), host.reflexive.Addr()
			return src.Addr() == c && dst.Addr() == h || src.Addr() == h && dst.Addr() == c
		})
		const punchTime = time.Second
		took, _, _, err := eagerConnect(t, client, host, host.reflexive, punchTime)
		if !errors.Is(err, nat.ErrNoPath) {
			t.Fatalf("err = %v, want ErrNoPath", err)
		}
		// The handshake alone would give up after 3 s (quicConf).
		if took > punchTime+700*time.Millisecond {
			t.Errorf("Connect returned after %s; the punch time is %s", took, punchTime)
		}
	})
}
