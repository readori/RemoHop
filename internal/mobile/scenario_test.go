package mobile

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/svc/desktop"
	"github.com/readori/RemoHop/internal/svc/desktop/h264test"
	"github.com/readori/RemoHop/internal/svc/sysinfo"
)

// The connection lifecycle through the phone apps' gateway (the page's API
// and its desktop socket, as app.js and desktop.js use them), for each kind
// of host that can run in-process:
//
//   - "desktop": a host daemon that asks its owner about every login and
//     lets them choose view only or control (the desktop app's built-in
//     host and the Windows service's front end decide this way), with a
//     provided screen;
//   - "phone": the phone's own host mode (Android; iOS shares it without
//     an input injector), with a fake screen and injector.
//
// Every wait has a deadline: a step that hangs fails the test.

// scenarioHost is a host kind the scenarios run against.
type scenarioHost interface {
	addr() string
	password() string
	// pending lists the requests waiting for the owner.
	pending() []int
	// answer answers request n.
	answer(n int, allow, control bool) error
	// sessions lists the connected sessions: id -> has control.
	sessions() map[int]bool
	setControl(id int, control bool) error
	end(id int) error
	// injected counts the input events that reached the device.
	injected() int
	// screenSize is the picture's size in the hello.
	screenSize() (int, int)
}

// --- the "desktop" kind -----------------------------------------------------

type deskHost struct {
	h      *hostd.Host
	screen *desktop.Screen
	src    *pushSource
	inj    *countInput
}

// pushSource is a provided screen's source that pushes a key frame and then
// deltas while it runs.
type pushSource struct {
	w, h   int
	screen func() *desktop.Screen
	mu     sync.Mutex
	stop   chan struct{}
	key    bool
}

func (p *pushSource) StartScreen(maxSize, fps int, bitrate int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stop != nil {
		close(p.stop)
	}
	stop := make(chan struct{})
	p.stop, p.key = stop, true
	scr := p.screen()
	go func() {
		scr.PushFrame(h264test.Config(p.w, p.h), 0)
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
			}
			p.mu.Lock()
			key := p.key
			p.key = false
			p.mu.Unlock()
			nal := h264test.Delta(200)
			if key {
				nal = h264test.IDR(2000)
			}
			scr.PushFrame(h264test.AnnexB(nal), time.Now().UnixMicro())
		}
	}()
	return nil
}

func (p *pushSource) StopScreen() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stop != nil {
		close(p.stop)
		p.stop = nil
	}
}

func (p *pushSource) RequestKeyframe() { p.mu.Lock(); p.key = true; p.mu.Unlock() }
func (p *pushSource) SetBitrate(int64) {}

type countInput struct {
	mu sync.Mutex
	n  int
}

func (c *countInput) Unavailable() string { return "" }
func (c *countInput) Inject(desktop.InputEvent) error {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return nil
}
func (c *countInput) TypeText(string) error { return c.Inject(desktop.InputEvent{}) }
func (c *countInput) ReleaseAll()           {}
func (c *countInput) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// startDeskHost runs the "desktop" kind in dir (a new one if empty), on
// listen ("127.0.0.1:0" if empty). stop ends it, as a host process ends.
func startDeskHost(t *testing.T, dir, listen string, ask time.Duration) (*deskHost, func()) {
	t.Helper()
	return startDeskHostSized(t, dir, listen, ask, 1280, 720)
}

// startDeskHostSized is startDeskHost with a picture of w x h.
func startDeskHostSized(t *testing.T, dir, listen string, ask time.Duration, w, hh int) (*deskHost, func()) {
	t.Helper()
	if dir == "" {
		dir = t.TempDir()
	}
	if listen == "" {
		listen = "127.0.0.1:0"
	}
	d := &deskHost{src: &pushSource{w: w, h: hh}, inj: &countInput{}}
	d.screen = desktop.NewScreen(desktop.ScreenConfig{Source: d.src, Input: d.inj, Encoder: "test"})
	d.src.screen = func() *desktop.Screen { return d.screen }
	d.screen.SetScreenInfo(w, hh, 0)
	reg := peer.HostServices.Wrapped(func(_ string, h peer.Handler) peer.Handler { return h })
	reg.Handle(desktop.ServiceName, d.screen.Serve)
	// A desktop's host has a display, whatever the test machine has.
	reg.Handle("sysinfo", sysinfo.Handler(func(i *sysinfo.Info) { i.Display = true }))
	var h *hostd.Host
	var err error
	for i := 0; ; i++ {
		// A restarted host takes its port back; the old socket may take a
		// moment to go.
		h, err = hostd.New(hostd.Config{Dir: dir, Listen: listen, Locals: func() []netip.Addr { return nil },
			Password: hostPassword, NoPairing: true, AskTimeout: ask, Services: reg,
			Overrides: &hostd.Overrides{AskAll: true}})
		if err == nil || i == 40 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	d.h = h
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			<-done
			d.screen.Close()
		})
	}
	t.Cleanup(stop)
	t.Cleanup(StopGateway) // runs first
	return d, stop
}

func (d *deskHost) addr() string     { return d.h.Addr().String() }
func (d *deskHost) password() string { return hostPassword }
func (d *deskHost) pending() []int {
	var out []int
	for _, p := range d.h.Pending() {
		out = append(out, p.N)
	}
	return out
}
func (d *deskHost) answer(n int, allow, control bool) error {
	fs := []perm.Feature{perm.Screen, perm.Info}
	if control {
		fs = append(fs, perm.Input)
	}
	for _, p := range d.h.Pending() {
		if p.N == n && len(p.Access) > 0 {
			return d.h.Decide(n, allow)
		}
	}
	return d.h.DecideWith(n, allow, fs)
}
func (d *deskHost) sessions() map[int]bool {
	m := map[int]bool{}
	for _, s := range d.h.Sessions() {
		all, fs := s.Features()
		m[s.ID()] = all || slices.Contains(fs, perm.Input)
	}
	return m
}
func (d *deskHost) setControl(id int, control bool) error {
	fs := []perm.Feature{perm.Screen, perm.Info}
	if control {
		fs = append(fs, perm.Input)
	}
	return d.h.SetSessionFeatures(id, false, fs)
}
func (d *deskHost) end(id int) error       { return d.h.Disconnect(id, hostd.ReasonDisconnectedAtHost) }
func (d *deskHost) injected() int          { return d.inj.count() }
func (d *deskHost) screenSize() (int, int) { return d.src.w, d.src.h }

// --- the "phone" kind -------------------------------------------------------

type phoneHost struct {
	inj  *fakeInjector
	scr  *fakeScreen
	addr string
}

func startPhoneScenario(t *testing.T, ask time.Duration) *phoneHost {
	t.Helper()
	scr, inj, _, addr := startPhoneHostWith(t, func(c *hostd.Config) {
		if ask > 0 {
			c.AskTimeout = ask
		}
	})
	SetHostScreenSharing(true)
	t.Cleanup(StopGateway)
	return &phoneHost{inj: inj, scr: scr, addr: addr}
}

type phoneKind struct{ *phoneHost }

func (p phoneKind) addr() string     { return p.phoneHost.addr }
func (p phoneKind) password() string { d, _ := HostStateJSON(); return docOf(d).Password }
func (p phoneKind) pending() []int {
	d, _ := HostStateJSON()
	var out []int
	for _, r := range docOf(d).Requests {
		out = append(out, r.N)
	}
	return out
}
func (p phoneKind) answer(n int, allow, control bool) error {
	return DecideHostRequest(n, allow, control)
}
func (p phoneKind) sessions() map[int]bool {
	d, _ := HostStateJSON()
	m := map[int]bool{}
	for _, s := range docOf(d).Sessions {
		m[s.ID] = s.Control
	}
	return m
}
func (p phoneKind) setControl(id int, control bool) error { return SetHostSessionControl(id, control) }
func (p phoneKind) end(id int) error                      { return DisconnectHostSession(id) }
func (p phoneKind) injected() int                         { ev, typed := p.inj.snapshot(); return len(ev) + len(typed) }
func (p phoneKind) screenSize() (int, int)                { return p.scr.w, p.scr.h }

func docOf(s string) hostDoc {
	var d hostDoc
	json.Unmarshal([]byte(s), &d)
	return d
}

// --- the page's side ------------------------------------------------------

// raw calls the API and returns the status and body, whatever they are.
func (c *freshClient) raw(method, path string, body any) (int, string) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+"api/v1/"+path, rd)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-RemoHop-Session", c.sid)
	req.Header.Set("X-RemoHop-CSRF", c.csrf)
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

type attemptDoc struct {
	Attempt string
	State   string
	Notice  string
	Error   *struct{ Code, Message string }
	Conn    *struct{ Key string }
}

// startConnect starts the page's connect flow and returns the attempt.
func (c *freshClient) startConnect(target, password string) attemptDoc {
	c.t.Helper()
	var att attemptDoc
	c.call("POST", "connect", map[string]any{"target": target, "password": password}, &att)
	return att
}

// settle polls attempt id until it is no longer dialing, within d.
func (c *freshClient) settle(id string, d time.Duration) attemptDoc {
	c.t.Helper()
	var att attemptDoc
	for end := time.Now().Add(d); ; time.Sleep(50 * time.Millisecond) {
		c.call("GET", "connect/"+id, nil, &att)
		if att.State != "dialing" && att.State != "waiting_approval" {
			return att
		}
		if time.Now().After(end) {
			c.t.Fatalf("the connect attempt hangs: %+v", att)
		}
	}
}

// deskSock is the page's desktop socket.
type deskSock struct {
	t  *testing.T
	ws *websocket.Conn
	ch chan deskMsg
}

type deskMsg struct {
	Type     string `json:"type"`
	Reason   string `json:"reason"`
	Code     string `json:"code"`
	Error    string `json:"error"`
	Input    bool   `json:"input"`
	InputErr string `json:"input_error"`
	ViewOnly bool   `json:"view_only"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	video    bool
	closed   error
}

func (c *freshClient) openDesktop(key string, viewOnly bool) *deskSock {
	c.t.Helper()
	var tk struct{ Ticket string }
	c.call("POST", "ticket", map[string]string{"purpose": "ws"}, &tk)
	u, _ := url.Parse(c.base)
	q := url.Values{"t": {tk.Ticket}, "c": {key}, "decode": {"h264"}, "view_only": {"0"}}
	if viewOnly {
		q.Set("view_only", "1")
	}
	cfg, err := websocket.NewConfig("ws://"+u.Host+u.Path+"api/v1/desktop/ws?"+q.Encode(), "http://"+u.Host)
	if err != nil {
		c.t.Fatal(err)
	}
	ws, err := websocket.DialConfig(cfg)
	if err != nil {
		c.t.Fatal(err)
	}
	d := &deskSock{t: c.t, ws: ws, ch: make(chan deskMsg, 256)}
	go func() {
		defer close(d.ch)
		for {
			var b []byte
			if err := websocket.Message.Receive(ws, &b); err != nil {
				d.ch <- deskMsg{Type: "closed", closed: err}
				return
			}
			var m deskMsg
			if len(b) > 0 && b[0] == 'V' {
				m.video = true
				m.Type = "video"
			} else if json.Unmarshal(b, &m) != nil {
				continue
			}
			select {
			case d.ch <- m:
			default: // video the test does not read
			}
		}
	}()
	c.t.Cleanup(func() { ws.Close() })
	return d
}

// next returns the next message of one of types, within d; others are
// skipped.
func (d *deskSock) next(dur time.Duration, types ...string) deskMsg {
	d.t.Helper()
	timer := time.After(dur)
	var seen []string
	for {
		select {
		case m, ok := <-d.ch:
			if !ok {
				d.t.Fatalf("the desktop socket closed while waiting for %v (saw %v)", types, seen)
			}
			if slices.Contains(types, m.Type) {
				return m
			}
			if m.Type != "video" && m.Type != "stats" {
				seen = append(seen, m.Type+":"+m.Code+m.Reason)
			}
			if m.Type == "closed" {
				d.t.Fatalf("the desktop socket closed while waiting for %v (saw %v)", types, seen)
			}
		case <-timer:
			d.t.Fatalf("no %v within %v (saw %v)", types, dur, seen)
		}
	}
}

func (d *deskSock) send(m map[string]any) {
	b, _ := json.Marshal(m)
	websocket.Message.Send(d.ws, string(b))
}

func (d *deskSock) close() { d.ws.Close() }

// waitFor polls cond within d.
func waitFor(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(d); !cond(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out after %v waiting for %s", d, what)
		}
	}
}

func onePending(t *testing.T, h scenarioHost) int {
	t.Helper()
	var p []int
	waitFor(t, "a request at the host", 15*time.Second, func() bool { p = h.pending(); return len(p) > 0 })
	if len(p) != 1 {
		t.Fatalf("%d requests at the host, want 1: %v", len(p), p)
	}
	return p[0]
}

func oneSession(t *testing.T, h scenarioHost) (id int, control bool) {
	t.Helper()
	var s map[int]bool
	waitFor(t, "one session at the host", 15*time.Second, func() bool { s = h.sessions(); return len(s) == 1 })
	for id, c := range s {
		return id, c
	}
	return 0, false
}

// connectAllowed connects the page to h, the owner allowing it with control
// or not, and returns the session's key.
func connectAllowed(t *testing.T, c *freshClient, h scenarioHost, control bool) string {
	t.Helper()
	att := c.startConnect(h.addr(), h.password())
	if err := h.answer(onePending(t, h), true, control); err != nil {
		t.Fatal(err)
	}
	return connected(t, c, att)
}

// connectAgain connects the page to h once more, answering for the owner
// if the host asks (a phone lets a device it allowed back in by itself).
func connectAgain(t *testing.T, c *freshClient, h scenarioHost, control bool) string {
	t.Helper()
	att := c.startConnect(h.addr(), h.password())
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if p := h.pending(); len(p) == 1 {
			if err := h.answer(p[0], true, control); err != nil {
				t.Fatal(err)
			}
			break
		}
		var a attemptDoc
		c.call("GET", "connect/"+att.Attempt, nil, &a)
		if a.State != "dialing" && a.State != "waiting_approval" || time.Now().After(end) {
			break
		}
	}
	return connected(t, c, att)
}

func connected(t *testing.T, c *freshClient, att attemptDoc) string {
	t.Helper()
	att = c.settle(att.Attempt, 15*time.Second)
	if att.State != "connected" || att.Conn == nil {
		t.Fatalf("allowed connect: %+v %+v", att, att.Error)
	}
	return att.Conn.Key
}

// picture opens the desktop on key and checks the hello and the first
// frames; it returns the socket and the hello.
func picture(t *testing.T, c *freshClient, h scenarioHost, key string) (*deskSock, deskMsg) {
	t.Helper()
	d := c.openDesktop(key, false)
	if m := d.next(5*time.Second, "waiting", "hello"); m.Type != "waiting" {
		t.Fatalf("first message %+v, want waiting", m)
	}
	hello := d.next(20*time.Second, "hello", "end")
	if hello.Type != "hello" {
		t.Fatalf("no picture: %+v", hello)
	}
	if w, hh := h.screenSize(); hello.Width != w || hello.Height != hh {
		t.Fatalf("hello %dx%d, want this host's %dx%d", hello.Width, hello.Height, w, hh)
	}
	d.next(10*time.Second, "video")
	return d, hello
}

type scenarioKind struct {
	name  string
	start func(t *testing.T, ask time.Duration) scenarioHost
}

var scenarioKinds = []scenarioKind{
	{"desktop", func(t *testing.T, ask time.Duration) scenarioHost {
		initDir(t)
		h, _ := startDeskHost(t, "", "", ask)
		return h
	}},
	{"phone", func(t *testing.T, ask time.Duration) scenarioHost {
		return phoneKind{startPhoneScenario(t, ask)}
	}},
}

func eachKind(t *testing.T, ask time.Duration, f func(t *testing.T, h scenarioHost, c *freshClient)) {
	for _, k := range scenarioKinds {
		t.Run(k.name, func(t *testing.T) {
			h := k.start(t, ask)
			f(t, h, pageOn(t))
		})
	}
}

// --- the scenarios ----------------------------------------------------------

// Approve with control: the picture comes, input reaches the device, and
// the session shows on both sides. Deny: the page is told no.
func TestScenarioApproveDeny(t *testing.T) {
	eachKind(t, 0, func(t *testing.T, h scenarioHost, c *freshClient) {
		// Denied first: a phone lets a device it allowed come back
		// without asking for a while (TestScenarioSilentReadmission).
		att := c.startConnect(h.addr(), h.password())
		if err := h.answer(onePending(t, h), false, false); err != nil {
			t.Fatal(err)
		}
		att = c.settle(att.Attempt, 15*time.Second)
		if att.State != "failed" || att.Error == nil || att.Error.Code != "denied" {
			t.Fatalf("denied connect: %+v %+v", att, att.Error)
		}
		if len(c.states()) != 0 || len(h.sessions()) != 0 {
			t.Fatalf("after a denial: page %+v, host %v", c.states(), h.sessions())
		}

		key := connectAllowed(t, c, h, true)
		if _, control := oneSession(t, h); !control {
			t.Fatal("allowed with control, the host session has none")
		}
		d, hello := picture(t, c, h, key)
		if !hello.Input || hello.ViewOnly {
			t.Fatalf("hello %+v, want input", hello)
		}
		before := h.injected()
		d.send(map[string]any{"type": "button", "button": 0, "down": true, "x": 0.5, "y": 0.5})
		d.send(map[string]any{"type": "button", "button": 0, "down": false, "x": 0.5, "y": 0.5})
		waitFor(t, "input at the device", 5*time.Second, func() bool { return h.injected() >= before+2 })
		d.close()
		c.call("POST", "disconnect", map[string]string{"c": key}, nil)
		waitFor(t, "the session to end at the host", 10*time.Second, func() bool { return len(h.sessions()) == 0 })
	})
}

// Nobody answers: the page is told at the host's deadline; an answer after
// it is refused and lets nothing in.
func TestScenarioTimeoutAndLateAnswer(t *testing.T) {
	eachKind(t, 1500*time.Millisecond, func(t *testing.T, h scenarioHost, c *freshClient) {
		start := time.Now()
		att := c.startConnect(h.addr(), h.password())
		n := onePending(t, h)
		att = c.settle(att.Attempt, 10*time.Second)
		if att.State != "failed" || att.Error == nil || att.Error.Code != "denied" {
			t.Fatalf("unanswered connect: %+v %+v", att, att.Error)
		}
		if took := time.Since(start); took > 6*time.Second {
			t.Fatalf("the page was told after %v", took)
		}
		if err := h.answer(n, true, true); err == nil {
			t.Fatal("a late answer was taken")
		}
		if len(h.pending()) != 0 || len(h.sessions()) != 0 || len(c.states()) != 0 {
			t.Fatalf("after a late answer: host %v %v, page %+v", h.pending(), h.sessions(), c.states())
		}
	})
}

// The page gives up while the owner is asked (Cancel): the request leaves
// the host's screen at once, not when the connection times out.
func TestScenarioClientGivesUp(t *testing.T) {
	eachKind(t, 0, func(t *testing.T, h scenarioHost, c *freshClient) {
		att := c.startConnect(h.addr(), h.password())
		n := onePending(t, h)
		c.call("DELETE", "connect/"+att.Attempt, nil, nil)
		waitFor(t, "the request to leave the host", 5*time.Second, func() bool { return len(h.pending()) == 0 })
		if err := h.answer(n, true, true); err == nil {
			t.Fatal("an answer to a request the page gave up was taken")
		}
		if att = c.settle(att.Attempt, 5*time.Second); att.State != "canceled" {
			t.Fatalf("after Cancel: %+v", att)
		}
		if len(h.sessions()) != 0 || len(c.states()) != 0 {
			t.Fatalf("after Cancel: host %v, page %+v", h.sessions(), c.states())
		}
	})
}

// Connect again for the same host while the first request waits (the
// app's web view was recreated and the user tapped Connect again): the
// first request leaves the owner's screen, so the owner is never left with
// a second one from the same device that nobody waits for, and the page
// ends with one session.
func TestScenarioSecondRequestSameDevice(t *testing.T) {
	eachKind(t, 0, func(t *testing.T, h scenarioHost, c *freshClient) {
		a1 := c.startConnect(h.addr(), h.password())
		n1 := onePending(t, h)
		a2 := c.startConnect(h.addr(), h.password())
		var p []int
		waitFor(t, "the second request alone at the host", 10*time.Second, func() bool {
			p = h.pending()
			return len(p) == 1 && p[0] != n1
		})
		if a1 = c.settle(a1.Attempt, 5*time.Second); a1.State != "canceled" {
			t.Fatalf("the first attempt: %+v", a1)
		}
		if err := h.answer(p[0], true, true); err != nil {
			t.Fatal(err)
		}
		if a2 = c.settle(a2.Attempt, 15*time.Second); a2.State != "connected" {
			t.Fatalf("the second attempt: %+v %+v", a2, a2.Error)
		}
		if s := c.states(); len(s) != 1 || s[0].State != "connected" {
			t.Fatalf("page sessions %+v", s)
		}
		waitFor(t, "one session at the host", 10*time.Second, func() bool { return len(h.sessions()) == 1 })
		time.Sleep(500 * time.Millisecond)
		if len(h.pending()) != 0 {
			t.Fatalf("requests left at the host: %v", h.pending())
		}
	})
}

// Another device asks while this page's request waits: each answer reaches
// the one it is for.
func TestScenarioTwoDevices(t *testing.T) {
	eachKind(t, 0, func(t *testing.T, h scenarioHost, c *freshClient) {
		att := c.startConnect(h.addr(), h.password())
		mine := onePending(t, h)
		other := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			conn, err := dial.Dial(ctx, h.addr(), dial.Options{Dir: t.TempDir(), Password: h.password()})
			if err == nil {
				conn.Close()
			}
			other <- err
		}()
		var p []int
		waitFor(t, "the other device's request", 10*time.Second, func() bool { p = h.pending(); return len(p) == 2 })
		theirs := p[0] + p[1] - mine
		if err := h.answer(theirs, false, false); err != nil {
			t.Fatal(err)
		}
		if err := <-other; auth.CodeOf(err) != auth.CodeDenied {
			t.Fatalf("the other device, denied: %v", err)
		}
		if err := h.answer(mine, true, false); err != nil {
			t.Fatal(err)
		}
		if att = c.settle(att.Attempt, 15*time.Second); att.State != "connected" {
			t.Fatalf("this page, allowed: %+v %+v", att, att.Error)
		}
	})
}

// View only, then Request control: denied keeps it view only and says so;
// allowed gives input, which the open picture learns with a new hello.
// The owner takes control away mid-session: a new hello without input.
func TestScenarioRequestAndRevokeControl(t *testing.T) {
	eachKind(t, 0, func(t *testing.T, h scenarioHost, c *freshClient) {
		key := connectAllowed(t, c, h, false)
		id, control := oneSession(t, h)
		if control {
			t.Fatal("allowed view only, the session has control")
		}
		d, hello := picture(t, c, h, key)
		if hello.Input {
			t.Fatalf("view-only hello %+v", hello)
		}
		ask := func() chan error {
			out := make(chan error, 1)
			go func() {
				code, body := c.raw("POST", "access", map[string]any{"c": key, "features": []string{"input"}})
				if code != 200 {
					out <- fmt.Errorf("%d %s", code, body)
					return
				}
				out <- nil
			}()
			return out
		}
		// Denied: the page's call fails (409 access_refused).
		out := ask()
		n := onePending(t, h)
		if err := h.answer(n, false, false); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-out:
			if err == nil || !strings.Contains(err.Error(), "access_refused") {
				t.Fatalf("denied Request control: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a denied Request control hangs")
		}
		if _, control := oneSession(t, h); control {
			t.Fatal("denied, but the session got control")
		}
		// Allowed (after the cooldown a refusal sets).
		time.Sleep(10 * time.Second)
		out = ask()
		if err := h.answer(onePending(t, h), true, true); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-out:
			if err != nil {
				t.Fatalf("allowed Request control: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("an allowed Request control hangs")
		}
		if m := d.next(10*time.Second, "hello"); !m.Input {
			t.Fatalf("hello after control was allowed %+v", m)
		}
		if _, control := oneSession(t, h); !control {
			t.Fatal("allowed, but the host session has no control")
		}
		// Revoked.
		if err := h.setControl(id, false); err != nil {
			t.Fatal(err)
		}
		if m := d.next(10*time.Second, "hello"); m.Input {
			t.Fatalf("hello after control was taken away %+v", m)
		}
		before := h.injected()
		d.send(map[string]any{"type": "key", "code": "KeyA", "down": true})
		time.Sleep(300 * time.Millisecond)
		if h.injected() != before {
			t.Fatal("input reached the device after control was taken away")
		}
	})
}

// The owner ends the session: the picture says the host ended it, the
// page's session is over (no reconnection, nothing asked at the host).
func TestScenarioHostEnds(t *testing.T) {
	eachKind(t, 0, func(t *testing.T, h scenarioHost, c *freshClient) {
		key := connectAllowed(t, c, h, true)
		id, _ := oneSession(t, h)
		d, _ := picture(t, c, h, key)
		if err := h.end(id); err != nil {
			t.Fatal(err)
		}
		if m := d.next(10*time.Second, "end"); m.Code != "host_disconnected" {
			t.Fatalf("end %+v, want host_disconnected", m)
		}
		s := c.waitState(key, "failed", 10*time.Second)
		if s.Error == nil || s.Error.Code != "host_disconnected" {
			t.Fatalf("page state %+v", s)
		}
		time.Sleep(2 * time.Second)
		if len(h.pending()) != 0 || len(h.sessions()) != 0 {
			t.Fatalf("after the host ended it: requests %v, sessions %v", h.pending(), h.sessions())
		}
		// The picture socket opened now says so too, and does not hang.
		d2 := c.openDesktop(key, false)
		if m := d2.next(5*time.Second, "end", "hello"); m.Type != "end" {
			t.Fatalf("desktop after the host ended the session: %+v", m)
		}
	})
}

// The network drops: the page's picture says so (conn_lost), the session
// comes back by itself (asking the owner again where the host asks every
// time), with the control it had, and the picture opens again.
func TestScenarioDropAndReconnect(t *testing.T) {
	eachKind(t, 0, func(t *testing.T, h scenarioHost, c *freshClient) {
		key := connectAllowed(t, c, h, true)
		d, _ := picture(t, c, h, key)
		before := c.reconnects(key)
		DropSessionsForTest()
		if m := d.next(10*time.Second, "end"); m.Code != "conn_lost" {
			t.Fatalf("end %+v, want conn_lost", m)
		}
		// The host asks again, or lets the device it allowed back in.
		var s []connState
		waitFor(t, "the session back", 20*time.Second, func() bool {
			if p := h.pending(); len(p) == 1 {
				h.answer(p[0], true, true)
			}
			s = c.states()
			return len(s) == 1 && s[0].State == "connected" && s[0].Reconnects > before
		})
		if _, control := oneSession(t, h); !control {
			t.Fatal("the session came back without control")
		}
		_, hello := picture(t, c, h, key)
		if !hello.Input {
			t.Fatalf("hello after the reconnect %+v, want input", hello)
		}
	})
}

// The app goes to the background (the gateway's listener is paused, as the
// apps do) and comes back: the session and picture are there again.
func TestScenarioBackgroundAndBack(t *testing.T) {
	eachKind(t, 0, func(t *testing.T, h scenarioHost, c *freshClient) {
		key := connectAllowed(t, c, h, true)
		d, _ := picture(t, c, h, key)
		PauseGateway()
		time.Sleep(300 * time.Millisecond)
		if _, err := EnsureGateway(); err != nil {
			t.Fatal(err)
		}
		CheckSessions()
		d.close()
		c.waitState(key, "connected", 10*time.Second)
		picture(t, c, h, key)
		if len(h.pending()) != 0 {
			t.Fatalf("coming back asked the host's owner: %v", h.pending())
		}
	})
}

// Two hosts in one page: the picture of each is its own, switching back
// and forth.
func TestScenarioSwitchHosts(t *testing.T) {
	ph := phoneKind{startPhoneScenario(t, 0)}
	dh, _ := startDeskHost(t, "", "", 0)
	c := pageOn(t)
	kp := connectAllowed(t, c, ph, true)
	kd := connectAllowed(t, c, dh, true)
	for i := 0; i < 2; i++ {
		d, _ := picture(t, c, ph, kp)
		d.close()
		d, _ = picture(t, c, dh, kd)
		d.close()
	}
}

// The host restarts (a new process with the same identity and address, as
// a service or the desktop app after an update): the page's session comes
// back once the owner allows it again.
func TestScenarioHostRestart(t *testing.T) {
	initDir(t)
	dir := t.TempDir()
	h, stop := startDeskHost(t, dir, "", 0)
	addr := h.addr()
	c := pageOn(t)
	key := connectAllowed(t, c, h, true)
	d, _ := picture(t, c, h, key)
	stop()
	if m := d.next(10*time.Second, "end"); m.Code != "conn_lost" {
		t.Fatalf("end %+v, want conn_lost", m)
	}
	c.waitState(key, "reconnecting", 10*time.Second)
	h2, _ := startDeskHost(t, dir, addr, 0)
	waitFor(t, "the session back", 45*time.Second, func() bool {
		if p := h2.pending(); len(p) == 1 {
			h2.answer(p[0], true, true)
		}
		s := c.states()
		return len(s) == 1 && s[0].State == "connected"
	})
	picture(t, c, h2, key)
}

// The phone host's silent readmission (unattended: the owner allows a
// device once and it comes back on its own while host mode runs), with and
// without control: a drop brings the session back without asking, with
// what the owner gave.
func TestScenarioSilentReadmission(t *testing.T) {
	for _, control := range []bool{true, false} {
		t.Run(fmt.Sprintf("control=%v", control), func(t *testing.T) {
			h := phoneKind{startPhoneScenario(t, 0)}
			// The host lists a login before it tells the phone's code:
			// stretch that moment, in which nothing may be shown to the
			// owner yet.
			testHookApproval = func() { time.Sleep(300 * time.Millisecond) }
			t.Cleanup(func() { testHookApproval = nil })
			if err := SetHostReadmit(ReadmitAlways); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { SetHostReadmit(0) })
			c := pageOn(t)
			key := connectAllowed(t, c, h, control)
			for i := 0; i < 2; i++ {
				before := c.reconnects(key)
				DropSessionsForTest()
				waitFor(t, "the session back", 20*time.Second, func() bool {
					if p := h.pending(); len(p) > 0 {
						t.Fatalf("the owner was asked again: %v", p)
					}
					s := c.states()
					return len(s) == 1 && s[0].State == "connected" && s[0].Reconnects > before
				})
				if _, got := oneSession(t, h); got != control {
					t.Fatalf("readmitted with control %v, want %v", got, control)
				}
				_, hello := picture(t, c, h, key)
				if hello.Input != control {
					t.Fatalf("hello after readmission %+v, want input %v", hello, control)
				}
			}
		})
	}
}

// The paired-token path: a host that pairs (remohop host without --no-pairing),
// paired from the app, connects with the token alone, and after a drop
// comes back with it; the password path is TestScenarioApproveDeny's.
func TestScenarioPairedToken(t *testing.T) {
	initDir(t)
	addr := startHost(t)
	if r := pairJSON(t, addr, hostPassword, "lab"); !r.OK {
		t.Fatalf("pair: %+v", r)
	}
	c := pageOn(t)
	att := c.startConnect("lab", "")
	if att = c.settle(att.Attempt, 15*time.Second); att.State != "connected" {
		t.Fatalf("connect with the pairing: %+v %+v", att, att.Error)
	}
	c.dropAndWait(att.Conn.Key, 20*time.Second)
	c.listFiles(att.Conn.Key)
	if strings.Contains(att.Notice, hostPassword) {
		t.Fatal("the password shows in a notice")
	}
}

// Sessions that end leave nothing running in the gateway or the hosts: a
// phone that connects, watches and disconnects all day must not grow.
func TestScenarioNoLeaks(t *testing.T) {
	eachKind(t, 0, func(t *testing.T, h scenarioHost, c *freshClient) {
		cycle := func(drop bool) {
			key := connectAgain(t, c, h, true)
			d, _ := picture(t, c, h, key)
			if drop {
				before := c.reconnects(key)
				DropSessionsForTest()
				waitFor(t, "the session back", 20*time.Second, func() bool {
					if p := h.pending(); len(p) == 1 {
						h.answer(p[0], true, true)
					}
					s := c.states()
					return len(s) == 1 && s[0].State == "connected" && s[0].Reconnects > before
				})
				d.close()
				d, _ = picture(t, c, h, key)
			}
			d.close()
			c.call("POST", "disconnect", map[string]string{"c": key}, nil)
			waitFor(t, "the session to end at the host", 10*time.Second, func() bool { return len(h.sessions()) == 0 && len(h.pending()) == 0 })
		}
		settle := func() int {
			n := 0
			for i := 0; i < 40; i++ {
				runtime.GC()
				time.Sleep(25 * time.Millisecond)
				n = runtime.NumGoroutine()
			}
			return n
		}
		cycle(false) // what lives as long as the gateway and the host starts here
		before := settle()
		for i := 0; i < 4; i++ {
			cycle(i%2 == 1)
		}
		if after := settle(); after > before+6 {
			buf := make([]byte, 1<<20)
			stacks := string(buf[:runtime.Stack(buf, true)])
			var heads []string
			for _, g := range strings.Split(stacks, "\n\n") {
				lines := strings.SplitN(g, "\n", 4)
				heads = append(heads, strings.Join(lines[:min(len(lines), 3)], " | "))
			}
			t.Fatalf("%d goroutines after one session, %d after four more:\n%s", before, after, strings.Join(heads, "\n"))
		}
	})
}

// The iOS host (no input injector: view only, control not even offered):
// the picture says why it cannot be controlled, in words the page does not
// offer Request control for, and a Request control anyway is refused at
// once without bothering the owner.
func TestScenarioIOSViewOnly(t *testing.T) {
	h := phoneKind{startPhoneScenario(t, 0)}
	SetInputInjector(nil)
	if d := hostDocNow(t); d.Offered {
		t.Fatalf("control offered without an injector: %+v", d)
	}
	c := pageOn(t)
	key := connectAllowed(t, c, h, true)
	if _, control := oneSession(t, h); control {
		t.Fatal("a phone without an injector gave control")
	}
	_, hello := picture(t, c, h, key)
	// The page offers Request control only for a host whose owner limited
	// the session (input_error naming the feature "input"), not for one
	// that cannot be controlled at all.
	if hello.Input || hello.InputErr == "" || strings.Contains(hello.InputErr, `feature "input"`) {
		t.Fatalf("hello %+v", hello)
	}
	start := time.Now()
	code, body := c.raw("POST", "access", map[string]any{"c": key, "features": []string{"input"}})
	if code != http.StatusConflict || time.Since(start) > 5*time.Second || len(h.pending()) != 0 {
		t.Fatalf("Request control on a view-only phone: %d %s after %v, requests %v", code, body, time.Since(start), h.pending())
	}
}
