package unattended

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/svc/screenshot"
)

func TestHandshake(t *testing.T) {
	secret := bytes.Repeat([]byte{7}, 32)
	run := func(serverSecret, clientSecret []byte) (serr, cerr error) {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		a.SetDeadline(time.Now().Add(5 * time.Second))
		b.SetDeadline(time.Now().Add(5 * time.Second))
		done := make(chan error, 1)
		go func() {
			err := serverHandshake(a, serverSecret)
			if err != nil {
				a.Close() // a real helper hangs up on a failed handshake
			}
			done <- err
		}()
		cerr = clientHandshake(b, clientSecret)
		if cerr != nil {
			b.Close()
		}
		return <-done, cerr
	}
	if serr, cerr := run(secret, secret); serr != nil || cerr != nil {
		t.Fatalf("same secret: server %v, client %v", serr, cerr)
	}
	other := bytes.Repeat([]byte{8}, 32)
	serr, cerr := run(secret, other)
	if !errors.Is(serr, errAuth) {
		t.Errorf("server accepted a client with the wrong secret: %v", serr)
	}
	if cerr == nil {
		t.Error("client thinks it is authenticated although the server refused it")
	}
	// A server that does not know the secret cannot fake its answer.
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	go func() {
		ns := make([]byte, nonceLen)
		a.Write(ns)
		in := make([]byte, nonceLen+macLen)
		io.ReadFull(a, in)
		a.Write(make([]byte, macLen)) // a guess
	}()
	if err := clientHandshake(b, secret); !errors.Is(err, errAuth) {
		t.Errorf("client accepted an impostor server: %v", err)
	}
	// MACs are bound to direction: the client's MAC replayed as the
	// server's does not verify.
	ns, nc := bytes.Repeat([]byte{1}, nonceLen), bytes.Repeat([]byte{2}, nonceLen)
	if bytes.Equal(handshakeMAC(secret, labelSvc, ns, nc), handshakeMAC(secret, labelHelpr, nc, ns)) {
		t.Error("service and helper MACs coincide")
	}
}

func TestMessages(t *testing.T) {
	var b bytes.Buffer
	if err := writeJSON(&b, msgRequest, request{Op: opMetric, Index: 78}); err != nil {
		t.Fatal(err)
	}
	if err := writeMsg(&b, msgData, []byte("pixels")); err != nil {
		t.Fatal(err)
	}
	var req request
	if err := readJSON(&b, msgRequest, &req); err != nil || req.Op != opMetric || req.Index != 78 {
		t.Fatalf("request: %+v, %v", req, err)
	}
	typ, data, err := readMsg(&b, nil)
	if err != nil || typ != msgData || string(data) != "pixels" {
		t.Fatalf("data: %q %q %v", typ, data, err)
	}
	if _, _, err := readMsg(&b, nil); err != io.EOF {
		t.Fatalf("at the end: %v", err)
	}
	// Oversized JSON is refused before reading it.
	big := []byte{msgRequest, 0x10, 0, 0, 0}
	if _, _, err := readMsg(bytes.NewReader(big), nil); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("oversized JSON: %v", err)
	}
	// Truncated payload.
	if _, _, err := readMsg(bytes.NewReader([]byte{msgData, 0, 0, 0, 9, 1, 2}), nil); err != io.ErrUnexpectedEOF {
		t.Errorf("truncated: %v", err)
	}
	// Wrong type.
	b.Reset()
	writeJSON(&b, msgReply, reply{})
	if err := readJSON(&b, msgRequest, &req); err == nil {
		t.Error("readJSON accepted the wrong message type")
	}
}

func TestHelperConfig(t *testing.T) {
	c, err := newHelperConfig(1234, 2)
	if err != nil {
		t.Fatal(err)
	}
	line, _ := json.Marshal(c)
	got, secret, err := parseHelperConfig(append(line, '\n'))
	if err != nil || got != c || len(secret) != 32 {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	c2, _ := newHelperConfig(1234, 2)
	if c2.Pipe == c.Pipe || c2.Secret == c.Secret {
		t.Error("two launches got the same pipe name or secret")
	}
	bad := []helperConfig{
		{Pipe: `\\.\pipe\other`, Secret: c.Secret, Parent: 1},
		{Pipe: c.Pipe + "x", Secret: c.Secret, Parent: 1},
		{Pipe: `\\server\pipe\remohop-ua-` + strings.Repeat("a", 32), Secret: c.Secret, Parent: 1},
		{Pipe: c.Pipe, Secret: "abcd", Parent: 1},
		{Pipe: c.Pipe, Secret: strings.Repeat("zz", 32), Parent: 1},
		{Pipe: c.Pipe, Secret: c.Secret, Parent: 0},
	}
	for _, b := range bad {
		line, _ := json.Marshal(b)
		if _, _, err := parseHelperConfig(line); err == nil {
			t.Errorf("accepted %+v", b)
		}
	}
	if _, _, err := parseHelperConfig([]byte("not json")); err == nil {
		t.Error("accepted garbage")
	}
}

func TestPickSession(t *testing.T) {
	sessions := []sessionInfo{
		{ID: 0, State: wtsDisconnected, Name: "Services"},
		{ID: 1, State: wtsConnected, Name: "Console"}, // sign-in screen
		{ID: 3, State: wtsActive, Name: "RDP-Tcp#0"},
		{ID: 2, State: wtsActive, Name: "RDP-Tcp#1"},
	}
	cases := []struct {
		mode    string
		console uint32
		list    []sessionInfo
		want    uint32
		ok      bool
	}{
		{"", 1, sessions, 1, true},                  // console: the sign-in screen
		{"console", 1, sessions, 1, true},           // same
		{"active", 1, sessions, 2, true},            // the lowest active remote session
		{"ACTIVE", 1, sessions, 2, true},            // case-insensitive
		{"", noSession, sessions, noSession, false}, // console between sessions
		{"active", noSession, sessions, 2, true},
		{"", 0, sessions, 0, false}, // never session 0
		{"active", 1, []sessionInfo{{ID: 1, State: wtsActive}, {ID: 2, State: wtsActive}}, 1, true}, // console has a user
		{"active", 1, []sessionInfo{{ID: 1, State: wtsConnected}}, 1, true},                         // nobody active: console
		{"active", noSession, nil, noSession, false},
	}
	for _, c := range cases {
		got, ok := pickSession(c.mode, c.console, c.list)
		if got != c.want || ok != c.ok {
			t.Errorf("pickSession(%q, %d) = %d, %v; want %d, %v", c.mode, c.console, got, ok, c.want, c.ok)
		}
	}
}

func TestRelaunchDelay(t *testing.T) {
	want := []time.Duration{0, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second, 30 * time.Second}
	for n, w := range want {
		if got := relaunchDelay(n); got != w {
			t.Errorf("relaunchDelay(%d) = %v, want %v", n, got, w)
		}
	}
	if relaunchDelay(1000) != 30*time.Second {
		t.Error("no upper bound")
	}
}

func TestSASAllowed(t *testing.T) {
	for v, want := range map[uint32]bool{0: false, 1: true, 2: false, 3: true, 4: false} {
		if got := sasAllowed(v, true); got != want {
			t.Errorf("sasAllowed(%d) = %v", v, got)
		}
	}
	if sasAllowed(1, false) {
		t.Error("an absent policy allows SAS")
	}
}

func TestDesktopKind(t *testing.T) {
	for name, want := range map[string]string{"Default": "user's desktop", "Winlogon": "secure desktop", "Screen-saver": "screen saver", "X": "desktop X"} {
		if got := DesktopKind(name); !strings.Contains(got, want) {
			t.Errorf("DesktopKind(%q) = %q", name, got)
		}
	}
}

// stepWriter records frames and says when it took one.
type stepWriter struct {
	mu     sync.Mutex
	frames [][]byte
	took   chan struct{}
}

func (w *stepWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	w.frames = append(w.frames, append([]byte(nil), b...))
	w.mu.Unlock()
	w.took <- struct{}{}
	return len(b), nil
}

func TestCopyFrames(t *testing.T) {
	const size = 8
	f1, f2 := bytes.Repeat([]byte{1}, size), bytes.Repeat([]byte{2}, size)
	// One message at a time, each written before the next comes: every
	// frame and repeat reaches ffmpeg.
	pr, pw := io.Pipe()
	w := &stepWriter{took: make(chan struct{}, 10)}
	done := make(chan error, 1)
	go func() { done <- copyFrames(w, pr, size, nil) }()
	for _, m := range []struct {
		typ byte
		b   []byte
	}{{msgFrame, f1}, {msgSame, nil}, {msgFrame, f2}, {msgSame, nil}, {msgSame, nil}} {
		writeMsg(pw, m.typ, m.b)
		select {
		case <-w.took:
		case <-time.After(5 * time.Second):
			t.Fatal("not written")
		}
	}
	writeJSON(pw, msgEnd, reply{})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got, want := bytes.Join(w.frames, nil), bytes.Join([][]byte{f1, f1, f2, f2, f2}, nil); !bytes.Equal(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}

	var src bytes.Buffer
	// The end carries the helper's reason.
	src.Reset()
	writeMsg(&src, msgFrame, f1)
	writeJSON(&src, msgEnd, reply{Error: "the display changed"})
	if err := copyFrames(io.Discard, &src, size, nil); err == nil || err.Error() != "the display changed" {
		t.Errorf("end with reason: %v", err)
	}
	// Bad streams.
	for name, msgs := range map[string]func(w io.Writer){
		"same first":  func(w io.Writer) { writeMsg(w, msgSame, nil) },
		"wrong size":  func(w io.Writer) { writeMsg(w, msgFrame, f1[:3]) },
		"unknown msg": func(w io.Writer) { writeMsg(w, msgReply, nil) },
	} {
		src.Reset()
		msgs(&src)
		if err := copyFrames(io.Discard, &src, size, nil); err == nil || err == io.EOF {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A pipe that breaks mid-stream is an error, not a normal end.
	src.Reset()
	writeMsg(&src, msgFrame, f1)
	if err := copyFrames(io.Discard, &src, size, nil); err != io.EOF {
		t.Errorf("broken stream: %v", err)
	}
}

func TestDisplayArea(t *testing.T) {
	ds := []screenshot.Display{
		{Index: 0, X: 0, Y: 0, Width: 1920, Height: 1080, Primary: true},
		{Index: 1, X: -1280, Y: 100, Width: 1280, Height: 1024},
	}
	r, err := displayArea(ds, 0)
	if err != nil || r != (rect{0, 0, 1920, 1080}) {
		t.Errorf("display 0: %+v %v", r, err)
	}
	r, err = displayArea(ds, 1)
	if err != nil || r != (rect{-1280, 100, 1280, 1024}) {
		t.Errorf("display 1: %+v %v", r, err)
	}
	all, err := displayArea(ds, screenshot.AllDisplays)
	if err != nil || all != (rect{-1280, 0, 3200, 1124}) {
		t.Errorf("all: %+v %v", all, err)
	}
	if _, err := displayArea(ds, 2); err == nil {
		t.Error("display 2 exists?")
	}
	if _, err := displayArea(nil, 0); err == nil {
		t.Error("no displays, no error")
	}
	for _, r := range []rect{{0, 0, 1920, 1080}, {-1280, 100, 1280, 1024}, all} {
		if !rectMatches(r, ds) {
			t.Errorf("%+v does not match", r)
		}
	}
	// After a resolution change the old area no longer matches.
	changed := []screenshot.Display{{X: 0, Y: 0, Width: 1280, Height: 720, Primary: true}}
	if rectMatches(rect{0, 0, 1920, 1080}, changed) {
		t.Error("an old area matches a changed layout")
	}
	if rectMatches(rect{0, 0, 1, 1}, nil) {
		t.Error("matches no displays")
	}
}

func TestSASPolicyHintFits(t *testing.T) {
	if len(SASPolicyHint) > 300 {
		t.Errorf("the hint is %d characters; viewers cut reasons at 300", len(SASPolicyHint))
	}
}

// TestSASPolicyValues: allowing services keeps Ease of Access applications
// allowed (2 becomes 3, anything else 1), and turning it back happens only
// while the policy still holds what was written.
func TestSASPolicyValues(t *testing.T) {
	for _, c := range []struct {
		prev    uint32
		present bool
		want    uint32
	}{{0, false, 1}, {0, true, 1}, {2, true, 3}, {7, true, 1}} {
		if got := sasAllowValue(c.prev, c.present); got != c.want {
			t.Errorf("sasAllowValue(%d, %v) = %d, want %d", c.prev, c.present, got, c.want)
		}
	}
	ch := SASChange{Prev: 2, HadPrev: true, Set: 3}
	if !sasRestore(ch, 3, true) || sasRestore(ch, 1, true) || sasRestore(ch, 3, false) {
		t.Error("restore only while the policy holds the value written")
	}
}

// TestCopyFramesStats: the helper's timings reach the service with its own
// side added (frames written into ffmpeg), and a stats message is not a
// frame: nothing extra is written.
func TestCopyFramesStats(t *testing.T) {
	const size = 8
	var src bytes.Buffer
	writeMsg(&src, msgFrame, bytes.Repeat([]byte{1}, size))
	writeMsg(&src, msgSame, nil)
	writeJSON(&src, msgStats, CaptureStats{Window: 1, Loops: 2, Frames: 1, Same: 1, GrabMS: 40, GrabMaxMS: 55})
	writeMsg(&src, msgSame, nil)
	writeJSON(&src, msgEnd, reply{})
	var dst bytes.Buffer
	var got []CaptureStats
	if err := copyFrames(&dst, &src, size, func(c CaptureStats) { got = append(got, c) }); err != nil {
		t.Fatal(err)
	}
	if dst.Len()%size != 0 || dst.Len() > 3*size {
		t.Errorf("wrote %d bytes, want up to 3 frames", dst.Len())
	}
	if len(got) != 1 || got[0].Loops != 2 || got[0].GrabMS != 40 || got[0].FeedMS < 0 || got[0].FPS() != 2 {
		t.Errorf("stats: %+v", got)
	}
}

// slowWriter takes a frame only when told to.
type slowWriter struct {
	mu     sync.Mutex
	frames [][]byte
	go_    chan struct{}
	took   chan struct{}
}

func (w *slowWriter) Write(b []byte) (int, error) {
	w.took <- struct{}{}
	<-w.go_
	w.mu.Lock()
	w.frames = append(w.frames, append([]byte(nil), b...))
	w.mu.Unlock()
	return len(b), nil
}

// TestCopyFramesBehind: while ffmpeg is busy with a frame, the repeats and
// frames that come meanwhile do not queue up: it gets the newest picture
// next, once, and the rest count as dropped.
func TestCopyFramesBehind(t *testing.T) {
	const size = 8
	f1, f2, f3 := bytes.Repeat([]byte{1}, size), bytes.Repeat([]byte{2}, size), bytes.Repeat([]byte{3}, size)
	pr, pw := io.Pipe()
	w := &slowWriter{go_: make(chan struct{}), took: make(chan struct{}, 100)}
	var got []CaptureStats
	done := make(chan error, 1)
	go func() { done <- copyFrames(w, pr, size, func(c CaptureStats) { got = append(got, c) }) }()
	writeMsg(pw, msgFrame, f1)
	<-w.took // ffmpeg is busy with f1
	for range 50 {
		writeMsg(pw, msgSame, nil)
	}
	writeMsg(pw, msgFrame, f2)
	for range 50 {
		writeMsg(pw, msgSame, nil)
	}
	writeMsg(pw, msgFrame, f3)
	writeJSON(pw, msgStats, CaptureStats{Window: 1, Frames: 3, Same: 100})
	w.go_ <- struct{}{} // f1 done
	<-w.took
	w.go_ <- struct{}{} // the next one
	writeJSON(pw, msgEnd, reply{})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(w.frames) != 2 || !bytes.Equal(w.frames[0], f1) || !bytes.Equal(w.frames[1], f3) {
		t.Errorf("wrote %v, want f1 then f3", w.frames)
	}
	if len(got) != 1 || got[0].Dropped != 101 {
		t.Errorf("stats: %+v, want 101 dropped", got)
	}
}

// TestCapTimer: averages per attempt and per changed frame, the longest
// grab, and a fresh start after each report.
func TestCapTimer(t *testing.T) {
	t0 := time.Unix(100, 0)
	ct := capTimer{since: t0}
	ct.capture(40*time.Millisecond, 2*time.Millisecond, false)
	ct.sent(true, 10*time.Millisecond)
	ct.capture(60*time.Millisecond, 4*time.Millisecond, false)
	ct.sent(false, 0)
	ct.capture(20*time.Millisecond, 0, true)
	if ct.due(t0.Add(500 * time.Millisecond)) {
		t.Error("due after half a second")
	}
	c := ct.take(t0.Add(2 * time.Second))
	if c.Loops != 3 || c.Frames != 1 || c.Same != 1 || c.Fails != 1 || c.GrabMS != 40 || c.GrabMaxMS != 60 || c.CmpMS != 2 || c.WriteMS != 10 || c.FPS() != 1.5 {
		t.Errorf("stats: %+v", c)
	}
	if c2 := ct.take(t0.Add(3 * time.Second)); c2.Loops != 0 || c2.Window != 1 {
		t.Errorf("after a report: %+v", c2)
	}
}
