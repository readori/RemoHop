package dial

import (
	"net/netip"
	"time"

	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/signal"
)

// When to set up the relay
//
// A dial whose server offers a relay punches alone first, and sets the
// relay up alongside the punch if no path has answered after a while
// (punchOrRelay). The wait is a guess at how long a punch that is going to
// work can take, made from what the introduction says: the two NAT types,
// how the punch will go about them, and how far away the host is. A path
// that works answers within a round trip of the punch's start, give or
// take a lost probe, once whatever the punch has to wait for on top has
// happened: the host's priming reaching its NAT, a spray meeting a spare.
// So the wait is that, plus two round trips and a margin:
//
//   - a pair that punches at once (the host has no NAT or a forwarded
//     port, both sides have IPv6, the host's NAT is symmetric and does not
//     hold back its probes): quick;
//   - a host behind a cone NAT primes it before the client's probes can
//     get in, which for a NAT far into the provider's network takes until
//     the last rung of the priming ladder: that much longer;
//   - a symmetric client whose ports cannot be predicted, facing a cone
//     host and no hard-NAT punching: only works if the host's NAT does not
//     filter by port, and then as fast as any cone pair behind a near NAT,
//     so it gets the first rungs of the ladder and not the last;
//   - a hard-NAT punch: the spray's lead and enough of it to meet a spare
//     almost surely; all of it when the host is the symmetric side, as a
//     session that starts on the relay then stays there (upgrade.go);
//   - two symmetric NATs that both hand out their ports in sequence, both
//     sides taking part (internal/nat, joint.go): the host's mappings are
//     there before we are introduced, and ours meets them while we open
//     our spares, so only that much longer than a quick pair.
//
// The round trip is the introduction's: from the connect request to the
// host's answer, through the server. It is longer than the direct one
// between the peers, so it errs on the side of waiting. The result is
// kept between relayWaitMin and relayWaitMax.
//
// Some pairs do not wait at all: two symmetric NATs, unless both hand out
// their ports in sequence and both sides take part (prediction and
// hard-NAT punching need a cone on the other side), or the host offers a
// path that needs no punch; and a host that needed the relay minutes ago
// from the same networks (the relay hint). Two machines behind one NAT
// reach each other on the LAN, or through the router, within moments or
// not at all. A host that offers a tailnet address gets tailnetPunchTime,
// as Tailscale may carry the first probes through its own relays.

// punchOutlook is what the client knows about a punch once it has been
// introduced: relayWait's input.
type punchOutlook struct {
	local, remote nat.Type
	// predicted: port prediction (nat.UsesPrediction); hard: hard-NAT
	// punching (nat.UsesHardNAT); joint: two symmetric NATs punched by
	// both predictions (nat.UsesJointPrediction).
	predicted, hard, joint bool
	// direct: the host offers a path that needs no punching (a port its
	// router forwards, or an address without NAT), or both sides have
	// IPv6, which no NAT translates.
	direct bool
	// sameNAT: both machines are behind one public address. tailnet: the
	// host offers an address on this machine's tailnet. hinted: punching
	// to this host failed minutes ago from the same networks.
	sameNAT, tailnet, hinted bool
	// rtt is the introduction's round trip.
	rtt time.Duration
}

// Bounds of relayWait (except where it is 0 or tailnetPunchTime). The upper
// one is what a working punch at the longest round trips worth planning for
// (a third of a second) needs. Variables for tests.
var (
	relayWaitMin = 300 * time.Millisecond
	relayWaitMax = 2500 * time.Millisecond
)

const (
	// relayMargin is what a working path may take beyond its round trips:
	// a lost probe or two (the punch probes after 40, 100 and 190 ms) and
	// a busy machine.
	relayMargin = 200 * time.Millisecond
	// sameNATWait is the wait between two machines behind one NAT.
	sameNATWait = 500 * time.Millisecond
	// maxPlannedRTT bounds the round trip relayWait plans with: a slower
	// introduction is a slow server or host rather than a long way.
	maxPlannedRTT = time.Second
)

// relayWait returns how long the punch described by o runs alone before
// the relay is set up alongside it, and why, for the debug log.
func relayWait(o punchOutlook) (time.Duration, string) {
	clamp := func(d time.Duration) time.Duration { return min(max(d, relayWaitMin), relayWaitMax) }
	rtt := min(max(o.rtt, 0), maxPlannedRTT)
	quick := 2*rtt + relayMargin
	sym := func(t nat.Type) bool { return t == nat.TypeSymmetric }
	switch {
	case o.hinted:
		return 0, "punching to this host failed minutes ago from these networks"
	case o.tailnet:
		return tailnetPunchTime, "the host offers an address on this machine's tailnet"
	case o.sameNAT:
		return clamp(sameNATWait), "both machines are behind the same NAT"
	case o.direct:
		return clamp(quick), "the host offers a path that needs no punching"
	case o.joint:
		return clamp(quick + nat.JointPassTime()), "both NATs are symmetric and hand out their ports in sequence"
	case sym(o.local) && sym(o.remote):
		return 0, "both NATs are symmetric"
	case o.hard:
		lead, spray := time.Duration(0), nat.SprayTime()
		if sym(o.local) {
			// The host sprays, after its lead; a session that starts
			// on the relay can still move to this kind of path later.
			lead, spray = nat.HostSprayLead(), nat.SprayHitTime()
		}
		return clamp(lead + spray + quick), "hard-NAT punching"
	case o.predicted && sym(o.remote):
		// The host's symmetric NAT does not hold back its probes, and
		// ours probes its predicted ports at once.
		return clamp(quick + nat.PredictPassTime()), "port prediction"
	case sym(o.remote) && o.local != nat.TypeUnknown:
		// The host's probes come from a port of their own at once: our
		// NAT lets them in, or never.
		return clamp(quick), "the host's NAT is symmetric"
	case sym(o.local) && !o.predicted:
		return clamp(quick + nat.PrimeRungTime(2)), "this side's NAT is symmetric and its ports cannot be predicted"
	}
	return clamp(quick + nat.PrimeTime()), "the host primes its NAT"
}

// offersDirect reports whether the host's candidates include a path that
// needs no punch: the port its router forwards to it, its own public
// address (no NAT), or an IPv6 address while this side has one too.
func offersDirect(host signal.Peer, ours []netip.AddrPort) bool {
	if host.NAT == nat.TypeNone {
		return true
	}
	v6 := func(list []netip.AddrPort) bool {
		for _, c := range list {
			if c.Addr().Is6() && !c.Addr().Is4In6() && nat.Routable(c.Addr()) {
				return true
			}
		}
		return false
	}
	for _, c := range host.Local {
		if mappedCandidate(c, host) {
			return true
		}
	}
	return v6(host.Local) && v6(ours)
}
