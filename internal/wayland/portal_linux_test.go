package wayland

import (
	"context"
	"errors"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/wayland/waylandtest"
)

// fakePortal serves f on a private bus and returns the bus.
func fakePortal(t *testing.T, f *waylandtest.FakePortal) *waylandtest.Desktop {
	t.Helper()
	d := waylandtest.StartBus(t)
	f.Serve(t, d)
	return d
}

func startPortal(t *testing.T, d *waylandtest.Desktop, token string) *PortalSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := StartPortal(ctx, d.Bus, token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func isSocket(t *testing.T, fd uintptr) bool {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Fstat(int(fd), &st); err != nil {
		t.Fatal(err)
	}
	return st.Mode&syscall.S_IFMT == syscall.S_IFSOCK
}

// TestPortalHandshake runs the whole start against a portal with remote
// desktop: the calls in order, with the options a host needs, the stream
// and token from Start, and a PipeWire connection.
func TestPortalHandshake(t *testing.T) {
	f := &waylandtest.FakePortal{RemoteDesktop: true, Clipboard: true, Node: 57, X: 1920, Y: 0, Width: 2560, Height: 1440}
	d := fakePortal(t, f)
	p, ok := HasPortal(d.Bus)
	if !ok || !p.RemoteDesktop || !p.Input() || !p.Clipboard || p.CursorModes&cursorEmbedded == 0 {
		t.Fatalf("HasPortal: %+v %v", p, ok)
	}
	s := startPortal(t, d, "")
	want := []string{
		"RemoteDesktop.CreateSession",
		"SelectDevices types=3 persist_mode=2",
		"SelectSources types=1 multiple=false cursor_mode=2 persist_mode=<nil>",
		"RequestClipboard",
		"RemoteDesktop.Start",
		"OpenPipeWireRemote",
	}
	if got := f.Calls(); !slices.Equal(got, want) {
		t.Fatalf("calls\n got %q\nwant %q", got, want)
	}
	if st := s.Stream(); st != (Stream{Node: 57, X: 1920, Y: 0, Width: 2560, Height: 1440}) {
		t.Fatalf("stream %+v", st)
	}
	if s.RestoreToken() == "" || s.RestoreToken() != f.Issued() {
		t.Error("the session does not carry the token Start returned")
	}
	if len(f.Tokens()) != 0 {
		t.Error("a restore token was sent although none was given")
	}
	if err := s.InputError(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		r, err := s.PipeWire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !isSocket(t, r.Fd()) {
			t.Error("the PipeWire connection is not a socket")
		}
		r.Close()
	}
	// The first one came from the start; the second is opened afresh.
	if got := f.Calls(); !slices.Equal(got, []string{"OpenPipeWireRemote"}) {
		t.Fatalf("calls for two connections: %q", got)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got := f.Calls(); !slices.Equal(got, []string{"Session.Close"}) {
		t.Fatalf("calls on Close: %q", got)
	}
	if err := s.Key(30, true); err == nil {
		t.Error("input after Close did not fail")
	}
}

// TestPortalInput: each input method reaches the portal with the session's
// stream and the portal's argument types.
func TestPortalInput(t *testing.T) {
	f := &waylandtest.FakePortal{RemoteDesktop: true, Node: 9, Width: 1280, Height: 720}
	d := fakePortal(t, f)
	s := startPortal(t, d, "")
	f.Calls()
	for _, err := range []error{
		s.Pointer(100.5, 200),
		s.PointerBy(-3, 4),
		s.Button(BtnLeft, true), s.Button(BtnLeft, false),
		s.Wheel(AxisVert, 2), s.Wheel(AxisHoriz, 0), s.Wheel(AxisHoriz, -1),
		s.Key(30, true), s.Key(30, false),
		s.Keysym('a', true), s.Keysym('a', false),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		"PointerMotionAbsolute 9 100.5 200",
		"PointerMotion -3 4",
		"PointerButton 0x110 1", "PointerButton 0x110 0",
		"PointerAxisDiscrete 0 2", "PointerAxisDiscrete 1 -1",
		"KeyboardKeycode 30 1", "KeyboardKeycode 30 0",
		"KeyboardKeysym 0x61 1", "KeyboardKeysym 0x61 0",
	}
	if got := f.Calls(); !slices.Equal(got, want) {
		t.Fatalf("calls\n got %q\nwant %q", got, want)
	}
	if err := s.Pointer(0, nanValue()); err == nil {
		t.Fatal("a NaN position was sent")
	}
	// Without a clipboard on the portal, pasting says so.
	if _, err := s.SetClipboard(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "no clipboard") {
		t.Fatalf("clipboard without the portal's: %v", err)
	}
}

// TestPortalClipboard offers text through the portal's clipboard: a
// program pasting it gets it, and the offer reports that.
func TestPortalClipboard(t *testing.T) {
	f := &waylandtest.FakePortal{RemoteDesktop: true, Clipboard: true, Node: 9, Width: 1280, Height: 720}
	d := fakePortal(t, f)
	s := startPortal(t, d, "")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	served, err := s.SetClipboard(ctx, "é✓")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-served:
	case <-ctx.Done():
		t.Fatal("the paste was not served")
	}
	if got := f.Pasted(); !slices.Equal(got, []string{"é✓"}) {
		t.Fatalf("pasted %q", got)
	}
	if text, err := s.Clipboard(ctx); err != nil || text != "é✓" {
		t.Fatalf("clipboard %q, %v", text, err)
	}
}

// TestPortalRestoreToken: the token is sent back with the devices on a
// remote desktop portal, and with the sources on a screen cast one.
func TestPortalRestoreToken(t *testing.T) {
	for _, rd := range []bool{true, false} {
		f := &waylandtest.FakePortal{RemoteDesktop: rd, Node: 3, Width: 800, Height: 600}
		d := fakePortal(t, f)
		first := startPortal(t, d, "")
		tok := first.RestoreToken()
		first.Close()
		f.Calls()
		second := startPortal(t, d, tok)
		if got := f.Tokens(); !slices.Equal(got, []string{tok}) {
			t.Errorf("remote desktop %v: the portal got %d token(s), want the first session's", rd, len(got))
		}
		if second.RestoreToken() == tok || second.RestoreToken() == "" {
			t.Errorf("remote desktop %v: the second session does not carry a new token", rd)
		}
		step := "SelectDevices"
		if !rd {
			step = "SelectSources"
		}
		if calls := strings.Join(f.Calls(), "; "); !strings.Contains(calls, step) || !strings.Contains(calls, "persist_mode=2") {
			t.Errorf("remote desktop %v: calls %q lack %s with persist_mode 2", rd, calls, step)
		}
	}
}

// TestPortalCancelled: a dialog the user cancelled (response 1) is an
// error that says so, and the session is closed.
func TestPortalCancelled(t *testing.T) {
	f := &waylandtest.FakePortal{RemoteDesktop: true, Respond: 1}
	d := fakePortal(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := StartPortal(ctx, d.Bus, "")
	if !errors.Is(err, ErrCancelled) || !strings.Contains(err.Error(), "dialog") {
		t.Fatalf("StartPortal: %v, want ErrCancelled", err)
	}
	if calls := f.Calls(); calls[len(calls)-1] != "Session.Close" {
		t.Fatalf("calls %q: the session was not closed", calls)
	}
	f.Respond = 2
	if _, err := StartPortal(ctx, d.Bus, ""); err == nil || errors.Is(err, ErrCancelled) || !strings.Contains(err.Error(), "response 2") {
		t.Fatalf("response 2: %v", err)
	}
}

// TestPortalViewOnly: a portal with ScreenCast only (wlroots, Hyprland)
// records the screen, and input says why it cannot go through.
func TestPortalViewOnly(t *testing.T) {
	f := &waylandtest.FakePortal{Node: 5, Width: 1920, Height: 1080}
	d := fakePortal(t, f)
	p, ok := HasPortal(d.Bus)
	if !ok || p.RemoteDesktop || p.Input() {
		t.Fatalf("HasPortal: %+v %v", p, ok)
	}
	s := startPortal(t, d, "")
	want := []string{
		"ScreenCast.CreateSession",
		"SelectSources types=1 multiple=false cursor_mode=2 persist_mode=2",
		"ScreenCast.Start",
		"OpenPipeWireRemote",
	}
	if got := f.Calls(); !slices.Equal(got, want) {
		t.Fatalf("calls\n got %q\nwant %q", got, want)
	}
	if st := s.Stream(); st.Node != 5 || st.Width != 1920 {
		t.Fatalf("stream %+v", st)
	}
	if !errors.Is(s.InputError(), ErrNoRemoteInput) {
		t.Fatalf("InputError %v", s.InputError())
	}
	for _, err := range []error{s.Pointer(1, 1), s.Button(BtnLeft, true), s.Key(30, true), s.Keysym('a', true)} {
		if !errors.Is(err, ErrNoRemoteInput) || !strings.Contains(err.Error(), "no remote input") {
			t.Fatalf("input: %v", err)
		}
	}
	if len(f.Calls()) != 0 {
		t.Fatal("input reached a portal without remote desktop")
	}
}

// TestPortalEnded: the desktop closing the session (the user stopped the
// sharing) ends it with ErrEnded.
func TestPortalEnded(t *testing.T) {
	f := &waylandtest.FakePortal{RemoteDesktop: true, Node: 5, Width: 640, Height: 480}
	d := fakePortal(t, f)
	s := startPortal(t, d, "")
	if err := f.EndSession(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
	if !errors.Is(s.Err(), ErrEnded) {
		t.Fatalf("Err %v", s.Err())
	}
	if err := s.Key(30, true); !errors.Is(err, ErrEnded) {
		t.Fatalf("input after the end: %v", err)
	}
}

// TestNoPortal: a bus without a portal has none, and starting says so.
func TestNoPortal(t *testing.T) {
	d := waylandtest.StartBus(t)
	if _, ok := HasPortal(d.Bus); ok {
		t.Fatal("a portal was found on an empty bus")
	}
	if _, err := StartPortal(context.Background(), d.Bus, ""); err == nil || !strings.Contains(err.Error(), "portal") {
		t.Fatalf("StartPortal: %v", err)
	}
}
