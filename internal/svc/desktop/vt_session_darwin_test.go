package desktop

import (
	"os"
	"sync"
	"testing"
	"time"
)

// The unit tests choose among fake ffmpeg listings: VideoToolbox in the
// host is left out of that choice unless a test of the real desktop asks
// for it (or REMOHOP_MAC_ENCODER=vt does).
func init() {
	vtByDefault = os.Getenv("REMOHOP_DESKTOP_E2E") == "1" || os.Getenv("REMOHOP_MAC_MEASURE") == "1"
}

// TestVTRun drives a VT encoder the way a session does, through its forcer
// and a hub subscription of its own: every frame at first, a frame rate
// held down in place, a key frame and a region on request (the timestamps'
// parity flips with each), and a stop that closes out.
func TestVTRun(t *testing.T) {
	if err := vtTestEncode(false, false); err != nil {
		if os.Getenv("REMOHOP_TEST_VT") == "1" {
			t.Fatal(err)
		}
		t.Skipf("no VideoToolbox hardware encoder here: %v", err)
	}
	const w, h, fps = 1280, 720, 60
	pool := &sync.Pool{}
	sub := &hubSub{latest: make(chan hubItem, 1), done: make(chan struct{})}
	released := make(chan struct{})
	kf := newVTKeyForcer()
	kf.withRate = true
	kf.start()
	defer kf.close()
	cfg := vtConfig{srcW: w, srcH: h, w: 640, h: 360, fps: fps, bitrate: 2_000_000, burstBytes: 2_000_000 / 8, burstSecs: 1, gop: 600}
	run := startVTRun(cfg, sub, func() { close(released) }, kf, 7, Region{}, 0)

	var mu sync.Mutex
	var frames []encFrame
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for f := range run.out {
			mu.Lock()
			frames = append(frames, f)
			mu.Unlock()
		}
	}()
	count := func() (n int) {
		mu.Lock()
		defer mu.Unlock()
		for _, f := range frames {
			if !f.config {
				n++
			}
		}
		return n
	}
	start := time.Now()
	sent := 0
	feed := func(d time.Duration) {
		end := time.Now().Add(d)
		for time.Now().Before(end) {
			f := &hubFrame{data: testNV12(w, h, sent), pool: pool}
			f.refs.Store(1)
			at := start.Add(time.Duration(sent) * time.Second / fps)
			select {
			case sub.latest <- hubItem{f: f, at: at.UnixMilli()}:
			case <-time.After(time.Second):
				t.Fatal("the feeder takes no frames")
			}
			sent++
			time.Sleep(time.Until(start.Add(time.Duration(sent) * time.Second / fps)))
		}
		time.Sleep(100 * time.Millisecond)
	}

	feed(time.Second)
	all := count()
	if all < fps*8/10 {
		t.Fatalf("%d frames coded in a second at %d fps", all, fps)
	}
	if run.fed.Load() < int64(all) {
		t.Fatalf("fed %d, coded %d", run.fed.Load(), all)
	}

	n := kf.setRate(15)
	feed(2 * time.Second)
	held := count() - all
	if held < 24 || held > 36 {
		t.Fatalf("%d frames in 2 s at 15 fps held in place", held)
	}
	if kf.rateDone.Load() != n {
		t.Fatalf("rate request %d not marked done (%d)", n, kf.rateDone.Load())
	}
	kf.setRate(0)

	// A key frame on request: the next frame, with the other parity.
	time.Sleep(keyForceGap)
	before := count()
	seq := kf.request()
	feed(300 * time.Millisecond)
	if _, ok := kf.applied(seq); !ok {
		t.Fatal("the key frame request was not applied")
	}
	mu.Lock()
	var coded []encFrame
	for _, f := range frames {
		if !f.config {
			coded = append(coded, f)
		}
	}
	mu.Unlock()
	k := coded[before]
	prev := coded[before-1]
	if key, err := avcIsIDR(k.data, 4); err != nil || !key {
		t.Fatalf("frame after the request is not a key frame (%v)", err)
	}
	if (k.ptsUS/1000)%2 == (prev.ptsUS/1000)%2 {
		t.Fatal("the forced key frame's timestamp kept the parity")
	}
	for i, f := range coded[1:before] {
		if key, _ := avcIsIDR(f.data, 4); key {
			t.Fatalf("frame %d is a key frame nobody asked for", i+1)
		}
		if f.ptsUS <= coded[i].ptsUS {
			t.Fatalf("timestamps go back: %d after %d", f.ptsUS, coded[i].ptsUS)
		}
		if f.gen != 7 {
			t.Fatalf("frame of generation %d", f.gen)
		}
	}

	// A region, with its key frame.
	time.Sleep(keyForceGap)
	r := Region{X: 320, Y: 180, W: 640, H: 360}
	kf.requestRegion(r)
	feed(300 * time.Millisecond)
	a := kf.roiDone.Load()
	if a == nil || a.r != r {
		t.Fatalf("region not applied: %+v", a)
	}

	run.Kill()
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		t.Fatal("out was not closed after Kill")
	}
	run.Wait()
	select {
	case <-released:
	default:
		t.Fatal("the hub subscription was not released")
	}
	if err := run.err(); err != nil {
		t.Fatalf("a stopped run reports %v", err)
	}
}

// TestVTRunFails: a VT session that cannot be made is a run that ends at
// once, having delivered nothing, with the reason.
func TestVTRunFails(t *testing.T) {
	sub := &hubSub{latest: make(chan hubItem, 1), done: make(chan struct{})}
	released := false
	run := startVTRun(vtConfig{srcW: 0, srcH: 0, w: 0, h: 0, fps: 30}, sub, func() { released = true }, nil, 1, Region{}, 0)
	if _, ok := <-run.out; ok {
		t.Fatal("a failed run delivered a frame")
	}
	if run.err() == nil || !released {
		t.Fatalf("err %v, released %v", run.err(), released)
	}
	run.Kill()
	run.Wait()
}

// TestVTRunOverflow: a coded frame lost to a full channel takes the frames
// that refer to it along, until the key frame that follows; a dropped
// forced key frame asks for another.
func TestVTRunOverflow(t *testing.T) {
	r := &vtRun{out: make(chan encFrame, 1)}
	frame := func(seq int64, key bool) vtOut { return vtOut{seq: seq, key: key, data: []byte{byte(seq)}} }
	if !r.put(frame(1, true)) {
		t.Fatal("first frame refused")
	}
	if r.put(frame(2, false)) {
		t.Fatal("a frame went into a full channel")
	}
	if !r.overflow.Load() {
		t.Fatal("no key frame asked for after a lost frame")
	}
	<-r.out
	r.put(frame(3, false)) // refers to frame 2
	select {
	case f := <-r.out:
		t.Fatalf("frame %d after a lost one, before the key frame", f.data[0])
	default:
	}
	r.put(frame(4, true))
	r.put(frame(5, false))
	if f := <-r.out; f.data[0] != 4 {
		t.Fatalf("got frame %d, want the key frame 4", f.data[0])
	}
	r.overflow.Store(false)
	r.put(vtOut{seq: 6, dropped: true})
	if r.overflow.Load() {
		t.Fatal("a frame VT dropped by itself asked for a key frame")
	}
	r.put(vtOut{seq: 7, dropped: true, force: true})
	if !r.overflow.Load() {
		t.Fatal("a dropped forced key frame was not asked for again")
	}
}
