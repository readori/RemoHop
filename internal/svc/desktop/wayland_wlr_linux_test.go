package desktop

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/readori/RemoHop/internal/wayland"
	"github.com/readori/RemoHop/internal/wayland/waylandtest"
)

// TestPortalWlrInputHost: on a portal without remote input (the wlroots
// portal's case) and a compositor with the virtual pointer and keyboard
// (a headless sway), viewer input and typed text reach a window through
// the injector, and CheckScreen says input works.
func TestPortalWlrInputHost(t *testing.T) {
	sw := waylandtest.StartSway(t, 1, "output HEADLESS-1 mode 1280x720 position 0 0")
	win := waylandtest.OpenWindow(t, sw)
	f := &waylandtest.FakePortal{Node: 4, Width: 1280, Height: 720}
	d := servePortal(t, f)
	portalHost(t, d, "portal")
	sw.Setenv(t)

	found, warning, err := CheckScreen()
	if err != nil || warning != "" || !strings.Contains(found, "virtual pointer and keyboard") {
		t.Fatalf("CheckScreen: %q, %q, %v", found, warning, err)
	}
	spec, err := discoverCapture(0, 30)
	if err != nil {
		t.Fatal(err)
	}
	inj, err := newInjector(spec)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := inj.(*waylandInjector)
	if !ok || m.wlr == nil {
		t.Fatalf("injector %T without the virtual devices", inj)
	}
	win.Ready(t)
	win.Take()

	for _, ev := range []InputEvent{
		{Kind: InputMove, X: 0.25, Y: 0.25},
		{Kind: InputButton, X: 0.75, Y: 0.5, Button: 0, Down: true},
		{Kind: InputButton, X: 0.75, Y: 0.5, Button: 0, Down: false},
		{Kind: InputWheel, DY: 1},
		{Kind: InputKey, Code: "ShiftLeft", Down: true},
		{Kind: InputKey, Code: "KeyQ", Down: true},
		{Kind: InputKey, Code: "KeyQ", Down: false},
		{Kind: InputKey, Code: "ShiftLeft", Down: false},
	} {
		if err := inj.inject(ev); err != nil {
			t.Fatalf("%+v: %v", ev, err)
		}
	}
	if err := inj.typeText("é€\x01x", func() bool { return false }); err == nil || !strings.Contains(err.Error(), "1 character(s)") {
		t.Errorf("typing a control character: %v", err)
	}
	got := win.WaitEvents(t, "input", func(ev []waylandtest.Input) bool {
		return count(ev, "key") >= 4+6 && count(ev, "keymap") >= 2
	})
	var summary []string
	mods := uint32(0)
	for _, e := range got {
		switch e.Kind {
		case "motion", "enter":
			summary = append(summary, "at "+strconv.Itoa(int(math.Round(e.X)))+","+strconv.Itoa(int(math.Round(e.Y))))
		case "button":
			summary = append(summary, "button "+strconv.Itoa(int(e.Code))+" "+strconv.Itoa(int(e.State)))
		case "axis_discrete":
			summary = append(summary, "wheel "+strconv.Itoa(int(e.Discrete)))
		case "modifiers":
			mods = e.Depressed
		case "key":
			if e.State == 1 {
				summary = append(summary, "key "+e.Keysym+" "+strconv.Itoa(int(mods)))
			}
		}
	}
	summary = slices.Compact(summary)
	want := []string{"at 320,180", "at 959,360", "button 272 1", "button 272 0", "wheel 1",
		"key Shift_L 0", "key q 1", "key eacute 0", "key U20AC 0", "key x 0"}
	if !slices.Equal(summary, want) {
		t.Errorf("the window received\n %q\nwant %q", summary, want)
	}
	inj.close()
	win.Gone(t)
}

// TestPortalNoWlrInputHost: on a portal without remote input and no
// compositor with the virtual devices, sessions are view only and say why.
func TestPortalNoWlrInputHost(t *testing.T) {
	f := &waylandtest.FakePortal{Node: 4, Width: 800, Height: 600}
	d := servePortal(t, f)
	portalHost(t, d, "portal")
	t.Setenv("WAYLAND_DISPLAY", "")
	spec, err := discoverCapture(0, 30)
	if err != nil {
		t.Fatal(err)
	}
	_, err = newInjector(spec)
	if !errors.Is(err, wayland.ErrNoRemoteInput) || !strings.Contains(err.Error(), "no Wayland socket") {
		t.Fatalf("injector: %v", err)
	}
	_, warning, _ := CheckScreen()
	if !strings.Contains(warning, "no remote input") || !strings.Contains(warning, "view only") {
		t.Errorf("CheckScreen's warning %q", warning)
	}
}

func count(ev []waylandtest.Input, kind string) int {
	n := 0
	for _, e := range ev {
		if e.Kind == kind {
			n++
		}
	}
	return n
}
