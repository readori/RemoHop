package dial

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/nat/vnet"
	"github.com/readori/RemoHop/internal/signal"
)

// longRelayWait makes every wait relayWait does not set to 0 (or to the
// tailnet's time) d, for the test.
func longRelayWait(t *testing.T, d time.Duration) {
	t.Helper()
	oldMin, oldMax := relayWaitMin, relayWaitMax
	relayWaitMin, relayWaitMax = d, d
	t.Cleanup(func() { relayWaitMin, relayWaitMax = oldMin, oldMax })
}

func TestRelayWait(t *testing.T) {
	const (
		cone = nat.TypeCone
		sym  = nat.TypeSymmetric
		none = nat.TypeNone
		unk  = nat.TypeUnknown
	)
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	rtt := ms(100)
	quick := 2*rtt + relayMargin // 400 ms
	for _, tc := range []struct {
		name string
		o    punchOutlook
		want time.Duration
	}{
		// At once. Two symmetric NATs whose ports cannot both be predicted,
		// or whose peer does not take part (an older one), are not joint
		// and get nothing.
		{"hint", punchOutlook{local: cone, remote: cone, hinted: true, rtt: rtt}, 0},
		{"two symmetric NATs", punchOutlook{local: sym, remote: sym, rtt: rtt}, 0},
		{"two symmetric NATs, one predictable", punchOutlook{local: sym, remote: sym, rtt: rtt}, 0},
		{"hint beats a tailnet", punchOutlook{local: cone, remote: cone, hinted: true, tailnet: true, rtt: rtt}, 0},
		{"hint beats joint prediction", punchOutlook{local: sym, remote: sym, joint: true, hinted: true, rtt: rtt}, 0},

		// Two symmetric NATs punched by both predictions: the host's part
		// is done before we are introduced, ours takes a pass over the
		// spares.
		{"two predictable symmetric NATs", punchOutlook{local: sym, remote: sym, joint: true, rtt: rtt}, quick + nat.JointPassTime()},
		{"two predictable symmetric NATs, host forwards a port", punchOutlook{local: sym, remote: sym, joint: true, direct: true, rtt: rtt}, quick},

		// A path that needs no punch: quick, even between two symmetric
		// NATs (no relay for a pair that connects anyway).
		{"two symmetric NATs, host forwards a port", punchOutlook{local: sym, remote: sym, direct: true, rtt: rtt}, quick},
		{"host without NAT", punchOutlook{local: cone, remote: none, direct: true, rtt: rtt}, quick},

		// The host's NAT does not hold back its probes.
		{"symmetric host", punchOutlook{local: cone, remote: sym, rtt: rtt}, quick},
		{"predictable symmetric host", punchOutlook{local: cone, remote: sym, predicted: true, rtt: rtt}, quick + nat.PredictPassTime()},

		// The host primes its NAT.
		{"two cone NATs", punchOutlook{local: cone, remote: cone, rtt: rtt}, quick + nat.PrimeTime()},
		{"unknown NATs", punchOutlook{local: unk, remote: unk, rtt: rtt}, quick + nat.PrimeTime()},
		{"unknown here, symmetric host", punchOutlook{local: unk, remote: sym, rtt: rtt}, quick + nat.PrimeTime()},
		{"predictable symmetric client", punchOutlook{local: sym, remote: cone, predicted: true, rtt: rtt}, quick + nat.PrimeTime()},
		{"no NAT here, cone host", punchOutlook{local: none, remote: cone, rtt: rtt}, quick + nat.PrimeTime()},

		// Unlikely to punch: earlier than any cone pair.
		{"unpredictable symmetric client, no hard-NAT", punchOutlook{local: sym, remote: cone, rtt: rtt}, quick + nat.PrimeRungTime(2)},

		// Hard-NAT punching.
		{"hard, host sprays", punchOutlook{local: sym, remote: cone, hard: true, rtt: rtt}, nat.HostSprayLead() + nat.SprayHitTime() + quick},
		{"hard, client sprays", punchOutlook{local: cone, remote: sym, hard: true, rtt: rtt}, min(nat.SprayTime()+quick, relayWaitMax)},

		// Bounds.
		{"same NAT", punchOutlook{local: cone, remote: cone, sameNAT: true, rtt: rtt}, sameNATWait},
		{"tailnet", punchOutlook{local: sym, remote: sym, tailnet: true, rtt: rtt}, tailnetPunchTime},
		{"floor", punchOutlook{local: cone, remote: sym, rtt: 0}, relayWaitMin},
		{"ceiling", punchOutlook{local: cone, remote: cone, rtt: 5 * time.Second}, relayWaitMax},
		{"no round trip measured", punchOutlook{local: cone, remote: cone}, relayMargin + nat.PrimeTime()},
	} {
		got, why := relayWait(tc.o)
		if got != tc.want || why == "" {
			t.Errorf("%s: relayWait = %s (%q), want %s", tc.name, got, why, tc.want)
		}
	}

	// Every pair that punches at all gets longer than a working punch
	// needs at that round trip, and less than the fixed 1.5 s it used to
	// get unless the punch itself needs that.
	for _, r := range []time.Duration{ms(10), ms(50), ms(100), ms(200)} {
		cones, _ := relayWait(punchOutlook{local: cone, remote: cone, rtt: r})
		unlikely, _ := relayWait(punchOutlook{local: sym, remote: cone, rtt: r})
		symHost, _ := relayWait(punchOutlook{local: cone, remote: sym, rtt: r})
		joint, _ := relayWait(punchOutlook{local: sym, remote: sym, joint: true, rtt: r})
		if unlikely >= cones || symHost >= cones || symHost < 2*r || joint >= cones || joint < 2*r+nat.JointPassTime() {
			t.Errorf("at %s: cones %s, unlikely %s, symmetric host %s, joint %s", r, cones, unlikely, symHost, joint)
		}
	}
}

func TestOffersDirect(t *testing.T) {
	ap := netip.MustParseAddrPort
	reflexive := ap("203.0.113.20:40001")
	v6 := ap("[2001:db8::20]:5000")
	for _, tc := range []struct {
		name string
		host signal.Peer
		ours []netip.AddrPort
		want bool
	}{
		{"behind a NAT", signal.Peer{Reflexive: reflexive, NAT: nat.TypeSymmetric, Local: []netip.AddrPort{ap("10.0.0.20:5000")}}, nil, false},
		{"forwarded port", signal.Peer{Reflexive: reflexive, NAT: nat.TypeSymmetric, Local: []netip.AddrPort{ap("203.0.113.20:41641")}}, nil, true},
		{"no NAT", signal.Peer{Reflexive: reflexive, NAT: nat.TypeNone}, nil, true},
		{"IPv6 there only", signal.Peer{Reflexive: reflexive, NAT: nat.TypeSymmetric, Local: []netip.AddrPort{v6}}, []netip.AddrPort{ap("192.168.1.10:5000")}, false},
		{"IPv6 on both sides", signal.Peer{Reflexive: reflexive, NAT: nat.TypeSymmetric, Local: []netip.AddrPort{v6}}, []netip.AddrPort{ap("[2001:db8:1::10]:6000")}, true},
		{"link-local IPv6 only", signal.Peer{Reflexive: reflexive, NAT: nat.TypeSymmetric, Local: []netip.AddrPort{ap("[fe80::1]:5000")}}, []netip.AddrPort{ap("[fe80::2]:6000")}, false},
	} {
		if got := offersDirect(tc.host, tc.ours); got != tc.want {
			t.Errorf("%s: offersDirect = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// relayStart returns when the relay was set up after the introduction in
// the steps of a dial, and whether it was.
func relayStart(t *testing.T, steps []step) (time.Duration, bool) {
	t.Helper()
	var intro, start time.Duration
	var introduced, started bool
	for _, s := range steps {
		switch s.name {
		case stepIntroduction:
			intro, introduced = s.at, true
		case stepRelayStart:
			start, started = s.at, true
		}
	}
	if !introduced {
		t.Fatalf("no introduction in %v", steps)
	}
	return start - intro, started
}

// End to end at realistic distances: a pair that is unlikely to punch gets
// the relay well before the fixed 1.5 s it used to wait, two symmetric NATs
// get it at once, and pairs that punch, or have a forwarded port, never
// start one.
func TestRelayWaitEndToEnd(t *testing.T) {
	random := func(b *vnet.NAT) { b.SetRandomPorts(true); b.SeedPorts(7) }
	for _, tc := range []struct {
		name               string
		client, host       vnet.NATKind
		clientNAT, hostNAT func(*vnet.NAT)
		mapped             bool
		wantPath           Path
		// relayBefore: the relay must have started within this long of
		// the introduction; zero: it must not have started at all.
		relayBefore time.Duration
	}{
		{"unpredictable symmetric client, port-restricted host", vnet.Symmetric, vnet.PortRestrictedCone, random, nil, false, PathRelayed, 1200 * time.Millisecond},
		{"two symmetric NATs", vnet.Symmetric, vnet.Symmetric, random, nil, false, PathRelayed, 200 * time.Millisecond},
		{"two port-restricted cones", vnet.PortRestrictedCone, vnet.PortRestrictedCone, nil, nil, false, PathPunched, 0},
		{"two symmetric NATs, host forwards a port", vnet.Symmetric, vnet.Symmetric, nil, random, true, PathDirect, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := relayWorld(t, &signal.RelayConfig{})
			w.net.SetPathLatency("203.0.113.10", "198.51.100.1", 20*time.Millisecond)
			w.net.SetPathLatency("203.0.113.20", "198.51.100.1", 30*time.Millisecond)
			w.net.SetPathLatency("203.0.113.10", "203.0.113.20", 25*time.Millisecond)
			box := func(ip string, kind vnet.NATKind, setup func(*vnet.NAT)) *vnet.NAT {
				b := w.net.NAT(ip, kind)
				if setup != nil {
					setup(b)
				}
				return b
			}
			hostBox := box("203.0.113.20", tc.host, tc.hostNAT)
			hh := hostBox.Host("10.0.0.20")
			pc := hh.MustListen(0)
			cfg := hostd.Config{Signal: vnetSignal, PacketConn: pc, Locals: func() []netip.Addr { return []netip.Addr{hh.Addr()} }}
			if tc.mapped {
				fwd := hostBox.Forward(41641, pc.LocalAddr().(*net.UDPAddr).AddrPort())
				cfg.Mapped = func() netip.AddrPort { return fwd }
			}
			host := startHost(t, cfg)
			waitFor(t, func() bool { return host.Status().NAT != string(nat.TypeUnknown) })
			// The client opens no spares, so no hard-NAT punching.
			opts := w.options(box("203.0.113.10", tc.client, tc.clientNAT).Host("192.168.1.10"), host.Password())
			opts.PunchTime = 0
			var steps []step
			testHookTimeline = func(s []step) { steps = s }
			defer func() { testHookTimeline = nil }()
			conn, err := Dial(testCtx(t), host.ID(), opts)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			if got := InfoOf(conn).Path; got != tc.wantPath {
				t.Fatalf("path %s, want %s", got, tc.wantPath)
			}
			echo(t, conn)
			after, started := relayStart(t, steps)
			switch {
			case tc.relayBefore == 0 && started:
				t.Errorf("relay started %s after the introduction for a pair that connects directly", after)
			case tc.relayBefore > 0 && !started:
				t.Errorf("relayed without the relay racing the punch: %v", steps)
			case tc.relayBefore > 0 && after > tc.relayBefore:
				t.Errorf("relay started %s after the introduction, want within %s", after, tc.relayBefore)
			}
		})
	}
}
