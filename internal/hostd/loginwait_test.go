package hostd_test

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nat/vnet"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/quic-go"
)

// The waits of a login follow the connection's round trip, between what a
// near client gets and a bound.
func TestLoginWaits(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct{ rtt, hello, login time.Duration }{
		{0, 2000 * ms, 5000 * ms},
		{-5 * ms, 2000 * ms, 5000 * ms},
		{40 * ms, 2000 * ms, 5000 * ms},
		{200 * ms, 2000 * ms, 5000 * ms},
		{300 * ms, 3000 * ms, 5000 * ms},
		{600 * ms, 6000 * ms, 7200 * ms},
		{800 * ms, 8000 * ms, 9600 * ms},
		{1500 * ms, 8000 * ms, 12000 * ms},
		{time.Minute, 8000 * ms, 12000 * ms},
	} {
		hello, login := hostd.LoginWaits(tc.rtt)
		if hello != tc.hello || login != tc.login {
			t.Errorf("round trip %s: hello %s and login %s, want %s and %s", tc.rtt, hello, login, tc.hello, tc.login)
		}
	}
}

// A client far away has longer to send its login hello than one nearby:
// what a lost packet costs it is counted in round trips. With 300 ms there
// and back, a host that used to hang up after two seconds waits three; a
// client next door still gets two.
func TestHostWaitsLongerForAFarClientsHello(t *testing.T) {
	for _, tc := range []struct {
		name        string
		oneWay      time.Duration
		alive, gone time.Duration // since the client's handshake
	}{
		// The host hangs up 3 s after its own handshake, which is half a
		// round trip after the client's, and the client hears of it
		// another half later: 3.3 s.
		{"far", 150 * time.Millisecond, 2800 * time.Millisecond, 3900 * time.Millisecond},
		{"near", 0, 1500 * time.Millisecond, 2600 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n := vnet.New()
			n.SetLatency(tc.oneWay)
			hh := n.Host("203.0.113.20")
			h, err := hostd.New(hostd.Config{Dir: t.TempDir(), PacketConn: hh.MustListen(4000),
				Locals: func() []netip.Addr { return []netip.Addr{hh.Addr()} }})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- h.Run(ctx) }()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Errorf("host: %v", err)
				}
			}()

			id, err := auth.NewIdentity()
			if err != nil {
				t.Fatal(err)
			}
			conf, err := id.ClientTLS(peer.ALPN, nil)
			if err != nil {
				t.Fatal(err)
			}
			tr := &quic.Transport{Conn: n.Host("203.0.113.10").MustListen(0)}
			defer tr.Close()
			dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
			defer dcancel()
			q, err := tr.Dial(dctx, net.UDPAddrFromAddrPort(netip.MustParseAddrPort("203.0.113.20:4000")), conf, peer.QUICConfig())
			if err != nil {
				t.Fatal(err)
			}
			defer q.CloseWithError(0, "")
			up := time.Now()

			// The client says nothing; the host waits, and then hangs up.
			select {
			case <-q.Context().Done():
				t.Fatalf("the host hung up %s after the handshake: %v", time.Since(up).Round(10*time.Millisecond), context.Cause(q.Context()))
			case <-time.After(time.Until(up.Add(tc.alive))):
			}
			select {
			case <-q.Context().Done():
			case <-time.After(time.Until(up.Add(tc.gone))):
				t.Fatalf("the host has not hung up %s after the handshake", tc.gone)
			}
			// And it says why, for the client to tell its user.
			cause := context.Cause(q.Context())
			if ae, ok := errors.AsType[*quic.ApplicationError](cause); !ok || !ae.Remote || !strings.Contains(ae.ErrorMessage, "did not arrive in time") {
				t.Errorf("the host hung up with %v, want it to say that the login did not arrive in time", cause)
			}
		})
	}
}
