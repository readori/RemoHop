package desktop

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMutter records the calls an injector makes.
type fakeMutter struct {
	mu    sync.Mutex
	calls []string
	clip  string
	// read, when set, is closed by the fake "program" reading a paste.
	read bool
}

func (f *fakeMutter) log(format string, a ...any) error {
	f.mu.Lock()
	f.calls = append(f.calls, fmt.Sprintf(format, a...))
	f.mu.Unlock()
	return nil
}
func (f *fakeMutter) Pointer(x, y float64) error         { return f.log("pointer %v,%v", x, y) }
func (f *fakeMutter) PointerBy(dx, dy float64) error     { return f.log("by %v,%v", dx, dy) }
func (f *fakeMutter) Button(code int32, down bool) error { return f.log("button %#x %v", code, down) }
func (f *fakeMutter) Wheel(axis uint32, steps int32) error {
	if steps == 0 {
		return nil
	}
	return f.log("wheel %d %d", axis, steps)
}
func (f *fakeMutter) Key(code uint32, down bool) error   { return f.log("key %d %v", code, down) }
func (f *fakeMutter) Keysym(sym uint32, down bool) error { return f.log("sym %#x %v", sym, down) }
func (f *fakeMutter) SetClipboard(_ context.Context, text string) (<-chan struct{}, error) {
	f.log("set %q", text)
	f.mu.Lock()
	f.clip = text
	f.mu.Unlock()
	served := make(chan struct{}, 1)
	if f.read {
		served <- struct{}{}
	}
	return served, nil
}
func (f *fakeMutter) Clipboard(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.clip == "" {
		return "", fmt.Errorf("empty")
	}
	return f.clip, nil
}

func (f *fakeMutter) take() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := strings.Join(f.calls, "; ")
	f.calls = nil
	return s
}

func waylandFakeInjector(f *fakeMutter) *waylandInjector {
	m := newWaylandInjector(captureSpec{width: 1281, height: 721})
	m.session = func() (waylandSession, error) { return f, nil }
	return m
}

func TestMutterInjectorEvents(t *testing.T) {
	f := &fakeMutter{}
	m := waylandFakeInjector(f)
	for _, tc := range []struct {
		ev   InputEvent
		want string
	}{
		{InputEvent{Kind: InputMove, X: 0.5, Y: 1}, "pointer 640,720"},
		{InputEvent{Kind: InputButton, X: 0, Y: 0, Button: 0, Down: true}, "pointer 0,0; button 0x110 true"},
		{InputEvent{Kind: InputButton, Button: 2, Down: true, Rel: true}, "button 0x111 true"},
		{InputEvent{Kind: InputButton, Button: 4, Down: true, Rel: true}, "button 0x114 true"},
		{InputEvent{Kind: InputMoveBy, DX: 2.5, DY: -1}, "by 2,-1"},
		{InputEvent{Kind: InputMoveBy, DX: 0.4}, ""},
		{InputEvent{Kind: InputWheel, DY: 1.5}, "wheel 0 1"},
		{InputEvent{Kind: InputWheel, DX: -1, DY: 0.5}, "wheel 0 1; wheel 1 -1"},
		{InputEvent{Kind: InputKey, Code: "KeyA", Down: true}, "key 30 true"},
		{InputEvent{Kind: InputKey, Code: "ShiftLeft", Down: true}, "key 42 true"},
		{InputEvent{Kind: InputKey, Code: "KeyA", Down: false}, "key 30 false"},
	} {
		if err := m.inject(tc.ev); err != nil {
			t.Fatalf("%+v: %v", tc.ev, err)
		}
		if got := f.take(); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.ev, got, tc.want)
		}
	}
	if err := m.inject(InputEvent{Kind: InputKey, Code: "NoSuchKey"}); err == nil {
		t.Error("an unknown key was sent")
	}
	if err := m.inject(InputEvent{Kind: InputButton, Button: 9, Rel: true}); err == nil {
		t.Error("an unknown button was sent")
	}
	// Release all lets go of Shift and the three buttons still down.
	if err := m.inject(InputEvent{Kind: InputReleaseAll}); err != nil {
		t.Fatal(err)
	}
	got := strings.Split(f.take(), "; ")
	if len(got) != 4 || !strings.Contains(strings.Join(got, ";"), "key 42 false") {
		t.Errorf("release all: %q", got)
	}
	if f.take(); m.inject(InputEvent{Kind: InputReleaseAll}) != nil || f.take() != "" {
		t.Error("a second release all sent something")
	}
}

func TestMutterInjectorTypes(t *testing.T) {
	f := &fakeMutter{clip: "before", read: true}
	m := waylandFakeInjector(f)
	m.inject(InputEvent{Kind: InputKey, Code: "ControlLeft", Down: true})
	f.take()
	if err := m.typeText("aB\n中文é!\x01", func() bool { return false }); err == nil || !strings.Contains(err.Error(), "1 character") {
		t.Errorf("the control character: %v", err)
	}
	want := "key 29 false; sym 0x61 true; sym 0x61 false; sym 0x42 true; sym 0x42 false; sym 0xff0d true; sym 0xff0d false; " +
		`set "中文é"; key 29 true; key 47 true; key 47 false; key 29 false; set "before"; sym 0x21 true; sym 0x21 false`
	if got := f.take(); got != want {
		t.Errorf("typed\n got %s\nwant %s", got, want)
	}

	// An empty clipboard stays with the pasted text; the paste waits for
	// the program at most pasteWait.
	f = &fakeMutter{}
	m = waylandFakeInjector(f)
	defer func(w time.Duration) { pasteWait = w }(pasteWait)
	pasteWait = 50 * time.Millisecond
	start := time.Now()
	if err := m.typeText("✓", func() bool { return false }); err != nil {
		t.Fatal(err)
	}
	if got := f.take(); got != `set "✓"; key 29 true; key 47 true; key 47 false; key 29 false` || time.Since(start) < pasteWait {
		t.Errorf("paste into an empty clipboard: %s after %v", got, time.Since(start))
	}
	stopped := 0
	m.typeText("abc", func() bool { stopped++; return stopped > 1 })
	if got := f.take(); got != "sym 0x61 true; sym 0x61 false" {
		t.Errorf("stop after the first character: %s", got)
	}
}

func TestMutterInjectorWithoutCapture(t *testing.T) {
	m := newWaylandInjector(captureSpec{width: 100, height: 100, wayland: "mutter:none"})
	if err := m.inject(InputEvent{Kind: InputMove}); err == nil || !strings.Contains(err.Error(), "not being recorded") {
		t.Errorf("input without a capture: %v", err)
	}
	m.close()
}

// fakeTyper is a session that types any keysym itself, as the wlroots
// virtual keyboard does.
type fakeTyper struct {
	fakeMutter
	typed []uint32
}

func (f *fakeTyper) TypeKeysyms(syms []uint32, stop func() bool) error {
	for _, s := range syms {
		if stop() {
			break
		}
		f.typed = append(f.typed, s)
	}
	return nil
}

// TestKeysymTyperTypes: a session that types any keysym gets the whole
// text as keysyms, nothing is pasted, and control characters are skipped.
func TestKeysymTyperTypes(t *testing.T) {
	f := &fakeTyper{}
	m := newWaylandInjector(captureSpec{width: 100, height: 100})
	m.session = func() (waylandSession, error) { return f, nil }
	err := m.typeText("aé中\x01\n", func() bool { return false })
	if err == nil || !strings.Contains(err.Error(), "1 character(s)") {
		t.Errorf("err %v", err)
	}
	want := []uint32{'a', 0xe9, 0x1004e2d, 0xff0d}
	if fmt.Sprint(f.typed) != fmt.Sprint(want) {
		t.Errorf("typed %#x, want %#x", f.typed, want)
	}
	if calls := f.take(); calls != "" {
		t.Errorf("other calls: %s", calls)
	}
}
