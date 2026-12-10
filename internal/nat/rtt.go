package nat

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"time"
)

// MeasureRTT measures the round trip from pc to each of targets, reflect
// servers (ServeReflect, ServeReflectQUIC), with reflect requests. It sends
// a round of requests every rttRound until each target has answered
// rttSamples of them or ctx ends, calls onRTT (if not nil) with each
// answer's round trip as it arrives, and returns the shortest round trip
// of each target that answered. Targets that did not answer are not in the
// result.
//
// pc should be a socket of its own rather than one a punch runs on: every
// target is a new destination, which a symmetric NAT gives a new mapping.
// It is read until MeasureRTT returns; the caller closes it.
func MeasureRTT(ctx context.Context, pc net.PacketConn, targets []netip.AddrPort, onRTT func(netip.AddrPort, time.Duration)) map[netip.AddrPort]time.Duration {
	type sent struct {
		to netip.AddrPort
		at time.Time
	}
	var (
		mu      sync.Mutex
		pending = map[[12]byte]sent{}
		best    = map[netip.AddrPort]time.Duration{}
		answers = map[netip.AddrPort]int{}
	)
	want := map[netip.AddrPort]bool{}
	for _, t := range targets {
		if t = normalize(t); t.IsValid() && t.Port() != 0 {
			want[t] = true
		}
	}
	if len(want) == 0 {
		return best
	}
	done := func() bool {
		for t := range want {
			if answers[t] < rttSamples {
				return false
			}
		}
		return true
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pc.SetReadDeadline(time.Time{})
	defer pc.SetReadDeadline(time.Time{})
	stop := context.AfterFunc(ctx, func() { pc.SetReadDeadline(time.Now()) })
	defer stop()
	read := make(chan struct{})
	go func() {
		defer close(read)
		buf := make([]byte, 128)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					continue
				}
				return
			}
			src, ok := addrPortOf(from)
			if !ok {
				continue
			}
			txid, _, ok := parseReflectResp(buf[:n])
			if !ok {
				continue
			}
			now := time.Now()
			mu.Lock()
			s, asked := pending[txid]
			// Only the target asked may answer.
			if !asked || s.to != src {
				mu.Unlock()
				continue
			}
			delete(pending, txid)
			rtt := now.Sub(s.at)
			if b, ok := best[src]; !ok || rtt < b {
				best[src] = rtt
			}
			answers[src]++
			all := done()
			mu.Unlock()
			if onRTT != nil {
				onRTT(src, rtt)
			}
			if all {
				cancel()
				return
			}
		}
	}()
	t := time.NewTicker(rttRound)
	defer t.Stop()
	for ctx.Err() == nil {
		mu.Lock()
		for to := range want {
			if answers[to] >= rttSamples {
				continue
			}
			pkt, txid := newReflectReq()
			pending[txid] = sent{to: to, at: time.Now()}
			pc.WriteTo(pkt, net.UDPAddrFromAddrPort(to))
		}
		mu.Unlock()
		select {
		case <-ctx.Done():
		case <-read:
			cancel() // pc failed
		case <-t.C:
		}
	}
	<-read
	mu.Lock()
	defer mu.Unlock()
	out := make(map[netip.AddrPort]time.Duration, len(best))
	for k, v := range best {
		out[k] = v
	}
	return out
}

// rttRound spaces the rounds of MeasureRTT and rttSamples is how many
// answers of each target it waits for: the shortest of two round trips is
// a fair measure of the path, and a lost request costs one round.
const (
	rttRound   = 100 * time.Millisecond
	rttSamples = 2
)
