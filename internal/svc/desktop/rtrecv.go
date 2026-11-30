package desktop

import (
	"context"
	"log/slog"
	"sort"
	"time"
)

// The client's half of real-time mode (realtime.go): rtReceiver rebuilds
// frames from the shards that arrive, and rtOrder hands frames to the
// application in sequence order, whichever transport brought them.
//
// A frame is given up when it cannot be complete any more: a later frame
// has been complete for rtReorderWait while it is not (datagrams are
// rarely reordered, and the host sends one frame's shards before the
// next's), or no shard of it came for rtPartialWait. The frames after a
// lost one cannot be decoded, so the session drops them up to the next key
// frame, as it does when the application falls behind, and asks the host
// for a key frame (again every rtKeyRetry while none comes). Frames lost
// on the way, and those dropped after them, are acknowledged with the next
// one consumed, or by the session itself when nothing is left to consume
// (Session.ackGivenUp), so the host's flow control does not wait for them.

const (
	rtReorderWait = 20 * time.Millisecond
	rtPartialWait = 250 * time.Millisecond
	// rtHelloWait: a frame of a generation whose Hello has not come
	// after this long is dropped.
	rtHelloWait = 2 * time.Second
	// rtKeyRetry: while frames are lost and no key frame has come, ask
	// again this often (at least).
	rtKeyRetry = 300 * time.Millisecond
	// rtTick is the receiver's housekeeping period.
	rtTick = 50 * time.Millisecond
	// Automatic fallback to the stream (Options.Transport auto only):
	// more than rtFallbackShare of the frames lost over rtFallbackSpan
	// (and at least rtFallbackMin), or no shard at all for rtSilence
	// while the host says it sends.
	rtFallbackSpan  = 5 * time.Second
	rtFallbackShare = 0.25
	rtFallbackMin   = 15
	rtSilence       = 3 * time.Second
)

// rtReady is a frame on its way to the application.
type rtReady struct {
	hdr  frameHeader
	data []byte
	// gen is the generation of a frame that came as datagrams, -1 for one
	// that came on the stream (which always follows its Hello).
	gen int
	// lost: the frame cannot be rebuilt.
	lost bool
}

// rtOrder puts frames in sequence order. The session's dmu guards it.
type rtOrder struct {
	next  uint32 // the next frame to deliver
	ready map[uint32]rtReady
	bytes int // held in ready
	// gapAt is when frames were first ready beyond a missing next;
	// heldAt when next started waiting for its Hello.
	gapAt, heldAt time.Time
}

func newRTOrder() *rtOrder { return &rtOrder{next: 1, ready: map[uint32]rtReady{}} }

// offerFrame takes a frame from either transport and delivers what is in
// order. The caller holds s.dmu.
func (s *Session) offerFrame(r rtReady, now time.Time) {
	o := s.order
	seq := r.hdr.seq
	ahead := seq - o.next
	switch {
	case ahead >= 1<<31:
		return // before the next one: delivered or given up
	case ahead >= rtSeqAhead:
		if r.gen >= 0 {
			return
		}
		// The stream does not skip ahead without reason: take it from here.
		for q := range o.ready {
			o.take(q)
		}
		s.netLoss(seq - 1)
		o.next = seq
	}
	if old, dup := o.ready[seq]; dup && (r.lost || !old.lost) {
		return
	}
	for len(o.ready) > 0 && (len(o.ready) >= rtMaxReady || o.bytes+len(r.data) > rtMaxPending) {
		// Too much waiting: give up on the frame everything waits for.
		o.take(o.next)
		s.netLoss(o.next)
		o.next++
		o.gapAt = time.Time{}
		if seq-o.next >= 1<<31 {
			return // given up itself
		}
	}
	if old, dup := o.ready[seq]; dup {
		o.bytes -= len(old.data)
	}
	o.ready[seq] = r
	o.bytes += len(r.data)
	s.flushOrder(now)
}

// take removes frame seq from those waiting, if it is there.
func (o *rtOrder) take(seq uint32) (rtReady, bool) {
	r, ok := o.ready[seq]
	if ok {
		delete(o.ready, seq)
		o.bytes -= len(r.data)
	}
	return r, ok
}

// flushOrder delivers the frames that are due. The caller holds s.dmu.
func (s *Session) flushOrder(now time.Time) {
	o := s.order
	for {
		r, ok := o.ready[o.next]
		if !ok {
			if len(o.ready) == 0 {
				o.gapAt = time.Time{}
				return
			}
			if o.gapAt.IsZero() {
				o.gapAt = now
			}
			if now.Sub(o.gapAt) < rtReorderWait {
				return
			}
			s.netLoss(o.next)
			o.next++
			continue
		}
		if r.lost {
			o.take(o.next)
			s.netLoss(o.next)
			o.next++
			continue
		}
		if r.gen >= 0 {
			s.mu.Lock()
			d := int16(uint16(r.gen) - uint16(s.hello.Generation))
			s.mu.Unlock()
			if d > 0 {
				// Its Hello has not come yet (the stream is slower).
				if o.heldAt.IsZero() {
					o.heldAt = now
				}
				if now.Sub(o.heldAt) < rtHelloWait {
					return
				}
				d = -1
			}
			o.heldAt = time.Time{}
			if d < 0 {
				// An earlier generation's frame, overtaken by the
				// Hello of the next one: the new one starts with a key
				// frame anyway.
				o.take(o.next)
				s.noteDrop(o.next, false)
				o.next++
				continue
			}
		}
		o.take(o.next)
		o.next++
		o.gapAt = time.Time{}
		s.onVideo(r.hdr, r.data)
	}
}

// orderDeadline is when flushOrder has something to do without news, zero
// if never. The caller holds s.dmu.
func (s *Session) orderDeadline() time.Time {
	o := s.order
	switch {
	case !o.heldAt.IsZero():
		return o.heldAt.Add(rtHelloWait)
	case !o.gapAt.IsZero():
		return o.gapAt.Add(rtReorderWait)
	}
	return time.Time{}
}

// netLoss notes that frame seq was lost on the way: the frames up to the
// next key frame are dropped, and a key frame is asked for.
func (s *Session) netLoss(seq uint32) {
	s.noteDrop(seq, true)
	s.mu.Lock()
	s.rtStats.Lost++
	s.mu.Unlock()
	if s.rt != nil {
		select {
		case s.rt.keyNow <- struct{}{}:
		default:
		}
	}
}

// rtReceiver rebuilds one session's frames from their shards.
type rtReceiver struct {
	s      *Session
	d      *rtDemux
	id     uint32
	in     chan []byte
	poke   chan struct{} // the stream side delivered a Hello or a frame
	keyNow chan struct{} // a frame was lost: ask for a key frame

	// Owned by run's goroutine.
	partial  map[uint32]*rtPartial
	bytes    int // memory held by partial
	lastKey  time.Time
	keyAsked bool // a key frame was asked for since frames were lost
	lastAt   time.Time
	report   rtReport // since the last report
	seen     uint32   // the newest frame of which a shard came
	seenSent uint32   // seen, as last reported
	// For the automatic fallback.
	spanAt     time.Time
	spanFrames uint64
	spanLost   uint64
	fellBack   bool
}

func newRTReceiver(d *rtDemux, id uint32, in chan []byte) *rtReceiver {
	return &rtReceiver{d: d, id: id, in: in, poke: make(chan struct{}, 1), keyNow: make(chan struct{}, 1),
		partial: map[uint32]*rtPartial{}}
}

// wake makes run look at the order of frames again.
func (r *rtReceiver) wake() {
	select {
	case r.poke <- struct{}{}:
	default:
	}
}

func (r *rtReceiver) run() {
	s := r.s
	defer r.d.unregister(r.id)
	tick := time.NewTicker(rtTick)
	defer tick.Stop()
	due := time.NewTimer(time.Hour)
	defer due.Stop()
	lastReport := time.Now()
	r.spanAt = lastReport
	for {
		select {
		case <-s.done:
			return
		case p := <-r.in:
			r.onShard(p, time.Now())
		case <-r.poke:
		case <-due.C:
		case <-r.keyNow:
			r.askKey(time.Now(), false)
		case now := <-tick.C:
			r.housekeeping(now)
			if now.Sub(lastReport) >= rtReportEvery {
				lastReport = now
				r.sendReport()
			}
		}
		s.dmu.Lock()
		s.flushOrder(time.Now())
		at := s.orderDeadline()
		s.dmu.Unlock()
		s.ackGivenUp()
		if !at.IsZero() {
			due.Reset(max(time.Until(at), time.Millisecond))
		}
	}
}

// askKey asks the host for a key frame: at once after a loss (at most
// every rtKeyRetry/3), and again every rtKeyRetry (or three round trips)
// while frames are being dropped for want of one.
func (r *rtReceiver) askKey(now time.Time, retry bool) {
	wait := rtKeyRetry / 3
	if retry {
		wait = max(rtKeyRetry, 3*r.s.RTT())
	}
	if now.Sub(r.lastKey) < wait {
		return
	}
	r.lastKey, r.keyAsked = now, true
	go r.s.RequestKeyframe()
}

func (r *rtReceiver) housekeeping(now time.Time) {
	s := r.s
	s.mu.Lock()
	waiting := s.dropping && s.lossDrop
	s.mu.Unlock()
	if waiting && r.keyAsked {
		r.askKey(now, true)
	} else if !waiting {
		r.keyAsked = false
	}
	// Frames that stopped arriving are given up; complete ones are kept a
	// little longer to count their late shards, then retired.
	for seq, p := range r.partial {
		if now.Sub(p.last) < rtPartialWait {
			continue
		}
		if !p.done {
			s.dmu.Lock()
			s.offerFrame(rtReady{hdr: frameHeader{seq: seq}, lost: true}, now)
			s.dmu.Unlock()
		}
		r.retire(seq, p)
	}
	r.checkFallback(now)
}

// retire forgets a frame and counts its shards for the reports.
func (r *rtReceiver) retire(seq uint32, p *rtPartial) {
	delete(r.partial, seq)
	r.bytes -= p.mem
	r.report.Shards += uint32(p.recv)
	r.report.Expected += uint32(p.layout.total())
	r.s.mu.Lock()
	r.s.rtStats.Shards += uint64(p.recv)
	r.s.rtStats.Expected += uint64(p.layout.total())
	r.s.mu.Unlock()
}

func (r *rtReceiver) sendReport() {
	rep := r.report
	if rep.Expected == 0 && r.seen == r.seenSent {
		return
	}
	rep.Seen, r.seenSent = r.seen, r.seen
	s := r.s
	s.mu.Lock()
	rep.Lost = uint32(s.rtStats.Lost - s.rtReported.Lost)
	rep.Recovered = uint32(s.rtStats.Recovered - s.rtReported.Recovered)
	s.rtReported = s.rtStats
	can := s.hello.Transport != ""
	s.mu.Unlock()
	r.report = rtReport{}
	if can {
		go s.send(Control{Type: ctlRTReport, RT: &rep})
	}
}

// checkFallback moves a session opened with TransportAuto back to the
// stream when its datagrams do not work: frames keep being lost although
// the parity is at its highest, or none arrive at all.
func (r *rtReceiver) checkFallback(now time.Time) {
	s := r.s
	if r.fellBack || s.opts.Transport != TransportAuto {
		return
	}
	s.mu.Lock()
	realtime := s.transport == TransportRealtime
	frames, lost := s.rtStats.Frames, s.rtStats.Lost
	sends := s.hostSends
	since := s.transportAt
	s.mu.Unlock()
	if !realtime {
		r.spanAt, r.spanFrames, r.spanLost = now, frames, lost
		return
	}
	why := ""
	if last := later(r.lastAt, since); sends && now.Sub(last) > rtSilence {
		why = "no video datagrams arrive"
	}
	if now.Sub(r.spanAt) >= rtFallbackSpan {
		df, dl := frames-r.spanFrames, lost-r.spanLost
		if dl >= rtFallbackMin && float64(dl) > rtFallbackShare*float64(df+dl) {
			why = "too many video frames are lost"
		}
		r.spanAt, r.spanFrames, r.spanLost = now, frames, lost
	}
	if why == "" {
		return
	}
	r.fellBack = true
	slog.Debug("desktop: real-time video does not work on this path; back to the stream", "why", why)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.SetTransport(ctx, TransportStream)
	}()
}

// onShard takes one datagram.
func (r *rtReceiver) onShard(p []byte, now time.Time) {
	sh, err := parseShard(p)
	if err != nil || sh.id != r.id {
		return
	}
	r.lastAt = now
	s := r.s
	s.dmu.Lock()
	next := s.order.next
	s.dmu.Unlock()
	if d := sh.seq - next; d >= rtSeqAhead && d < 1<<31 {
		return // far ahead: not a frame this session can be waiting for
	}
	if d := sh.seq - r.seen; d != 0 && d < 1<<31 {
		r.seen = sh.seq
	}
	pf := r.partial[sh.seq]
	if pf != nil && !pf.done && !pf.matches(sh) {
		// The host cut the frame again (the path's MTU fell): start over.
		r.bytes -= pf.mem
		delete(r.partial, sh.seq)
		pf = nil
	}
	if pf == nil {
		if sh.seq-next >= 1<<31 {
			return // a frame already given up or delivered, forgotten since
		}
		need := sh.layout.data * sh.layout.size
		for len(r.partial) >= rtMaxPartial || (r.bytes+need > rtMaxPending && len(r.partial) > 0) {
			r.evictOldest(now)
		}
		pf = newPartial(sh, now)
		r.partial[sh.seq] = pf
		r.bytes += pf.mem
	}
	if pf.done || !pf.matches(sh) {
		if pf.matches(sh) && !pf.have[sh.index] {
			pf.have[sh.index] = true // a late shard of a frame already rebuilt
			pf.recv++
		}
		return
	}
	before := pf.mem
	payload, fixed, ok := pf.add(sh, now)
	r.bytes += pf.mem - before
	if !ok {
		return
	}
	hdr, err := parseFrameHeader(payload)
	s.dmu.Lock()
	defer s.dmu.Unlock()
	if err != nil || hdr.seq != sh.seq || hdr.key != sh.key {
		s.offerFrame(rtReady{hdr: frameHeader{seq: sh.seq}, lost: true}, now)
		return
	}
	s.mu.Lock()
	s.rtStats.Frames++
	if fixed {
		s.rtStats.Recovered++
	}
	s.mu.Unlock()
	s.offerFrame(rtReady{hdr: hdr, data: payload[frameHeaderLen:], gen: int(sh.gen)}, now)
}

// evictOldest gives up the oldest frame in reassembly to make room.
func (r *rtReceiver) evictOldest(now time.Time) {
	seqs := make([]uint32, 0, len(r.partial))
	for q := range r.partial {
		seqs = append(seqs, q)
	}
	s := r.s
	s.dmu.Lock()
	base := s.order.next
	s.dmu.Unlock()
	sort.Slice(seqs, func(i, j int) bool { return int32(seqs[i]-base) < int32(seqs[j]-base) })
	q := seqs[0]
	p := r.partial[q]
	if !p.done {
		s.dmu.Lock()
		s.offerFrame(rtReady{hdr: frameHeader{seq: q}, lost: true}, now)
		s.dmu.Unlock()
	}
	r.retire(q, p)
}

// rtPartial is a frame being rebuilt from its shards.
type rtPartial struct {
	seq    uint32
	gen    uint16
	key    bool
	layout shardLayout
	length int

	buf    []byte   // the data shards, in place
	have   []bool   // by shard index
	parity [][]byte // by parity index (group*parity + r), nil if missing
	groupN []int    // shards of each group received
	gdone  []bool
	ndone  int
	recv   int
	fixed  bool
	done   bool
	mem    int
	last   time.Time
}

func newPartial(sh rtShard, now time.Time) *rtPartial {
	l := sh.layout
	p := &rtPartial{
		seq: sh.seq, gen: sh.gen, key: sh.key, layout: l, length: sh.length,
		buf:    make([]byte, l.data*l.size),
		have:   make([]bool, l.total()),
		parity: make([][]byte, l.groups*l.parity),
		groupN: make([]int, l.groups),
		gdone:  make([]bool, l.groups),
		last:   now,
	}
	// The buffer, and the bookkeeping of every shard (a flag and a slice).
	p.mem = len(p.buf) + l.total()*25
	return p
}

func (p *rtPartial) matches(sh rtShard) bool {
	return p.layout == sh.layout && p.length == sh.length && p.gen == sh.gen && p.key == sh.key
}

// add stores a shard. When the frame is complete it returns its payload
// (the frame header and the frame), and whether parity rebuilt any of it.
func (p *rtPartial) add(sh rtShard, now time.Time) (payload []byte, fixed, ok bool) {
	l := p.layout
	i := sh.index
	if p.have[i] {
		return nil, false, false
	}
	p.have[i] = true
	p.recv++
	p.last = now
	g, _ := l.groupOf(i)
	if p.gdone[g] {
		return nil, false, false
	}
	if i < l.data {
		copy(p.buf[i*l.size:], sh.data)
	} else {
		p.parity[i-l.data] = append([]byte(nil), sh.data...)
		p.mem += l.size
	}
	p.groupN[g]++
	lo, hi := l.group(g)
	if p.groupN[g] < hi-lo {
		return nil, false, false
	}
	// The group has as many shards as data shards: rebuild what is missing.
	missing := false
	data := make([][]byte, l.data)
	for j := lo; j < hi; j++ {
		if p.have[j] {
			data[j] = p.buf[j*l.size : (j+1)*l.size]
		} else {
			missing = true
		}
	}
	if missing {
		par := make([][]byte, l.parity)
		copy(par, p.parity[g*l.parity:(g+1)*l.parity])
		if err := rebuildGroup(l, g, data, par); err != nil {
			return nil, false, false
		}
		for j := lo; j < hi; j++ {
			if !p.have[j] {
				copy(p.buf[j*l.size:], data[j])
			}
		}
		p.fixed = true
	}
	for j := g * l.parity; j < (g+1)*l.parity; j++ {
		if p.parity[j] != nil {
			p.mem -= l.size
			p.parity[j] = nil
		}
	}
	p.gdone[g] = true
	p.ndone++
	if p.ndone < l.groups {
		return nil, false, false
	}
	p.done = true
	out := p.buf[:p.length:p.length]
	p.buf = nil
	p.mem -= l.data * l.size
	return out, p.fixed, true
}
