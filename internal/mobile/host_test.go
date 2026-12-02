package mobile

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/svc/desktop"
	"github.com/readori/RemoHop/internal/svc/desktop/h264test"
)

// fakeScreen stands in for the app's MediaProjection + MediaCodec: once
// started it pushes a codec-config buffer, an IDR and then deltas, and an
// IDR again whenever asked for a key frame.
type fakeScreen struct {
	w, h int

	mu      sync.Mutex
	stop    chan struct{}
	key     bool
	starts  int
	stops   int
	keys    int
	bitrate int64
}

func (f *fakeScreen) StartScreen(maxSize, fps int, bitrate int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	f.bitrate = bitrate
	if f.stop != nil {
		close(f.stop)
	}
	stop := make(chan struct{})
	f.stop = stop
	f.key = true
	go func() {
		PushScreenFrame(h264test.Config(f.w, f.h), 0)
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
			}
			f.mu.Lock()
			key := f.key
			f.key = false
			f.mu.Unlock()
			nal := h264test.Delta(200)
			if key {
				nal = h264test.IDR(2000)
			}
			PushScreenFrame(h264test.AnnexB(nal), time.Now().UnixMicro())
		}
	}()
	return nil
}

func (f *fakeScreen) StopScreen() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
	if f.stop != nil {
		close(f.stop)
		f.stop = nil
	}
}

func (f *fakeScreen) RequestKeyframe() {
	f.mu.Lock()
	f.keys++
	f.key = true
	f.mu.Unlock()
}

func (f *fakeScreen) SetBitrate(b int64) {
	f.mu.Lock()
	f.bitrate = b
	f.mu.Unlock()
}

func (f *fakeScreen) counts() (starts, stops int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts, f.stops
}

// fakeInjector records the input that reaches the phone.
type fakeInjector struct {
	mu     sync.Mutex
	why    string
	events []string
	typed  []string
}

func (f *fakeInjector) Unavailable() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.why
}

func (f *fakeInjector) add(s string) error {
	f.mu.Lock()
	f.events = append(f.events, s)
	f.mu.Unlock()
	return nil
}

func (f *fakeInjector) Move(x, y float64) error { return f.add("move") }
func (f *fakeInjector) Button(b int, down bool, x, y float64) error {
	if down {
		return f.add("down")
	}
	return f.add("up")
}
func (f *fakeInjector) Wheel(dx, dy float64) error       { return f.add("wheel") }
func (f *fakeInjector) Key(code string, down bool) error { return f.add("key " + code) }
func (f *fakeInjector) TypeText(text string) error {
	f.mu.Lock()
	f.typed = append(f.typed, text)
	f.mu.Unlock()
	return nil
}
func (f *fakeInjector) ReleaseAll() { f.add("release") }

func (f *fakeInjector) snapshot() ([]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...), append([]string(nil), f.typed...)
}

// listener collects HostListener events.
type listener struct {
	mu       sync.Mutex
	last     string
	requests chan string
}

func (l *listener) HostChanged(state string) {
	l.mu.Lock()
	l.last = state
	l.mu.Unlock()
}

func (l *listener) HostRequest(r string) { l.requests <- r }

func (l *listener) lastState() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.last
}

func hostDocNow(t *testing.T) hostDoc {
	t.Helper()
	s, err := HostStateJSON()
	if err != nil {
		t.Fatal(err)
	}
	var d hostDoc
	if err := json.Unmarshal([]byte(s), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func waitDoc(t *testing.T, what string, cond func(hostDoc) bool) hostDoc {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if d := hostDocNow(t); cond(d) {
			return d
		}
	}
	t.Fatalf("timed out waiting for %s: %+v", what, hostDocNow(t))
	return hostDoc{}
}

// startPhoneHost runs host mode on loopback without a rendezvous server,
// with fake native screen and input.
func startPhoneHost(t *testing.T) (*fakeScreen, *fakeInjector, *listener, string) {
	t.Helper()
	return startPhoneHostWith(t, nil)
}

// startPhoneHostWith is startPhoneHost, with more changes to the host's
// configuration (hook, if not nil).
func startPhoneHostWith(t *testing.T, hook func(*hostd.Config)) (*fakeScreen, *fakeInjector, *listener, string) {
	t.Helper()
	initDir(t)
	hostConfigHook = func(c *hostd.Config) {
		c.Listen = "127.0.0.1:0"
		c.Locals = func() []netip.Addr { return nil }
		if hook != nil {
			hook(c)
		}
	}
	scr, inj, l := &fakeScreen{w: 864, h: 1920}, &fakeInjector{}, &listener{requests: make(chan string, 8)}
	SetScreenSource(scr)
	SetInputInjector(inj)
	SetHostListener(l)
	SetScreenInfo(1080, 2400, 0)
	t.Cleanup(func() {
		StopHost()
		SetHostListener(nil)
		SetScreenSource(nil)
		SetInputInjector(nil)
		screenSharing.Store(screenUnknown)
		hostConfigHook = nil
	})
	if err := StartHost(); err != nil {
		t.Fatal(err)
	}
	if err := StartHost(); err != nil { // already running: fine
		t.Fatal(err)
	}
	d := waitDoc(t, "the host", func(d hostDoc) bool { return d.Phase == hostNoServer && d.Password != "" })
	if !d.On || d.ID != "" || !d.Control || d.Timeout != 60 {
		t.Fatalf("state %+v", d)
	}
	run, _ := runningHost()
	return scr, inj, l, run.h.Addr().String()
}

type dialed struct {
	conn *peer.Conn
	err  error
}

// login dials the phone's host as another device and returns the request
// the phone was asked about, with the dial's outcome to come.
func login(t *testing.T, l *listener, addr, password, clientDir string) (hostRequest, chan dialed) {
	t.Helper()
	out := make(chan dialed, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := dial.Dial(ctx, addr, dial.Options{Password: password, Dir: clientDir})
		out <- dialed{c, err}
	}()
	select {
	case r := <-l.requests:
		var req hostRequest
		if err := json.Unmarshal([]byte(r), &req); err != nil {
			t.Fatal(err)
		}
		return req, out
	case d := <-out:
		t.Fatalf("dial ended without asking the phone: %v", d.err)
	case <-time.After(15 * time.Second):
		t.Fatal("no request reached the phone")
	}
	return hostRequest{}, nil
}

func nextHello(t *testing.T, s *desktop.Session) desktop.Hello {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		ev, err := s.Next(ctx)
		if err != nil {
			t.Fatalf("waiting for a Hello: %v", err)
		}
		if ev.Hello != nil {
			return *ev.Hello
		}
	}
}

// The phone as a host, end to end: a client logs in with the temporary
// password, the phone's owner is asked and allows control, the client
// opens the desktop service and gets the phone's H.264 stream (Hello with
// the size of the encoder's SPS, then key frame and deltas), and its input
// reaches the phone's injector.
func TestHostModeEndToEnd(t *testing.T) {
	scr, inj, l, addr := startPhoneHost(t)
	pw := hostDocNow(t).Password
	device := t.TempDir()

	req, out := login(t, l, addr, pw, device)
	if !req.FirstSeen || req.Identity == "" || req.Auth != "password" || req.From != "127.0.0.1" || req.Left <= 0 || req.Left > 60 {
		t.Fatalf("request %+v", req)
	}
	d := waitDoc(t, "the request in the state", func(d hostDoc) bool { return len(d.Requests) == 1 })
	if d.Requests[0].N != req.N {
		t.Fatalf("state requests %+v", d.Requests)
	}
	if err := DecideHostRequest(req.N, true, true); err != nil {
		t.Fatal(err)
	}
	r := <-out
	if r.err != nil {
		t.Fatal(r.err)
	}
	conn := r.conn
	defer conn.Close()
	d = waitDoc(t, "the session", func(d hostDoc) bool { return len(d.Sessions) == 1 && len(d.Requests) == 0 })
	if !d.Sessions[0].Control || d.Sessions[0].Identity != req.Identity {
		t.Fatalf("sessions %+v", d.Sessions)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := desktop.Open(ctx, conn, desktop.Options{FPS: 30})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := s.Hello()
	if h.Width != 864 || h.Height != 1920 || !h.IsH264() || !h.Input || h.ScreenWidth != 1080 || h.ScreenHeight != 2400 || h.Encoder != "mediacodec" {
		t.Fatalf("hello %+v", h)
	}
	if !strings.HasPrefix(h.Codec, "avc1.42") {
		t.Fatalf("codec %s", h.Codec)
	}
	key, deltas := false, 0
	for deltas < 3 {
		ev, err := s.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if f := ev.Frame; f != nil {
			if !key && !f.Key {
				t.Fatal("the first frame is not a key frame")
			}
			key = true
			if !f.Key {
				deltas++
			}
		}
	}
	if d := hostDocNow(t); d.Viewers != 1 {
		t.Fatalf("viewers %d", d.Viewers)
	}

	if err := s.SendInput(desktop.InputEvent{Kind: desktop.InputButton, X: 0.5, Y: 0.5, Down: true}); err != nil {
		t.Fatal(err)
	}
	s.SendInput(desktop.InputEvent{Kind: desktop.InputButton, X: 0.5, Y: 0.5})
	if err := s.TypeText(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	ev, typed := inj.snapshot()
	if len(ev) < 2 || ev[0] != "down" || ev[1] != "up" || len(typed) != 1 || typed[0] != "hello" {
		t.Fatalf("input %q typed %q", ev, typed)
	}

	// Nothing but the phone's own services is served.
	if _, err := conn.Open(ctx, "exec", map[string]any{"argv": []string{"id"}}); err == nil {
		t.Fatal("the phone's host served exec")
	}
	if _, err := hostd.Pair(ctx, conn, hostd.PairRequest{Name: "x"}); err == nil {
		t.Fatal("the phone's host issued a pairing token")
	}

	// The owner takes control away: the open stream turns view-only.
	if err := SetHostSessionControl(d.Sessions[0].ID, false); err != nil {
		t.Fatal(err)
	}
	if h := nextHello(t, s); h.Input {
		t.Fatalf("hello after control was taken away %+v", h)
	}

	// Disconnecting on the phone ends the session; the screen stops.
	if err := DisconnectHostSession(0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-conn.Context().Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not end")
	}
	waitDoc(t, "no sessions", func(d hostDoc) bool { return len(d.Sessions) == 0 && d.Viewers == 0 })
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if starts, stops := scr.counts(); starts >= 1 && stops >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the screen was not stopped")
		}
	}
	if !strings.Contains(l.lastState(), `"phase":"no_server"`) {
		t.Fatalf("listener state %s", l.lastState())
	}

	// The same device again is no longer new.
	req, out = login(t, l, addr, pw, device)
	if req.FirstSeen {
		t.Fatal("a known device is marked new")
	}
	DecideHostRequest(req.N, false, false)
	if r := <-out; r.err == nil {
		r.conn.Close()
		t.Fatal("a denied login connected")
	}

	StopHost()
	if d := hostDocNow(t); d.On || d.Phase != hostOff {
		t.Fatalf("state after stop %+v", d)
	}
	if err := PushScreenFrame([]byte{0, 0, 0, 1, 0x65}, 0); err == nil {
		t.Fatal("a frame was taken with host mode off")
	}
}

// Turning host mode off tells each viewer that the owner ended the session,
// so its app does not reconnect (as it would to a host that restarts).
func TestHostModeStopEndsSessionsForGood(t *testing.T) {
	_, _, l, addr := startPhoneHost(t)
	req, out := login(t, l, addr, hostDocNow(t).Password, t.TempDir())
	if err := DecideHostRequest(req.N, true, false); err != nil {
		t.Fatal(err)
	}
	r := <-out
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.conn.Close()
	waitDoc(t, "the session", func(d hostDoc) bool { return len(d.Sessions) == 1 })

	StopHost()
	select {
	case <-r.conn.Context().Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not end")
	}
	reason, ok := peer.ClosedByPeer(r.conn)
	if !ok || !hostd.OwnerEnded(reason) {
		t.Fatalf("closed by the host %v with %q; want a reason that stops reconnects", ok, reason)
	}
}

// A device the owner allowed logs in again without asking (a viewing phone
// whose app came back from the background), with the control it had; until
// the owner disconnects it. Another device still asks.
func TestHostModeReadmit(t *testing.T) {
	_, _, l, addr := startPhoneHost(t)
	pw := hostDocNow(t).Password
	device := t.TempDir()
	req, out := login(t, l, addr, pw, device)
	if err := DecideHostRequest(req.N, true, true); err != nil {
		t.Fatal(err)
	}
	r := <-out
	if r.err != nil {
		t.Fatal(r.err)
	}
	waitDoc(t, "the session", func(d hostDoc) bool { return len(d.Sessions) == 1 })
	r.conn.Close() // the app was suspended
	waitDoc(t, "no session", func(d hostDoc) bool { return len(d.Sessions) == 0 })

	quick := func() dialed {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		c, err := dial.Dial(ctx, addr, dial.Options{Password: pw, Dir: device})
		return dialed{c, err}
	}
	again := quick()
	if again.err != nil {
		t.Fatalf("the allowed device was not let in again: %v", again.err)
	}
	d := waitDoc(t, "the session again", func(d hostDoc) bool { return len(d.Sessions) == 1 })
	if !d.Sessions[0].Control || len(d.Requests) != 0 {
		t.Fatalf("readmitted %+v, requests %+v", d.Sessions, d.Requests)
	}
	select {
	case q := <-l.requests:
		t.Fatalf("the owner was asked again: %s", q)
	default:
	}

	// Another device still asks.
	req2, out2 := login(t, l, addr, pw, t.TempDir())
	DecideHostRequest(req2.N, false, false)
	if r := <-out2; r.err == nil {
		r.conn.Close()
		t.Fatal("a denied device connected")
	}

	// The owner disconnects it: next time it asks again.
	if err := DisconnectHostSession(0); err != nil {
		t.Fatal(err)
	}
	waitDoc(t, "no session", func(d hostDoc) bool { return len(d.Sessions) == 0 })
	again.conn.Close()
	req3, out3 := login(t, l, addr, pw, device)
	if req3.Identity != req.Identity {
		t.Fatalf("identity %s, want %s", req3.Identity, req.Identity)
	}
	DecideHostRequest(req3.N, false, false)
	if r := <-out3; r.err == nil {
		r.conn.Close()
		t.Fatal("a denied login connected")
	}
}

// The owner's readmission time: kept in the configuration directory,
// reported in the state document, and applied at once to a device that is
// away (ReadmitAlways: however long it was away).
func TestHostModeReadmitTime(t *testing.T) {
	_, _, l, addr := startPhoneHost(t)
	if m := HostReadmitMinutes(); m != 10 {
		t.Fatalf("default %d minutes, want 10", m)
	}
	for _, bad := range []int{-2, maxReadmitMinutes + 1} {
		if err := SetHostReadmit(bad); err == nil {
			t.Fatalf("%d minutes accepted", bad)
		}
	}
	pw := hostDocNow(t).Password
	req, out := login(t, l, addr, pw, t.TempDir())
	if err := DecideHostRequest(req.N, true, false); err != nil {
		t.Fatal(err)
	}
	r := <-out
	if r.err != nil {
		t.Fatal(r.err)
	}
	r.conn.Close()
	waitDoc(t, "no session", func(d hostDoc) bool { return len(d.Sessions) == 0 })
	run, err := runningHost()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	run.refreshReadmit(now)
	run.mu.Lock()
	a := run.readmit[req.Identity]
	run.mu.Unlock()
	// away puts the device back as away for 20 minutes. The host's own
	// refresh runs every second, and with the default 10 minutes it may
	// drop the device before the test sets a longer time: as the host
	// should, but then nothing is left to readmit.
	away := func() {
		run.mu.Lock()
		a.away = now.Add(-20 * time.Minute)
		run.readmit[req.Identity] = a
		run.mu.Unlock()
	}
	away()
	if _, ok := run.readmitted(req.Identity, now); ok {
		t.Fatal("readmitted after 20 minutes with the default 10")
	}
	for _, c := range []struct {
		minutes int
		ok      bool
	}{{30, true}, {ReadmitAlways, true}, {15, false}, {ReadmitAlways, false}} {
		if err := SetHostReadmit(c.minutes); err != nil {
			t.Fatal(err)
		}
		if c.minutes == 30 {
			away() // as it was when the time was set
		}
		want := c.minutes
		if m := HostReadmitMinutes(); m != want {
			t.Fatalf("set %d, read %d", c.minutes, m)
		}
		if d := hostDocNow(t); d.ReadmitMinutes != want {
			t.Fatalf("state document says %d minutes, want %d", d.ReadmitMinutes, want)
		}
		if _, ok := run.readmitted(req.Identity, now); ok != c.ok {
			t.Fatalf("%d minutes, away 20: readmitted %v, want %v", c.minutes, ok, c.ok)
		}
	}
	// A time that ran out dropped the device (15 minutes): choosing always
	// afterwards does not bring it back.
	SetHostReadmit(0)

	// Always: an allowed device stays readmitted however long it is away,
	// and the periodic refresh does not drop it.
	if err := SetHostReadmit(ReadmitAlways); err != nil {
		t.Fatal(err)
	}
	req2, out2 := login(t, l, addr, pw, t.TempDir())
	if err := DecideHostRequest(req2.N, true, false); err != nil {
		t.Fatal(err)
	}
	if r := <-out2; r.err != nil {
		t.Fatal(r.err)
	} else {
		r.conn.Close()
	}
	waitDoc(t, "no session", func(d hostDoc) bool { return len(d.Sessions) == 0 })
	now = time.Now()
	run.refreshReadmit(now)
	later := now.Add(90 * 24 * time.Hour)
	run.refreshReadmit(later)
	if _, ok := run.readmitted(req2.Identity, later); !ok {
		t.Fatal("not readmitted after 90 days with always")
	}
	SetHostReadmit(0)
	run.refreshReadmit(later)
	if _, ok := run.readmitted(req2.Identity, later); ok {
		t.Fatal("still readmitted after going back to 10 minutes")
	}
}

// Allowed without control, the session views only, whatever the injector
// could do; and a phone without an injector is view-only for everyone.
func TestHostModeViewOnly(t *testing.T) {
	_, inj, l, addr := startPhoneHost(t)
	pw := hostDocNow(t).Password
	req, out := login(t, l, addr, pw, t.TempDir())
	if err := DecideHostRequest(req.N, true, false); err != nil {
		t.Fatal(err)
	}
	r := <-out
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := desktop.Open(ctx, r.conn, desktop.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if h := s.Hello(); h.Input || h.InputError == "" {
		t.Fatalf("hello %+v", h)
	}
	if err := s.TypeText(ctx, "x"); err == nil {
		t.Fatal("typing worked without control")
	}
	if ev, typed := inj.snapshot(); len(ev) != 0 || len(typed) != 0 {
		t.Fatalf("input reached the phone: %q %q", ev, typed)
	}
	if d := hostDocNow(t); len(d.Sessions) != 1 || d.Sessions[0].Control {
		t.Fatalf("sessions %+v", d.Sessions)
	}

	// The accessibility service is switched off on the phone: the state
	// says so.
	inj.mu.Lock()
	inj.why = "the accessibility service is off"
	inj.mu.Unlock()
	if d := hostDocNow(t); d.Control || d.NoControl != "the accessibility service is off" {
		t.Fatalf("state %+v", d)
	}
	SetInputInjector(nil)
	if d := hostDocNow(t); d.Control || d.NoControl == "" {
		t.Fatalf("state %+v", d)
	}
}

func TestHostModeRegenerateAndOff(t *testing.T) {
	if err := RegenerateHostPassword(); err == nil {
		t.Fatal("regenerated with host mode off")
	}
	if err := DecideHostRequest(1, true, true); err == nil {
		t.Fatal("decided with host mode off")
	}
	startPhoneHost(t)
	before := hostDocNow(t).Password
	if err := RegenerateHostPassword(); err != nil {
		t.Fatal(err)
	}
	if after := hostDocNow(t).Password; after == before || after == "" {
		t.Fatalf("password %q -> %q", before, after)
	}
	if err := DecideHostRequest(99, true, true); err == nil {
		t.Fatal("decided a request that does not exist")
	}
	if !HostRunning() {
		t.Fatal("not running")
	}
	StopHost()
	if HostRunning() {
		t.Fatal("still running")
	}
	if err := DisconnectHostSession(0); err == nil {
		t.Fatal("disconnected with host mode off")
	}
}

// A phone without an input injector (the iOS app) does not offer control
// at all: the state says so and a login allowed "with control" views only.
// The encoder's name and the frame rate cap reach the viewer's Hello.
func TestHostModeNoInjectorAndScreenOptions(t *testing.T) {
	SetScreenOptions("videotoolbox", 30)
	t.Cleanup(func() { SetScreenOptions("mediacodec", 0) })
	_, _, l, addr := startPhoneHost(t)
	SetInputInjector(nil)
	d := hostDocNow(t)
	if d.Offered || d.Control {
		t.Fatalf("state %+v", d)
	}
	req, out := login(t, l, addr, d.Password, t.TempDir())
	if err := DecideHostRequest(req.N, true, true); err != nil {
		t.Fatal(err)
	}
	r := <-out
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.conn.Close()
	if d := waitDoc(t, "the session", func(d hostDoc) bool { return len(d.Sessions) == 1 }); d.Sessions[0].Control {
		t.Fatalf("control granted without an injector: %+v", d.Sessions)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := desktop.Open(ctx, r.conn, desktop.Options{FPS: 60})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if h := s.Hello(); h.Encoder != "videotoolbox" || h.FPS != 30 || h.Input {
		t.Fatalf("hello %+v", h)
	}
	SetInputInjector(&fakeInjector{})
	if d := hostDocNow(t); !d.Offered {
		t.Fatalf("state %+v", d)
	}
}

// The owner's own password for host mode: refused when weak, kept across
// starts, shown in the state, the only one that logs in; "" goes back to a
// temporary password.
func TestHostModeOwnPassword(t *testing.T) {
	_, _, l, addr := startPhoneHost(t)
	if d := hostDocNow(t); d.PasswordMode != "temporary" {
		t.Fatalf("mode %q", d.PasswordMode)
	}
	temp := hostDocNow(t).Password
	if err := SetHostFixedPassword("password"); err == nil {
		t.Fatal("a weak password was accepted")
	}
	if err := SetHostFixedPassword("Garden-42-Ok"); err != nil {
		t.Fatal(err)
	}
	d := hostDocNow(t)
	if d.PasswordMode != "fixed" || d.Password != "Garden-42-Ok" {
		t.Fatalf("after setting: %+v", d)
	}
	req, out := login(t, l, addr, "Garden-42-Ok", t.TempDir())
	if err := DecideHostRequest(req.N, true, false); err != nil {
		t.Fatal(err)
	}
	if r := <-out; r.err != nil {
		t.Fatalf("the own password: %v", r.err)
	} else {
		r.conn.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := dial.Dial(ctx, addr, dial.Options{Password: temp, Dir: t.TempDir()}); err == nil {
		t.Fatal("the old temporary password still logs in")
	}
	// Kept across a restart of host mode.
	StopHost()
	if err := StartHost(); err != nil {
		t.Fatal(err)
	}
	waitDoc(t, "the host again", func(d hostDoc) bool { return d.On && d.PasswordMode == "fixed" && d.Password != "" })
	if err := SetHostFixedPassword(""); err != nil {
		t.Fatal(err)
	}
	if d := hostDocNow(t); d.PasswordMode != "temporary" || d.Password == "" || auth.NormalizePassword(d.Password) == auth.NormalizePassword("Garden-42-Ok") {
		t.Fatalf("back to temporary: %+v", d)
	}
}

// The own password saved by another process sharing the configuration
// directory (iOS: the app, while the broadcast extension runs the host):
// ReloadHostPassword gives it to the running host, and going back to a
// temporary password the same way.
func TestHostModeReloadOwnPassword(t *testing.T) {
	_, _, l, addr := startPhoneHost(t)
	if err := ReloadHostPassword(); err != nil {
		t.Fatal(err)
	}
	temp := hostDocNow(t).Password
	if d := hostDocNow(t); d.PasswordMode != "temporary" || temp == "" {
		t.Fatalf("before: %+v", d)
	}
	dir, err := configDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, hostPasswordFile)
	// What SetHostFixedPassword in the other process leaves behind.
	if err := os.WriteFile(path, []byte("Garden-42-Ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if d := hostDocNow(t); d.Password != temp {
		t.Fatalf("applied before the reload: %+v", d)
	}
	if err := ReloadHostPassword(); err != nil {
		t.Fatal(err)
	}
	if d := hostDocNow(t); d.PasswordMode != "fixed" || d.Password != "Garden-42-Ok" {
		t.Fatalf("after the reload: %+v", d)
	}
	if err := ReloadHostPassword(); err != nil { // unchanged: nothing to do
		t.Fatal(err)
	}
	req, out := login(t, l, addr, "Garden-42-Ok", t.TempDir())
	if err := DecideHostRequest(req.N, true, false); err != nil {
		t.Fatal(err)
	}
	if r := <-out; r.err != nil {
		t.Fatalf("the own password: %v", r.err)
	} else {
		r.conn.Close()
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := ReloadHostPassword(); err != nil {
		t.Fatal(err)
	}
	if d := hostDocNow(t); d.PasswordMode != "temporary" || d.Password == "" || d.Password == "Garden-42-Ok" {
		t.Fatalf("back to temporary: %+v", d)
	}
	// Off: nothing to apply, no error.
	StopHost()
	if err := ReloadHostPassword(); err != nil {
		t.Fatal(err)
	}
}

// refusingScreen is a native screen that cannot start, saying why.
type refusingScreen struct{ why string }

func (r refusingScreen) StartScreen(maxSize, fps int, bitrate int64) error { return errors.New(r.why) }
func (refusingScreen) StopScreen()                                         {}
func (refusingScreen) RequestKeyframe()                                    {}
func (refusingScreen) SetBitrate(int64)                                    {}

// The Android app's "not started yet" is marked as waiting for the owner
// (viewers are told so), its words unchanged; another failure is not.
func TestScreenWaitsForOwner(t *testing.T) {
	t.Cleanup(func() { SetScreenSource(nil) })
	const why = "java.lang.IllegalStateException: the phone's owner has not started screen sharing yet"
	SetScreenSource(refusingScreen{why})
	if err := (screenProxy{}).StartScreen(1920, 60, 1e6); !errors.Is(err, desktop.ErrWaitingForOwner) || err.Error() != why {
		t.Fatalf("%v", err)
	}
	SetScreenSource(refusingScreen{"the encoder failed"})
	if err := (screenProxy{}).StartScreen(1920, 60, 1e6); err == nil || errors.Is(err, desktop.ErrWaitingForOwner) {
		t.Fatalf("another failure: %v", err)
	}
}
