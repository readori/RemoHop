package nat_test

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/nat"
	"github.com/readori/RemoHop/internal/nat/vnet"
)

// MeasureRTT finds each reflect server's round trip, from behind a NAT, and
// leaves out a target that does not answer.
func TestMeasureRTT(t *testing.T) {
	n := vnet.New()
	near, far, silent := n.Host("198.51.100.10"), n.Host("198.51.100.20"), n.Host("198.51.100.30")
	for _, h := range []*vnet.Host{near, far} {
		pc := h.MustListen(21116)
		go nat.ServeReflect(pc)
		t.Cleanup(func() { pc.Close() })
	}
	silent.MustListen(21116)
	n.SetPathLatency("203.0.113.1", "198.51.100.10", 5*time.Millisecond)
	n.SetPathLatency("203.0.113.1", "198.51.100.20", 40*time.Millisecond)
	pc := n.NAT("203.0.113.1", vnet.Symmetric).Host("10.0.0.1").MustListen(0)
	defer pc.Close()

	targets := []netip.AddrPort{
		netip.MustParseAddrPort("198.51.100.10:21116"),
		netip.MustParseAddrPort("198.51.100.20:21116"),
		netip.MustParseAddrPort("198.51.100.30:21116"),
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	calls := 0
	start := time.Now()
	got := nat.MeasureRTT(ctx, pc, targets, func(netip.AddrPort, time.Duration) { calls++ })
	took := time.Since(start)
	if len(got) != 2 || calls < 2 {
		t.Fatalf("measured %v with %d calls, want the two that answer", got, calls)
	}
	if d := got[targets[0]]; d < 10*time.Millisecond || d > 40*time.Millisecond {
		t.Errorf("near: %s, want about 10 ms", d)
	}
	if d := got[targets[1]]; d < 80*time.Millisecond || d > 140*time.Millisecond {
		t.Errorf("far: %s, want about 80 ms", d)
	}
	if took < 900*time.Millisecond {
		t.Errorf("returned after %s although a target never answered", took)
	}

	// All answering: it returns once each has answered twice.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	start = time.Now()
	if got := nat.MeasureRTT(ctx2, pc, targets[:2], nil); len(got) != 2 {
		t.Fatalf("measured %v", got)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("took %s for two targets that answer", took)
	}
}
