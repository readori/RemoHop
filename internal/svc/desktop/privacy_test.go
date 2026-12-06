package desktop

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCover stands in for the platform's cover: it counts how often it
// was put up and taken down.
type fakeCover struct {
	mu    sync.Mutex
	ups   int
	downs int
	fail  error  // start fails with this
	why   string // unsupported, with this reason
	panic bool   // stop panics
	ended func(code string)
}

func (f *fakeCover) platform() (privacyStart, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.why != "" {
		return nil, f.why
	}
	return f.start, ""
}

func (f *fakeCover) start(ended func(code string)) (func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return nil, f.fail
	}
	f.ended = ended
	f.ups++
	return func() {
		f.mu.Lock()
		f.downs++
		p := f.panic
		f.mu.Unlock()
		if p {
			panic("cover stop")
		}
	}, nil
}

// end is the platform ending privacy mode on its own, as the Windows cover
// does when the session locks: from the cover's thread, so not waiting.
func (f *fakeCover) end(code string) {
	f.mu.Lock()
	ended := f.ended
	f.mu.Unlock()
	ended(code)
}

// isUp reports whether the cover is up: put up more often than taken down.
func (f *fakeCover) isUp() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ups > f.downs
}

func (f *fakeCover) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ups, f.downs
}

// useFakeCover makes privacy mode available with a fake cover for the test,
// and checks at the end that the test left no cover up.
func useFakeCover(t *testing.T) *fakeCover {
	t.Helper()
	f := &fakeCover{}
	old, oldBlocked := privacyPlatform, privacyBlocked
	privacyPlatform = f.platform
	// The machine running the tests may be locked; a test that needs
	// that sets privacyBlocked itself.
	privacyBlocked = func() (string, string) { return "", "" }
	t.Cleanup(func() {
		privacyPlatform, privacyBlocked = old, oldBlocked
		privacy.mu.Lock()
		left := len(privacy.holders)
		stop := privacy.stop
		privacy.holders, privacy.stop = nil, nil
		privacy.mu.Unlock()
		if stop != nil {
			stop()
		}
		if left != 0 || stop != nil {
			t.Errorf("the test left the privacy cover up (%d holders)", left)
		}
	})
	return f
}

// waitDown waits for the cover to come down.
func waitDown(t *testing.T, f *fakeCover, why string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for f.isUp() || privacy.up() {
		if time.Now().After(deadline) {
			t.Fatalf("the privacy cover is still up %s", why)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The cover goes up with the first holder and comes down with the last;
// switching on twice holds once; releasing a stranger does nothing.
func TestPrivacyHubCounts(t *testing.T) {
	f := useFakeCover(t)
	a, b := new(int), new(int)
	if err := privacy.set(a, true, nil); err != nil {
		t.Fatal(err)
	}
	if err := privacy.set(a, true, nil); err != nil {
		t.Fatal(err)
	}
	if err := privacy.set(b, true, nil); err != nil {
		t.Fatal(err)
	}
	if ups, _ := f.counts(); ups != 1 {
		t.Fatalf("cover put up %d times", ups)
	}
	privacy.release(new(int))
	privacy.release(a)
	if !f.isUp() || !privacy.holds(b) || privacy.holds(a) {
		t.Fatal("the cover came down while b still holds it")
	}
	if err := privacy.set(b, false, nil); err != nil {
		t.Fatal(err)
	}
	if ups, downs := f.counts(); ups != 1 || downs != 1 || privacy.up() {
		t.Fatalf("up %d, down %d, hub up %v", ups, downs, privacy.up())
	}
	privacy.release(b) // again: nothing
	if _, downs := f.counts(); downs != 1 {
		t.Fatalf("taken down %d times", downs)
	}
}

// A platform that cannot do it, or a cover that fails to go up, leaves
// nothing held and says why.
func TestPrivacyHubFailures(t *testing.T) {
	f := useFakeCover(t)
	f.why = "no cover here"
	h := new(int)
	if err := privacy.set(h, true, nil); err == nil || err.Error() != "no cover here" {
		t.Fatalf("unsupported: %v", err)
	}
	f.why = ""
	f.fail = errors.New("cannot hide the cover from capture")
	if err := privacy.set(h, true, nil); err == nil || !strings.Contains(err.Error(), "hide") {
		t.Fatalf("failed start: %v", err)
	}
	if privacy.holds(h) || privacy.up() {
		t.Fatal("a failed start left the session holding the cover")
	}
}

// A panic while taking the cover down does not leave the hub thinking the
// cover is up, so the next session can put it up again.
func TestPrivacyHubStopPanics(t *testing.T) {
	f := useFakeCover(t)
	f.panic = true
	h := new(int)
	if err := privacy.set(h, true, nil); err != nil {
		t.Fatal(err)
	}
	privacy.release(h)
	if privacy.up() {
		t.Fatal("hub still up after a panicking stop")
	}
	f.panic = false
	if err := privacy.set(h, true, nil); err != nil {
		t.Fatal(err)
	}
	privacy.release(h)
}

// The control and the Hello fields as they go over the wire.
func TestPrivacyWire(t *testing.T) {
	b, _ := json.Marshal(Control{Type: ctlPrivacy, On: true, ID: 3})
	if s := string(b); !strings.Contains(s, `"type":"privacy"`) || !strings.Contains(s, `"on":true`) {
		t.Fatalf("control: %s", s)
	}
	b, _ = json.Marshal(Hello{Privacy: true, PrivacyOn: true})
	if s := string(b); !strings.Contains(s, `"privacy":true`) || !strings.Contains(s, `"privacy_on":true`) {
		t.Fatalf("hello: %s", s)
	}
	// An older host's Hello has neither: no switch is offered.
	var h Hello
	if err := json.Unmarshal([]byte(`{"width":640,"height":360,"input":true}`), &h); err != nil || h.Privacy || h.PrivacyOn {
		t.Fatalf("older hello: %+v %v", h, err)
	}
	// The client keeps the host's reason for privacy mode.
	got := sanitizeReasons(map[string]string{ControlPrivacy: "needs Windows 10 2004\x00", "bogus": "x"})
	if got[ControlPrivacy] != "needs Windows 10 2004" || len(got) != 1 {
		t.Fatalf("sanitized: %v", got)
	}
}

// The capability: offered with a cover that works and input; with input
// off, or on a host that cannot, it is listed unsupported with the reason.
func TestPrivacyCapability(t *testing.T) {
	f := useFakeCover(t)
	if why, ok := unsupportedControls("")[ControlPrivacy]; ok {
		t.Fatalf("supported host lists privacy unsupported: %q", why)
	}
	if why := unsupportedControls("view only")[ControlPrivacy]; !strings.Contains(why, "input is off") {
		t.Fatalf("without input: %q", why)
	}
	f.why = "not on this host"
	if why := unsupportedControls("")[ControlPrivacy]; why != "not on this host" {
		t.Fatalf("unsupported host: %q", why)
	}
	if why := providedUnsupported("")[ControlPrivacy]; why == "" {
		t.Fatal("a provided screen offers privacy mode")
	}
}

// Through the session's control path: switched on and off by the client;
// refused without input; and the owner switching input off takes the
// cover down at once.
func TestPrivacyHostControl(t *testing.T) {
	f := useFakeCover(t)
	h, _, client := inputSession(t)
	roundTrip(t, h, client, Control{Type: ctlPrivacy, On: true, ID: 1})
	if !f.isUp() || !privacy.holds(h) {
		t.Fatal("privacy on did not put the cover up")
	}
	roundTrip(t, h, client, Control{Type: ctlPrivacy, ID: 2})
	if f.isUp() {
		t.Fatal("privacy off left the cover up")
	}
	// The owner switches input off: the cover comes down with it, and
	// cannot be put up again until input is back.
	if err := h.hostControl(Control{Type: ctlPrivacy, On: true}); err != nil {
		t.Fatal(err)
	}
	h.setHostInput(false)
	waitDown(t, f, "after the owner switched input off")
	if err := h.hostControl(Control{Type: ctlPrivacy, On: true}); err == nil || !strings.Contains(err.Error(), "input is off") {
		t.Fatalf("privacy on without input: %v", err)
	}
	// Off is always accepted.
	if err := h.hostControl(Control{Type: ctlPrivacy}); err != nil {
		t.Fatalf("privacy off without input: %v", err)
	}
}

// Once the session's teardown has released the cover, a "privacy" control
// that arrives late does not put it up again.
func TestPrivacyAfterTeardown(t *testing.T) {
	f := useFakeCover(t)
	h, _, _ := inputSession(t)
	if err := h.hostControl(Control{Type: ctlPrivacy, On: true}); err != nil {
		t.Fatal(err)
	}
	// What run's deferred teardown does.
	h.injMu.Lock()
	h.privacyEnded = true
	privacy.release(h)
	h.injMu.Unlock()
	waitDown(t, f, "after teardown")
	if err := h.hostControl(Control{Type: ctlPrivacy, On: true}); err == nil {
		t.Fatal("privacy on after teardown was accepted")
	}
	if f.isUp() {
		t.Fatal("the cover went up after teardown")
	}
}

// shortWatchdog makes the privacy watchdog act within the test's time.
func shortWatchdog(t *testing.T, quiet time.Duration) {
	t.Helper()
	oq, ot := privacyQuiet, privacyTick
	privacyQuiet, privacyTick = quiet, quiet/10
	t.Cleanup(func() { privacyQuiet, privacyTick = oq, ot })
}

// A controller that goes quiet without closing anything (killed, a pulled
// cable) loses the cover within the watchdog time, while the session
// itself stays; run is told so that a Hello says so; and privacy can be
// switched on again afterwards.
func TestPrivacyWatchdogQuiet(t *testing.T) {
	f := useFakeCover(t)
	shortWatchdog(t, 300*time.Millisecond)
	h, _, client := inputSession(t)
	h.privacyLost = make(chan struct{}, 1)
	start := time.Now()
	roundTrip(t, h, client, Control{Type: ctlPrivacy, On: true, ID: 1})
	if !f.isUp() {
		t.Fatal("privacy on did not put the cover up")
	}
	waitDown(t, f, "after the controller went quiet")
	if d := time.Since(start); d < privacyQuiet || d > 10*privacyQuiet {
		t.Errorf("the cover came down after %v, the watchdog time is %v", d, privacyQuiet)
	}
	select {
	case <-h.privacyLost:
	case <-time.After(time.Second):
		t.Fatal("run was not told that privacy mode ended")
	}
	if h.ctx.Err() != nil {
		t.Fatal("the watchdog ended the session, not just privacy mode")
	}
	// Back: a new "on" puts the cover up and watches it again.
	roundTrip(t, h, client, Control{Type: ctlPrivacy, On: true, ID: 2})
	if !f.isUp() {
		t.Fatal("privacy could not be switched on again")
	}
	waitDown(t, f, "the second time the controller went quiet")
}

// While the controller's pings keep coming the cover stays, however long;
// once they stop it goes.
func TestPrivacyWatchdogKeepalive(t *testing.T) {
	f := useFakeCover(t)
	shortWatchdog(t, 300*time.Millisecond)
	h, _, client := inputSession(t)
	roundTrip(t, h, client, Control{Type: ctlPrivacy, On: true, ID: 1})
	for end := time.Now().Add(5 * privacyQuiet); time.Now().Before(end); {
		roundTrip(t, h, client, Control{Type: ctlPing, T: 1}) // about what pingLoop sends
		time.Sleep(privacyQuiet / 4)
		if !f.isUp() {
			t.Fatal("the cover came down while the controller kept pinging")
		}
	}
	waitDown(t, f, "after the pings stopped")
}

// A host control that keeps readControl busy (typing a long text) is not
// silence from the controller.
func TestPrivacyWatchdogBusy(t *testing.T) {
	f := useFakeCover(t)
	shortWatchdog(t, 200*time.Millisecond)
	h, _, client := inputSession(t)
	roundTrip(t, h, client, Control{Type: ctlPrivacy, On: true, ID: 1})
	h.ctlBusy.Store(true)
	time.Sleep(4 * privacyQuiet)
	if !f.isUp() {
		t.Fatal("the cover came down while a control was running")
	}
	h.heard.Store(time.Now().UnixNano())
	h.ctlBusy.Store(false)
	waitDown(t, f, "after the control finished and nothing more came")
}

// The host's session locks (or a secure screen comes up) while privacy mode
// is on: every holder loses it, each session is told why in its next Hello,
// and nothing switches it back on by itself.
func TestPrivacyEndedByHost(t *testing.T) {
	f := useFakeCover(t)
	a, _, ca := inputSession(t)
	b, _, cb := inputSession(t)
	for _, h := range []*hostSession{a, b} {
		h.privacyLost = make(chan struct{}, 1)
	}
	roundTrip(t, a, ca, Control{Type: ctlPrivacy, On: true, ID: 1})
	roundTrip(t, b, cb, Control{Type: ctlPrivacy, On: true, ID: 1})
	if ups, _ := f.counts(); ups != 1 {
		t.Fatalf("cover put up %d times", ups)
	}
	f.end(PrivacyEndedLocked)
	waitDown(t, f, "after the session locked")
	for i, h := range []*hostSession{a, b} {
		select {
		case <-h.privacyLost:
		case <-time.After(5 * time.Second):
			t.Fatalf("session %d: run was not told", i)
		}
		if why := h.privacyWhy.Swap(nil); why == nil || *why != PrivacyEndedLocked {
			t.Fatalf("session %d: reason for the next Hello %v", i, why)
		}
		if privacy.holds(h) {
			t.Fatalf("session %d still holds the cover", i)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if ups, _ := f.counts(); ups != 1 {
		t.Fatal("privacy mode came back on by itself")
	}
	// An ended call from a cover that is already gone changes nothing
	// for the next one.
	old := f.ended
	roundTrip(t, a, ca, Control{Type: ctlPrivacy, On: true, ID: 2})
	old(PrivacyEndedSecure)
	time.Sleep(50 * time.Millisecond)
	if !f.isUp() || !privacy.holds(a) {
		t.Fatal("a stale ended call took the new cover down")
	}
	f.end(PrivacyEndedSecure)
	waitDown(t, f, "after a secure screen")
	if why := a.privacyWhy.Swap(nil); why == nil || *why != PrivacyEndedSecure {
		t.Fatalf("reason %v", why)
	}
}

// The WTS session changes that end privacy mode on Windows.
func TestPrivacySessionEnd(t *testing.T) {
	for ev, want := range map[uintptr]bool{
		0x1: false, // WTS_CONSOLE_CONNECT
		0x2: true,  // WTS_CONSOLE_DISCONNECT
		0x3: false, // WTS_REMOTE_CONNECT
		0x4: true,  // WTS_REMOTE_DISCONNECT
		0x5: false, // WTS_SESSION_LOGON
		0x6: true,  // WTS_SESSION_LOGOFF
		0x7: true,  // WTS_SESSION_LOCK
		0x8: false, // WTS_SESSION_UNLOCK: never back on by itself
	} {
		if got := privacySessionEnd(ev); got != want {
			t.Errorf("event %#x: %v, want %v", ev, got, want)
		}
	}
}

// fakeBlocked makes privacyBlocked report code (with its reason) for the
// rest of the test; "" for not blocked.
func fakeBlocked(t *testing.T) func(code string) {
	t.Helper()
	old := privacyBlocked
	var mu sync.Mutex
	cur := ""
	privacyBlocked = func() (string, string) {
		mu.Lock()
		defer mu.Unlock()
		if cur == "" {
			return "", ""
		}
		return cur, privacyBlockedWhy(cur)
	}
	t.Cleanup(func() { privacyBlocked = old })
	return func(code string) { mu.Lock(); cur = code; mu.Unlock() }
}

// Switching privacy on while the host is already locked, or on a secure
// screen, is refused with the reason, and nothing goes up; once the host is
// back on its desktop it works.
func TestPrivacyRefusedWhileLocked(t *testing.T) {
	f := useFakeCover(t)
	block := fakeBlocked(t)
	h, _, _ := inputSession(t)
	for code, want := range map[string]string{PrivacyEndedLocked: "locked", PrivacyEndedSecure: "secure screen"} {
		block(code)
		err := h.hostControl(Control{Type: ctlPrivacy, On: true})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: privacy on: %v", code, err)
		}
		if ups, _ := f.counts(); ups != 0 || privacy.holds(h) {
			t.Fatalf("%s: the cover went up", code)
		}
	}
	block("")
	if err := h.hostControl(Control{Type: ctlPrivacy, On: true}); err != nil {
		t.Fatalf("after unlocking: %v", err)
	}
	if !f.isUp() {
		t.Fatal("the cover did not go up after unlocking")
	}
	// A second session joining the cover that is already up is refused
	// too while the host is locked (the platform is ending the cover).
	block(PrivacyEndedLocked)
	other := new(int)
	if err := privacy.set(other, true, nil); err == nil || privacy.holds(other) {
		t.Fatalf("joining while locked: %v", err)
	}
	block("")
	privacy.release(h)
}

// wtsSample is a WTSINFOEXW as Windows 11 gave it (232 bytes, session 3,
// WTSActive, unlocked), with SessionFlags set to flags: Level at 0, padding
// at 4 (the level-1 union holds LARGE_INTEGERs, so it is 8-byte aligned),
// SessionId at 8, SessionState at 12, SessionFlags at 16.
func wtsSample(flags int32) []byte {
	b := make([]byte, 232)
	binary.LittleEndian.PutUint32(b[0:], 1)  // Level
	binary.LittleEndian.PutUint32(b[8:], 3)  // SessionId
	binary.LittleEndian.PutUint32(b[12:], 0) // SessionState: WTSActive
	binary.LittleEndian.PutUint32(b[16:], uint32(flags))
	return b
}

// The lock state as WTSQuerySessionInformation(WTSSessionInfoEx) gives it,
// at the measured offsets.
func TestWTSLockState(t *testing.T) {
	if wtsInfoLevel != 0 || wtsInfoSessionID != 8 || wtsInfoSessionState != 12 || wtsInfoSessionFlags != 16 {
		t.Fatal("WTSINFOEXW offsets changed: the level-1 union is 8-byte aligned (LARGE_INTEGER), SessionFlags is at 16")
	}
	locked := wtsSample(0)
	other := wtsSample(1)
	binary.LittleEndian.PutUint32(other[0:], 2)
	for _, c := range []struct {
		name          string
		b             []byte
		locked, known bool
	}{
		{"unlocked (measured)", wtsSample(1), false, true},
		{"locked", locked, true, true},
		{"unknown", wtsSample(-1), false, false},
		{"other level", other, false, false},
		{"too short for SessionFlags", locked[:19], false, false},
		{"empty", nil, false, false},
	} {
		if l, k := wtsLockState(c.b); l != c.locked || k != c.known {
			t.Errorf("%s: locked %v known %v", c.name, l, k)
		}
	}
}

// The decision the Windows cover polls every 250 ms and refuses with: an
// active, unlocked session on the user's desktop (the measured sample)
// leaves privacy mode on; locked or a secure desktop ends it.
func TestPrivacyBlockedBy(t *testing.T) {
	if code, why := privacyBlockedBy(wtsSample(1), ""); code != "" || why != "" {
		t.Fatalf("unlocked session on its desktop counted as blocked: %q %q", code, why)
	}
	if code, _ := privacyBlockedBy(wtsSample(0), ""); code != PrivacyEndedLocked {
		t.Fatalf("locked: %q", code)
	}
	if code, _ := privacyBlockedBy(wtsSample(1), "secure"); code != PrivacyEndedSecure {
		t.Fatalf("secure desktop: %q", code)
	}
	if code, _ := privacyBlockedBy(nil, ""); code != "" {
		t.Fatalf("unreadable info: %q", code)
	}
	// Through the hub, with the poll's decision on the measured unlocked
	// sample: privacy goes on and stays on.
	f := useFakeCover(t)
	old := privacyBlocked
	privacyBlocked = func() (string, string) { return privacyBlockedBy(wtsSample(1), "") }
	t.Cleanup(func() { privacyBlocked = old })
	h := new(int)
	if err := privacy.set(h, true, nil); err != nil {
		t.Fatalf("privacy on with an unlocked session: %v", err)
	}
	if code, _ := privacyBlocked(); code != "" || !f.isUp() {
		t.Fatal("the poll would end privacy on an unlocked session")
	}
	privacy.release(h)
}
