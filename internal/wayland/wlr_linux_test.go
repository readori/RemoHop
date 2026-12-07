package wayland

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/wayland/waylandtest"
)

// openWlr opens the virtual pointer and keyboard on sway for a monitor
// recorded as st, and waits until win has them.
func openWlr(t *testing.T, s *waylandtest.Sway, win *waylandtest.Window, st Stream) *WlrInput {
	t.Helper()
	s.Setenv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	in, err := OpenWlrInput(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close() })
	win.Ready(t)
	win.Take()
	return in
}

func near(a, b float64) bool { return math.Abs(a-b) < 1.01 }

// pointerAt waits until the window's pointer is at x, y. (sway puts the
// pointer in the middle of the focused monitor at the start, so a move
// there sends no event.)
func pointerAt(t *testing.T, win *waylandtest.Window, x, y float64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		px, py, ok := win.Pointer()
		if ok && near(px, x) && near(py, y) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pointer is at %v,%v (inside %v), want %v,%v", px, py, ok, x, y)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// TestWlrInputSway sends input through a virtual pointer and keyboard on
// a headless sway and checks what a window received: pointer positions in
// the monitor's pixels, buttons, the wheel, keys with their modifiers, and
// characters a US keyboard lacks through a keymap made for them.
func TestWlrInputSway(t *testing.T) {
	s := waylandtest.StartSway(t, 1, "output HEADLESS-1 mode 1280x720 position 0 0")
	win := waylandtest.OpenWindow(t, s)
	if w, h := win.Size(); w != 1280 || h != 720 {
		t.Fatalf("the window is %dx%d, not the monitor's 1280x720", w, h)
	}
	in := openWlr(t, s, win, Stream{Width: 1280, Height: 720})

	must(t, in.Pointer(640, 360))
	pointerAt(t, win, 640, 360)
	must(t, in.Pointer(1279, 0))
	pointerAt(t, win, 1279, 0)
	must(t, in.PointerBy(-79, 100))
	pointerAt(t, win, 1200, 100)

	must(t, in.Button(BtnLeft, true))
	must(t, in.Button(BtnLeft, false))
	must(t, in.Button(BtnRight, true))
	must(t, in.Button(BtnRight, false))
	ev := win.WaitEvents(t, "buttons", func(ev []waylandtest.Input) bool { return countKind(ev, "button") >= 4 })
	var buttons []uint32
	for _, e := range ev {
		if e.Kind == "button" {
			buttons = append(buttons, e.Code, e.State)
		}
	}
	if want := []uint32{0x110, 1, 0x110, 0, 0x111, 1, 0x111, 0}; !slices.Equal(buttons, want) {
		t.Errorf("buttons %v, want %v", buttons, want)
	}

	must(t, in.Wheel(AxisVert, 2))
	must(t, in.Wheel(AxisHoriz, -1))
	ev = win.WaitEvents(t, "the wheel", func(ev []waylandtest.Input) bool { return countKind(ev, "axis_discrete") >= 2 })
	var wheel []string
	for _, e := range ev {
		switch e.Kind {
		case "axis":
			wheel = append(wheel, "axis "+itoa(int(e.Axis))+" "+itoa(int(e.Value)))
		case "axis_discrete":
			wheel = append(wheel, "discrete "+itoa(int(e.Axis))+" "+itoa(int(e.Discrete)))
		}
	}
	if want := []string{"axis 0 30", "discrete 0 2", "axis 1 -15", "discrete 1 -1"}; !sameSet(wheel, want) {
		t.Errorf("wheel %q, want %q", wheel, want)
	}

	// Keys: a, then Shift+a, Ctrl+c and Alt+Tab. A modifier key comes
	// before the modifiers it sets, as from a real keyboard.
	for _, k := range []struct {
		code uint32
		down bool
	}{{30, true}, {30, false}, {42, true}, {30, true}, {30, false}, {42, false},
		{29, true}, {46, true}, {46, false}, {29, false}, {56, true}, {15, true}, {15, false}, {56, false}} {
		must(t, in.Key(k.code, k.down))
	}
	ev = win.WaitEvents(t, "keys", func(ev []waylandtest.Input) bool { return countKind(ev, "key") >= 14 })
	var keys []string
	mods := uint32(0)
	for _, e := range ev {
		switch e.Kind {
		case "modifiers":
			mods = e.Depressed
		case "key":
			if e.State == 1 {
				keys = append(keys, e.Keysym+"/"+itoa(int(mods)))
			}
		}
	}
	if want := []string{"a/0", "Shift_L/0", "a/1", "Control_L/0", "c/4", "Alt_L/0", "Tab/8"}; !slices.Equal(keys, want) {
		t.Errorf("keys (keysym/modifiers when pressed) %q, want %q", keys, want)
	}
	if mods != 0 {
		t.Errorf("modifiers %#x after every key was released", mods)
	}

	// Text: US characters on their keys (with Shift), others on spare
	// keys bound to their keysyms, then the US keymap again.
	text := "aB é€中!"
	var syms []uint32
	for _, r := range text {
		syms = append(syms, runeKeysym(r))
	}
	must(t, in.TypeKeysyms(syms, func() bool { return false }))
	ev = win.WaitEvents(t, "typed text", func(ev []waylandtest.Input) bool {
		return countKind(ev, "key") >= 2*len(syms)+4 && countKind(ev, "keymap") >= 2
	})
	var typed []string
	mods = 0
	for _, e := range ev {
		switch e.Kind {
		case "modifiers":
			mods = e.Depressed
		case "key":
			if e.State == 1 && e.Keysym != "Shift_L" {
				k := e.Keysym
				if mods&1 != 0 {
					k = "Shift+" + k
				}
				typed = append(typed, k)
			}
		}
	}
	if want := []string{"a", "Shift+b", "space", "eacute", "U20AC", "U4E2D", "Shift+1"}; !slices.Equal(typed, want) {
		t.Errorf("typed %q, want %q", typed, want)
	}
	if n := countKind(ev, "keymap"); n != 2 {
		t.Errorf("%d keymaps while typing, want the one with the three characters and the US one", n)
	}

	// More characters than spare keys take several keymaps, and the
	// stop function ends the typing.
	var many []uint32
	for r := rune(0x4e00); r < 0x4e00+40; r++ {
		many = append(many, runeKeysym(r))
	}
	n := 0
	must(t, in.TypeKeysyms(many, func() bool { n++; return n > 30 }))
	ev = win.WaitEvents(t, "many characters", func(ev []waylandtest.Input) bool {
		return countKind(ev, "key") >= 60 && countKind(ev, "keymap") >= 3
	})
	var got []string
	for _, e := range ev {
		if e.Kind == "key" && e.State == 1 {
			got = append(got, e.Keysym)
		}
	}
	if len(got) != 30 || got[0] != "U4E00" || got[29] != "U4E1D" {
		t.Errorf("typed %d characters: %q", len(got), got)
	}

	// Keysym by itself: A with Shift; 中 on a spare key, and the US
	// keymap back once it is released.
	for _, sym := range []uint32{'A', 0x1004e2d} {
		must(t, in.Keysym(sym, true))
		must(t, in.Keysym(sym, false))
	}
	ev = win.WaitEvents(t, "keysyms", func(ev []waylandtest.Input) bool {
		return countKind(ev, "key") >= 6 && countKind(ev, "keymap") >= 2
	})
	typed = nil
	for _, e := range ev {
		if e.Kind == "key" && e.State == 1 {
			typed = append(typed, e.Keysym)
		}
	}
	if want := []string{"Shift_L", "a", "U4E2D"}; !slices.Equal(typed, want) {
		t.Errorf("keysyms typed %q, want %q", typed, want)
	}
	must(t, in.Sync(context.Background()))
}

// TestWlrInputScaledOutput: with two monitors, one of them scaled to 2,
// the pointer lands where the recorded monitor's pixels say, through the
// pointer bound to that output (version 2) and through the whole layout
// (version 1).
func TestWlrInputScaledOutput(t *testing.T) {
	s := waylandtest.StartSway(t, 2, "output HEADLESS-1 mode 1280x720 position 0 0\noutput HEADLESS-2 mode 1600x900 position 1280 0 scale 2")
	s.Msg(t, "focus output HEADLESS-2")
	win := waylandtest.OpenWindow(t, s)
	if w, h := win.Size(); w != 800 || h != 450 {
		t.Fatalf("the window is %dx%d, not the scaled monitor's 800x450", w, h)
	}
	// wlroots' portal says 0, 0 for every monitor, and its pixels.
	st := Stream{Width: 1600, Height: 900}
	for _, version := range []uint32{2, 1} {
		t.Run("version "+itoa(int(version)), func(t *testing.T) {
			old := pointerVersion
			pointerVersion = version
			defer func() { pointerVersion = old }()
			in := openWlr(t, s, win, st)
			if in.pointersVer != version {
				t.Fatalf("pointer manager version %d", in.pointersVer)
			}
			must(t, in.Pointer(800, 450))
			pointerAt(t, win, 400, 225)
			must(t, in.Pointer(1598, 2))
			pointerAt(t, win, 799, 1)
			must(t, in.Close())
			// Closing the connection removes the virtual devices.
			win.Gone(t)
		})
	}
}

// TestWlrPickOutput: which output a portal's stream is.
func TestWlrPickOutput(t *testing.T) {
	a := &wlOutput{name: "A", w: 1920, h: 1080, scale: 1, logical: true, lw: 1920, lh: 1080}
	b := &wlOutput{name: "B", w: 2560, h: 1440, scale: 2, logical: true, lx: 1920, lw: 1280, lh: 720}
	c := &wlOutput{name: "C", w: 1920, h: 1080, scale: 1, logical: true, lx: 3200, lw: 1920, lh: 1080}
	turned := &wlOutput{name: "D", w: 1920, h: 1080, transform: 1, scale: 1, y: 1080}
	for _, tc := range []struct {
		outs []*wlOutput
		st   Stream
		want string
		env  string
	}{
		{[]*wlOutput{a}, Stream{Width: 1, Height: 1}, "A", ""},
		{[]*wlOutput{a, b}, Stream{Width: 2560, Height: 1440}, "B", ""},
		{[]*wlOutput{a, b}, Stream{Width: 1280, Height: 720}, "B", ""},
		{[]*wlOutput{a, b, c}, Stream{X: 3200, Width: 1920, Height: 1080}, "C", ""},
		{[]*wlOutput{a, b, c}, Stream{Width: 1920, Height: 1080}, "REMOHOP_WAYLAND_OUTPUT", ""},
		{[]*wlOutput{a, b, c}, Stream{Width: 1920, Height: 1080}, "C", "C"},
		{[]*wlOutput{a, b, c}, Stream{Width: 1920, Height: 1080}, "no output of that name", "X"},
		{[]*wlOutput{a, turned}, Stream{Width: 1080, Height: 1920}, "D", ""},
		{[]*wlOutput{a, b}, Stream{Width: 800, Height: 600}, "no monitor of the shared size", ""},
		{nil, Stream{Width: 800, Height: 600}, "no monitor", ""},
	} {
		t.Setenv("REMOHOP_WAYLAND_OUTPUT", tc.env)
		o, err := pickOutput(tc.outs, tc.st)
		got := ""
		if err != nil {
			got = err.Error()
		} else {
			got = o.name
		}
		if !strings.Contains(got, tc.want) || (err == nil) != (len(tc.want) == 1) {
			t.Errorf("%+v with %q: %q, want %q", tc.st, tc.env, got, tc.want)
		}
	}
	if x, y, w, h := turned.box(); x != 0 || y != 1080 || w != 1080 || h != 1920 {
		t.Errorf("a turned monitor without xdg-output is at %d,%d %dx%d", x, y, w, h)
	}
}

// TestCompositorSocket finds the compositor's socket: WAYLAND_DISPLAY, or
// else the one socket in the runtime directory.
func TestCompositorSocket(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("WAYLAND_DISPLAY", "wayland-5")
	if p, err := CompositorSocket(); err != nil || p != filepath.Join(dir, "wayland-5") {
		t.Errorf("relative: %q, %v", p, err)
	}
	t.Setenv("WAYLAND_DISPLAY", "/somewhere/else")
	if p, err := CompositorSocket(); err != nil || p != "/somewhere/else" {
		t.Errorf("absolute: %q, %v", p, err)
	}
	t.Setenv("WAYLAND_DISPLAY", "")
	if _, err := CompositorSocket(); err == nil || !strings.Contains(err.Error(), "no Wayland socket") {
		t.Errorf("none: %v", err)
	}
	for _, name := range []string{"wayland-1", "wayland-1.lock"} {
		os.WriteFile(filepath.Join(dir, name), nil, 0o600)
	}
	if p, err := CompositorSocket(); err != nil || p != filepath.Join(dir, "wayland-1") {
		t.Errorf("one: %q, %v", p, err)
	}
	os.WriteFile(filepath.Join(dir, "wayland-2"), nil, 0o600)
	if _, err := CompositorSocket(); err == nil || !strings.Contains(err.Error(), "set WAYLAND_DISPLAY") {
		t.Errorf("two: %v", err)
	}
	// Not a compositor with the protocols: the reason.
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")
	if err := CheckWlrInput(context.Background()); err == nil || errors.Is(err, ErrNoVirtualInput) {
		t.Errorf("a socket nobody listens on: %v", err)
	}
}

func countKind(ev []waylandtest.Input, kind string) int {
	n := 0
	for _, e := range ev {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func itoa(n int) string {
	if n < 0 {
		return "-" + itoa(-n)
	}
	if n < 10 {
		return string(rune('0' + n))
	}
	return itoa(n/10) + string(rune('0'+n%10))
}

// runeKeysym is the keysym of a character, as the desktop service's
// typing makes it (inject.RuneKeysym).
func runeKeysym(r rune) uint32 {
	if r < 0x100 {
		return uint32(r)
	}
	return 0x01000000 + uint32(r)
}
