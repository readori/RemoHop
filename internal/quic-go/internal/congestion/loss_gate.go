package congestion

// This file is RemoHop's, not quic-go's (see README.md at the root of this copy).

import (
	"math"
	"os"
	"time"

	"github.com/readori/RemoHop/internal/quic-go/internal/monotime"
	"github.com/readori/RemoHop/internal/quic-go/internal/protocol"
)

// lossGateOff turns the gate off: the sender is quic-go's then, unchanged.
var lossGateOff = os.Getenv("REMOHOP_QUIC_LOSS_GATE") == "0"

const (
	// lossLimit is the share of lost packets that is congestion in any case.
	lossLimit = 0.1

	// A round trip longer than the path's shortest by a quarter, but at least
	// queueMin and at most queueMax, means that packets wait in a queue.
	queueMin = 20 * time.Millisecond
	queueMax = 50 * time.Millisecond

	// floorAge is how long the path's shortest round trip is remembered, up
	// to twice as long.
	floorAge = 5 * time.Minute

	// moreLoss is how many times the path's own losses the losses have to be
	// to count as more, and moreLossEvidence how sure that has to be: the log
	// of the odds, about six losses more than expected in quick succession.
	moreLoss         = 3
	moreLossEvidence = 6

	// How sure a trial has to be before it ends, the log of the odds: that the
	// cutback changed nothing (9 to 1), or that it helped (20 to 1).
	trialUseless = 2.2
	trialHelped  = -3

	// CUBIC's scaling constant, in packets per second cubed (RFC 9438).
	cubicC = 0.4
)

// A lossGate tells a Reno sender which lost packets are a sign of congestion.
//
// For Reno all of them are: it sends 30 % less after each and then one packet
// more per round trip. On a long path that loses a packet now and then
// whatever is sent (a line to another continent, a radio link) next to nothing
// is left that way: 0.6 Mbit/s of a line of 40 with a round trip of 300 ms and
// one packet in a hundred lost.
//
// The gate finds out by trying. It lets the sender cut back once, as Reno
// does. If packets go on being lost as before, the losses are the path's own:
// the window goes back to what it was, and that share of the packets may be
// lost from then on. Only when clearly more are lost is there another trial.
// There is none, and a loss is congestion at once, while packets wait in a
// queue or more than a tenth of them are lost.
//
// The second thing the gate does is growth: while no queue is seen, the window
// grows as CUBIC's (RFC 9438), back to its last size within seconds, then
// slowly, then faster. One packet per round trip is a minute's wait for the
// window that a key frame of a remote desktop needs at 300 ms.
//
// Marks for congestion (ECN) do not pass the gate: a path has none of its own.
type lossGate struct {
	off bool

	// This round trip and the one before it. This one ends when a packet
	// sent after roundEnd is acknowledged.
	round, lastRound lossRound
	roundEnd         protocol.PacketNumber
	ackedAt          monotime.Time

	// The shortest round trip since floorSince and in the time before it.
	floor, lastFloor time.Duration
	floorSince       monotime.Time

	// The round trip at the latest cutback for a queue, the shortest since,
	// and how many such cutbacks in a row did not make it shorter.
	queueRTT, sinceQueueRTT time.Duration
	uselessCutbacks         int

	// pathLoss is the share of the packets that the path loses whatever is
	// sent; 0 means that it is not known to lose any. It comes down to the
	// average share, avgLost of avgAll packets, over some 30 round trips.
	pathLoss        float64
	avgLost, avgAll float64
	// excess is the evidence that more is lost than that.
	excess float64

	trial lossTrial

	// ignored is the number of losses let pass since the latest cutback.
	ignored uint64

	// CUBIC's: the window before the latest cutback, when it began to grow
	// again, and after how many seconds it is back.
	lastMax protocol.ByteCount
	growing monotime.Time
	backIn  float64
}

type lossRound struct {
	acked, lost int
	rtt         time.Duration // the shortest
}

// A lossTrial is the time after a cutback in which the losses show whether it
// was of any use.
type lossTrial struct {
	on bool
	// The window and the slow start threshold before the first cutback.
	window, threshold protocol.ByteCount
	// The share of the packets lost before the cutback, and the one to expect
	// after it if it helps.
	before, expected float64
	// evidence is the log of the odds that the losses since the cutback are
	// those of before, against the expected ones.
	evidence float64
	// Packets sent since the cutback; limited of the acknowledged ones were
	// sent with the window full.
	acked, lost, limited int
}

// onLost counts a lost packet and reports whether it is a sign of congestion,
// so that the sender has to cut back.
func (g *lossGate) onLost(c *renoSender, pn protocol.PacketNumber) bool {
	if g.off {
		return true
	}
	g.round.lost++
	if pn <= c.largestSentAtLastCutback {
		return true // sent before the latest cutback, which was the answer to it
	}
	lost := float64(g.round.lost + g.lastRound.lost)
	all := lost + float64(g.round.acked+g.lastRound.acked)
	switch {
	case g.queue():
		g.queueCutback()
		g.endTrial()
		return true
	case lost > 2 && lost > lossLimit*all+3*math.Sqrt(lossLimit*all):
		// More than the limit, and by more than chance explains.
		g.endTrial()
		return true
	case g.trial.on:
		g.trial.lost++
		g.trial.evidence += math.Log(g.trial.before / g.trial.expected)
		if 2*g.trial.limited < g.trial.acked {
			// The window was not what limited the sender, so the cutback
			// has not tried anything yet: cut back further.
			break
		}
		if g.trial.evidence >= trialUseless {
			g.takeBack(c, lost/all)
		}
		g.ignored++
		return false
	case g.pathLoss > 0:
		g.excess += math.Log(moreLoss)
		if g.excess < moreLossEvidence {
			g.ignored++
			return false
		}
	case c.inSlowStart() && lost <= 2:
		// A window that doubles does not overflow a queue by one packet.
		g.ignored++
		return false
	}
	if !g.trial.on {
		g.trial.window, g.trial.threshold = c.congestionWindow, c.slowStartThreshold
	}
	before := max(lost/all, moreLoss*g.pathLoss)
	g.trial = lossTrial{
		on:        true,
		window:    g.trial.window,
		threshold: g.trial.threshold,
		before:    before,
		expected:  max(g.pathLoss, before/20),
	}
	return true
}

// takeBack takes the cutbacks of the trial back: they were of no use. share is
// the share of the packets lost in the last two round trips.
func (g *lossGate) takeBack(c *renoSender, share float64) {
	t := g.trial
	share = min(share, float64(t.lost)/float64(t.lost+t.acked), lossLimit)
	g.pathLoss = max(g.pathLoss, share)
	g.avgAll = float64(g.round.acked + g.round.lost + g.lastRound.acked + g.lastRound.lost)
	g.avgLost = g.pathLoss * g.avgAll
	c.congestionWindow = max(c.congestionWindow, t.window)
	c.slowStartThreshold = max(c.slowStartThreshold, t.threshold)
	g.growFrom(c.congestionWindow)
	g.endTrial()
}

func (g *lossGate) endTrial() {
	g.trial = lossTrial{}
	g.excess = 0
}

// onAcked counts an acknowledged packet.
func (g *lossGate) onAcked(c *renoSender, pn protocol.PacketNumber, priorInFlight protocol.ByteCount, now monotime.Time) {
	if g.off {
		return
	}
	g.ackedAt = now
	if pn > g.roundEnd {
		g.nextRound(c.largestSent)
	}
	g.round.acked++
	if rtt := c.rttStats.LatestRTT(); rtt > 0 {
		if g.floorSince.IsZero() || now.Sub(g.floorSince) > floorAge {
			g.floor, g.lastFloor, g.floorSince = 0, g.floor, now
		}
		g.floor = shorter(g.floor, rtt)
		g.round.rtt = shorter(g.round.rtt, rtt)
		g.sinceQueueRTT = shorter(g.sinceQueueRTT, rtt)
	}
	if !g.trial.on {
		g.excess = max(0, g.excess-(moreLoss-1)*g.pathLoss)
		return
	}
	if pn <= c.largestSentAtLastCutback {
		return
	}
	g.trial.acked++
	if c.isCwndLimited(priorInFlight) {
		g.trial.limited++
	}
	g.trial.evidence -= g.trial.before - g.trial.expected
	if g.trial.evidence <= trialHelped {
		g.endTrial() // the cutback stands
	}
}

func (g *lossGate) nextRound(end protocol.PacketNumber) {
	g.avgLost = g.avgLost*31/32 + float64(g.round.lost)
	g.avgAll = g.avgAll*31/32 + float64(g.round.lost+g.round.acked)
	if g.pathLoss > 0 {
		g.pathLoss = min(g.pathLoss, g.avgLost/g.avgAll)
		if g.pathLoss < 1./5000 {
			g.pathLoss = 0
		}
	}
	g.round, g.lastRound, g.roundEnd = lossRound{}, g.round, end
}

// shorter returns the shorter of two round trips, of which 0 is none.
func shorter(a, b time.Duration) time.Duration {
	if a == 0 || b > 0 && b < a {
		return b
	}
	return a
}

// rtt is the shortest round trip of the last two. Jitter makes some packets
// late, a queue all of them.
func (g *lossGate) rtt() time.Duration { return shorter(g.round.rtt, g.lastRound.rtt) }

// queue reports whether packets wait in a queue on the path, or it is not
// known.
func (g *lossGate) queue() bool {
	floor := shorter(g.floor, g.lastFloor)
	return floor == 0 || g.rtt() > floor+min(max(floor/4, queueMin), queueMax)
}

// queueCutback notes a cutback for a queue. When two in a row have not made
// the round trip shorter, there is no queue that this sender could drain: the
// path has become longer, or others fill the queue.
func (g *lossGate) queueCutback() {
	if g.queueRTT > 0 && g.sinceQueueRTT >= g.queueRTT*9/10 {
		g.uselessCutbacks++
	} else {
		g.uselessCutbacks = 0
	}
	g.queueRTT, g.sinceQueueRTT = g.rtt(), 0
	if g.uselessCutbacks == 2 {
		g.floor, g.lastFloor = g.queueRTT, 0
		g.queueRTT, g.uselessCutbacks = 0, 0
	}
}

// onCutback notes that the sender cuts back from window, for a loss or for a
// mark (ECN), and returns how many losses the gate let pass since the last time.
func (g *lossGate) onCutback(window protocol.ByteCount, mark bool) (ignored uint64) {
	if g.off {
		return 0
	}
	if mark {
		g.endTrial()
	}
	g.growFrom(window)
	ignored, g.ignored = g.ignored, 0
	return ignored
}

// onUndo notes that the latest cutback was taken back, because the packets
// were late and not lost.
func (g *lossGate) onUndo(window protocol.ByteCount) {
	g.endTrial()
	g.growFrom(window)
}

func (g *lossGate) growFrom(lastMax protocol.ByteCount) {
	g.lastMax, g.growing = lastMax, 0
}

// grow adds what CUBIC's window has grown to by now. The caller adds Reno's
// one packet per round trip, which is all there is with a queue on the path or
// during a trial. The clock also runs while the sender does not use its
// window: one that was large enough for long may grow fast once it is not.
func (g *lossGate) grow(c *renoSender, ackedBytes protocol.ByteCount) {
	if g.off || g.trial.on || g.queue() {
		return
	}
	packet := float64(c.maxDatagramSize)
	window := float64(c.congestionWindow) / packet
	if g.growing.IsZero() {
		g.growing = g.ackedAt
		g.lastMax = max(g.lastMax, c.congestionWindow)
		g.backIn = math.Cbrt((float64(g.lastMax)/packet - window) / cubicC)
	}
	t := (g.ackedAt.Sub(g.growing) + g.rtt()).Seconds() - g.backIn
	if target := float64(g.lastMax)/packet + cubicC*t*t*t; target > window {
		c.congestionWindow += protocol.ByteCount(float64(ackedBytes) * min(0.5, (target-window)/window))
	}
}
