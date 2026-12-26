package congestion

// This file is RemoHop's, not quic-go's (see README.md at the root of this copy).

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/quic-go/internal/monotime"
	"github.com/readori/RemoHop/internal/quic-go/internal/protocol"
	"github.com/readori/RemoHop/internal/quic-go/internal/utils"
)

const gatePacket protocol.ByteCount = 1200

// A gatePath is a sender and what is in front of it, without a clock of its
// own: in every round trip the sender fills its window (or sends what it has),
// and the path loses some of it and delivers the rest.
type gatePath struct {
	t      *testing.T
	s      *renoSender
	stats  utils.RTTStats
	now    monotime.Time
	nextPN protocol.PacketNumber
	rng    *rand.Rand

	rtt      time.Duration // without a queue
	loss     float64       // share lost whatever is sent
	capacity int           // packets per round trip; 0: no limit
	queue    int           // packets that wait at the bottleneck before it drops
	want     int           // packets the application has per round trip; 0: no end

	sent, lost int
}

func newGatePath(t *testing.T, rtt time.Duration) *gatePath {
	p := &gatePath{t: t, rtt: rtt, nextPN: 1, now: monotime.Now(), rng: rand.New(rand.NewPCG(1, 2))}
	p.s = newRenoSender(&p.stats, gatePacket, 32*gatePacket, false, nil)
	return p
}

func (p *gatePath) window() int { return int(p.s.congestionWindow / gatePacket) }

// round sends for one round trip. Packets are acknowledged one by one, spread
// over the round trip, and a lost one is found out three packets later.
func (p *gatePath) round() (lost int) {
	n := p.window()
	if p.want > 0 {
		n = min(n, p.want)
	}
	passed, wait := n, time.Duration(0)
	if p.capacity > 0 && n > p.capacity {
		passed = min(n, p.capacity+p.queue)
		wait = p.rtt * time.Duration(passed-p.capacity) / time.Duration(p.capacity)
	}
	first := p.nextPN
	for range n {
		p.s.OnPacketSent(p.now, p.nextPN, gatePacket, true)
		p.nextPN++
	}
	p.sent += n
	// A full queue drops the packets that come last.
	missing := make([]bool, n)
	for i := range missing {
		missing[i] = i >= passed || p.rng.Float64() < p.loss
	}
	for i := range n {
		p.now = p.now.Add((p.rtt + wait) / time.Duration(n))
		pn := first + protocol.PacketNumber(i)
		if i >= 3 && missing[i-3] {
			p.s.OnCongestionEvent(pn - 3)
			lost++
		}
		if !missing[i] {
			p.stats.UpdateRTT(p.rtt+wait, 0)
			p.s.MaybeExitSlowStart()
			// The sender fills up its window at once when it grows.
			inFlight := p.s.congestionWindow
			if p.want > 0 {
				inFlight = min(inFlight, protocol.ByteCount(p.want)*gatePacket)
			}
			p.s.OnPacketAcked(pn, gatePacket, inFlight, p.now)
		}
	}
	for i := max(0, n-3); i < n; i++ {
		if missing[i] {
			p.s.OnCongestionEvent(first + protocol.PacketNumber(i))
			lost++
		}
	}
	p.lost += lost
	return lost
}

func (p *gatePath) rounds(n int) *gatePath {
	for range n {
		p.round()
	}
	return p
}

// mean returns the mean window and the share of lost packets of n round trips.
func (p *gatePath) mean(n int) (window float64, lost float64) {
	p.sent, p.lost = 0, 0
	for range n {
		window += float64(p.window())
		p.round()
	}
	return window / float64(n), float64(p.lost) / float64(p.sent)
}

// A path that loses one packet in a hundred, whatever is sent, does not keep
// the window small.
func TestLossGatePathLoss(t *testing.T) {
	for _, loss := range []float64{0.001, 0.01, 0.05} {
		with, without := newGatePath(t, 300*time.Millisecond), newGatePath(t, 300*time.Millisecond)
		with.loss, without.loss = loss, loss
		with.capacity, without.capacity = 1000, 1000
		with.queue, without.queue = 100, 100
		without.s.gate.off = true
		w, _ := with.rounds(200).mean(200)
		wo, _ := without.rounds(200).mean(200)
		t.Logf("%.1f %% lost: a window of %.0f packets, %.0f without the gate", loss*100, w, wo)
		if w < 300 || w < 5*wo && loss >= 0.01 {
			t.Errorf("%.1f %% lost: a window of %.0f packets (%.0f without the gate) where 1000 would fit", loss*100, w, wo)
		}
	}
}

// A bottleneck with a queue too short to be seen in the round trip: the
// losses there are the sender's own, and it must not get used to them.
func TestLossGateShallowQueue(t *testing.T) {
	with, without := newGatePath(t, 300*time.Millisecond), newGatePath(t, 300*time.Millisecond)
	with.capacity, without.capacity = 150, 150
	with.queue, without.queue = 5, 5
	without.s.gate.off = true
	w, lost := with.rounds(300).mean(1000)
	wo, lostWithout := without.rounds(300).mean(1000)
	t.Logf("window %.0f, %.2f %% lost; without the gate %.0f, %.2f %%", w, lost*100, wo, lostWithout*100)
	if lost > 0.02 {
		t.Errorf("%.2f %% of the packets are lost at the bottleneck, %.2f %% without the gate", lost*100, lostWithout*100)
	}
	if w < wo*0.9 {
		t.Errorf("a window of %.0f packets, %.0f without the gate", w, wo)
	}
}

// While packets wait in a queue, a loss is congestion at once, however sure
// the gate was that the path loses packets of its own.
func TestLossGateQueue(t *testing.T) {
	p := newGatePath(t, 100*time.Millisecond)
	p.loss, p.capacity, p.queue = 0.01, 400, 400
	p.rounds(400)
	if p.s.gate.pathLoss == 0 {
		t.Fatal("the gate did not learn that the path loses packets")
	}
	// The next round trips take a quarter longer and then some.
	p.stats.UpdateRTT(140*time.Millisecond, 0)
	p.s.OnPacketSent(p.now, p.nextPN, gatePacket, true)
	p.s.gate.nextRound(p.nextPN)
	p.s.gate.nextRound(p.nextPN)
	p.s.gate.onAcked(p.s, p.nextPN, 0, p.now)
	before := p.s.congestionWindow
	p.s.OnCongestionEvent(p.nextPN)
	if p.s.congestionWindow >= before {
		t.Errorf("the window stays at %d after a loss with 40 ms of queue", p.window())
	}
}

// What the path loses may change: more is a reason to try again, much more to
// cut back at once, and less is noticed too.
func TestLossGateChange(t *testing.T) {
	p := newGatePath(t, 200*time.Millisecond)
	p.loss, p.want = 0.01, 300
	p.rounds(300)
	learned := p.s.gate.pathLoss
	if learned < 0.003 || learned > 0.03 {
		t.Fatalf("the path loses 1 %%, and the gate says %.2f %%", learned*100)
	}
	if w := p.window(); w < 300 {
		t.Errorf("a window of %d packets where the application wants 300", w)
	}

	p.loss = 0.06
	p.rounds(200)
	if got := p.s.gate.pathLoss; got < 0.03 || got > lossLimit {
		t.Errorf("the path loses 6 %% now, and the gate says %.2f %%", got*100)
	}
	if w := p.window(); w < 200 {
		t.Errorf("a window of %d packets at 6 %%", w)
	}

	p.loss = 0.3
	p.rounds(30)
	if w := p.window(); w > 30 {
		t.Errorf("a window of %d packets with 30 %% lost", w)
	}

	p.loss = 0
	p.rounds(600)
	if got := p.s.gate.pathLoss; got != 0 {
		t.Errorf("nothing is lost any more, and the gate says %.3f %%", got*100)
	}
}

// One or two losses do not end slow start, a third does.
func TestLossGateSlowStart(t *testing.T) {
	p := newGatePath(t, 100*time.Millisecond)
	p.rounds(2)
	for i := range 3 {
		if !p.s.inSlowStart() {
			t.Fatalf("slow start is over after %d losses", i)
		}
		p.s.OnPacketSent(p.now, p.nextPN, gatePacket, true)
		p.s.OnCongestionEvent(p.nextPN)
		p.nextPN++
	}
	if p.s.inSlowStart() {
		t.Error("still slow start after three losses in a round trip")
	}
}

// Losses that turn out to be late packets undo a cutback only when all of
// them do, those that the gate had let pass included.
func TestLossGateSpurious(t *testing.T) {
	p := newGatePath(t, 100*time.Millisecond)
	p.rounds(2)
	before := p.s.congestionWindow
	first := p.nextPN
	for range 3 { // the third is the cutback
		p.s.OnPacketSent(p.now, p.nextPN, gatePacket, true)
		p.nextPN++
	}
	for i := range 3 {
		p.s.OnCongestionEvent(first + protocol.PacketNumber(i))
	}
	if p.s.congestionWindow >= before || !p.s.gate.trial.on {
		t.Fatalf("no cutback and trial after three losses: window %d, trial %v", p.window(), p.s.gate.trial.on)
	}
	for i := range 3 {
		if p.s.congestionWindow == before {
			t.Fatalf("the cutback is undone after %d of 3 packets", i)
		}
		p.s.OnSpuriousLoss(first + protocol.PacketNumber(i))
	}
	if p.s.congestionWindow != before || p.s.gate.trial.on {
		t.Errorf("the packets were only late: window %d (%d before), trial %v", p.window(), before/gatePacket, p.s.gate.trial.on)
	}
}

// A route that becomes longer looks like a queue that never drains. After
// three cutbacks its round trip is the new shortest.
func TestLossGateNewRoute(t *testing.T) {
	p := newGatePath(t, 100*time.Millisecond)
	p.loss, p.want = 0.01, 200
	p.rounds(200)
	p.rtt = 250 * time.Millisecond
	p.rounds(150)
	if floor := shorter(p.s.gate.floor, p.s.gate.lastFloor); floor != p.rtt {
		t.Errorf("the shortest round trip is said to be %v, the path has %v", floor, p.rtt)
	}
	if w := p.window(); w < 150 {
		t.Errorf("a window of %d packets on the new route, the application wants 200", w)
	}
}

// The path's shortest round trip is remembered for five to ten minutes.
func TestLossGateFloorAge(t *testing.T) {
	p := newGatePath(t, 50*time.Millisecond)
	p.want = 20
	p.round()
	p.rtt = 200 * time.Millisecond
	for start := p.now; p.now.Sub(start) < 4*time.Minute; {
		p.round()
	}
	if !p.s.gate.queue() {
		t.Error("150 ms longer than four minutes ago, and no queue")
	}
	for start := p.now; p.now.Sub(start) < 7*time.Minute; {
		p.round()
	}
	if p.s.gate.queue() {
		t.Error("the round trip of eleven minutes ago still counts")
	}
}

// A mark for congestion (ECN) is an order: it does not pass the gate, and a
// trial is over with it.
func TestLossGateECN(t *testing.T) {
	p := newGatePath(t, 200*time.Millisecond)
	p.loss, p.want = 0.02, 200
	for i := 0; !p.s.gate.trial.on; i++ {
		if i > 100 {
			t.Fatal("no trial in 100 round trips with 2 % lost")
		}
		p.round()
	}
	p.loss = 0
	p.s.OnPacketSent(p.now, p.nextPN, gatePacket, true)
	before := p.s.congestionWindow
	p.s.OnECNCongestionEvent(p.nextPN, 1, p.now)
	if p.s.congestionWindow >= before {
		t.Error("the sender did not cut back for a mark")
	}
	if p.s.gate.trial.on {
		t.Error("the trial goes on after a mark")
	}
}

// Switched off, and for Prague, the sender is quic-go's own.
func TestLossGateOff(t *testing.T) {
	if s := newRenoSender(&utils.RTTStats{}, gatePacket, 32*gatePacket, true, nil); !s.gate.off {
		t.Error("the gate judges a Prague sender's losses")
	}
	p := newGatePath(t, 100*time.Millisecond)
	p.s.gate.off = true
	p.rounds(2)
	before := p.s.congestionWindow
	p.s.OnPacketSent(p.now, p.nextPN, gatePacket, true)
	p.s.OnCongestionEvent(p.nextPN)
	if want := protocol.ByteCount(float64(before) * renoBeta); p.s.congestionWindow != want {
		t.Errorf("window %d after one loss, Reno's is %d", p.s.congestionWindow, want)
	}
}

// The window comes back to its last size within seconds, and slowly there.
func TestLossGateGrowth(t *testing.T) {
	p := newGatePath(t, 300*time.Millisecond)
	p.capacity, p.queue = 1000, 0
	for p.round() == 0 {
	}
	p.rounds(2)
	last := int(p.s.gate.lastMax / gatePacket)
	low := p.window()
	if low >= last {
		t.Fatalf("no cutback: window %d, %d before", low, last)
	}
	p.capacity = 0
	start := p.now
	for p.window() < last*95/100 {
		if p.now.Sub(start) > 20*time.Second {
			t.Fatalf("the window is at %d packets after 20 s, it was %d", p.window(), last)
		}
		p.round()
	}
	t.Logf("from %d to %d of %d packets in %v", low, p.window(), last, p.now.Sub(start))
}
