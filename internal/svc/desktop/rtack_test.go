package desktop

import (
	"slices"
	"testing"
	"time"
)

// TestSessionAcksWhatItDrops: frames the session drops never reach the
// application, so once nothing waits for the application the session
// acknowledges them itself; and what the host makes of a client's report
// of lost frames and of a new generation's Hello.
func TestSessionAcksWhatItDrops(t *testing.T) {
	s := &Session{events: make(chan Event, eventQueue), done: make(chan struct{}), order: newRTOrder(), opts: Options{ManualAck: true}}
	s.rt = newRTReceiver(nil, 1, nil)
	s.rt.s = s
	s.hello.Generation = 2
	now := time.Now()
	frame := func(seq uint32, key bool, gen int) rtReady {
		return rtReady{hdr: frameHeader{seq: seq, key: key}, data: []byte{byte(seq)}, gen: gen}
	}
	offer := func(r rtReady, at time.Time) {
		s.dmu.Lock()
		s.offerFrame(r, at)
		s.dmu.Unlock()
	}
	if _, ok := s.givenUp(); ok {
		t.Fatal("something to acknowledge before any frame came")
	}
	// A frame of the generation before, overtaken by the Hello of this one.
	offer(frame(1, false, 1), now)
	if seq, ok := s.givenUp(); !ok || seq != 1 {
		t.Fatalf("after a frame of the generation before: %d, %v; want 1 acknowledged", seq, ok)
	}
	if _, ok := s.givenUp(); ok {
		t.Fatal("acknowledged twice")
	}
	// A frame for the application, a lost one and two that cannot be
	// decoded without it: the application's ack of the first would cover
	// the others, so the session waits while that frame is queued.
	offer(frame(2, true, 2), now)
	offer(frame(4, false, 2), now)
	offer(frame(5, false, 2), now.Add(rtReorderWait))
	if _, ok := s.givenUp(); ok {
		t.Fatal("acknowledged while a frame waits for the application")
	}
	if got := drainSeqs(s); !slices.Equal(got, []uint32{2}) {
		t.Fatalf("delivered %v, want [2]", got)
	}
	if seq, ok := s.givenUp(); !ok || seq != 5 {
		t.Fatalf("after a lost frame and those dropped behind it: %d, %v; want 5 acknowledged", seq, ok)
	}

	// The host: a report of lost frames gives up everything the client
	// had seen by then.
	var r rtHost
	if _, ok := r.rtGivenUp(10, 30); ok {
		t.Error("frames given up without a report")
	}
	r.lastRT = 30
	report := func(seen, lost uint32) {
		t.Helper()
		c := Control{Type: ctlRTReport, RT: &rtReport{Shards: 1, Expected: 1, Seen: seen, Lost: lost}}
		if handled, err := r.rtControl(c, &Options{}); !handled || err != nil {
			t.Fatalf("report: %v, %v", handled, err)
		}
	}
	report(25, 0)
	if _, ok := r.rtGivenUp(10, 30); ok {
		t.Error("frames given up by a report of no loss")
	}
	report(28, 2)
	if seq, ok := r.rtGivenUp(10, 30); !ok || seq != 28 {
		t.Errorf("after a report of loss with frame 28 seen: %d, %v", seq, ok)
	}
	if _, ok := r.rtGivenUp(10, 30); ok {
		t.Error("the same report taken twice")
	}
	report(28, 1)
	if _, ok := r.rtGivenUp(29, 30); ok {
		t.Error("a report of frames already acknowledged moved the acks")
	}
	// A Hello supersedes what is unacknowledged, with datagrams only.
	if r.rtSuperseded(10, 30) {
		t.Error("frames on the stream superseded by a Hello")
	}
	r.rt = &rtSender{}
	if !r.rtSuperseded(10, 30) || r.rtSuperseded(30, 30) {
		t.Error("with datagrams, a Hello supersedes the unacknowledged frames, and only those")
	}
}
