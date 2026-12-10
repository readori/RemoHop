package signal

import (
	"net"
	"net/netip"
	"slices"
	"testing"

	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/nat/vnet"
)

// Hard-NAT punching (internal/nat, hard.go) is offered by a client for a
// new session and accepted by a host that can take part, through an
// unchanged server, as a hint after the candidates that the receiving
// side takes off again. Without the client's offer the host says nothing,
// and to a peer that predates it the hint is a duplicate of the address it
// already probes first.
func TestHardNATHint(t *testing.T) {
	tn := newTestNet(t, Limits{})
	ctx := testCtx(t)
	hb := tn.net.NAT("203.0.113.20", vnet.Symmetric)
	hb.SetRandomPorts(true)
	hh := hb.Host("10.0.0.20")
	hostSock := tn.socket(hh)
	hostSock.ListenSpare = func() (net.PacketConn, error) { return hh.Listen(0) }
	hostSock.ServeSpare = func(net.PacketConn) (*nat.Socket, error) { return nil, net.ErrClosed }
	hc := tn.dial(hostSock, Options{})
	reg, err := hc.Register(ctx, newIdentity(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := hostSock.Prediction(); hc.NATType() != nat.TypeSymmetric || ok {
		t.Fatalf("host NAT %s with a prediction: %v", hc.NATType(), ok)
	}
	offers := make(chan Offer, 4)
	go hc.ServeOffers(ctx, func(o Offer) Answer {
		offers <- o
		return Answer{Local: hostSock.Candidates(), NAT: nat.TypeSymmetric, HardNAT: true}
	})

	clientSock := tn.socket(tn.net.NAT("203.0.113.10", vnet.PortRestrictedCone).Host("192.168.1.10"))
	cc := tn.dial(clientSock, Options{})
	if cc.NATType() != nat.TypeCone {
		t.Fatalf("client NAT %s", cc.NATType())
	}
	var observed netip.AddrPort // the client, as the server saw it
	for _, offer := range []bool{true, false} {
		cc.OfferHardNAT = offer
		in, err := cc.Connect(ctx, reg.ID, clientSock.Candidates(), nat.TypeCone)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		o := <-offers
		observed = in.Reflexive
		if o.Peer.Reflexive != observed {
			t.Fatalf("host saw the client at %s, the server says %s", o.Peer.Reflexive, observed)
		}
		if o.Peer.HardNAT != offer || in.Peer.HardNAT != offer {
			t.Errorf("offered %v: the host read %v, the client %v", offer, o.Peer.HardNAT, in.Peer.HardNAT)
		}
		// The hint is not a candidate.
		if !slices.Equal(in.Peer.Local, hostSock.Candidates()) || !slices.Equal(o.Peer.Local, clientSock.Candidates()) {
			t.Errorf("offered %v: candidates %v and %v", offer, in.Peer.Local, o.Peer.Local)
		}
	}

	// What a peer that predates the hint sees: the observed address once
	// more, at the end.
	if h, ok := clientSock.HardHint(nat.TypeCone, nat.RoleClient); !ok || h != observed {
		t.Fatalf("hint %s (%v), want the observed address %s", h, ok, observed)
	}
	raw := advertise(clientSock.Candidates(), nat.TypeCone, clientSock, true, nat.RoleClient)
	old, err := parseCandidates(raw, observed.Addr())
	if err != nil || len(old) == 0 || old[len(old)-1] != observed {
		t.Errorf("an old host parses %v (%v), want the observed address %s last", old, err, observed)
	}
	// It never takes the place of a candidate.
	var full []netip.AddrPort
	for i := range maxCandidates {
		full = append(full, netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 168, 1, byte(10 + i)}), 4000))
	}
	if got := advertise(full, nat.TypeCone, clientSock, true, nat.RoleClient); len(got) != maxCandidates || got[len(got)-1] != full[len(full)-1].String() {
		t.Errorf("a full list became %v", got)
	}
	// A side that cannot take part adds nothing: a host without ServeSpare,
	// a symmetric NAT without spares.
	hostSock.ServeSpare = nil
	if _, ok := hostSock.HardHint(nat.TypeSymmetric, nat.RoleHost); ok {
		t.Error("a host without ServeSpare offers hard-NAT punching")
	}
	hostSock.ListenSpare = nil
	if _, ok := hostSock.HardHint(nat.TypeSymmetric, nat.RoleClient); ok {
		t.Error("a symmetric NAT without spares offers hard-NAT punching")
	}
}

// Between two symmetric NATs that hand out their ports in sequence, the
// same hint offers punching them by both predictions (internal/nat,
// joint.go): it travels together with both predictions' hints through an
// unchanged server, each side reads all of it back, and none of it is
// left among the candidates.
func TestJointHint(t *testing.T) {
	tn := newTestNet(t, Limits{})
	ctx := testCtx(t)
	hh := tn.net.NAT("203.0.113.20", vnet.Symmetric).Host("10.0.0.20")
	hostSock := tn.socket(hh)
	hc := tn.dial(hostSock, Options{})
	reg, err := hc.Register(ctx, newIdentity(t))
	if err != nil {
		t.Fatal(err)
	}
	offers := make(chan Offer, 4)
	go hc.ServeOffers(ctx, func(o Offer) Answer {
		offers <- o
		return Answer{Local: hostSock.Candidates(), NAT: nat.TypeSymmetric, HardNAT: true}
	})

	ch := tn.net.NAT("203.0.113.10", vnet.Symmetric).Host("192.168.1.10")
	clientSock := tn.socket(ch)
	clientSock.ListenSpare = func() (net.PacketConn, error) { return ch.Listen(0) }
	cc := tn.dial(clientSock, Options{})
	// NATType waits for each side's measurement, which also makes the
	// prediction.
	for i, c := range []*Client{hc, cc} {
		if c.NATType() != nat.TypeSymmetric {
			t.Fatalf("%s NAT %s", []string{"host", "client"}[i], c.NATType())
		}
	}
	for i, s := range []*nat.Socket{hostSock, clientSock} {
		if p, ok := s.Prediction(); !ok {
			t.Fatalf("no prediction for the %s's sequential symmetric NAT: %+v", []string{"host", "client"}[i], p)
		}
	}
	for _, offer := range []bool{true, false} {
		cc.OfferHardNAT = offer
		in, err := cc.Connect(ctx, reg.ID, clientSock.Candidates(), cc.NATType())
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		o := <-offers
		if o.Peer.HardNAT != offer || in.Peer.HardNAT != offer {
			t.Errorf("offered %v: the host read %v, the client %v", offer, o.Peer.HardNAT, in.Peer.HardNAT)
		}
		if !o.Peer.Prediction.Valid() || !in.Peer.Prediction.Valid() {
			t.Errorf("offered %v: predictions %+v and %+v", offer, o.Peer.Prediction, in.Peer.Prediction)
		}
		if !slices.Equal(in.Peer.Local, hostSock.Candidates()) || !slices.Equal(o.Peer.Local, clientSock.Candidates()) {
			t.Errorf("offered %v: candidates %v and %v", offer, in.Peer.Local, o.Peer.Local)
		}
		joint := nat.UsesJointPrediction(cc.NATType(), in.Peer.NAT, true, in.Peer.Prediction.Valid(), in.Peer.HardNAT)
		if joint != offer {
			t.Errorf("offered %v: joint prediction %v", offer, joint)
		}
	}
}
