package dial

import (
	"net/netip"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/nat/vnet"
	"github.com/readori/RemoHop/internal/signal"
)

// Two symmetric NATs, at realistic distances, through an unchanged
// rendezvous server that offers a relay. When both hand out their ports in
// sequence and both sides take part (internal/nat, joint.go), the whole
// stack connects directly, before the relay is due, also with other
// traffic behind either NAT between the measurement and the punch. When
// either picks its ports at random, or the client does not offer (as an
// older one would not), the relay is set up at once as before.
func TestEndToEndJoint(t *testing.T) {
	t.Cleanup(nat.SetSpareLimitForTest(1 << 12))
	stride := func(s int) func(*vnet.NAT) { return func(b *vnet.NAT) { b.SetPortStep(s) } }
	random := func(b *vnet.NAT) { b.SetRandomPorts(true); b.SeedPorts(7) }
	for _, tc := range []struct {
		name               string
		clientNAT, hostNAT func(*vnet.NAT)
		// clientBurn ports are taken from the client's NAT right before
		// the punch, hostBurn from the host's after it measured it.
		clientBurn, hostBurn int
		// noSpares: the client cannot open spares, so it does not offer
		// to take part, as an older client does not.
		noSpares bool
		direct   bool
	}{
		{name: "+1 and +1", clientNAT: stride(1), hostNAT: stride(1), direct: true},
		{name: "+2 client, +1 host", clientNAT: stride(2), hostNAT: stride(1), direct: true},
		{name: "+1 client, +2 host", clientNAT: stride(1), hostNAT: stride(2), direct: true},
		{name: "traffic behind the client's NAT", clientNAT: stride(1), hostNAT: stride(1), clientBurn: 3, direct: true},
		{name: "traffic behind the host's NAT", clientNAT: stride(1), hostNAT: stride(1), hostBurn: 6, direct: true},
		{name: "random client, sequential host", clientNAT: random, hostNAT: stride(1)},
		{name: "sequential client, random host", clientNAT: stride(1), hostNAT: random},
		{name: "client does not take part", clientNAT: stride(1), hostNAT: stride(1), noSpares: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := relayWorld(t, &signal.RelayConfig{})
			w.net.SetPathLatency("203.0.113.10", "198.51.100.1", 20*time.Millisecond)
			w.net.SetPathLatency("203.0.113.20", "198.51.100.1", 30*time.Millisecond)
			w.net.SetPathLatency("203.0.113.10", "203.0.113.20", 25*time.Millisecond)
			hb := w.net.NAT("203.0.113.20", vnet.Symmetric)
			tc.hostNAT(hb)
			hh := hb.Host("10.0.0.20")
			host := startHost(t, hostd.Config{
				Signal:      vnetSignal,
				PacketConn:  hh.MustListen(0),
				Locals:      func() []netip.Addr { return []netip.Addr{hh.Addr()} },
				ListenSpare: listenOn(hh),
			})
			waitFor(t, func() bool { return host.Status().NAT != string(nat.TypeUnknown) })
			hb.Burn(tc.hostBurn)
			cb := w.net.NAT("203.0.113.10", vnet.Symmetric)
			tc.clientNAT(cb)
			ch := cb.Host("192.168.1.10")
			opts := w.options(ch, host.Password())
			opts.PunchTime = 0
			if !tc.noSpares {
				opts.PacketConn.Close() // sockets come from Listen instead
				opts.PacketConn, opts.Listen = nil, listenOn(ch)
			}
			beforePunch = func(int) { cb.Burn(tc.clientBurn) }
			defer func() { beforePunch = nil }()
			var steps []step
			testHookTimeline = func(s []step) { steps = s }
			defer func() { testHookTimeline = nil }()
			rec := recordOutcomes(t, nil)

			start := time.Now()
			conn, err := Dial(testCtx(t), host.ID(), opts)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			took := time.Since(start)
			echo(t, conn)
			info := InfoOf(conn)
			after, started := relayStart(t, steps)
			if tc.direct {
				if info.Path != PathPunched || info.Remote.Addr() != netip.MustParseAddr("203.0.113.20") {
					t.Fatalf("path %s to %s, want punched to the host's NAT", info.Path, info.Remote)
				}
				if started {
					t.Errorf("relay started %s after the introduction for a pair that punches", after)
				}
				if took > 1500*time.Millisecond {
					t.Errorf("connect took %s", took)
				}
				if o := rec.next(t).o; o.Path != signal.PathPredicted {
					t.Errorf("reported path %q, want %q", o.Path, signal.PathPredicted)
				}
				return
			}
			if info.Path != PathRelayed {
				t.Fatalf("path %s, want relayed", info.Path)
			}
			if !started || after > 200*time.Millisecond {
				t.Errorf("relay started %v, %s after the introduction; want at once", started, after)
			}
		})
	}
}
