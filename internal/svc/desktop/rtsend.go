package desktop

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/peer"
)

// The host's half of real-time mode (realtime.go): rtSender cuts a
// session's frames into shards with parity and paces them out as
// datagrams. Its goroutine does the work, so the session's loop never
// waits on the network; the loop asks it whether frames queue up
// (congested) and drops frames then, as it does when the client's acks
// lag.
//
// Pacing. QUIC's own congestion control and pacer decide how fast
// datagrams leave, so the shards of a large frame never go out faster
// than the path takes them. But QUIC queues up to 32 datagrams in front
// of its congestion window (and Send waits while that queue is full),
// which on a slow or lossy path is tens of milliseconds of video that
// can no longer be dropped. So the shards are paced at no more than the
// congestion window per round trip, which keeps that queue empty: frames
// that do not fit wait here, where the session sees them queue up
// (congested) and drops frames and lowers the bitrate. Within that the
// shards go at rtPaceFactor times the video bitrate (with parity), in
// bursts of at most rtBurst bytes: a typical frame leaves at once, but a
// key frame, many times larger, is spread over about rtSpread of a frame
// period instead of arriving as one burst that would overflow a shallow
// router or Wi-Fi queue.

const (
	rtPaceFactor = 4.0
	rtBurst      = 16 << 10
	rtSpread     = 0.8
	// rtPathFactor: the shards go out at up to this times the congestion
	// window per round trip, as QUIC's own pacer does (it lets out 1.25
	// times that), so that the window is used but QUIC's queue stays short.
	rtPathFactor = 1.25
	// rtMinPace is the slowest pace, in bytes per second.
	rtMinPace = 250_000
	// rtSendQueue bounds the frames waiting for the sender. The session
	// drops frames before (congested).
	rtSendQueue = 64
	// Frames queueing here are congestion. More than rtSoftFrames
	// waiting, or the oldest waiting rtSoftAge (at least two frame
	// periods), for rtSoftHold lowers the bitrate (QUIC's congestion
	// window shrinks for a moment after every loss; that alone is not a
	// path narrower than the bitrate); more than rtHardFrames, or rtHardAge
	// (at least six frame periods), drops frames. A dropped frame costs a
	// key frame, many times the size of a delta frame, so dropping is
	// kept for a queue that a lower bitrate did not drain: on a narrow
	// path a key frame alone takes a few hundred milliseconds to go out,
	// and dropping the frames behind it would only call for another. The
	// stream allows as much (window, in flow.go).
	rtSoftFrames = 2
	rtSoftAge    = 40 * time.Millisecond
	rtSoftHold   = 500 * time.Millisecond
	rtHardFrames = 48
	rtHardAge    = window
	// rtShardCeiling is the largest shard tried: about what a 1500-byte
	// path MTU carries. rtProbeEvery is how often a smaller limit learnt
	// from QUIC is tried again (QUIC raises it as it discovers the MTU).
	rtShardCeiling = 1452 - peer.DatagramOverhead - rtHeaderLen
	rtProbeEvery   = 10 * time.Second
	// rtStartLoss is the loss assumed before the client's first report,
	// rtLossFloor the least ever assumed, and rtLossMargin how much the
	// measured loss is raised for safety (losses come in bursts).
	rtStartLoss  = 0.01
	rtLossFloor  = 0.005
	rtLossMargin = 1.25
	// rtReportMin: reports are pooled until they cover this many shards.
	rtReportMin = 64
)

// rtFrame is one frame for the sender: the frame header and the frame.
type rtFrame struct {
	seq     uint32
	gen     uint16
	key     bool
	payload []byte
}

type rtSender struct {
	id   uint32
	send func([]byte) error
	// pathRate is what QUIC's congestion control lets out now, in bytes
	// per second (0: unknown).
	pathRate func() float64

	in       chan rtFrame
	stopped  chan struct{} // closed to stop at once
	done     chan struct{} // closed when the goroutine is gone
	stopOnce sync.Once

	rate   atomic.Int64 // video bitrate, bits/s
	period atomic.Int64 // frame period, ns

	mu      sync.Mutex
	pending []time.Time // when each queued frame was accepted, oldest first
	closed  bool
	err     error
	loss    float64 // smoothed loss share the client reports
	pool    rtReport
	// fec is the parity's share of recent frames' bytes: the moving
	// averages of their parity and data bytes. A share averaged per frame
	// read 100 % on a screen of small changes (a one-shard frame gets one
	// parity shard) while the parity cost next to nothing.
	fec             float64
	fecData, fecPar float64

	// Owned by the goroutine.
	maxShard int
	probeAt  time.Time
	tokens   float64
	last     time.Time
}

func newRTSender(id uint32, send func([]byte) error, pathRate func() float64) *rtSender {
	s := &rtSender{
		id: id, send: send, pathRate: pathRate,
		in:      make(chan rtFrame, rtSendQueue),
		stopped: make(chan struct{}),
		done:    make(chan struct{}),
		loss:    rtStartLoss,
		fec:     rtMinFEC,
	}
	s.maxShard = rtShardCeiling
	s.rate.Store(minAutoBitrate)
	s.period.Store(int64(time.Second / defaultFPS))
	go s.run()
	return s
}

// setPace tells the sender the session's bitrate and frame rate.
func (s *rtSender) setPace(bitrate int64, fps int) {
	s.rate.Store(max(bitrate, minBitrate))
	s.period.Store(int64(time.Second / time.Duration(max(fps, 1))))
}

// submit queues a frame; false if the sender cannot take it (stopped,
// failed or full), and the frame was not sent.
func (s *rtSender) submit(f rtFrame) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.err != nil {
		return false
	}
	select {
	case s.in <- f:
		s.pending = append(s.pending, time.Now())
		return true
	default:
		return false
	}
}

// congested reports whether frames queue up in front of the network:
// soft says the bitrate should come down, hard that frames must be
// dropped.
func (s *rtSender) congested(now time.Time, period time.Duration) (soft, hard bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		return false, false
	}
	n, age := len(s.pending), now.Sub(s.pending[0])
	hard = n > rtHardFrames || age > max(rtHardAge, 6*period)
	soft = hard || n > rtSoftFrames || age > max(rtSoftAge, 2*period)
	return soft, hard
}

// queueAge is how long the oldest frame not yet sent has been waiting
// (the one going out now included), 0 for none.
func (s *rtSender) queueAge(now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		return 0
	}
	return now.Sub(s.pending[0])
}

// failure is why the session's datagrams cannot carry its video (nil
// while they can).
func (s *rtSender) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *rtSender) fail(err error) {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
}

// stop ends the sender. With drain, the frames already queued are sent
// first (a switch to the stream); without, they are dropped.
func (s *rtSender) stop(drain bool) {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.in)
	}
	s.mu.Unlock()
	if !drain {
		s.stopOnce.Do(func() { close(s.stopped) })
	}
}

// onReport takes a client report. Reports are pooled until they cover
// rtReportMin shards; the loss estimate then rises quickly and falls
// slowly.
func (s *rtSender) onReport(r rtReport) {
	if r.Expected == 0 || r.Shards > r.Expected || r.Expected > 1<<24 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pool.Shards += r.Shards
	s.pool.Expected += r.Expected
	if s.pool.Expected < rtReportMin {
		return
	}
	sample := 1 - float64(s.pool.Shards)/float64(s.pool.Expected)
	s.pool = rtReport{}
	if sample > s.loss {
		s.loss += (sample - s.loss) / 2
	} else {
		s.loss += (sample - s.loss) / 5
	}
}

// stats returns the smoothed loss and the parity share, in percent.
func (s *rtSender) stats() (lossPct, fecPct float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return 100 * s.loss, 100 * s.fec
}

// design is the loss the parity is computed for.
func (s *rtSender) design() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return max(rtLossFloor, s.loss*rtLossMargin)
}

func (s *rtSender) run() {
	defer close(s.done)
	for {
		select {
		case <-s.stopped:
			return
		case f, ok := <-s.in:
			if !ok {
				return
			}
			if err := s.sendFrame(f); err != nil {
				s.fail(err)
			}
			s.mu.Lock()
			if len(s.pending) > 0 {
				s.pending = s.pending[1:]
			}
			failed := s.err != nil
			s.mu.Unlock()
			if failed {
				return
			}
		}
	}
}

var errStopped = errors.New("desktop: real-time sender stopped")

// sendFrame sends one frame's shards. A shard QUIC finds too large for
// the path makes the whole frame go out again, cut to fit.
func (s *rtSender) sendFrame(f rtFrame) error {
	p := max(rtLossFloor, s.design())
	tail := rtTailDelta
	if f.key {
		tail = rtTailKey
	}
	parity := func(n int) int { return parityFor(n, p, tail) }
	for attempt := 0; ; attempt++ {
		now := time.Now()
		if s.maxShard < rtShardCeiling && now.After(s.probeAt) {
			s.maxShard = rtShardCeiling
		}
		l := layoutFor(len(f.payload), s.maxShard, parity)
		shards, err := encodeShards(f.payload, l)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.fecData += (float64(l.data*l.size) - s.fecData) / 16
		s.fecPar += (float64(l.groups*l.parity*l.size) - s.fecPar) / 16
		s.fec = s.fecPar / s.fecData
		s.mu.Unlock()
		hdr := rtShard{id: s.id, seq: f.seq, gen: f.gen, key: f.key, layout: l, length: len(f.payload)}
		pace := s.paceRate(l.total() * (l.size + rtHeaderLen))
		retry := false
		for _, i := range sendOrder(l) {
			n := rtHeaderLen + l.size
			if err := s.pace(n, pace); err != nil {
				return nil // stopped: the frame is dropped
			}
			buf := make([]byte, n)
			hdr.index = i
			hdr.put(buf)
			copy(buf[rtHeaderLen:], shards[i])
			err := s.send(buf)
			if err == nil {
				continue
			}
			limit, tooLarge := peer.DatagramTooLarge(err)
			if !tooLarge {
				return fmt.Errorf("desktop: sending video datagrams: %w", err)
			}
			s.maxShard = min(s.maxShard-1, limit-rtHeaderLen)
			s.probeAt = now.Add(rtProbeEvery)
			if s.maxShard < rtMinShard || attempt >= 3 {
				return fmt.Errorf("desktop: the path's datagrams take only %d bytes", limit)
			}
			retry = true
			break
		}
		if !retry {
			return nil
		}
		slog.Debug("desktop: video shards cut smaller to fit the path", "shard", s.maxShard)
	}
}

// paceRate is the pace for a frame of n bytes, in bytes per second.
func (s *rtSender) paceRate(n int) float64 {
	s.mu.Lock()
	fec := s.fec
	s.mu.Unlock()
	rate := float64(s.rate.Load()) / 8 * rtPaceFactor * (1 + fec)
	spread := time.Duration(float64(s.period.Load()) * rtSpread)
	if spread > 0 {
		rate = max(rate, float64(n)/spread.Seconds())
	}
	rate = max(rate, rtMinPace)
	if s.pathRate != nil {
		if p := s.pathRate(); p > 0 {
			rate = min(rate, p)
		}
	}
	return rate
}

// pace waits until n more bytes may go out at rate bytes per second.
func (s *rtSender) pace(n int, rate float64) error {
	for {
		now := time.Now()
		if !s.last.IsZero() {
			s.tokens = min(rtBurst, s.tokens+now.Sub(s.last).Seconds()*rate)
		} else {
			s.tokens = rtBurst
		}
		s.last = now
		if s.tokens >= float64(n) {
			s.tokens -= float64(n)
			return nil
		}
		wait := time.Duration((float64(n) - s.tokens) / rate * float64(time.Second))
		t := time.NewTimer(max(wait, 200*time.Microsecond))
		select {
		case <-s.stopped:
			t.Stop()
			return errStopped
		case <-t.C:
		}
	}
}

// rtHost is real-time mode as a host session (hostSession,
// providedSession) runs it: the sender while video goes as datagrams.
// Only the session's loop uses it.
type rtHost struct {
	conn *peer.Conn
	rt   *rtSender
	// lastRT is the last frame sent as datagrams, ackAt when the client's
	// acks last moved forward (see rtStalled).
	lastRT uint32
	ackAt  time.Time
	// seen is the newest frame the client reports shards of; sent the
	// frames sent as datagrams and not acknowledged yet, oldest first.
	seen uint32
	sent []rtSent
	// softSince is since when frames have been queueing (rtQueueing).
	softSince time.Time
	// gaveUp: the client reported frames lost when the newest frame it
	// had seen was gaveUpSeq, and the session has not taken that yet
	// (rtGivenUp).
	gaveUp    bool
	gaveUpSeq uint32
}

// rtAckTimeout: see rtStalled.
const rtAckTimeout = time.Second

// rtSentKept bounds rtHost.sent (more than a window holds).
const rtSentKept = 1024

type rtSent struct {
	seq uint32
	at  time.Time
}

// rtStalled reports whether frames sent as datagrams are presumed lost:
// acks have not moved for rtAckTimeout (or four round trips), and a frame
// sent that long ago is neither acknowledged nor reported seen by the
// client. On the stream a frame always arrives, late at worst; a datagram
// may not, and when every frame in the window was lost (an outage of the
// link, the client's datagrams gone), no ack would ever come and the host
// would wait for one forever. The caller then takes the window as
// acknowledged and restarts from a key frame. A client that has the
// frames but does not acknowledge them (its decoder is stuck, its page
// hidden) is waited for, as on the stream.
func (r *rtHost) rtStalled(now time.Time, acked uint32, srtt time.Duration) bool {
	i := 0
	for i < len(r.sent) && acked-r.sent[i].seq < 1<<31 {
		i++ // acknowledged
	}
	r.sent = r.sent[i:]
	wait := max(rtAckTimeout, 4*srtt)
	if len(r.sent) == 0 || now.Sub(r.ackAt) < wait {
		return false
	}
	// The newest frame sent at least wait ago.
	old := -1
	for j, e := range r.sent {
		if now.Sub(e.at) < wait {
			break
		}
		old = j
	}
	if old < 0 {
		return false
	}
	if d := r.sent[old].seq - r.seen; d == 0 || d >= 1<<31 {
		return false // the client has it
	}
	r.ackAt = now
	r.sent = r.sent[:0]
	return true
}

// rtGivenUp is the frame up to which the client has given up what it did
// not consume, if it reported so since the last call and that is news:
// past acked, and no later than seq, the last frame sent. A client that
// lost frames drops those that follow until a key frame; it has seen them,
// so they do not count as lost (rtStalled), and one that predates
// Session.ackDrops does not acknowledge them before it consumes a frame
// again. When they filled the window, that frame, the key frame it waits
// for, was never sent. The caller takes them as acknowledged.
func (r *rtHost) rtGivenUp(acked, seq uint32) (uint32, bool) {
	if !r.gaveUp || !hostTakesGivenUp {
		return 0, false
	}
	r.gaveUp = false
	if d := r.gaveUpSeq - acked; d == 0 || d > seq-acked {
		return 0, false
	}
	return r.gaveUpSeq, true
}

// rtSuperseded reports whether the frames sent so far no longer count as
// on their way now that the Hello of a new generation goes out: video goes
// as datagrams and some are unacknowledged. A client drops the frames of
// the generation before that reach it after that Hello (the new one starts
// with a key frame), and one that predates Session.ackDrops acknowledges
// them only with the next frame it consumes: when they filled the window
// (it is counted in frames, so it also shrinks under them when the restart
// lowers the frame rate), that frame, the new generation's key frame, was
// dropped for it. The pace of the datagrams and their queue (rtBusy) still
// hold back what the path does not take. On the stream frames arrive in
// order, behind their Hello.
func (r *rtHost) rtSuperseded(acked, seq uint32) bool {
	return r.rt != nil && acked != seq && hostTakesGivenUp
}

// rtAcked notes that the client's acks moved forward.
func (r *rtHost) rtAcked(now time.Time) { r.ackAt = now }

// startRealtime starts sending video as datagrams if the session should
// (realtimeFor) and can.
func (r *rtHost) startRealtime(opts Options) bool {
	if r.rt != nil {
		return true
	}
	if !realtimeFor(r.conn, opts) {
		return false
	}
	d, err := rtDemuxOf(r.conn)
	if err != nil {
		return false
	}
	q := peer.QUICConn(r.conn)
	r.rt = newRTSender(opts.RealtimeID, d.send, func() float64 {
		st := q.ConnectionStats()
		if st.SmoothedRTT <= 0 || st.CongestionWindow == 0 {
			return 0
		}
		return rtPathFactor * float64(st.CongestionWindow) / st.SmoothedRTT.Seconds()
	})
	return true
}

// stopRealtime puts the video back on the stream: with why nil because
// the client asked (the frames queued as datagrams still go out), else
// because the datagrams failed.
func (r *rtHost) stopRealtime(why error) {
	if r.rt == nil {
		return
	}
	if why != nil {
		slog.Debug("desktop: video datagrams failed; back to the stream", "err", why)
	}
	r.rt.stop(why == nil)
	r.rt = nil
}

// transport names the video's transport now.
func (r *rtHost) transport() string {
	if r.rt != nil {
		return TransportRealtime
	}
	return TransportStream
}

// rtBusy reports whether so many frames queue up in front of the
// datagrams that the next must be dropped.
func (r *rtHost) rtBusy(now time.Time, period time.Duration) bool {
	if r.rt == nil {
		return false
	}
	_, hard := r.rt.congested(now, period)
	return hard
}

// rtQueueing reports whether frames have been queueing up in front of
// the datagrams for rtSoftHold: the bitrate is too high for the path. It
// keeps track as it is called (on every tick).
func (r *rtHost) rtQueueing(now time.Time, period time.Duration) bool {
	soft := false
	if r.rt != nil {
		soft, _ = r.rt.congested(now, period)
	}
	if !soft {
		r.softSince = time.Time{}
		return false
	}
	if r.softSince.IsZero() {
		r.softSince = now
	}
	if now.Sub(r.softSince) < rtSoftHold {
		return false
	}
	r.softSince = time.Time{}
	return true
}

// rtFailed checks the sender: when its datagrams failed, the video goes
// back to the stream, and true says the frames it held were lost (a key
// frame is due).
func (r *rtHost) rtFailed() bool {
	if r.rt == nil {
		return false
	}
	if err := r.rt.failure(); err != nil {
		r.stopRealtime(err)
		return true
	}
	return false
}

// sendRealtime hands a frame to the sender if video goes as datagrams:
// sent says it did, ok false that it could not take it (the frame is
// dropped). A frame too large for datagrams goes on the stream.
// acked is the last frame the client acknowledged.
func (r *rtHost) sendRealtime(hdr frameHeader, gen int, data []byte, acked uint32, bitrate int64, fps int) (sent, ok bool) {
	if r.rt == nil || frameHeaderLen+len(data) > rtMaxFrame {
		return false, true
	}
	r.rt.setPace(bitrate, fps)
	payload := make([]byte, frameHeaderLen+len(data))
	hdr.put(payload)
	copy(payload[frameHeaderLen:], data)
	if !r.rt.submit(rtFrame{seq: hdr.seq, gen: uint16(gen), key: hdr.key, payload: payload}) {
		return true, false
	}
	now := time.Now()
	if d := r.lastRT - acked; d == 0 || d >= 1<<31 {
		r.ackAt = now // the first frame outstanding: the wait starts now
	}
	r.lastRT = hdr.seq
	if len(r.sent) >= rtSentKept {
		r.sent = r.sent[1:]
	}
	r.sent = append(r.sent, rtSent{hdr.seq, now})
	return true, true
}

// rtControl handles the controls of real-time mode; handled is false for
// any other. opts is the session's, whose Transport it updates.
func (r *rtHost) rtControl(c Control, opts *Options) (handled bool, err error) {
	switch c.Type {
	case ctlRTReport:
		if c.RT == nil {
			return true, nil
		}
		if r.rt != nil {
			r.rt.onReport(*c.RT)
		}
		// Only frames that were sent count.
		if d := c.RT.Seen - r.seen; d != 0 && d < 1<<31 && r.lastRT-c.RT.Seen < 1<<31 {
			r.seen = c.RT.Seen
		}
		if c.RT.Lost > 0 && c.RT.Seen == r.seen {
			r.gaveUp, r.gaveUpSeq = true, r.seen
		}
		return true, nil
	case ctlTransport:
	default:
		return false, nil
	}
	switch c.Transport {
	case TransportStream:
		r.stopRealtime(nil)
	case TransportAuto, TransportRealtime:
		next := *opts
		next.Transport = c.Transport
		if !r.startRealtime(next) && c.Transport == TransportRealtime {
			return true, errors.New("this session cannot carry video as datagrams")
		}
	default:
		return true, fmt.Errorf("unknown transport %q", c.Transport)
	}
	opts.Transport = c.Transport
	return true, nil
}

// rtLossPct is the share of shards the client reports lost, smoothed, in
// percent (0 on the stream).
func (r *rtHost) rtLossPct() float64 {
	if r.rt == nil {
		return 0
	}
	loss, _ := r.rt.stats()
	return loss
}

// rtStats fills in the real-time part of the host's stats.
func (r *rtHost) rtStats(st *HostStats) {
	st.Transport = r.transport()
	if r.rt != nil {
		st.LossPct, st.FECPct = r.rt.stats()
	}
}
