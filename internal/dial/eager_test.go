package dial

import (
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/nat"
)

// The QUIC handshake goes out with the first probe only between two NATs
// that keep one mapping for every destination, or none: with a symmetric
// NAT on either side, or one that could not be measured, the address the
// connection will run to is not known before the punch.
func TestEagerHandshake(t *testing.T) {
	for _, tc := range []struct {
		local, remote nat.Type
		want          bool
	}{
		{nat.TypeCone, nat.TypeCone, true},
		{nat.TypeNone, nat.TypeCone, true},
		{nat.TypeCone, nat.TypeNone, true},
		{nat.TypeNone, nat.TypeNone, true},
		{nat.TypeSymmetric, nat.TypeCone, false},
		{nat.TypeCone, nat.TypeSymmetric, false},
		{nat.TypeSymmetric, nat.TypeNone, false},
		{nat.TypeSymmetric, nat.TypeSymmetric, false},
		{nat.TypeUnknown, nat.TypeCone, false},
		{nat.TypeCone, nat.TypeUnknown, false},
	} {
		if got := eagerHandshake(tc.local, tc.remote); got != tc.want {
			t.Errorf("eagerHandshake(%s, %s) = %v, want %v", tc.local, tc.remote, got, tc.want)
		}
	}
}

// A dial by ID between two cone NATs has its QUIC connection when the
// first path answers, not a round trip later: the handshake went out with
// the first probe. Behind a symmetric NAT the host answers from a port
// nobody knew, and the handshake follows the answer as before.
func TestDialHandshakeWithFirstProbe(t *testing.T) {
	const oneWay = 80 * time.Millisecond
	defer func(cs, hs, ch time.Duration, loss float64) {
		timingClientServer, timingHostServer, timingClientHost, timingLoss = cs, hs, ch, loss
	}(timingClientServer, timingHostServer, timingClientHost, timingLoss)
	timingClientServer, timingHostServer, timingClientHost, timingLoss = 20*time.Millisecond, 20*time.Millisecond, oneWay, 0
	pair := func(name string) timingPair {
		for _, p := range timingPairs() {
			if p.name == name {
				return p
			}
		}
		t.Fatalf("no pair %q", name)
		return timingPair{}
	}

	r, err := timeOneDial(t, pair("full cone / port-restricted"))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("cones: %s, path after %s, QUIC %s later", r.path, r.punch.Round(time.Millisecond), r.connect.Round(time.Millisecond))
	if r.path != PathPunched {
		t.Fatalf("path %s, want punched", r.path)
	}
	if r.punch < 2*oneWay-10*time.Millisecond {
		t.Fatalf("the first path answered after %s, less than the round trip of %s", r.punch, 2*oneWay)
	}
	if r.connect > oneWay {
		t.Errorf("the QUIC connection was up %s after the first path answered; the handshake should have gone out with the first probe", r.connect)
	}

	r, err = timeOneDial(t, pair("port-restricted / sequential symmetric"))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("symmetric host: %s, path after %s, QUIC %s later", r.path, r.punch.Round(time.Millisecond), r.connect.Round(time.Millisecond))
	if r.connect < 2*oneWay-10*time.Millisecond {
		t.Errorf("the QUIC connection to a host behind a symmetric NAT was up %s after its path answered, less than a round trip: where did the handshake go before that?", r.connect)
	}
}
