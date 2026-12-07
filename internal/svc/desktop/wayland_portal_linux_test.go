package desktop

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/wayland"
	"github.com/readori/RemoHop/internal/wayland/waylandtest"
)

// portalHost makes this process a host on a desktop whose portal is f:
// REMOHOP_WAYLAND as given, a config directory of its own, and the session
// the host keeps closed when the test ends. It returns the config
// directory.
func portalHost(t *testing.T, d *waylandtest.Desktop, setting string) string {
	t.Helper()
	if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
		t.Skip("gst-launch-1.0 is not installed")
	}
	d.Setenv(t)
	t.Setenv("REMOHOP_WAYLAND", setting)
	dir := t.TempDir()
	t.Setenv("REMOHOP_CONFIG_DIR", dir)
	t.Cleanup(func() {
		if s := heldPortal(); s != nil {
			dropPortal(s, false)
		}
	})
	return dir
}

func servePortal(t *testing.T, f *waylandtest.FakePortal) *waylandtest.Desktop {
	t.Helper()
	d := waylandtest.StartBus(t)
	f.Serve(t, d)
	return d
}

// TestPortalDiscover finds the capture through the portal: the monitor the
// dialog gave, the restore token stored privately, the session kept for
// the next discovery, and the token sent back once it was closed.
func TestPortalDiscover(t *testing.T) {
	f := &waylandtest.FakePortal{RemoteDesktop: true, Node: 9, X: 1920, Width: 1366, Height: 768}
	d := servePortal(t, f)
	dir := portalHost(t, d, "portal")

	spec, err := discoverCapture(0, 30)
	if err != nil {
		t.Fatal(err)
	}
	if spec.backend != waylandCaptureName || spec.wayland != portalKey || spec.x != 1920 || spec.width != 1366 || spec.height != 768 ||
		len(spec.displays) != 1 || spec.all {
		t.Fatalf("spec %q %q at %d %dx%d, %d display(s), all %v", spec.backend, spec.wayland, spec.x, spec.width, spec.height, len(spec.displays), spec.all)
	}
	// Frames are a multiple of 4 wide, as for Mutter.
	if in := strings.Join(spec.input, " "); !strings.Contains(in, "-video_size 1364x768") {
		t.Errorf("input %q", in)
	}
	path := filepath.Join(dir, portalTokenFile)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("token file mode %v, want 0600", fi.Mode().Perm())
	}
	if loadPortalToken() != f.Issued() {
		t.Error("the stored token is not the one the portal gave")
	}
	if !Wayland().PortalToken || Wayland().Backend != "portal" {
		t.Errorf("Wayland: %+v", Wayland())
	}
	f.Calls()

	// A second discovery (the session after a probe, a second viewer)
	// uses the same session: no second dialog.
	if _, err := discoverCapture(1, 30); err != nil {
		t.Fatal(err)
	}
	if calls := f.Calls(); len(calls) != 0 {
		t.Fatalf("a second discovery called the portal: %q", calls)
	}
	if inj, err := newInjector(spec); err != nil {
		t.Errorf("injector: %v", err)
	} else if _, ok := inj.(*waylandInjector); !ok {
		t.Errorf("injector %T, want the Wayland one", inj)
	}
	if why := unsupportedControls("")[ControlAllMonitors]; !strings.Contains(why, "portal") {
		t.Errorf("all monitors: %q", why)
	}
	for _, display := range []int{DisplayAll, 2} {
		if _, err := discoverCapture(display, 30); err == nil || !strings.Contains(err.Error(), "portal's dialog") {
			t.Errorf("display %d: %v", display, err)
		}
	}

	// Closed (it lingered unused), the next discovery starts a new
	// session with the stored token, and stores the new one.
	first := loadPortalToken()
	dropPortal(heldPortal(), false)
	if calls := f.Calls(); !slices.Equal(calls, []string{"Session.Close"}) {
		t.Fatalf("calls on close: %q", calls)
	}
	if _, err := discoverCapture(0, 30); err != nil {
		t.Fatal(err)
	}
	if got := f.Tokens(); !slices.Equal(got, []string{first}) {
		t.Errorf("the portal got %d token(s), want the stored one", len(got))
	}
	if tok := loadPortalToken(); tok == first || tok != f.Issued() {
		t.Error("the new token was not stored")
	}
}

// TestPortalInputThroughHost: viewer input and typed text reach the portal
// through the injector, with the pointer in the stream's coordinates.
func TestPortalInputThroughHost(t *testing.T) {
	f := &waylandtest.FakePortal{RemoteDesktop: true, Clipboard: true, Node: 9, Width: 1280, Height: 720}
	d := servePortal(t, f)
	portalHost(t, d, "portal")
	spec, err := discoverCapture(0, 30)
	if err != nil {
		t.Fatal(err)
	}
	inj, err := newInjector(spec)
	if err != nil {
		t.Fatal(err)
	}
	defer inj.close()
	// A run of the capture hub makes the session live for input.
	s := heldPortal()
	setLiveWayland(portalKey, s)
	defer clearLiveWayland(portalKey, s)
	f.Calls()
	for _, ev := range []InputEvent{
		{Kind: InputButton, X: 0.5, Y: 0.5, Button: 0, Down: true},
		{Kind: InputButton, X: 0.5, Y: 0.5, Button: 0, Down: false},
		{Kind: InputWheel, DY: 1},
		{Kind: InputKey, Code: "KeyQ", Down: true},
		{Kind: InputKey, Code: "KeyQ", Down: false},
	} {
		if err := inj.inject(ev); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		"PointerMotionAbsolute 9 640 360", "PointerButton 0x110 1",
		"PointerMotionAbsolute 9 640 360", "PointerButton 0x110 0",
		"PointerAxisDiscrete 0 1",
		"KeyboardKeycode 16 1", "KeyboardKeycode 16 0",
	}
	if got := f.Calls(); !slices.Equal(got, want) {
		t.Fatalf("calls\n got %q\nwant %q", got, want)
	}
	if err := inj.typeText("a✓", func() bool { return false }); err != nil {
		t.Fatal(err)
	}
	calls := strings.Join(f.Calls(), "; ")
	if !strings.Contains(calls, "KeyboardKeysym 0x61 1") || !strings.Contains(calls, "KeyboardKeycode 29 1; KeyboardKeycode 47 1") {
		t.Errorf("typing calls %q: want a by keysym, then Ctrl+V", calls)
	}
	if got := f.Pasted(); !slices.Equal(got, []string{"✓"}) {
		t.Errorf("pasted %q", got)
	}
}

// TestPortalViewOnlyHost: on a portal with ScreenCast only, the capture
// works and sessions are view only, saying why.
func TestPortalViewOnlyHost(t *testing.T) {
	f := &waylandtest.FakePortal{Node: 4, Width: 1920, Height: 1080}
	d := servePortal(t, f)
	portalHost(t, d, "portal")
	found, warning, err := CheckScreen()
	if err != nil || !strings.Contains(found, "desktop portal") || !strings.Contains(warning, "no remote input") {
		t.Fatalf("CheckScreen before a session: %q, %q, %v", found, warning, err)
	}
	if len(f.Calls()) != 0 {
		t.Fatal("CheckScreen started a portal session (it would show the dialog)")
	}
	spec, err := discoverCapture(0, 30)
	if err != nil {
		t.Fatal(err)
	}
	_, err = newInjector(spec)
	if !errors.Is(err, wayland.ErrNoRemoteInput) || !strings.Contains(err.Error(), "this compositor's portal offers no remote input") {
		t.Fatalf("injector: %v", err)
	}
	if found, _, _ := CheckScreen(); !strings.Contains(found, "1920x1080") {
		t.Errorf("CheckScreen during a session: %q", found)
	}
}

// TestPortalCancelledHost: a cancelled dialog fails discovery with the
// reason, and stores no token.
func TestPortalCancelledHost(t *testing.T) {
	f := &waylandtest.FakePortal{RemoteDesktop: true, Respond: 1}
	d := servePortal(t, f)
	dir := portalHost(t, d, "portal")
	_, err := discoverCapture(0, 30)
	if !errors.Is(err, wayland.ErrCancelled) || !strings.Contains(err.Error(), "dialog") {
		t.Fatalf("discover: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, portalTokenFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a token file after a cancelled dialog: %v", err)
	}
	if heldPortal() != nil {
		t.Error("a session is kept after a cancelled dialog")
	}
}

// TestWaylandAuto: auto takes the portal where there is one that records
// monitors and no Mutter, else X11, and only on a Wayland session; without
// the setting the host stays on X11.
func TestWaylandAuto(t *testing.T) {
	f := &waylandtest.FakePortal{Node: 4, Width: 800, Height: 600}
	d := servePortal(t, f)
	portalHost(t, d, "auto")
	if got := waylandChoice(); got != "portal" {
		t.Errorf("auto with a portal: %q", got)
	}
	t.Setenv("REMOHOP_WAYLAND", "")
	if got := waylandChoice(); got != "" {
		t.Errorf("no setting: %q, want X11", got)
	}
	t.Setenv("REMOHOP_WAYLAND", "auto")
	t.Setenv("XDG_SESSION_TYPE", "x11")
	t.Setenv("WAYLAND_DISPLAY", "")
	if got := waylandChoice(); got != "" {
		t.Errorf("auto on an X11 session: %q, want X11", got)
	}

	windows := servePortal(t, &waylandtest.FakePortal{WindowsOnly: true})
	windows.Setenv(t)
	if got := waylandChoice(); got != "" {
		t.Errorf("auto with a portal that records no monitor: %q, want X11", got)
	}
}

// TestPortalCapturePipeWire reads a PipeWire test stream through the
// portal's connection, as the host reads a real portal's: GStreamer gets
// the connection as its descriptor 3. It needs PipeWire, WirePlumber,
// pw-dump and GStreamer's PipeWire plugin, and is skipped without them.
func TestPortalCapturePipeWire(t *testing.T) {
	d := waylandtest.StartPipeWire(t)
	if _, err := exec.LookPath("pw-dump"); err != nil {
		t.Skip("pw-dump is not installed")
	}
	for _, el := range []string{"pipewiresrc", "pipewiresink", "videotestsrc"} {
		if exec.Command("gst-inspect-1.0", el).Run() != nil {
			t.Skipf("GStreamer has no %s", el)
		}
	}
	const w, h = 320, 240
	src := exec.Command("gst-launch-1.0", "-q", "videotestsrc", "is-live=true", "!",
		"video/x-raw,format=BGRx,width=320,height=240,framerate=30/1", "!",
		"pipewiresink", "mode=provide", "stream-properties=props,media.class=Video/Source,node.name=remohop-portal-test")
	src.Env = d.Env
	if err := src.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { src.Process.Kill(); src.Wait() })
	node := waylandtest.WaitFor(t, "the test stream's node", func() (uint32, bool) {
		dump := exec.Command("pw-dump")
		dump.Env = d.Env
		out, err := dump.Output()
		if err != nil {
			return 0, false
		}
		var objs []struct {
			ID   uint32
			Type string
			Info struct {
				Props map[string]any
			}
		}
		if json.Unmarshal(out, &objs) != nil {
			return 0, false
		}
		for _, o := range objs {
			if o.Type == "PipeWire:Interface:Node" && o.Info.Props["node.name"] == "remohop-portal-test" {
				return o.ID, true
			}
		}
		return 0, false
	})

	var opened atomic.Int32
	f := &waylandtest.FakePortal{RemoteDesktop: true, Node: node, Width: w, Height: h,
		PipeWire: func() (*os.File, error) {
			opened.Add(1)
			c, err := net.Dial("unix", filepath.Join(d.Runtime, "pipewire-0"))
			if err != nil {
				return nil, err
			}
			defer c.Close()
			return c.(*net.UnixConn).File()
		}}
	f.Serve(t, d)
	portalHost(t, d, "portal")
	spec, err := discoverCapture(0, 30)
	if err != nil {
		t.Fatal(err)
	}
	r, release, _, err := spec.attach(30, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	defer r.Close()
	frame := make([]byte, w*h*3/2)
	r.SetReadDeadline(time.Now().Add(15 * time.Second))
	for i := 0; i < 10; i++ {
		if _, err := io.ReadFull(r, frame); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
	}
	if opened.Load() != 1 {
		t.Errorf("%d PipeWire connections opened, want the start's one", opened.Load())
	}
	if !gstReads(fmt.Sprintf("fd=%d", pipeWireFD), fmt.Sprintf("path=%d", node)) {
		t.Error("no pipeline reads the node through descriptor 3")
	}
}

// gstReads reports whether one of this user's pipelines has all of args.
func gstReads(args ...string) bool {
	cmdlines, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, p := range cmdlines {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		have := strings.Split(string(b), "\x00")
		if filepath.Base(have[0]) == "gst-launch-1.0" && !slices.ContainsFunc(args, func(a string) bool { return !slices.Contains(have, a) }) {
			return true
		}
	}
	return false
}
