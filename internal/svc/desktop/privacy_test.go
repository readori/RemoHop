package desktop

import (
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
}

func (f *fakeCover) platform() (func() (func(), error), string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.why != "" {
		return nil, f.why
	}
	return f.start, ""
}

func (f *fakeCover) start() (func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return nil, f.fail
	}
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
	old := privacyPlatform
	privacyPlatform = f.platform
	t.Cleanup(func() {
		privacyPlatform = old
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
	if err := privacy.set(a, true); err != nil {
		t.Fatal(err)
	}
	if err := privacy.set(a, true); err != nil {
		t.Fatal(err)
	}
	if err := privacy.set(b, true); err != nil {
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
	if err := privacy.set(b, false); err != nil {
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
	if err := privacy.set(h, true); err == nil || err.Error() != "no cover here" {
		t.Fatalf("unsupported: %v", err)
	}
	f.why = ""
	f.fail = errors.New("cannot hide the cover from capture")
	if err := privacy.set(h, true); err == nil || !strings.Contains(err.Error(), "hide") {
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
	if err := privacy.set(h, true); err != nil {
		t.Fatal(err)
	}
	privacy.release(h)
	if privacy.up() {
		t.Fatal("hub still up after a panicking stop")
	}
	f.panic = false
	if err := privacy.set(h, true); err != nil {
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
