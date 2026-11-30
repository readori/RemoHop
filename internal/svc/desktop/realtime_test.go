package desktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"math/rand/v2"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/svc/desktop/h264test"
)

func TestShardLayout(t *testing.T) {
	for _, n := range []int{frameHeaderLen, 100, 1135, 1136, 1137, 5000, 36_000, 36_400, 80_000, 1 << 20, rtMaxFrame} {
		for _, size := range []int{rtMinShard, 1000, 1136, rtShardCeiling} {
			l := layoutFor(n, size, func(k int) int { return parityFor(k, 0.03, rtTailDelta) })
			if !l.valid() || l.size > size || l.data*l.size < n || (l.data-1)*l.size >= n {
				t.Fatalf("n=%d size=%d: bad layout %+v", n, size, l)
			}
			// Every shard index maps to one group and position, and back.
			seen := map[[2]int]bool{}
			for i := range l.total() {
				g, pos := l.groupOf(i)
				lo, hi := l.group(g)
				if g < 0 || g >= l.groups || pos < 0 || pos >= hi-lo+l.parity || seen[[2]int{g, pos}] {
					t.Fatalf("n=%d size=%d: shard %d -> group %d pos %d (%+v)", n, size, i, g, pos, l)
				}
				if i < l.data && (i < lo || i >= hi || i-lo != pos) {
					t.Fatalf("n=%d: data shard %d not in its group's range [%d,%d)", n, i, lo, hi)
				}
				seen[[2]int{g, pos}] = true
			}
			order := sendOrder(l)
			if s := slices.Sorted(slices.Values(order)); len(s) != l.total() || s[0] != 0 || s[len(s)-1] != l.total()-1 {
				t.Fatalf("n=%d: send order is not a permutation: %v", n, order)
			}
		}
	}
}

func TestParityFor(t *testing.T) {
	for _, c := range []struct {
		n      int
		p      float64
		lo, hi int
	}{
		{1, 0.005, 1, 1}, {20, 0.005, 2, 2}, {32, 0.005, 4, 4},
		{20, 0.03, 4, 6}, {32, 0.0625, 8, 12}, {32, 0.5, 16, 16}, {5, 0.0625, 3, 4},
	} {
		if m := parityFor(c.n, c.p, rtTailDelta); m < c.lo || m > c.hi {
			t.Errorf("parityFor(%d, %v) = %d, want %d..%d", c.n, c.p, m, c.lo, c.hi)
		}
	}
	if d, k := parityFor(20, 0.03, rtTailDelta), parityFor(20, 0.03, rtTailKey); k < d {
		t.Errorf("key frames get less parity (%d) than deltas (%d)", k, d)
	}
}

// TestFECRebuild loses random shards of frames and checks that a frame is
// rebuilt exactly when every group kept as many shards as it has data
// shards.
func TestFECRebuild(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for trial := range 300 {
		n := frameHeaderLen + r.IntN(200_000)
		size := rtMinShard + r.IntN(rtShardCeiling-rtMinShard)
		parity := 1 + r.IntN(8)
		l := layoutFor(n, size, func(int) int { return parity })
		payload := make([]byte, n)
		for i := range payload {
			payload[i] = byte(r.Uint32())
		}
		shards, err := encodeShards(payload, l)
		if err != nil {
			t.Fatal(err)
		}
		loss := r.Float64() * 0.3
		now := time.Now()
		var p *rtPartial
		var got []byte
		recoverable := true
		perGroup := make([]int, l.groups)
		for _, i := range sendOrder(l) {
			if r.Float64() < loss {
				continue
			}
			g, _ := l.groupOf(i)
			perGroup[g]++
			sh := rtShard{seq: 7, index: i, layout: l, length: n, data: shards[i]}
			if p == nil {
				p = newPartial(sh, now)
			}
			if out, _, ok := p.add(sh, now); ok {
				got = out
			}
		}
		for g := range l.groups {
			lo, hi := l.group(g)
			if perGroup[g] < hi-lo {
				recoverable = false
			}
		}
		switch {
		case recoverable && !bytes.Equal(got, payload):
			t.Fatalf("trial %d (%+v, loss %.2f): frame not rebuilt", trial, l, loss)
		case !recoverable && got != nil:
			t.Fatalf("trial %d: frame complete although a group lost too much", trial)
		}
	}
}

func TestParseShardBounds(t *testing.T) {
	l := shardLayout{size: 1000, data: 10, groups: 1, parity: 3}
	good := rtShard{id: 9, seq: 5, gen: 2, key: true, index: 12, layout: l, length: 9500}
	mk := func(s rtShard, size int) []byte {
		b := make([]byte, rtHeaderLen+size)
		s.put(b)
		return b
	}
	if s, err := parseShard(mk(good, 1000)); err != nil || s.layout != l || s.index != 12 || !s.key || s.gen != 2 || s.length != 9500 {
		t.Fatalf("good shard: %+v %v", s, err)
	}
	bad := map[string]func(*rtShard) int{
		"index past the end": func(s *rtShard) int { s.index = 13; return 1000 },
		"no data shards":     func(s *rtShard) int { s.layout.data = 0; return 1000 },
		"more groups":        func(s *rtShard) int { s.layout.groups = 11; return 1000 },
		"group too large":    func(s *rtShard) int { s.layout.data, s.length = 40, 39_500; return 1000 },
		"too much parity":    func(s *rtShard) int { s.layout.parity = rtMaxParity + 1; return 1000 },
		"length too short":   func(s *rtShard) int { s.length = 9000; return 1000 },
		"length too long":    func(s *rtShard) int { s.length = 10_001; return 1000 },
		"frame too large":    func(s *rtShard) int { s.layout.data, s.layout.groups, s.length = 4000, 125, 3_999_500; return 1100 },
		"shard too large":    func(s *rtShard) int { return rtMaxShard + 1 },
		"no header":          func(s *rtShard) int { s.length = 10; return 0 },
		"tiny shards":        func(s *rtShard) int { s.length, s.index = 95, 0; return 10 },
		"more parity":        func(s *rtShard) int { s.layout.parity = 11; return 1000 },
	}
	for name, f := range bad {
		s := good
		size := f(&s)
		if s.length == 9500 && size != 1000 {
			s.length = 9 * size
		}
		if _, err := parseShard(mk(s, size)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := parseShard([]byte{2, 0, 0, 0, 9}); err == nil {
		t.Error("unknown kind accepted")
	}
}

// TestReceiverBounds feeds a receiver shards of many frames that never
// complete, the largest a host could claim, and checks that what it holds
// stays bounded.
func TestReceiverBounds(t *testing.T) {
	s := &Session{events: make(chan Event, eventQueue), done: make(chan struct{}), order: newRTOrder(), opts: Options{ManualAck: true}}
	s.hello.Generation = 1
	r := newRTReceiver(nil, 1, nil)
	r.s, s.rt = s, r
	now := time.Now()
	l := layoutFor(rtMaxFrame, 1400, func(int) int { return rtMaxParity })
	for seq := uint32(1); seq < 400; seq++ {
		sh := rtShard{id: 1, seq: seq, gen: 1, layout: l, length: rtMaxFrame, index: l.total() - 1}
		b := make([]byte, rtHeaderLen+l.size)
		sh.put(b)
		r.onShard(b, now)
		if r.bytes > rtMaxPending+l.data*l.size || len(r.partial) > rtMaxPartial {
			t.Fatalf("after %d frames: %d bytes in %d frames", seq, r.bytes, len(r.partial))
		}
	}
	// Far ahead of what is due: not taken at all.
	sh := rtShard{id: 1, seq: 1 << 30, gen: 1, layout: l, length: rtMaxFrame}
	b := make([]byte, rtHeaderLen+l.size)
	sh.put(b)
	r.onShard(b, now)
	if r.partial[1<<30] != nil {
		t.Fatal("a frame far ahead was taken")
	}
	s.dmu.Lock()
	if len(s.order.ready) > rtMaxReady {
		t.Errorf("%d frames waiting in order", len(s.order.ready))
	}
	s.dmu.Unlock()
}

// TestOrderWaitsForHello checks that a frame that overtook its Hello waits
// for it, and that frames are delivered in sequence with a lost one
// skipped up to the next key frame.
func TestOrderWaitsForHello(t *testing.T) {
	s := &Session{events: make(chan Event, eventQueue), done: make(chan struct{}), order: newRTOrder(), opts: Options{ManualAck: true}}
	s.rt = newRTReceiver(nil, 1, nil)
	s.rt.s = s
	s.hello.Generation = 1
	now := time.Now()
	frame := func(seq uint32, key bool, gen int) rtReady {
		return rtReady{hdr: frameHeader{seq: seq, key: key}, data: []byte{byte(seq)}, gen: gen}
	}
	s.dmu.Lock()
	s.offerFrame(frame(1, true, 1), now)
	s.offerFrame(frame(3, false, 1), now) // 2 is missing
	s.dmu.Unlock()
	if got := drainSeqs(s); !slices.Equal(got, []uint32{1}) {
		t.Fatalf("delivered %v before the gap was given up", got)
	}
	s.dmu.Lock()
	s.flushOrder(now.Add(rtReorderWait))
	// 3 is dropped (it follows a lost frame); 4, a key frame of the next
	// generation, waits for its Hello.
	s.offerFrame(frame(4, true, 2), now.Add(rtReorderWait))
	s.dmu.Unlock()
	if got := drainSeqs(s); len(got) != 0 {
		t.Fatalf("delivered %v: after a lost frame, or before the Hello", got)
	}
	s.dmu.Lock()
	s.mu.Lock()
	s.hello.Generation = 2
	s.mu.Unlock()
	s.flushOrder(now.Add(rtReorderWait))
	s.dmu.Unlock()
	if got := drainSeqs(s); !slices.Equal(got, []uint32{4}) {
		t.Fatalf("after the Hello: delivered %v, want [4]", got)
	}
	if st := s.Realtime(); st.Lost != 1 {
		t.Errorf("lost %d frames, want 1", st.Lost)
	}
	select {
	case <-s.rt.keyNow:
	default:
		t.Error("no key frame asked for after the loss")
	}
}

func drainSeqs(s *Session) []uint32 {
	var out []uint32
	for {
		select {
		case ev := <-s.events:
			if ev.Frame != nil {
				out = append(out, ev.Frame.Seq)
			}
		default:
			return out
		}
	}
}

// synthSource is a ScreenSource that encodes nothing: it pushes H.264
// access units of a set size at a set rate, a key frame first and
// whenever one is asked for, each carrying its number so that the client
// can check what arrives.
type synthSource struct {
	sc               *Screen
	fps              int
	keyBytes, dBytes int
	keyEvery         time.Duration
	// follow sizes the frames from the bitrate the host asks for, as an
	// encoder would: a key frame eight times a delta frame.
	follow  bool
	bitrate atomic.Int64

	mu      sync.Mutex
	stop    chan struct{}
	keyWant atomic.Bool
	keys    atomic.Int64
}

func (src *synthSource) StartScreen(maxSize, fps int, bitrate int64) error {
	src.mu.Lock()
	defer src.mu.Unlock()
	if src.stop != nil {
		return nil
	}
	src.bitrate.Store(bitrate)
	src.stop = make(chan struct{})
	stop := src.stop
	src.keyWant.Store(true)
	go func() {
		t := time.NewTicker(time.Second / time.Duration(src.fps))
		defer t.Stop()
		n, lastKey := 0, time.Now()
		for {
			select {
			case <-stop:
				return
			case now := <-t.C:
				n++
				kb, db := src.keyBytes, src.dBytes
				if src.follow {
					db = int(src.bitrate.Load() / 8 / int64(src.fps) * 9 / 10)
					kb = 8 * db
				}
				if src.keyWant.Swap(false) || (src.keyEvery > 0 && now.Sub(lastKey) >= src.keyEvery) {
					lastKey = now
					src.keys.Add(1)
					src.sc.PushFrame(h264test.AnnexB(h264test.SPS(1280, 720), h264test.PPS(), synthNAL(0x65, n, kb)), now.UnixMicro())
				} else {
					src.sc.PushFrame(h264test.AnnexB(synthNAL(0x41, n, db)), now.UnixMicro())
				}
			}
		}
	}()
	return nil
}

func (src *synthSource) StopScreen() {
	src.mu.Lock()
	defer src.mu.Unlock()
	if src.stop != nil {
		close(src.stop)
		src.stop = nil
	}
}

func (src *synthSource) RequestKeyframe()   { src.keyWant.Store(true) }
func (src *synthSource) SetBitrate(b int64) { src.bitrate.Store(b) }

// synthNAL is a slice NAL unit of about size bytes whose payload is
// derived from n (and free of start codes).
func synthNAL(hdr byte, n, size int) []byte {
	out := make([]byte, max(size, 8))
	out[0], out[1] = hdr, 0x88
	for i, v := 2, n; i < 6; i, v = i+1, v/200 {
		out[i] = byte(0x10 + v%200)
	}
	r := uint32(n)*2654435761 + 1
	for i := 6; i < len(out); i++ {
		r = r*1664525 + 1013904223
		out[i] = byte(0x10 + (r>>24)%0xd0)
	}
	return out
}

// checkSynth reports whether f is a whole frame of a synthSource.
func checkSynth(f *Frame) bool {
	if len(f.Data) < 4+8 {
		return false
	}
	nal := f.Data[4:]
	if int(binary.BigEndian.Uint32(f.Data)) != len(nal) {
		return false
	}
	n := 0
	for i := 5; i >= 2; i-- {
		n = n*200 + int(nal[i]) - 0x10
	}
	return bytes.Equal(nal, synthNAL(nal[0], n, len(nal)))
}

// synthPair serves a synthetic screen to a client over a session with the
// given loss and one-way latency.
func synthPair(t testing.TB, src *synthSource, o peertest.Options) *peer.Conn {
	t.Helper()
	sc := NewScreen(ScreenConfig{Source: src, Encoder: "synthetic", MaxFPS: 120})
	src.sc = sc
	sc.SetScreenInfo(1280, 720, 0)
	t.Cleanup(sc.Close)
	reg := peer.NewRegistry()
	reg.Handle(ServiceName, sc.Serve)
	client, _ := peertest.PairOpts(t, reg, o)
	return client
}

// TestRealtimeLossy runs a session over a link that loses 3 % of its
// packets: the video goes as datagrams, parity rebuilds frames, and every
// frame delivered is intact and in order.
func TestRealtimeLossy(t *testing.T) {
	src := &synthSource{fps: 60, keyBytes: 40_000, dBytes: 6000}
	conn := synthPair(t, src, peertest.Options{Loss: 0.03, Latency: 5 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sess, err := Open(ctx, conn, Options{FPS: 60})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if tr := sess.Hello().Transport; tr != TransportRealtime {
		t.Fatalf("transport %q, want realtime", tr)
	}
	var frames, bad int
	var last uint32
	var stats *HostStats
	end := time.Now().Add(4 * time.Second)
	for time.Now().Before(end) {
		ev, err := sess.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ev.Stats != nil {
			stats = ev.Stats
		}
		if f := ev.Frame; f != nil {
			frames++
			if !checkSynth(f) {
				bad++
			}
			if f.Seq <= last {
				t.Fatalf("frame %d after %d", f.Seq, last)
			}
			last = f.Seq
		}
	}
	rt := sess.Realtime()
	t.Logf("%d frames, %+v, host %+v", frames, rt, stats)
	if bad > 0 {
		t.Fatalf("%d of %d frames corrupt", bad, frames)
	}
	if frames < 150 || rt.Recovered == 0 || rt.Expected == 0 || rt.LossPct() < 1 || rt.Transport != TransportRealtime {
		t.Errorf("frames %d, realtime %+v (loss %.1f%%)", frames, rt, rt.LossPct())
	}
	if stats == nil || stats.Transport != TransportRealtime || stats.FECPct < 9 || stats.LossPct <= 0 {
		t.Errorf("host stats %+v", stats)
	}
}

// oldHostStream makes a new host look like one that predates real-time
// mode: the request loses its real-time fields, and Hello and stats lose
// Transport.
type oldHostStream struct{ peer.Stream }

func (s oldHostStream) Write(b []byte) (int, error) {
	if len(b) > 5 && (b[4] == frameHello || b[4] == frameStats) {
		var m map[string]any
		if json.Unmarshal(b[5:], &m) == nil {
			delete(m, "transport")
			delete(m, "loss_pct")
			delete(m, "fec_pct")
			body, _ := json.Marshal(m)
			msg := make([]byte, 5+len(body))
			putFrameHead(msg, b[4], len(body))
			copy(msg[5:], body)
			if _, err := s.Stream.Write(msg); err != nil {
				return 0, err
			}
			return len(b), nil
		}
	}
	return s.Stream.Write(b)
}

func TestRealtimeCompat(t *testing.T) {
	t.Run("new client, old host", func(t *testing.T) {
		src := &synthSource{fps: 60, keyBytes: 20_000, dBytes: 3000}
		sc := NewScreen(ScreenConfig{Source: src, Encoder: "synthetic"})
		src.sc = sc
		sc.SetScreenInfo(1280, 720, 0)
		t.Cleanup(sc.Close)
		reg := peer.NewRegistry()
		reg.Handle(ServiceName, func(ctx context.Context, c *peer.Conn, s peer.Stream, raw json.RawMessage) error {
			var m map[string]any
			json.Unmarshal(raw, &m)
			if m["rt_id"] == nil || m["transport"] != TransportAuto {
				t.Errorf("the client did not offer real-time mode: %s", raw)
			}
			delete(m, "rt_id")
			delete(m, "transport")
			raw, _ = json.Marshal(m)
			return sc.Serve(ctx, c, oldHostStream{s}, raw)
		})
		conn, _ := peertest.PairOpts(t, reg, peertest.Options{})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		sess, err := Open(ctx, conn, Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		if tr := sess.Hello().Transport; tr != "" {
			t.Fatalf("transport %q from an old host", tr)
		}
		want := uint32(0)
		for want < 60 {
			ev, err := sess.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if f := ev.Frame; f != nil {
				if want++; f.Seq != want || !checkSynth(f) {
					t.Fatalf("frame %d (intact %v), want %d", f.Seq, checkSynth(f), want)
				}
			}
		}
		if err := sess.SetTransport(ctx, TransportRealtime); err != ErrNoTransport {
			t.Errorf("SetTransport to an old host: %v", err)
		}
		if rt := sess.Realtime(); rt.Frames != 0 || rt.Transport != "" {
			t.Errorf("realtime stats from an old host: %+v", rt)
		}
	})

	t.Run("old client, new host", func(t *testing.T) {
		src := &synthSource{fps: 60, keyBytes: 20_000, dBytes: 3000}
		conn := synthPair(t, src, peertest.Options{})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		// What a client that predates real-time mode sends.
		s, err := conn.Open(ctx, ServiceName, map[string]any{"fps": 60, "decode": []string{"h264"}})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		var videos int
		for videos < 30 {
			s.SetReadDeadline(time.Now().Add(10 * time.Second))
			typ, payload, err := wireRead(s)
			if err != nil {
				t.Fatal(err)
			}
			switch typ {
			case frameHello:
				var h Hello
				json.Unmarshal(payload, &h)
				if h.Transport != TransportStream {
					t.Errorf("hello to an old client: transport %q", h.Transport)
				}
			case frameVideo:
				videos++
			}
		}
	})

	t.Run("switch both ways", func(t *testing.T) {
		src := &synthSource{fps: 60, keyBytes: 20_000, dBytes: 3000}
		conn := synthPair(t, src, peertest.Options{})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		sess, err := Open(ctx, conn, Options{Transport: TransportStream})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		if tr := sess.Hello().Transport; tr != TransportStream {
			t.Fatalf("transport %q, want stream", tr)
		}
		want := uint32(0)
		read := func(n int) {
			t.Helper()
			for range n {
				for {
					ev, err := sess.Next(ctx)
					if err != nil {
						t.Fatal(err)
					}
					if f := ev.Frame; f != nil {
						if want++; f.Seq != want || !checkSynth(f) {
							t.Fatalf("frame %d (intact %v), want %d", f.Seq, checkSynth(f), want)
						}
						break
					}
				}
			}
		}
		read(30)
		if err := sess.SetTransport(ctx, TransportRealtime); err != nil {
			t.Fatal(err)
		}
		read(60)
		if rt := sess.Realtime(); rt.Frames < 30 || rt.Transport != TransportRealtime {
			t.Fatalf("after switching to realtime: %+v", rt)
		}
		if err := sess.SetTransport(ctx, TransportStream); err != nil {
			t.Fatal(err)
		}
		before := sess.Realtime().Frames
		read(60)
		if rt := sess.Realtime(); rt.Transport != TransportStream || rt.Frames > before+10 || rt.Lost != 0 {
			t.Fatalf("after switching back: %+v (had %d)", rt, before)
		}
	})
}

func wireRead(s peer.Stream) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := readFull(s, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:4])
	b := make([]byte, n)
	_, err := readFull(s, b)
	return hdr[4], b, err
}

func readFull(s peer.Stream, b []byte) (int, error) {
	n := 0
	for n < len(b) {
		m, err := s.Read(b[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// TestRealtimeFallback: when no datagram arrives although the host says
// it sends, a session in auto mode goes back to the stream by itself.
func TestRealtimeFallback(t *testing.T) {
	src := &synthSource{fps: 30, keyBytes: 20_000, dBytes: 3000}
	conn := synthPair(t, src, peertest.Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sess, err := Open(ctx, conn, Options{FPS: 30})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if tr := sess.Hello().Transport; tr != TransportRealtime {
		t.Fatalf("transport %q", tr)
	}
	// Datagrams for this session no longer reach it.
	sess.rt.d.unregister(sess.rt.id)
	deadline := time.Now().Add(15 * time.Second)
	var after int
	for after < 30 {
		if time.Now().After(deadline) {
			t.Fatalf("no fallback: %+v", sess.Realtime())
		}
		ev, err := sess.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ev.Frame != nil && sess.Realtime().Transport == TransportStream {
			after++
		}
	}
}

func TestOptionsTransport(t *testing.T) {
	for _, tr := range []string{"", TransportAuto, TransportRealtime, TransportStream} {
		o := Options{Transport: tr}
		if err := o.normalize(); err != nil {
			t.Errorf("%q: %v", tr, err)
		}
	}
	o := Options{Transport: "udp"}
	if err := o.normalize(); err == nil {
		t.Error("unknown transport accepted")
	}
	h := Hello{Width: 10, Height: 10, Codec: "av01.0.04M.08", Transport: "carrier pigeon"}
	if err := validateHello(&h); err != nil || h.Transport != "" {
		t.Errorf("hello transport %q, %v", h.Transport, err)
	}
}

// transportRun is what one measured session delivered.
type transportRun struct {
	fps                  float64
	p50, p95, maxGap     float64 // frame intervals, ms
	stallMS              float64 // time in gaps over stallGap, per 10 s
	lat50, lat95         float64 // capture to delivered, ms
	lossPct, fecPct      float64
	lost, recovered, key int
	mbps                 float64 // video received
}

// stallGap is the frame interval counted as a stall: three frame periods
// at 60 fps, a visible hitch.
const stallGap = 50 * time.Millisecond

// measureTransport runs a 60 fps synthetic session over a link with the
// given loss and round trip, and measures what reaches the application.
// The frames follow the bitrate the host sets, as an encoder's would.
func measureTransport(t *testing.T, transport string, loss float64, rtt, warmup, d time.Duration) transportRun {
	src := &synthSource{fps: 60, follow: true}
	conn := synthPair(t, src, peertest.Options{Loss: loss, Latency: rtt / 2})
	ctx, cancel := context.WithTimeout(context.Background(), warmup+d+30*time.Second)
	defer cancel()
	sess, err := Open(ctx, conn, Options{FPS: 60, Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	start := time.Now().Add(warmup)
	end := start.Add(d)
	var at []time.Time
	var lat []float64
	var stats HostStats
	var startRT RealtimeStats
	var run transportRun
	keys0 := int64(-1)
	for {
		ev, err := sess.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if now.After(end) {
			break
		}
		if now.Before(start) {
			startRT = sess.Realtime()
			continue
		}
		if keys0 < 0 {
			keys0 = src.keys.Load()
		}
		switch {
		case ev.Stats != nil:
			stats = *ev.Stats
		case ev.Frame != nil:
			f := ev.Frame
			if !checkSynth(f) {
				t.Fatalf("frame %d corrupt", f.Seq)
			}
			at = append(at, f.Received)
			run.mbps += float64(len(f.Data)) * 8 / 1e6
			lat = append(lat, float64(f.Received.Sub(sess.HostToLocal(f.Capture)).Microseconds())/1000)
		}
	}
	rt := sess.Realtime()
	run.mbps /= d.Seconds()
	run.fps = float64(len(at)) / d.Seconds()
	var gaps []float64
	prev := start
	for _, a := range append(at, end) {
		g := a.Sub(prev)
		gaps = append(gaps, float64(g.Microseconds())/1000)
		if g > stallGap {
			run.stallMS += float64(g.Microseconds()) / 1000
		}
		prev = a
	}
	run.stallMS *= 10 / d.Seconds()
	gs, ls := summarize(gaps), summarize(lat)
	run.p50, run.p95, run.maxGap = gs.P50, gs.P95, gs.Max
	run.lat50, run.lat95 = ls.P50, ls.P95
	run.lossPct, run.fecPct = stats.LossPct, stats.FECPct
	run.lost, run.recovered = int(rt.Lost-startRT.Lost), int(rt.Recovered-startRT.Recovered)
	run.key = int(src.keys.Load() - keys0)
	return run
}

// TestRealtimeReport compares the stream and real-time mode over lossy
// links, for the numbers in docs/en/remote-desktop.md:
//
//	REMOHOP_REALTIME_REPORT=1 go test ./internal/svc/desktop -run TestRealtimeReport -v
//
// REMOHOP_REALTIME_REPORT=20s measures each case for 20 s (default 10 s).
func TestRealtimeReport(t *testing.T) {
	v := os.Getenv("REMOHOP_REALTIME_REPORT")
	if v == "" {
		t.Skip("set REMOHOP_REALTIME_REPORT=1 to measure")
	}
	d := 10 * time.Second
	if x, err := time.ParseDuration(v); err == nil {
		d = x
	}
	t.Logf("%-8s %5s %5s | %5s %5s %6s %6s %6s %8s | %6s %6s | %5s %5s %5s %5s %4s",
		"mode", "rtt", "loss", "fps", "Mbps", "p50", "p95", "max", "stall/10s", "lat50", "lat95", "loss%", "fec%", "lost", "fixed", "keys")
	for _, rtt := range []time.Duration{20 * time.Millisecond, 40 * time.Millisecond} {
		for _, loss := range []float64{0, 0.01, 0.03, 0.05} {
			for _, tr := range []string{TransportStream, TransportRealtime} {
				r := measureTransport(t, tr, loss, rtt, 3*time.Second, d)
				t.Logf("%-8s %5v %4.0f%% | %5.1f %5.2f %6.1f %6.1f %6.0f %8.0f | %6.1f %6.1f | %5.1f %5.0f %5d %5d %4d",
					tr, rtt, loss*100, r.fps, r.mbps, r.p50, r.p95, r.maxGap, r.stallMS, r.lat50, r.lat95, r.lossPct, r.fecPct, r.lost, r.recovered, r.key)
			}
		}
	}
}

// TestRealtimeOutage: every datagram is lost for a second (the client is
// still there, the stream works). The host stops when its window is full
// of frames nobody acknowledges, takes them as lost, and the video comes
// back from a key frame.
func TestRealtimeOutage(t *testing.T) {
	src := &synthSource{fps: 30, keyBytes: 20_000, dBytes: 3000}
	conn := synthPair(t, src, peertest.Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sess, err := Open(ctx, conn, Options{FPS: 30, Transport: TransportRealtime})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	frames := func(n int) (last *Frame) {
		t.Helper()
		for n > 0 {
			ev, err := sess.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if ev.Frame != nil {
				n--
				last = ev.Frame
				if !checkSynth(ev.Frame) {
					t.Fatalf("frame %d corrupt", ev.Frame.Seq)
				}
			}
		}
		return last
	}
	before := frames(20)
	d, id, in := sess.rt.d, sess.rt.id, sess.rt.in
	d.unregister(id)
	time.Sleep(time.Second)
	d.mu.Lock()
	d.subs[id] = in
	d.mu.Unlock()
	start := time.Now()
	after := frames(1)
	took := time.Since(start)
	if !after.Key || after.Seq <= before.Seq {
		t.Fatalf("resumed with frame %d (key %v) after %d", after.Seq, after.Key, before.Seq)
	}
	frames(30)
	t.Logf("resumed %v after the link came back; %+v", took.Round(time.Millisecond), sess.Realtime())
	if tr := sess.Realtime().Transport; tr != TransportRealtime {
		t.Errorf("transport %q after the outage", tr)
	}
}

// TestRealtimeLostWindow: a burst of loss takes most of a window of frames,
// and the frames after it arrive. The client cannot decode those and asks
// for a key frame, but it consumes nothing any more, so its acks stop
// while the host's window is full: the host sent nothing, the key frame
// included, until its measure of the path ran out ten seconds later (the
// client has seen the newest frame, so rtStalled does not take the window
// as lost). Now the client acknowledges what it gives up, and the host
// takes the client's report of lost frames as that; either is enough, so
// each is also run against an end that predates it.
func TestRealtimeLostWindow(t *testing.T) {
	for _, c := range []struct {
		name         string
		client, host bool
		limit        time.Duration
	}{
		{"both", true, true, time.Second},
		{"a client that predates it", false, true, 2 * time.Second},
		{"a host that predates it", true, false, time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			clientAcksGivenUp, hostTakesGivenUp = c.client, c.host
			defer func() { clientAcksGivenUp, hostTakesGivenUp = true, true }()
			gap, st := lostWindow(t)
			t.Logf("the picture stood still for %v; %+v", gap.Round(time.Millisecond), st)
			if gap > c.limit {
				t.Errorf("the picture stood still for %v after a burst of loss, want at most %v", gap.Round(time.Millisecond), c.limit)
			}
		})
	}
}

// lostWindow runs a 60 fps session, loses sixteen frames in a row (most of
// the window: 300 ms on a short path) and returns how long the client went
// without a frame.
func lostWindow(t *testing.T) (time.Duration, RealtimeStats) {
	src := &synthSource{fps: 60, keyBytes: 20_000, dBytes: 3000}
	conn := synthPair(t, src, peertest.Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	sess, err := Open(ctx, conn, Options{FPS: 60, Transport: TransportRealtime})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	next := func() *Frame {
		t.Helper()
		for {
			ev, err := sess.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if ev.Frame != nil {
				if !checkSynth(ev.Frame) {
					t.Fatalf("frame %d corrupt", ev.Frame.Seq)
				}
				return ev.Frame
			}
		}
	}
	var last *Frame
	for range 40 {
		last = next()
	}
	// The shards of frames first..first+15 are lost on the way.
	first := last.Seq + 3
	d, id, in := sess.rt.d, sess.rt.id, sess.rt.in
	filter := make(chan []byte, rtQueue)
	go func() {
		for {
			select {
			case p := <-filter:
				if len(p) >= 9 && binary.BigEndian.Uint32(p[5:9])-first < 16 {
					continue
				}
				in <- p
			case <-sess.Done():
				return
			}
		}
	}()
	d.mu.Lock()
	d.subs[id] = filter
	d.mu.Unlock()
	for last.Seq < first-1 {
		last = next()
	}
	if last.Seq != first-1 {
		t.Fatalf("frame %d came through, of %d to %d that were lost", last.Seq, first, first+15)
	}
	f := next()
	gap := f.Received.Sub(last.Received)
	if !f.Key {
		t.Fatalf("resumed with frame %d, not a key frame", f.Seq)
	}
	for range 60 {
		next()
	}
	return gap, sess.Realtime()
}
