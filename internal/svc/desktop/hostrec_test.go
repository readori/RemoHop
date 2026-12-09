package desktop

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// recEnd collects what a host recording tells the host when it ends.
type recEnd struct {
	mu    sync.Mutex
	calls int
	files []string
	exit  string
}

func (e *recEnd) end(files []string, exit string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	e.files, e.exit = files, exit
}

func (e *recEnd) get() (int, []string, string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls, e.files, e.exit
}

func (e *recEnd) wait(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if n, _, _ := e.get(); n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the recording did not end")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// pts is a frame's timestamp as the host sends it (frameHeader.pts).
func pts(f *Frame) int64 { return f.PTS.Microseconds() }

// The size limit ends the recording (once) with a playable file under it;
// the session's later frames and its end change nothing.
func TestHostRecSizeLimit(t *testing.T) {
	st := makeStream(t, codecH264, 320, 240, 60, 15, 5*time.Second)
	var total int64
	for _, f := range st.frames {
		total += int64(len(f.Data))
	}
	limit := total/2 + hostRecSlack
	path := filepath.Join(t.TempDir(), "rec.mp4")
	var e recEnd
	r := newHostRec(path, e.end, limit)
	if r == nil || !r.active() {
		t.Fatal("the recording did not start")
	}
	r.stream(st.hello)
	for _, f := range st.frames {
		r.frame(f.Key, pts(f), f.Data)
	}
	e.wait(t)
	if r.active() {
		t.Fatal("the recording is still active past its limit")
	}
	r.frame(true, pts(st.frames[0])+10e6, st.frames[0].Data) // ignored
	r.end(nil)
	r.end(nil)
	n, files, exit := e.get()
	if n != 1 || exit != hostRecLimitExit || len(files) != 1 || files[0] != path {
		t.Fatalf("ended %d times with %v, %q", n, files, exit)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > limit {
		t.Fatalf("the file has %d bytes, more than the limit of %d", fi.Size(), limit)
	}
	_, w, h, frames, _, _ := ffprobe(t, path)
	if w != 320 || h != 240 || frames < 10 || frames >= len(st.frames) {
		t.Fatalf("%dx%d, %d of %d frames recorded", w, h, frames, len(st.frames))
	}
	if msg := decodeErrors(t, path); msg != "" {
		t.Fatalf("decoder: %s", msg)
	}
	t.Logf("%d of %d frames, %d bytes under a limit of %d", frames, len(st.frames), fi.Size(), limit)
}

// The session's end ends the recording, saying so; a change of size goes
// on in a second file.
func TestHostRecEnd(t *testing.T) {
	a := makeStream(t, codecH264, 320, 240, 20, 10, time.Second)
	b := makeStream(t, codecH264, 160, 120, 20, 10, 2*time.Second)
	dir := t.TempDir()
	path := filepath.Join(dir, "rec.mp4")
	var e recEnd
	r := newHostRec(path, e.end, maxHostRecording)
	for _, st := range []testStream{a, b} {
		r.stream(st.hello)
		for _, f := range st.frames {
			r.frame(f.Key, pts(f), f.Data)
		}
	}
	r.end(nil)
	n, files, exit := e.get()
	if n != 1 || exit != "the session ended" || len(files) != 2 || files[0] != path || files[1] != filepath.Join(dir, "rec-2.mp4") {
		t.Fatalf("ended %d times with %v, %q", n, files, exit)
	}
	for i, want := range [][3]int{{320, 240, 20}, {160, 120, 20}} {
		if _, w, h, frames, _, _ := ffprobe(t, files[i]); w != want[0] || h != want[1] || frames != want[2] {
			t.Fatalf("%s: %dx%d, %d frames", files[i], w, h, frames)
		}
	}
	if r.active() {
		t.Fatal("active after the end")
	}
}

// A recording whose session never sent a frame leaves no file, and the
// host is told it ended with none; one whose file cannot be created is
// over at once.
func TestHostRecEmptyAndFailed(t *testing.T) {
	dir := t.TempDir()
	var e recEnd
	r := newHostRec(filepath.Join(dir, "none.mp4"), e.end, maxHostRecording)
	r.end(nil)
	if n, files, _ := e.get(); n != 1 || len(files) != 0 {
		t.Fatalf("ended %d times with %v", n, files)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("left %v", ents)
	}

	var f recEnd
	if r := newHostRec(filepath.Join(dir, "missing", "x.mp4"), f.end, maxHostRecording); r != nil {
		t.Fatal("a recording started without its directory")
	}
	if n, files, exit := f.get(); n != 1 || len(files) != 0 || exit == "" {
		t.Fatalf("ended %d times with %v, %q", n, files, exit)
	}
	var none *hostRec
	none.stream(Hello{})
	none.frame(true, 0, nil)
	none.end(nil)
	if none.active() {
		t.Fatal("a nil recording is active")
	}
}

// When the disk falls behind, frames are left out up to the next key
// frame, and the stream goes on decodable from there.
func TestHostRecGap(t *testing.T) {
	st := makeStream(t, codecH264, 320, 240, 30, 10, time.Second)
	path := filepath.Join(t.TempDir(), "rec.mp4")
	rec, err := NewRecorder(path, false)
	if err != nil {
		t.Fatal(err)
	}
	var e recEnd
	// No writer yet: the queue fills.
	r := &hostRec{path: path, ended: e.end, rec: rec, max: maxHostRecording, q: make(chan hostRecItem, 6), done: make(chan struct{})}
	r.stream(st.hello)
	for _, f := range st.frames[:8] { // the hello and 5 frames fit
		r.frame(f.Key, pts(f), f.Data)
	}
	if !r.gap || r.left.Load() != 3 {
		t.Fatalf("gap %v, %d left out", r.gap, r.left.Load())
	}
	go r.write()
	drain := func() {
		for len(r.q) > 0 {
			time.Sleep(time.Millisecond)
		}
	}
	drain()
	// Frames 8 and 9 are deltas: left out. Frame 10 is a key frame. The
	// disk keeps up from here.
	for _, f := range st.frames[8:] {
		r.frame(f.Key, pts(f), f.Data)
		drain()
	}
	r.end(nil)
	if r.left.Load() != 5 {
		t.Fatalf("%d frames left out, want 5", r.left.Load())
	}
	if _, _, _, frames, _, _ := ffprobe(t, path); frames != 25 {
		t.Fatalf("%d frames recorded, want 25", frames)
	}
	if msg := decodeErrors(t, path); msg != "" {
		t.Fatalf("decoder: %s", msg)
	}
}
