package desktop

import (
	"fmt"
	"time"
)

// Restarts made by the rate adaptation (host.go: onCongestion, adapt,
// fitRate). Every change of frame rate or bitrate is an encoder restart:
// ffmpeg cannot change a running encoder's rate. A session whose viewer
// cannot take the frame rate asked for (a weak machine, or the host's own
// screen viewed on the host, where viewer and host share the CPU and GPU)
// lowered the rate on repeated congestion and probed it straight back up
// five seconds later on the local network, where it failed again: in
// TestChurnReportXvfb, a viewer decoding 45 of 60 fps cost 18 restarts a
// minute, and one whose late acks were taken for a narrow link also took
// the bitrate down to its floor for good. So:
//
//   - The frame rate that met congestion, or that the pipeline could not
//     sustain, is remembered as the bitrate's is (fpsCeil): probes come
//     back to just below it, and go past it only after a hold that doubles
//     with every probe past it that failed; a failed probe goes straight
//     back to the rate that worked.
//   - The wait before a probe doubles with every rate lowered within
//     dropMemory beyond the first (recoverWait).
//   - The frame rate the host's own capture and encoder fell behind at
//     (fitRate) is remembered apart (pipeCeil), and probes stay at or
//     below it for a hold that doubles each time the pipeline falls
//     behind within pipeFailWindow of a probe: a slow pipeline shows only
//     after some seconds to a minute at a rate just past what it delivers,
//     well past probeFailWindow, so that every such probe passed for one
//     that worked, and a host whose pipeline delivers 30-37 fps was
//     probed past it, and restarted twice, every two to four minutes.
//   - Acks that come back late while neither the network (QUIC's own round
//     trip) nor the host's sending queue accounts for it are the viewer's
//     (consumerLate): they lower the frame rate, not the bitrate.

// noteFPSCeil records that the frame rate was lowered and that ceil is the
// highest rate known to work, for hold (doubled for every probe past a
// ceiling that failed, up to eight times, until one works or ceilLife
// passes without a rate lowered).
func (h *hostSession) noteFPSCeil(now time.Time, ceil int, hold time.Duration) {
	switch {
	case h.probingPast(now):
		h.fpsFails++
	case h.fpsCeilAt.IsZero() || now.Sub(h.fpsCeilAt) > ceilLife:
		h.fpsFails = 0
	}
	h.fpsCeil, h.fpsCeilAt, h.fpsHold = ceil, now, hold<<min(h.fpsFails, 3)
	h.fpsProbedAt, h.fpsPast = time.Time{}, false
}

// pipeFailWindow: the pipeline falling behind this soon after a probe
// raised the frame rate counts as that probe failing; pipeMaxDoublings
// bounds the doubling of the hold (fitCeilingLife: 2, 4, ... 32 minutes);
// pipeMemory: a fall that comes longer than this after the last one, not
// after a probe, starts the doubling anew.
const (
	pipeFailWindow   = 2 * time.Minute
	pipeMaxDoublings = 4
	pipeMemory       = 30 * time.Minute
)

// notePipeCeil records that the host's own pipeline fell behind and the
// frame rate was lowered to fps for it (fitRate).
func (h *hostSession) notePipeCeil(now time.Time, fps int) {
	switch {
	case !h.fpsRaisedAt.IsZero() && now.Sub(h.fpsRaisedAt) < pipeFailWindow:
		h.pipeFails++
	case h.pipeAt.IsZero() || now.Sub(h.pipeAt) > pipeMemory:
		h.pipeFails = 0
	}
	h.pipeCeil, h.pipeAt, h.pipeHold = fps, now, fitCeilingLife<<min(h.pipeFails, pipeMaxDoublings)
}

// probingPast reports whether the frame rate is on trial past the
// ceiling: a probe raised it there less than probeFailWindow ago.
func (h *hostSession) probingPast(now time.Time) bool {
	return h.fpsPast && !h.fpsProbedAt.IsZero() && now.Sub(h.fpsProbedAt) < probeFailWindow
}

// fpsProbe is the frame rate to probe next (h.fps for none now): back up
// by 3/2 towards what was asked for, to the ceiling while it holds, and
// past it by a quarter after that. A step past it that stands is the new
// ceiling, held for ceilHold (settleProbe): probing past what works costs
// at most a restart a minute, fewer as failures double the hold.
func (h *hostSession) fpsProbe(now time.Time) int {
	up := h.fpsProbePath(now)
	if h.pipeCeil > 0 && now.Sub(h.pipeAt) < h.pipeHold {
		// Not past what the host's own pipeline delivered, for now.
		up = min(up, max(h.fps, h.pipeCeil))
	}
	return up
}

// fpsProbePath is fpsProbe as fpsCeil alone has it.
func (h *hostSession) fpsProbePath(now time.Time) int {
	up := min(h.opts.FPS, h.fps*3/2)
	switch {
	case h.fpsCeil == 0:
		return up
	case h.fps < h.fpsCeil:
		return min(up, h.fpsCeil)
	case now.Sub(h.fpsCeilAt) < h.fpsHold || h.probingPast(now):
		return h.fps
	}
	return min(up, max(h.fps+1, h.fps*5/4))
}

// settleProbe runs periodically: a probe past the frame rate ceiling that
// was not undone within probeFailWindow worked. Its rate is the ceiling
// now, held for ceilHold before the next step, and the next failure starts
// the doubling anew.
func (h *hostSession) settleProbe(now time.Time) {
	if h.fpsProbedAt.IsZero() || now.Sub(h.fpsProbedAt) < probeFailWindow {
		return
	}
	if h.fpsPast {
		h.fpsFails = 0
		h.fpsCeil, h.fpsCeilAt, h.fpsHold = max(h.fpsCeil, h.fps), now, ceilHold
	}
	h.fpsProbedAt, h.fpsPast = time.Time{}, false
}

// resetFPSCeil forgets the frame rate ceiling (the viewer asked for a rate).
func (h *hostSession) resetFPSCeil() {
	h.fpsCeil, h.fpsFails, h.fpsHold = 0, 0, 0
	h.pipeCeil, h.pipeAt, h.pipeHold, h.pipeFails, h.fpsRaisedAt = 0, time.Time{}, 0, 0, time.Time{}
	h.fpsProbedAt, h.fpsPast = time.Time{}, false
}

// noteDrop records that a rate was lowered now (see recoverWait).
func (h *hostSession) noteDrop(now time.Time) {
	recent := h.drops[:0]
	for _, t := range h.drops {
		if now.Sub(t) < dropMemory {
			recent = append(recent, t)
		}
	}
	h.drops = append(recent, now)
}

// recoverWait is how long after the last drop or restart adapt waits
// before probing back up: recoverAfter (lanRecoverAfter on the local
// network) after a single drop, doubled for every further one within
// dropMemory, up to eight times.
func (h *hostSession) recoverWait(now time.Time) time.Duration {
	wait := recoverAfter
	if h.lan {
		wait = lanRecoverAfter
	}
	n := 0
	for _, t := range h.drops {
		if now.Sub(t) < dropMemory {
			n++
		}
	}
	if n > 1 {
		wait <<= min(n-1, 3)
	}
	return wait
}

// sendQueue is how long video has been waiting on the host to go out: in
// front of the datagrams, or for the stream to take it (the latest frame
// the stream took in the last second, and the write the writer is in now:
// QUIC's flow and congestion control hold a write until they let the data
// out).
func (h *hostSession) sendQueue(now time.Time) time.Duration {
	q := time.Duration(0)
	if h.rt != nil {
		q = h.rt.queueAge(now)
	}
	if done := h.writeDoneUS.Load(); done != 0 && now.Sub(time.UnixMicro(done)) < time.Second {
		q = max(q, time.Duration(h.writeLagUS.Load())*time.Microsecond)
	}
	if busy := h.writeBusyUS.Load(); busy != 0 {
		q = max(q, now.Sub(time.UnixMicro(busy)))
	}
	return q
}

// pathQueue is how much of the round trip from sending a frame to its ack
// the path accounts for beyond its floor: QUIC's smoothed round trip over
// its smallest (a queue in the network, a relay or a bridge's TCP), and
// the host's own sending queue (QUIC's congestion window holding the video
// back). ok is false where QUIC's round trip is not known.
func (h *hostSession) pathQueue(now time.Time) (q time.Duration, ok bool) {
	if h.netRTT == nil {
		return 0, false
	}
	srtt, least := h.netRTT()
	if srtt <= 0 {
		return 0, false
	}
	return max(0, srtt-least) + max(h.sendQueue(now), h.recentQueue(now)), true
}

// noteQueue keeps how long video has been waiting on the host to go out,
// as seen on every tick, for recentQueue.
func (h *hostSession) noteQueue(now time.Time) {
	h.queueI = (h.queueI + 1) % len(h.queues)
	h.queues[h.queueI], h.queuesAt[h.queueI] = h.sendQueue(now), now
}

// recentQueue is the longest video waited on the host to go out over the
// last half second. The acks' round trips are smoothed over the frames of
// about that long, and each includes the frame's wait here: a wait that
// has just ended (QUIC's congestion window shrinks for a moment at every
// loss) still shows in them, and looked at only now it was taken for a
// viewer slow to decode, which lowers the frame rate.
func (h *hostSession) recentQueue(now time.Time) (q time.Duration) {
	for i, at := range h.queuesAt {
		if !at.IsZero() && now.Sub(at) <= 500*time.Millisecond {
			q = max(q, h.queues[i])
		}
	}
	return q
}

// consumerLate reports whether acks come back late (against the floor) for
// reasons other than the path: the path accounts for less than half of the
// lateness, so the rest is the viewer taking long to decode or ack.
func (h *hostSession) consumerLate(now time.Time) bool {
	excess := h.acks.srtt - h.acks.floor(now)
	pq, ok := h.pathQueue(now)
	return ok && excess > 0 && 2*pq < excess
}

// ackCause describes acks that come back late, for the reason of a
// restart (and the log line of the encoder that starts).
func (h *hostSession) ackCause(now time.Time) string {
	s := fmt.Sprintf("acks come back ever later: %d ms against a floor of %d ms",
		h.acks.srtt.Milliseconds(), h.acks.floor(now).Milliseconds())
	if pq, ok := h.pathQueue(now); ok {
		s += fmt.Sprintf(", the path and the host's sending account for %d ms", pq.Milliseconds())
		if h.consumerLate(now) {
			s += ", so the viewer is slow"
		}
	}
	return s
}

// sinceText is how long ago t was, for logs ("" for never).
func sinceText(now, t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return now.Sub(t).Round(time.Millisecond).String()
}
