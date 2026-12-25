package nat_test

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/nat/vnet"
)

// A dial gives the NAT measurement only moments (signal: natGrace, 300 ms
// after the rendezvous connection is up). On a path that loses packets the
// measurement must still finish in that time: the first requests follow
// each other closely enough that losing three of them to each of the
// server's ports costs 150 ms, not the whole of it.
func TestProbeNATWhenRequestsAreLost(t *testing.T) {
	w := newWorld(t)
	var mu sync.Mutex
	seen := map[netip.AddrPort]int{}
	w.net.SetDrop(func(_, dst netip.AddrPort, _ []byte) bool {
		if dst != reflectMain && dst != reflectAlt {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		seen[dst]++
		return seen[dst] <= 3
	})
	h := w.net.NAT("203.0.113.7", vnet.PortRestrictedCone).Host("10.0.0.2")
	sock, err := nat.NewSocket(h.MustListen(0))
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	sock.Locals = func() []netip.Addr { return []netip.Addr{h.Addr()} }

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	got := sock.ProbeNAT(ctx, reflectMain)
	took := time.Since(start)
	if got != nat.TypeCone {
		t.Fatalf("ProbeNAT = %s after %s with the first three requests to each port lost, want %s", got, took.Round(time.Millisecond), nat.TypeCone)
	}
	if took > 250*time.Millisecond {
		t.Errorf("the measurement took %s", took.Round(time.Millisecond))
	}
	mu.Lock()
	defer mu.Unlock()
	for _, port := range []netip.AddrPort{reflectMain, reflectAlt} {
		if seen[port] < 4 || seen[port] > 6 {
			t.Errorf("%d requests to %s, want the three that were lost, the one that was answered and no flood", seen[port], port)
		}
	}
}
