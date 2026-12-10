package nat

import (
	"fmt"
	"net/netip"
	"time"
)

// # Two symmetric NATs that hand out ports in sequence
//
// Port prediction (predict.go) needs a cone on the other side: the cone
// probes a window of predicted ports from its one public port. Between two
// symmetric NATs that does not work, because every probe to a new port
// takes a new port of the sender's own NAT. But when both NATs hand out
// their ports in sequence and both sides know each other's prediction,
// that is exactly what makes a meeting point computable: each new mapping
// a side makes takes the next port of its NAT, in the order it sends.
//
// Count each NAT's new mappings from the last port the rendezvous server
// saw it use (Prediction.Last): mapping i of the client's NAT has port
// Last+i·Step, and so on the host's. A path exists when the host has a
// mapping at some port X towards the client's port Y, and the client has
// one at Y towards the host's X: each NAT then lets in what the other
// sends. Nobody knows exactly where the allocators stand, as other traffic
// may have taken some ports since the measurement, so both sides lay their
// mappings out such that they meet whatever that traffic did, within
// bounds:
//
//   - The host (from its main socket, before it answers the introduction)
//     makes jointHostSlack+1 mappings, towards the client's predicted
//     ports, in falling order: its m-th towards the client's port number
//     1+jointClientSlack+jointHostSlack−m. That is the host's window.
//   - The client opens jointSpares spare sockets (as hard-NAT punching
//     does, hard.go), one after the other, each of which probes the same
//     port of the host: number 1+jointHostSlack. Each spare's first probe
//     is a new mapping, so the spares take consecutive ports of the
//     client's NAT.
//
// If other traffic took eh ports of the host's NAT (0 ≤ eh ≤
// jointHostSlack), the host's mapping at port number 1+jointHostSlack is
// its window's (jointHostSlack−eh)-th, which points at the client's port
// number 1+jointClientSlack+eh. If other traffic took ec ports of the
// client's NAT, the spare at that port is the (jointClientSlack+eh−ec)-th,
// which exists for any ec up to jointClientSlack+eh. That spare and that
// mapping of the host point at each other: the spare's probe gets in at
// the host, which answers and probes back from its main socket, and the
// spare takes the session over, as a spare does in hard-NAT punching.
// With no other traffic at all it is the spare after the first
// jointClientSlack. The client's measurement is moments old when it
// punches, so its slack is small; the host's can be older, which its
// larger slack is for.
//
// The QUIC session then runs from the client's spare to the host's main
// socket, so a session that started on the relay can move to such a path
// later too (internal/dial, upgrade.go): the client moves its end, and the
// host's stays where it is.
//
// # Order of the packets
//
// Only the first packet towards a new destination takes a port, so the
// host sends its window first, before its ordinary probes, and the client
// opens its spares before its main socket probes anything. The host's
// first pass goes out with low TTLs where it can (see "Who sends first" in
// the package comment): it opens the host's NAT without reaching the
// client's, which has not sent anything yet. Where the host cannot set a
// TTL it sends normal probes at once: the order of its mappings is what
// matters, and a symmetric NAT drops what arrives for a port it has no
// mapping for. Either way the host's mappings exist before the client
// learns about the session, so the spares' probes, which go out with the
// normal TTL from the start, find them. The host repeats its window with
// the normal TTL after predictLead and once more a second later, for a NAT
// farther away than its low TTLs reach and for probes that were lost. The
// spares probe again after 0.3, 1 and 2 seconds.
//
// # Accounting for our own mappings
//
// A host's punch makes some thirty mappings of its own, more than its
// slack, and its next introduction (a client retrying, or moving a relayed
// session to a direct path) may come before its NAT has forgotten the
// mapping towards the server's second port, so that RefreshPrediction
// still sees the old one. So once the punch is over, the host moves its
// prediction on past the mappings it knows it made (advancePrediction),
// and a refresh that answers with the old mapping leaves that as it is.
// A dial's client measures its NAT afresh on a new socket each time.
//
// # Who takes part
//
// It takes both sides, and both have to know: the client sends the same
// hint it sends for hard-NAT punching (HardHint), which an older peer
// never sends with a prediction, and the host answers with it only if its
// own punch took part (Session.Hard). A peer that predates this reads the
// hint as an offer of hard-NAT punching, which needs a cone, so it does
// nothing new; a side that sees no hint from the other punches as before,
// which between two symmetric NATs means the relay. The server passes the
// hint on like any candidate.
//
// # Bounds
//
// The host's window goes to the address the rendezvous server observed
// the client at, the only one a prediction is read for, and is
// jointHostSlack+1 ports wide: at most four probes to each, 100 probes of
// 36 bytes per introduction. A host takes part in at most maxHostHard
// such punches (or hard-NAT ones) at once. The client's spares all send
// to one address and port, on the address the server observed the host
// at, len(jointSpareRounds) probes each; they come out of the process's
// budget for spares like hard-NAT punching's (fewer only lower the odds),
// and are closed when the punch ends or spareLife after they were opened.

const (
	// jointClientSlack and jointHostSlack are how many ports other traffic
	// may have taken from the client's and the host's NAT, beyond the
	// predictions, for the two sides still to meet.
	jointClientSlack = 8
	jointHostSlack   = 24

	// jointSpares is how many spares the client opens.
	jointSpares = jointClientSlack + jointHostSlack + 1
)

// jointSpareRounds are the rounds of probes each of the client's spares
// sends: all with the normal TTL, as the host's mappings exist before the
// client hears of the session.
var jointSpareRounds = []spareRound{
	{0, nil},
	{300 * time.Millisecond, nil},
	{time.Second, nil},
	{2 * time.Second, nil},
}

// UsesJointPrediction reports whether a punch between two sides with these
// NAT types punches both symmetric NATs by their predictions: both are
// symmetric, both have a prediction (localPred, remotePred), and the peer
// said it takes part (peerHard: its candidates had a HardHint). Both sides
// come to the same answer.
func UsesJointPrediction(local, remote Type, localPred, remotePred, peerHard bool) bool {
	return peerHard && local == TypeSymmetric && remote == TypeSymmetric && localPred && remotePred
}

// jointWindow returns the host's window: the client's predicted ports its
// mappings go to, in the order they are made, or nil if one of them falls
// on port 0.
func jointWindow(client Prediction) []netip.AddrPort {
	out := make([]netip.AddrPort, 0, jointHostSlack+1)
	for m := range jointHostSlack + 1 {
		port := client.Port(1 + jointClientSlack + jointHostSlack - m)
		if port == 0 {
			return nil
		}
		out = append(out, netip.AddrPortFrom(client.IP, port))
	}
	return out
}

// jointTarget returns the host's port that the client's spares probe.
func jointTarget(host Prediction) (netip.AddrPort, bool) {
	port := host.Port(1 + jointHostSlack)
	return netip.AddrPortFrom(host.IP, port), port != 0
}

// jointPlan decides this side's part in a punch between two predictable
// symmetric NATs: the window to probe (a host), or the address to open
// spares towards (a client). The prediction must be for a globally
// routable IPv4 address that is among the candidates, as for a sweep.
func (p *Session) jointPlan(cfg PunchConfig, natType Type) (window []netip.AddrPort, spares netip.AddrPort) {
	s := p.sock
	pred := cfg.Predicted
	_, ownPred := s.Prediction()
	if !UsesJointPrediction(natType, cfg.PeerNAT, ownPred, pred.Valid(), cfg.PeerHard) || cfg.parent != nil ||
		!Routable(pred.IP) || s.excludes(pred.IP) || !p.remoteIP(pred.IP) {
		return nil, netip.AddrPort{}
	}
	if p.role == RoleHost {
		return jointWindow(pred), netip.AddrPort{}
	}
	if s.ListenSpare == nil {
		return nil, netip.AddrPort{}
	}
	if to, ok := jointTarget(pred); ok {
		return nil, to
	}
	return nil, netip.AddrPort{}
}

// jointPrime sends the host's first pass over its window, unpaced: with
// low TTLs where the socket can set them, else with the normal one.
func (p *Session) jointPrime(window []netip.AddrPort) {
	ttls := primeLadder[0].ttls
	for _, to := range window {
		if p.sock.ttl == nil {
			p.sock.send(p.packet(pktProbe, nil), to)
			continue
		}
		for _, ttl := range ttls {
			p.sock.ttl(p.packet(pktProbe, nil), to, ttl)
		}
	}
}

// jointSweep sends the host's later passes over its window, with the
// normal TTL, and gives back its place among the Socket's hard-NAT
// punches once they are done. Then it also moves the socket's prediction
// on past the mappings the punch made: they are the host's own "other
// traffic" for the next introduction (see "Accounting for our own
// mappings"). Not before: the answer to this introduction carries the
// prediction the window was made from.
func (p *Session) jointSweep(window []netip.AddrPort) {
	defer p.endHard()
	defer p.sock.advancePrediction(p.jointPred, p.jointMade)
	p.sweep(window, predictSweeps-1, predictLead)
}

// ExplainJoint is Explain for a punch that took the joint way (see
// UsesJointPrediction) and found no path.
func ExplainJoint(local, remote Type) string {
	types := fmt.Sprintf("NAT here: %s, NAT at the peer: %s", local, remote)
	return "both sides are behind symmetric NATs that seemed to hand out their ports in sequence, so both opened ports where the other's " +
		"were predicted to be, but none met: other traffic behind one of them may have moved its ports on too far, or it may not " +
		"allocate them as regularly as it seemed; one side needs a different network, a forwarded UDP port, or IPv6 (" + types + ")"
}
