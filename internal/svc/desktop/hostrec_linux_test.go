package desktop

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
)

// The recording sinks are global: one collects for every test, and each
// test looks at the recordings of its own host (Recording.Dir).
var recSink struct {
	once sync.Once
	mu   sync.Mutex
	got  []hostd.Recording
}

func watchRecordings() {
	recSink.once.Do(func() {
		hostd.RegisterRecordingSink(func(r hostd.Recording) {
			recSink.mu.Lock()
			recSink.got = append(recSink.got, r)
			recSink.mu.Unlock()
		})
	})
}

func sunkRecordings(dir string) []hostd.Recording {
	recSink.mu.Lock()
	defer recSink.mu.Unlock()
	var out []hostd.Recording
	for _, r := range recSink.got {
		if r.Dir == dir {
			out = append(out, r)
		}
	}
	return out
}

func waitSunk(t *testing.T, dir string, timeout time.Duration) hostd.Recording {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if rs := sunkRecordings(dir); len(rs) > 0 {
			return rs[0]
		}
		if time.Now().After(deadline) {
			t.Fatal("the recording sinks were not told of the recording")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// recordingLogin logs in to th with a grant that allows the desktop and
// records.
func recordingLogin(t *testing.T, th *talkHost, name string) *peer.Conn {
	t.Helper()
	_, code, err := hostd.IssueGrant(th.dir, hostd.GrantRequest{Name: name, For: time.Hour, Allow: []string{"desktop"}, Record: true})
	if err != nil {
		t.Fatal(err)
	}
	clientDir := t.TempDir()
	store, err := dial.OpenStore(clientDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := dial.Redeem(store, th.h.Addr().String(), code, ""); err != nil {
		t.Fatal(err)
	}
	return th.dial(t, dial.Options{Dir: clientDir})
}

// recordingNotices are the host's recording notices so far.
func (th *talkHost) recordingNotices() []hostd.Notice {
	th.mu.Lock()
	defer th.mu.Unlock()
	var out []hostd.Notice
	for _, n := range th.notices {
		if n.Kind == hostd.NoticeRecording {
			out = append(out, n)
		}
	}
	return out
}

// recordingAudit returns the host's audit entries about recordings.
func recordingAudit(t *testing.T, dir string) []hostd.AuditEntry {
	t.Helper()
	all, err := hostd.ReadAudit(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []hostd.AuditEntry
	for _, e := range all {
		if strings.HasPrefix(e.Event, "grant-recording") {
			out = append(out, e)
		}
	}
	return out
}

// frames reads n video frames, returning the last Hello seen.
func readFrames(t *testing.T, ctx context.Context, sess *Session, n int) (last *Hello) {
	t.Helper()
	for got := 0; got < n; {
		f, h := nextFrame(t, ctx, sess)
		if h != nil {
			last = h
		}
		if f != nil {
			got++
		}
	}
	return last
}

// untilHello reads until a Hello that ok accepts and n frames after it.
func untilHello(t *testing.T, ctx context.Context, sess *Session, n int, ok func(*Hello) bool) *Hello {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var hello *Hello
	for got := 0; got < n; {
		f, h := nextFrame(t, ctx, sess)
		if h != nil && ok(h) {
			hello = h
		}
		if f != nil && hello != nil {
			got++
		}
	}
	return hello
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	in, err := os.Open(from)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
}

var recName = regexp.MustCompile(`^\d{8}T\d{6}Z-desktop-\d+-session\d+(-\d+)?\.mp4$`)

// TestHostRecordingXvfb runs a desktop session on a grant that records,
// end to end on a real host: the host records what it sends this viewer,
// as MP4 files in the grant's recordings directory (a new file for a new
// size; a zoom into part of the screen recorded as the viewer saw it), with
// the pointer in the video, and says so in its audit log, to its front
// end and to the recording sinks. A session with full access is not
// recorded.
func TestHostRecordingXvfb(t *testing.T) {
	watchRecordings()
	x := startXvfb(t, 640, 480)
	paint(t, x,
		rect{0, 0, 320, 480, 0xff0000},
		rect{320, 0, 320, 480, 0x0000ff},
	)
	th := newTalkHost(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Full access: nothing is recorded.
	full, err := Open(ctx, th.login(t), Options{FPS: 15, Codec: codecH264, Cursor: true})
	if err != nil {
		t.Fatal(err)
	}
	readFrames(t, ctx, full, 5)
	full.Close()

	const grantName = "support"
	sess, err := Open(ctx, recordingLogin(t, th, grantName), Options{FPS: 15, Codec: codecH264, Cursor: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	h := sess.Hello()
	if h.Width != 640 || h.Height != 480 {
		t.Fatalf("hello %dx%d", h.Width, h.Height)
	}
	if h.Cursor {
		t.Fatal("the host left the pointer out of the video of a recorded session")
	}
	if ns := th.recordingNotices(); len(ns) != 1 || !ns[0].On || ns[0].Who == "" || ns[0].Session == 0 {
		t.Fatalf("notices once the recording started: %+v", ns)
	}
	readFrames(t, ctx, sess, 15)

	// A smaller picture: a new file.
	if err := sess.Configure(Config{MaxHeight: 240}); err != nil {
		t.Fatal(err)
	}
	small := untilHello(t, ctx, sess, 10, func(h *Hello) bool { return h.Width == 320 && h.Height == 240 })
	// The viewer zooms into the right half's top: the recording shows it
	// as the viewer saw it, all blue.
	zoomed := false
	if small.ROI {
		if err := sess.SetRegion(320, 0, 320, 240); err != nil {
			t.Fatal(err)
		}
		untilHello(t, ctx, sess, 15, func(h *Hello) bool { return h.Region != nil && h.Region.X == 320 })
		zoomed = true
	} else {
		t.Log("this host does not offer zooming: the recording of a zoom is not checked")
	}
	sess.Close()

	rec := waitSunk(t, th.dir, 15*time.Second)
	t.Logf("recording: %+v", rec)
	if rec.Kind != "desktop" || rec.Format != hostd.FormatMP4 || rec.Grant != grantName || rec.Title == "" ||
		!strings.HasPrefix(rec.Exit, "the session ended") {
		t.Fatalf("recording %+v", rec)
	}
	if len(rec.Files) < 2 || rec.Path != rec.Files[0] {
		t.Fatalf("files %v, path %s", rec.Files, rec.Path)
	}
	grantDir := filepath.Join(th.dir, hostd.RecordingsDir, grantName)
	if fi, err := os.Stat(grantDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("recordings directory: %v %v", fi.Mode().Perm(), err)
	}
	for _, f := range rec.Files {
		if !filepath.IsAbs(f) || filepath.Dir(f) != grantDir || !recName.MatchString(filepath.Base(f)) {
			t.Fatalf("file %s", f)
		}
		if fi, err := os.Stat(f); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v", f, err)
		}
		if msg := decodeErrors(t, f); msg != "" {
			t.Fatalf("%s: decoder: %s", f, msg)
		}
	}
	if codec, w, hh, frames, _, _ := ffprobe(t, rec.Files[0]); codec != "h264" || w != 640 || hh != 480 || frames < 15 {
		t.Fatalf("first file: %s %dx%d, %d frames", codec, w, hh, frames)
	}
	last := rec.Files[len(rec.Files)-1]
	if _, w, hh, frames, _, _ := ffprobe(t, last); w != 320 || hh != 240 || frames < 10 {
		t.Fatalf("last file: %dx%d, %d frames", w, hh, frames)
	}
	if listed, err := hostd.Recordings(th.dir, grantName); err != nil || len(listed) != len(rec.Files) {
		t.Fatalf("remohop host audit lists %v (%v)", listed, err)
	}

	// What the frames show: the whole screen first, then the zoom.
	check := func(path string, x, y int, want [3]int) {
		t.Helper()
		tmp := filepath.Join(t.TempDir(), "rec.mp4")
		copyFile(t, path, tmp)
		w, _, rgb := decodeLast(t, tmp)
		r, g, b := pixel(rgb, w, x, y)
		for i, v := range [3]int{r, g, b} {
			if d := v - want[i]; d > 40 || d < -40 {
				t.Fatalf("%s: pixel (%d,%d) = %v, want ~%v", filepath.Base(path), x, y, [3]int{r, g, b}, want)
			}
		}
	}
	check(rec.Files[0], 100, 100, [3]int{255, 0, 0})
	check(rec.Files[0], 540, 400, [3]int{0, 0, 255})
	if zoomed {
		check(last, 80, 120, [3]int{0, 0, 255}) // red without the zoom
	}

	es := recordingAudit(t, th.dir)
	if len(es) != 2 || es[0].Event != "grant-recording" || es[1].Event != "grant-recording-end" {
		t.Fatalf("audit %+v", es)
	}
	if f := es[0].Fields; f["kind"] != "desktop" || f["grant"] != grantName || f["identity"] == "" ||
		f["file"] != filepath.Join(hostd.RecordingsDir, grantName, filepath.Base(rec.Path)) {
		t.Fatalf("start: %+v", f)
	}
	if f := es[1].Fields; f["kind"] != "desktop" || f["files"] == "" || f["files"] == "0" || f["bytes"] == "0" ||
		f["seconds"] == "" || !strings.HasPrefix(f["exit"], "the session ended") || f["identity"] != es[0].Fields["identity"] {
		t.Fatalf("end: %+v", f)
	}
	if ns := th.recordingNotices(); len(ns) != 2 || ns[1].On || ns[1].Session != ns[0].Session {
		t.Fatalf("notices: %+v", ns)
	}
	if rs := sunkRecordings(th.dir); len(rs) != 1 {
		t.Fatalf("%d recordings sunk, want 1 (the session with full access is not recorded)", len(rs))
	}
}

// TestHostRecordingLimitXvfb: a recording that reaches its size limit
// stops, saying so in the audit log and to the sinks, while the session
// goes on.
func TestHostRecordingLimitXvfb(t *testing.T) {
	watchRecordings()
	const limit = 96 << 10
	old := hostRecMax
	hostRecMax = limit
	t.Cleanup(func() { hostRecMax = old })

	x := startXvfb(t, 640, 480)
	th := newTalkHost(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	sess, err := Open(ctx, recordingLogin(t, th, "limited"), Options{FPS: 30, Codec: codecH264})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// A changing picture, until the recording stops.
	deadline := time.Now().Add(45 * time.Second)
	var frames int
	for i := 0; len(sunkRecordings(th.dir)) == 0; i++ {
		if time.Now().After(deadline) {
			t.Fatalf("the recording did not stop at its limit (%d frames)", frames)
		}
		paintQuiet(x, i)
		readFrames(t, ctx, sess, 1)
		frames++
	}
	rec := sunkRecordings(th.dir)[0]
	if rec.Exit != hostRecLimitExit || len(rec.Files) != 1 {
		t.Fatalf("recording %+v", rec)
	}
	fi, err := os.Stat(rec.Path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > limit {
		t.Fatalf("%d bytes past a limit of %d", fi.Size(), limit)
	}
	if msg := decodeErrors(t, rec.Path); msg != "" {
		t.Fatalf("decoder: %s", msg)
	}
	t.Logf("stopped after %d frames at %d bytes", frames, fi.Size())

	// The session goes on.
	for i := range 30 {
		paintQuiet(x, i)
		readFrames(t, ctx, sess, 1)
	}
	select {
	case <-sess.Done():
		t.Fatalf("the session ended: %v", sess.Err())
	default:
	}
	es := recordingAudit(t, th.dir)
	if len(es) != 2 || es[1].Event != "grant-recording-end" || es[1].Fields["exit"] != hostRecLimitExit || es[1].Fields["files"] != "1" {
		t.Fatalf("audit %+v", es)
	}
	if ns := th.recordingNotices(); len(ns) != 2 || !ns[0].On || ns[1].On {
		t.Fatalf("notices: %+v", ns)
	}
	if fi2, _ := os.Stat(rec.Path); fi2.Size() != fi.Size() {
		t.Fatal("the file grew after the recording stopped")
	}

	// Its end adds nothing.
	sess.Close()
	waitAudit := time.Now().Add(10 * time.Second)
	for {
		all, _ := hostd.ReadAudit(th.dir, 0)
		if len(all) > 0 && all[len(all)-1].Event == "session-end" || time.Now().After(waitAudit) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if es := recordingAudit(t, th.dir); len(es) != 2 {
		t.Fatalf("audit after the session: %+v", es)
	}
	if rs := sunkRecordings(th.dir); len(rs) != 1 {
		t.Fatalf("%d recordings sunk", len(rs))
	}
}
