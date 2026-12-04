package desktop

import (
	"fmt"
	"time"
)

// The bitrate follows the path, in place.
//
// Where the running encoder takes frame rates by command (rate.go), a
// change of bitrate costs nothing: no restart, no key frame. So the
// bitrate no longer has to move in the few large steps that restarts
// called for (0.7 down when a queue had stood for 600 ms or the window was
// full, 1.25 up after 15 s or more, both doubling their waits), and a
// queue no longer has to end in dropped frames and the key frame they
// cost: the session can hold frames back before the encoder for as long
// as the queue takes to drain, and let the bitrate follow what the path
// carries, as the congestion controllers of real-time media do.
//
// The signal is the queue on the path: QUIC's smoothed round trip over its
// lowest of the last half minute, plus how long video has been waiting on
// the host to go out (QUIC's congestion window holding it back). QUIC
// measures its round trip with its own acknowledgements, so a viewer that
// is slow to decode does not show in it, and neither does the viewer's
// start-up; the lowest of a window, not of the session, follows a path
// that becomes longer; and the lowest of the smoothed value sits near the
// middle of a jittery path's round trips, not at their bottom, so jitter
// alone is no queue.
//
// Holding back. A queue above pathDelayHigh (or two frame periods) and the
// encoder codes pathDrain of the frames the bitrate allows; above twice
// that, as few as it may (minAdaptFPS). Below half of it, all of them
// again. This is at once, from one frame to the next, and it is what a
// key frame on a narrow path needs (it alone is a quarter of a second of a
// link that runs at the bitrate: the frames behind it used to fill the
// window and be dropped, which called for the next key frame), or a path
// that stalls for a moment.
//
// The bitrate. One queue says little: an encoder's frames differ in size
// by many times (its rate-control buffer is a quarter of a second of the
// bitrate), and a large one is a queue on a path that carries twice the
// bitrate. Lowering the bitrate for each (as a first version did, taking
// the bitrate the viewer acknowledged in the last half second for what
// the path carries) took it to half of what a 2 Mbit/s link carries. What
// says that the path carries less than is sent is frames being held back
// much of the time: more than pathDutyHigh of the last seconds (a moving
// average over pathDutySpan). The video that was sent over the last
// pathTookSpan, with the frames held back, is what the path took, so the
// bitrate goes to pathBeta of that in one step, at least pathMinDown and
// at most pathMaxDown of what it was. A queue that stands for pathStuck although
// frames are held back lowers it by pathMaxDown at once. The rate that
// met the queue is remembered as the ceiling. A queue in the wake of a
// key frame (for as long as the key frame takes to cross at the bitrate)
// is the key frame's and counts for neither. With no queue the
// bitrate climbs by pathUp every pathUpEvery, while video is in fact being
// sent at half the bitrate or more (a still screen says nothing about the
// path, and neither does one whose frames are being dropped); near the
// remembered ceiling it first holds for pathCeilHold
// (doubled, up to eight times, for every decrease that followed another
// within pathMetSpan: a path that keeps meeting its ceiling is probed
// less and less often) and then climbs at pathUpNear.
//
// The control moves the session's bitrate between its floor and what the
// running encoder gives at the session's full frame rate. Where the
// bitrate falls below what the encoder may be held to in place, the bits
// per frame come down with a restart (rateChanged). They go up with one
// too, once the bitrate has been at the top for pathTopHold with next to
// no queue: the new encoder starts at the same bitrate, with more bits per
// frame and fewer frames (startRates), so the restart itself sends no more
// than before, and the climb from there is in place again. That is why it
// does not need the waits of the old probe (probeBitrate), which raised
// the bitrate with the restart. And they come down with one when the
// bitrate has held the encoder below pathLowRate of the session's frame
// rate for pathLowHold: fewer frames for a moment are the price of a
// queue, not a frame rate to stay at.
//
// The old steps remain as they were for an encoder that cannot be
// commanded and for a bitrate the viewer set, and as the backstop here: a
// full window still drops frames and lowers the bitrate.
const (
	pathDelayHigh = 40 * time.Millisecond
	pathDrain     = 0.6
	pathDutyHigh  = 0.3
	pathDutySpan  = 3 * time.Second
	pathStuck     = 1500 * time.Millisecond
	// pathDownGap is the least time between two decreases (or two round
	// trips and a little, where that is more): the effect of one shows
	// only once the frames sent before it have arrived.
	pathDownGap = 500 * time.Millisecond
	pathBeta    = 0.9
	pathMinDown = 0.95
	pathMaxDown = 0.7
	pathUp      = 1.04
	pathUpNear  = 1.02
	pathUpEvery = 500 * time.Millisecond
	// pathUpAfter is how long after a decrease the bitrate holds before it
	// climbs again.
	pathUpAfter  = 2 * time.Second
	pathCeilHold = 5 * time.Second
	pathMetSpan  = 2 * time.Minute
	// On a path that loses packets at random (pathLossy percent of them or
	// more, as the viewer reports), QUIC's congestion control takes every
	// loss for congestion, and what it lets through swings by half from
	// one moment to the next. A bitrate near its average meets a queue
	// every few seconds, each a visible hitch however briefly frames are
	// held back; well below it there are few (the old steps ended there
	// too). So frames held back pathLossDuty of the time are enough, the
	// bitrate goes to pathLossBeta of what the path took (at most
	// pathLossMaxDown of what it was in one step) and stays clear of the
	// ceiling (four fifths of it) for pathLossHold at least.
	pathLossy       = 0.7
	pathLossDuty    = 0.1
	pathLossBeta    = 0.7
	pathLossMaxDown = 0.5
	pathLossHold    = 40 * time.Second
	// pathFloorSpan is how far back the lowest round trip is looked for.
	pathFloorSpan = 30 * time.Second
	// pathRateSpan is the time over which the video sent is averaged to
	// tell whether any is, and pathTookSpan to tell what the path took
	// with frames held back (a few rounds of holding back and letting go).
	pathRateSpan = 600 * time.Millisecond
	pathTookSpan = 1500 * time.Millisecond
	// pathSettle: for this long after a decrease, a full window is taken
	// for the queue that decrease answers, not for a new one.
	pathSettle = 1500 * time.Millisecond
	// pathKeyHold bounds how long after a key frame a queue counts as the
	// key frame's.
	pathKeyHold = time.Second
	// pathTopHold is how long the bitrate stays at the most the running
	// encoder gives, with frames held back less than pathTopDuty of the
	// time, before a restart gives it more bits per frame; pathTopGap is
	// the least time between an encoder's start and that restart.
	pathTopHold = 6 * time.Second
	pathTopDuty = 0.1
	pathTopGap  = 10 * time.Second
	// pathLowRate and pathLowHold: see the top of this file.
	pathLowRate = 0.62
	pathLowHold = 8 * time.Second
)

// How far frames are held back before the encoder (pathControl.level).
const (
	pathFlow  = iota // every frame the bitrate allows
	pathDrip         // pathDrain of them
	pathPause        // as few as may be
)

// pathControl is the state of the path's bitrate control for one session.
type pathControl struct {
	// floor: the lowest smoothed round trip of each tenth of pathFloorSpan.
	floor   [10]time.Duration
	floorAt [10]time.Time
	fi      int
	// hist are the queue's last sizes, one per tick, the newest last.
	hist [4]time.Duration
	// level is how far frames are held back now. since is when the queue
	// that holds them back began to count (later than it began where a
	// key frame went out first) and own that it is a key frame's so far.
	// duty is the share of the last seconds in which frames were held
	// back for a queue that counts (a moving average over pathDutySpan),
	// and took the bitrate the path took when the bitrate last came down.
	level int
	since time.Time
	own   bool
	duty  float64
	took  float64
	// noise is how much the queue's size moves between two ticks while no
	// frames are held back (a moving average, in nanoseconds).
	noise float64
	// lastDown and lastUp are when the bitrate last moved, and topSince
	// since when it has been at the most the running encoder gives.
	lastDown, lastUp time.Time
	topSince         time.Time
	// lowSince is since when the bitrate has held the encoder below
	// pathLowRate of the session's frame rate.
	lowSince time.Time
	// ceilMet counts the decreases that came within pathMetSpan of the one
	// before, in a row.
	ceilMet int
	// tape are the totals of video bytes sent and acknowledged, one entry
	// per tick.
	tape [24]pathSample
	ti   int
}

type pathSample struct {
	at          time.Time
	sent, acked int64
}

// sample notes the session's totals of video bytes sent and acknowledged.
func (c *pathControl) sample(now time.Time, sent, acked int64) {
	c.ti = (c.ti + 1) % len(c.tape)
	c.tape[c.ti] = pathSample{now, sent, acked}
}

// rates are the bitrates of the video sent and of the video acknowledged
// over about span, and whether there is enough to tell.
func (c *pathControl) rates(now time.Time, span time.Duration) (sent, acked float64, ok bool) {
	cur := c.tape[c.ti]
	var old pathSample
	for i := 1; i < len(c.tape); i++ {
		s := c.tape[(c.ti-i+len(c.tape))%len(c.tape)]
		if s.at.IsZero() {
			break
		}
		old = s
		if now.Sub(s.at) >= span {
			break
		}
	}
	dt := cur.at.Sub(old.at).Seconds()
	if old.at.IsZero() || dt < span.Seconds()/2 {
		return 0, 0, false
	}
	return float64(cur.sent-old.sent) * 8 / dt, float64(cur.acked-old.acked) * 8 / dt, true
}

// queue is the queue on the path now, from QUIC's smoothed round trip and
// the time video has been waiting to go out; it keeps the round trip's
// floor.
func (c *pathControl) queue(now time.Time, srtt, waiting time.Duration) time.Duration {
	bucket := pathFloorSpan / time.Duration(len(c.floor))
	if c.floorAt[c.fi].IsZero() || now.Sub(c.floorAt[c.fi]) >= bucket {
		c.fi = (c.fi + 1) % len(c.floor)
		c.floor[c.fi], c.floorAt[c.fi] = srtt, now
	} else if srtt < c.floor[c.fi] {
		c.floor[c.fi] = srtt
	}
	least := srtt
	for i, v := range c.floor {
		if !c.floorAt[i].IsZero() && now.Sub(c.floorAt[i]) <= pathFloorSpan && v < least {
			least = v
		}
	}
	return srtt - least + waiting
}

// pathInput is what a step of the control looks at.
type pathInput struct {
	now time.Time
	// queue is the queue on the path (pathControl.queue), srtt QUIC's
	// smoothed round trip and period the frame period.
	queue, srtt, period time.Duration
	// bitrate is the session's bitrate; least and most are the bounds the
	// control moves it between (see the top of this file), and ceil the
	// rate that last met a queue (0: none remembered).
	bitrate, least, most, ceil int64
	// keyUntil: a queue up to then is a key frame's own. tick is the
	// time between two steps.
	keyUntil time.Time
	tick     time.Duration
	// hold: the bitrate is not to climb now (frames are being dropped).
	// lossy: the path loses packets at random (the viewer reports so).
	hold, lossy bool
}

// step looks at the path once (every tick). It sets how far frames are
// held back (level) and returns the bitrate to move to: lower with down,
// the same or higher without.
func (c *pathControl) step(in pathInput) (bitrate int64, down bool) {
	now, d := in.now, in.queue
	// How much the queue's size moves from one tick to the next while no
	// frames are held back is the path's jitter, not a queue: the
	// threshold stands that far above it (twice, and 30 ms at most).
	weight := min(1, float64(max(in.tick, time.Millisecond))/float64(pathDutySpan))
	high := max(pathDelayHigh, 2*in.period)
	if last := c.hist[len(c.hist)-1]; c.level == pathFlow && d <= high {
		c.noise += (float64(max(d-last, last-d)) - c.noise) * weight
	}
	high += min(2*time.Duration(c.noise), 30*time.Millisecond)
	shrinking := d < c.hist[0]-5*time.Millisecond
	copy(c.hist[:], c.hist[1:])
	c.hist[len(c.hist)-1] = d
	was := c.level
	switch {
	case d > 2*high:
		c.level = pathPause
	case d > high:
		c.level = max(c.level, pathDrip)
	case d >= high/2:
		c.level = min(c.level, pathDrip)
	default:
		c.level = pathFlow
	}
	ownKey := now.Before(in.keyUntil)
	switch {
	case c.level == pathFlow:
		c.since, c.own = time.Time{}, false
	case was == pathFlow:
		c.since, c.own = now, ownKey
	case c.own && !ownKey:
		// It outlasts the key frame: it counts from here.
		c.since, c.own = now, false
	}
	// The moving average of how much of the time frames are held back.
	held := 0.0
	if c.level != pathFlow && !c.own {
		held = 1
	}
	c.duty += (held - c.duty) * weight
	sent, _, ok := c.rates(now, pathRateSpan)
	if c.level != pathFlow {
		gap := max(pathDownGap, 2*in.srtt+200*time.Millisecond)
		stuck := !c.own && now.Sub(c.since) >= pathStuck && !shrinking
		dutyHigh, beta, most := pathDutyHigh, pathBeta, pathMaxDown
		if in.lossy {
			dutyHigh, beta, most = pathLossDuty, pathLossBeta, pathLossMaxDown
		}
		if !(c.duty > dutyHigh || stuck) || now.Sub(c.lastDown) < gap || in.bitrate <= in.least {
			return in.bitrate, false
		}
		next := int64(most * float64(in.bitrate))
		c.took = 0
		if took, _, ok := c.rates(now, pathTookSpan); ok && c.duty > dutyHigh {
			// What was sent with the frames held back is what the path took.
			c.took = took
			next = min(max(int64(beta*took), next), int64(pathMinDown*float64(in.bitrate)))
		}
		next = max(next, in.least)
		if !c.lastDown.IsZero() && now.Sub(c.lastDown) < pathMetSpan {
			c.ceilMet++
		} else {
			c.ceilMet = 0
		}
		c.lastDown, c.since, c.duty = now, now, 0
		return next, true
	}
	if in.hold || in.bitrate >= in.most || now.Sub(c.lastDown) < pathUpAfter || now.Sub(c.lastUp) < pathUpEvery {
		return in.bitrate, false
	}
	if !ok || sent < float64(in.bitrate)/2 {
		return in.bitrate, false // nothing is being sent that would test the path
	}
	up := pathUp
	near, hold := in.ceil*9/10, pathCeilHold<<min(c.ceilMet, 3)
	if in.lossy {
		near, hold = in.ceil*8/10, max(hold, pathLossHold)
	}
	if in.ceil > 0 && in.bitrate >= near {
		if now.Sub(c.lastDown) < hold {
			return in.bitrate, false
		}
		up = pathUpNear
	}
	c.lastUp = now
	return min(in.most, max(in.bitrate+1, int64(float64(in.bitrate)*up))), false
}

// pathControlled reports whether the session's bitrate follows the path in
// place: it is automatic, QUIC's round trip is known and the running
// encoder takes frame rates by command.
func (h *hostSession) pathControlled() bool {
	return h.netRTT != nil && h.opts.Bitrate == 0 && h.canRate()
}

// pathKey notes a key frame of n bytes going out: the queue it makes, for
// as long as it takes to cross at the bitrate and a round trip, is its
// own.
func (h *hostSession) pathKey(now time.Time, n int) {
	hold := time.Duration(float64(n) * 8 / float64(max(h.bitrate, 1)) * float64(time.Second))
	if h.netRTT != nil {
		srtt, _ := h.netRTT()
		hold += 2 * srtt
	}
	h.pathKeyUntil = now.Add(min(hold, pathKeyHold))
}

// restartGivesMore reports whether an encoder started now would get more
// bits per frame than the running one. It does not when the frame rate is
// already at the least it may be held to in place (leastInPlace: half
// what the viewer asked for, as when the pipeline fell behind its
// source): startRates then gives the new encoder the running one's
// bitrate and frame rate, and a restart for "more bits per frame" would
// only cost a key frame. One was made every pathTopGap for as long as a
// session lasted.
func (h *hostSession) restartGivesMore() bool {
	p := h.proc
	if p == nil {
		return false
	}
	if h.fps != p.fps {
		return true // not the same encoder anyway
	}
	bitrate, _ := h.startRates(p.rateOK)
	return bitrate > p.bitrate
}

// pathStep runs the path's bitrate control (every tick, from adapt).
func (h *hostSession) pathStep(now time.Time) {
	c := &h.path
	c.sample(now, h.sentTotal, h.ackedTotal)
	if !h.pathControlled() || h.next != nil || !h.restartAt.IsZero() {
		if c.level != pathFlow && h.proc != nil && h.next == nil && h.canRate() {
			// Not held back by a control that is not running.
			c.level, c.since, c.own = pathFlow, time.Time{}, false
			h.rateChanged(now, "the path's control stopped")
		}
		return
	}
	srtt, _ := h.netRTT()
	if srtt <= 0 {
		return
	}
	p := h.proc
	perFrame := float64(p.bitrate) / float64(p.fps)
	var ceil int64
	if now.Sub(h.ceilAt) < ceilLife {
		ceil = h.ceilBitrate
	}
	in := pathInput{
		now: now, queue: c.queue(now, srtt, h.sendQueue(now)), srtt: srtt, period: time.Second / time.Duration(max(h.fps, 1)),
		bitrate: h.bitrate, ceil: ceil, keyUntil: h.pathKeyUntil, hold: h.waitKey, tick: adaptTick,
		lossy: h.rt != nil && h.rtLossPct() >= pathLossy,
		least: max(minAutoBitrate, h.floorBitrate()),
		most:  min(h.targetBitrate(), int64(perFrame*float64(h.fps))),
	}
	// No more than the running encoder gives (the frame rate may have come
	// down under the bitrate).
	in.bitrate = max(min(in.bitrate, in.most), in.least)
	h.bitrate = in.bitrate
	was := c.level
	next, down := c.step(in)
	if down || next < in.most || c.duty >= pathTopDuty || in.most >= h.targetBitrate() {
		c.topSince = time.Time{}
	} else if c.topSince.IsZero() {
		c.topSince = now
	}
	if float64(next) >= pathLowRate*perFrame*float64(h.fps) {
		c.lowSince = time.Time{}
	} else if c.lowSince.IsZero() {
		c.lowSince = now
	}
	// Near a ceiling the path keeps meeting, more bits per frame would
	// only bring the next queue sooner: the wait doubles as the hold
	// before a climb does.
	topHold := pathTopHold
	if ceil > 0 && in.most >= ceil*9/10 {
		topHold <<= min(c.ceilMet+1, 3)
	}
	switch {
	case !c.topSince.IsZero() && now.Sub(c.topSince) >= topHold && now.Sub(h.lastRestart) >= pathTopGap && c.level == pathFlow && h.restartGivesMore():
		c.topSince = time.Time{}
		h.restartFor(now, "the path has room: more bits per frame")
	case !c.lowSince.IsZero() && now.Sub(c.lowSince) >= pathLowHold && now.Sub(h.lastRestart) >= pathTopGap && c.level == pathFlow && !down:
		c.lowSince = time.Time{}
		h.bitrate = next
		h.restartFor(now, fmt.Sprintf("the path takes %.2f Mbit/s: fewer bits per frame, for the frame rate", float64(next)/1e6))
	case down:
		why := fmt.Sprintf("queues on the path (%d ms now; with frames held back it took %.2f Mbit/s): a lower bitrate, %.2f Mbit/s",
			in.queue.Milliseconds(), c.took/1e6, float64(next)/1e6)
		// The ceiling is what the path took, where that is known: the
		// bitrate was above it.
		h.ceilBitrate, h.ceilAt = h.bitrate, now
		if took := int64(c.took); took > next && took < h.bitrate {
			h.ceilBitrate = took
		}
		h.bitrate, h.lastDrop = next, now
		h.acks.highFrom = time.Time{}
		h.rateChanged(now, why)
	case next != h.bitrate:
		h.bitrate = next
		h.rateChanged(now, fmt.Sprintf("the path has room: a higher bitrate, %.2f Mbit/s", float64(next)/1e6))
	case c.level > was:
		h.rateChanged(now, fmt.Sprintf("a queue on the path (%d ms): frames held back while it drains", in.queue.Milliseconds()))
	case c.level < was:
		h.rateChanged(now, "the queue on the path has drained")
	}
}
