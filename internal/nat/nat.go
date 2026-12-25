// Package nat gets two peers behind NATs talking directly: it gathers the
// addresses a peer might be reachable at (candidates), discovers how the
// local NAT behaves, and punches UDP holes so that a QUIC connection can be
// established peer to peer. There is no relay; when no direct path exists
// the caller gets ErrNoPath and Explain says why that is likely.
//
// Everything runs on one UDP socket per process (Socket). The same socket
// carries the QUIC connection to the rendezvous server, the punch probes
// and finally the P2P QUIC session, because a NAT mapping belongs to a
// socket: the public address the rendezvous server observed is only useful
// to the peer if the session later leaves from that very socket.
//
// # Sharing the socket with QUIC
//
// quic-go's Transport demultiplexes on the first byte of each datagram: it
// treats a packet as QUIC when bit 0x80 (long header) or bit 0x40 (the QUIC
// "fixed bit") is set and hands everything else to ReadNonQUICPacket. All
// packets defined here therefore start with a type byte below 0x40. They
// are sent with Transport.WriteTo.
//
//	probe / probe-ack (36 bytes)
//	  type(1)=0x01|0x02  magic(3)="SDK"  tag(8)  txid(8)  mac(16)
//	reflect request (40 bytes) / response (36 bytes)
//	  type(1)=0x03  magic(3)  txid(12)  zero padding(24)
//	  type(1)=0x04  magic(3)  txid(12)  port(2)  ip(16)  alt-port(2)
//
// # Punching
//
// The rendezvous server gives both peers the same fresh 32-byte nonce and
// each other's candidates. Both then send probes to every candidate of the
// other side, repeatedly, for a few seconds. The first probes usually die
// at the receiving NAT, but each one opens (or refreshes) the sender's own
// mapping, so that the other side's next probe gets through. A probe is
// answered with a probe-ack to the address it came from; receiving an ack
// proves the path works in both directions, and the client then dials QUIC
// to that address.
//
// tag and mac are derived from the nonce (HMAC-SHA256), so a peer only
// reacts to probes of a session it was told about, and the mac covers the
// sender's role so a probe cannot be bounced back at its sender. This is
// not what authenticates the session (the rendezvous server knows the
// nonce): it only keeps strangers from steering our probes. A valid probe
// from an address that is not among the candidates (peer-reflexive: the
// peer's NAT picked a new port for this destination, as symmetric NATs do)
// is answered and adopted as a further candidate, a bounded number of
// times per session.
//
// # Who sends first
//
// Many NATs keep state for packets they refuse. A Linux router whose own
// input chain accepts unsolicited packets is the common case: a probe that
// arrives at its public address before the machine behind it has sent
// anything to the prober is recorded as a flow to the router itself, and
// when the inside machine then sends its own probe, the router finds the
// obvious translation taken and moves the packet to a different source
// port. A cone NAT has turned symmetric for exactly this peer, and the
// punch is lost.
//
// The host learns about a connection attempt before the client does (the
// rendezvous server asks the host first), so it is the host's probes that
// would arrive early. A host therefore starts by sending its probes to the
// client's public candidates with a very low TTL: enough to cross its own
// NAT and open the mapping there, not enough to reach the client's NAT.
// Normal probes follow once the host has heard from the client, whose own
// first probe has then already opened the client's NAT, or after hostHold
// at the latest. While it has not heard from the client, the host raises
// the TTL step by step (primeLadder): its own NAT may be more hops away
// than the first probes get, as an office firewall or a carrier-grade NAT
// is, and until that NAT is open the client's probes cannot get in. The
// client just sends. Where a per-packet TTL is not
// available (not Linux, or not a kernel UDP socket) the host sends normal
// probes from the start, as it would have to anyway to open its own NAT.
//
// # The handshake with the first probe
//
// A probe and its answer are a round trip, and the QUIC handshake that
// follows over the path they proved is another. Between two far machines
// each is a third of a second. Where both NATs keep one mapping for every
// destination (cones, or none at all), the client knows the address the
// connection will run to before any probe is answered: the host's address
// as the rendezvous server saw it. By the time the client is introduced
// the host has been opening its NAT towards the client for a while, so
// the client sends the handshake's first packet along with its first
// probe (ConnectConfig.Eager). It is one more packet of the flow the
// probes are, from the same port to the same port: a NAT that lets the
// probe in lets it in too, and one that does not treats it as it treats
// the probe. The host's QUIC listener answers it like any other, and the
// connection is up when the probe's answer arrives instead of a round
// trip later.
//
// Nothing depends on it. If the handshake's first packet is lost, or the
// host's NAT was not open yet, the answer to a later probe starts a second
// handshake a moment later (eagerGrace), as it would have started the
// first one; and a handshake to an address that never answers a probe is
// given up when the punch is. With a symmetric NAT on either side the
// address is not known in advance, and the punch goes as before.
//
// # Symmetric NATs
//
// A peer behind a symmetric NAT reaches the other side from a port nobody
// advertised; that works when the other NAT does not filter by port, and
// the address is then adopted as peer-reflexive. When the other NAT does
// filter by port, the punch still works if the symmetric NAT hands out its
// ports in sequence: the symmetric side advertises a prediction of its
// next ports and the other side probes a bounded window of them (see
// predict.go). When it hands them out at random, the symmetric side opens
// many spare mappings towards the other side and the other side probes a
// bounded number of random ports until one meets (see hard.go). Two
// symmetric NATs can be punched only when both hand out their ports in
// sequence: each side then knows which ports the other's next mappings
// get, and both lay theirs out so that two of them meet (see joint.go).
// Two symmetric NATs of which either picks its ports at random cannot.
package nat

import (
	"errors"
	"fmt"
	"time"
)

// Role is the side of a punch session, mixed into probe MACs.
type Role byte

const (
	// RoleClient is the side that will dial QUIC.
	RoleClient Role = 1
	// RoleHost is the side that listens for QUIC.
	RoleHost Role = 2
)

func (r Role) peer() Role {
	if r == RoleClient {
		return RoleHost
	}
	return RoleClient
}

// Type describes a NAT's mapping behaviour, which decides whether hole
// punching can work.
type Type string

const (
	// TypeUnknown: not measured (no second server port, or no answer).
	TypeUnknown Type = "unknown"
	// TypeNone: the socket's public address is a local interface address.
	TypeNone Type = "none"
	// TypeCone: endpoint-independent mapping. The public port is the same
	// whatever the destination, so the address the rendezvous server saw
	// is where the peer can reach us. Punchable.
	TypeCone Type = "cone"
	// TypeSymmetric: the public port depends on the destination, so the
	// peer cannot know which port our packets to it will come from. It
	// only works when the peer accepts packets from unexpected ports.
	TypeSymmetric Type = "symmetric"
)

// ParseType validates a NAT type received from the network.
func ParseType(s string) Type {
	switch t := Type(s); t {
	case TypeNone, TypeCone, TypeSymmetric:
		return t
	}
	return TypeUnknown
}

// ErrNoPath is returned when no candidate answered: the peers could not be
// connected directly.
var ErrNoPath = errors.New("no direct path to the peer")

// Explain turns the two sides' NAT types into the most likely reason a
// punch failed, for the error shown to the user. predicted says the punch
// used port prediction (see UsesPrediction); a punch that took the joint
// way (UsesJointPrediction) is ExplainJoint's.
func Explain(local, remote Type, predicted bool) string {
	types := fmt.Sprintf("NAT here: %s, NAT at the peer: %s", local, remote)
	switch {
	case local == TypeSymmetric && remote == TypeSymmetric:
		return "both sides are behind symmetric NATs, which cannot be hole-punched unless both hand out their ports in sequence " +
			"and both sides' RemoHop is recent enough to use that (each picks a new port per destination, so neither side knows where to send); " +
			"one side needs a different network, a forwarded UDP port, or IPv6 (" + types + ")"
	case (local == TypeSymmetric || remote == TypeSymmetric) && predicted:
		side, other := "this side is", "the peer"
		if remote == TypeSymmetric {
			side, other = "the peer is", "this side"
		}
		return side + " behind a symmetric NAT that seemed to hand out its ports in sequence, so " + other + " also probed the ports it was likely to use next, " +
			"but none answered: other traffic behind that NAT may have moved its ports on too far, it may not allocate them as regularly as it seemed, " +
			"or the other side's RemoHop may be too old to probe them; one side needs a different network, a forwarded UDP port, or IPv6 (" + types + ")"
	case local == TypeSymmetric || remote == TypeSymmetric:
		side := "this side is"
		if remote == TypeSymmetric {
			side = "the peer is"
		}
		return side + " behind a symmetric NAT whose ports cannot be predicted and the other side's NAT only accepts packets from ports it has sent to (port-restricted), " +
			"a combination that cannot be hole-punched; one side needs a different network, a forwarded UDP port, or IPv6 (" + types + ")"
	case local == TypeUnknown || remote == TypeUnknown:
		return "no probe got through in either direction; a firewall may be blocking UDP, or a NAT on the path is not punchable (" + types + ")"
	default:
		return "no probe got through although both NATs look punchable. Likely causes: a firewall on either side that blocks UDP, " +
			"or a NAT that keeps state for unsolicited inbound packets (some Linux-based routers and VM or container hosts do) " +
			"and then remaps the port for this one peer; retrying sometimes helps, and a forwarded UDP port or IPv6 on both sides usually does (" + types + ")"
	}
}

// ExplainHard is Explain for a punch that took the hard-NAT way (see
// UsesHardNAT) and found no path.
func ExplainHard(local, remote Type) string {
	types := fmt.Sprintf("NAT here: %s, NAT at the peer: %s", local, remote)
	side := "this side is"
	if remote == TypeSymmetric {
		side = "the peer is"
	}
	return side + " behind a symmetric NAT that picks its ports at random, so it opened many extra ports towards the other side " +
		"while the other side probed many random ports on its address, but none met: a firewall may limit how many ports one machine " +
		"may open or how many packets may arrive, or the NAT may allocate ports from a range too wide for the probes; " +
		"one side needs a different network, a forwarded UDP port, or IPv6 (" + types + ")"
}

// PunchTime is how long it is worth probing given what both sides measured.
// Two symmetric NATs cannot be punched without their predictions, so only
// a moment is spent on the chance that a LAN or IPv6 candidate answers;
// with one symmetric NAT it either works within the first few probes (the
// other NAT does not filter by port) or never. With port prediction
// (predicted, see UsesPrediction and UsesJointPrediction) the window of
// predicted ports is probed in several passes over the first few seconds,
// the first of them possibly only after predictLead. A hard-NAT punch
// (UsesHardNAT) sprays for two seconds, after sprayLead on a host, which
// the four seconds cover.
func PunchTime(local, remote Type, predicted bool) time.Duration {
	switch {
	case local == TypeSymmetric && remote == TypeSymmetric && !predicted:
		return 1200 * time.Millisecond
	case (local == TypeSymmetric || remote == TypeSymmetric) && predicted:
		return 5 * time.Second
	case local == TypeSymmetric || remote == TypeSymmetric:
		return 4 * time.Second
	}
	return DefaultPunchTime
}
