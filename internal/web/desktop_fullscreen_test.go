package web

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

// Full screen on the Desktop tab (testdata/desktop_fullscreen.js): the
// toolbar folds into a small handle at the top edge, so that the picture
// has the screen, and unfolds while the pointer is on the handle or after a
// tap on it; one Esc on the picture reaches the host and full screen stays,
// holding Esc for a second leaves (its repeats are not sent); F11 on the
// picture goes in and out and never reaches the host; the exit button
// leaves; in view only, where the picture's keys do not reach the host, F11
// goes in and one Esc leaves. After a click on a toolbar button the bar
// folds once the mouse leaves it and the picture has the keys again; a menu
// keeps it open until a choice is made; focus from the keyboard keeps it
// open until it leaves. The page's banner (reconnecting) shows on the
// picture. Leaving puts the toolbar and the banner back.
func TestDesktopTabFullScreen(t *testing.T) {
	j := runDesktopScript(t, "desktop_fullscreen.js")
	type box struct{ X, Y, W, H float64 }
	type look struct {
		Real, Pseudo, Folded, AboveStage, BarHidden, ToolbarSeen, ExitShown bool
		Toolbar, Handle                                                     box
		Inner                                                               struct{ W, H float64 }
	}
	type withSent struct {
		Sent []string
		Look look
	}
	type withFocus struct {
		Look  look
		Focus string
	}
	var res struct {
		AfterClick, MenuChosen withFocus
		MenuOpen, KeyboardOpen look
		KeyboardLeft           look
		Banner                 struct {
			InStage, Visible, OnTop bool
			X, Y, W, H              float64
			Inner                   struct{ W, H float64 }
		}
		BannerBack                                      bool
		Fatal                                           string
		Errors                                          []string
		Before, Folded, Hover, Away, Tapped, TappedAway look
		EscShort, F11On, ExitButton, ViewOnlyF11        look
		EscOnce, EscHeld, F11Off, ViewOnlyEsc           withSent
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("page: %s %q", res.Fatal, res.Errors)
	}
	on := func(l look) bool { return l.Real || l.Pseudo }
	// The Fullscreen API where the browser grants it, else the page's own
	// full screen (pseudoFs); either must do.
	t.Logf("element full screen: from the button %v, from F11 %v", res.Folded.Real, res.F11On.Real)
	// out: not in full screen, the toolbar above the picture as before.
	out := func(name string, l look) {
		t.Helper()
		if on(l) || l.Folded || !l.AboveStage || !l.BarHidden || !l.ToolbarSeen {
			t.Errorf("%s: %+v", name, l)
		}
	}
	out("before", res.Before)

	f := res.Folded
	if !on(f) || !f.Folded || f.BarHidden || f.ToolbarSeen {
		t.Fatalf("full screen: the toolbar is not folded away: %+v", f)
	}
	// With a mouse there is no floating exit button over the host's
	// top-right corner (its window buttons); the bar and the keys leave.
	if f.ExitShown {
		t.Errorf("full screen with a mouse: the floating exit button shows: %+v", f)
	}
	if hc := f.Handle.X + f.Handle.W/2; f.Handle.Y > 0.5 || f.Handle.H > 20 || f.Handle.W > 100 || math.Abs(hc-f.Inner.W/2) > 1 {
		t.Errorf("the handle is not a small tab at the middle of the top edge: %+v in %+v", f.Handle, f.Inner)
	}
	for name, l := range map[string]look{"pointer on the handle": res.Hover, "tap on the handle": res.Tapped} {
		if !on(l) || !l.Folded || !l.ToolbarSeen || l.Toolbar.Y > 0.5 || l.Toolbar.X < 0 || l.Toolbar.X+l.Toolbar.W > l.Inner.W {
			t.Errorf("%s: the toolbar does not unfold at the top of the screen: %+v", name, l)
		}
	}
	for name, l := range map[string]look{"pointer away": res.Away, "click on the picture": res.TappedAway} {
		if !on(l) || l.ToolbarSeen {
			t.Errorf("%s: the toolbar does not fold again: %+v", name, l)
		}
	}

	if l := res.AfterClick.Look; !on(l) || l.ToolbarSeen || res.AfterClick.Focus != "d-canvas" {
		t.Errorf("after a click on a toolbar button and the mouse away: the bar does not fold or the picture lacks the keys (%q): %+v", res.AfterClick.Focus, l)
	}
	if !res.MenuOpen.ToolbarSeen {
		t.Errorf("the bar folded while one of its menus had the focus: %+v", res.MenuOpen)
	}
	if l := res.MenuChosen.Look; l.ToolbarSeen || res.MenuChosen.Focus != "d-canvas" {
		t.Errorf("after a choice in a menu: the bar does not fold or the picture lacks the keys (%q): %+v", res.MenuChosen.Focus, l)
	}
	if !res.KeyboardOpen.ToolbarSeen {
		t.Errorf("focus from the keyboard on the handle does not unfold the bar: %+v", res.KeyboardOpen)
	}
	if res.KeyboardLeft.ToolbarSeen {
		t.Errorf("the bar stays open after the focus left it: %+v", res.KeyboardLeft)
	}
	if b := res.Banner; !b.InStage || !b.Visible || !b.OnTop || b.Y < 0 || b.X < 0 || b.X+b.W > b.Inner.W || b.Y+b.H > b.Inner.H {
		t.Errorf("the page's banner does not show on the picture in full screen: %+v", b)
	}
	if !res.BannerBack {
		t.Error("the page's banner is not back in its place after full screen")
	}

	if got := strings.Join(res.EscOnce.Sent, " "); got != "Escape+ Escape-" || !on(res.EscOnce.Look) {
		t.Errorf("one Esc: sent %q, still full screen %v", got, on(res.EscOnce.Look))
	}
	if !on(res.EscShort) {
		t.Error("Esc held for less than a second left full screen")
	}
	if got := strings.Join(res.EscHeld.Sent, " "); got != "Escape+ Escape-" {
		t.Errorf("Esc held: sent %q, want one press and its release", got)
	}
	out("after holding Esc", res.EscHeld.Look)

	if !on(res.F11On) || !res.F11On.Folded {
		t.Errorf("F11 did not go full screen: %+v", res.F11On)
	}
	if len(res.F11Off.Sent) > 0 {
		t.Errorf("F11 reached the host: %q", res.F11Off.Sent)
	}
	out("after F11 again", res.F11Off.Look)
	out("after the exit button", res.ExitButton)

	if !on(res.ViewOnlyF11) {
		t.Errorf("view only: F11 did not go full screen: %+v", res.ViewOnlyF11)
	}
	if len(res.ViewOnlyEsc.Sent) > 0 {
		t.Errorf("view only: keys reached the host: %q", res.ViewOnlyEsc.Sent)
	}
	out("view only, after one Esc", res.ViewOnlyEsc.Look)
}
