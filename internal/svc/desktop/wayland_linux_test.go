package desktop

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/wayland/waylandtest"
)

func TestGstArgs(t *testing.T) {
	got := strings.Join(gstArgs(42, 30, 1280, 720), " ")
	for _, want := range []string{
		"pipewiresrc path=42 keepalive-time=133 always-copy=true !",
		"video/x-raw,format=NV12,width=1280,height=720,colorimetry=bt709 !",
		"fdsink fd=1",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("pipeline %q lacks %q", got, want)
		}
	}
	if got := strings.Join(gstArgs(1, 60, 2, 2), " "); !strings.Contains(got, "keepalive-time=100") {
		t.Errorf("at 60 fps the keepalive is at least 100 ms: %q", got)
	}
}

func TestWaylandBackend(t *testing.T) {
	for v, want := range map[string]string{"": "", "off": "", "mutter": "mutter", " Mutter ": "mutter", "portal": ""} {
		t.Setenv("REMOHOP_WAYLAND", v)
		if got := waylandBackend(); got != want {
			t.Errorf("REMOHOP_WAYLAND=%q: %q, want %q", v, got, want)
		}
	}
}

// gstRunning counts this user's pipelines reading a PipeWire node.
func gstRunning(t *testing.T) int {
	t.Helper()
	cmdlines, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	n := 0
	for _, p := range cmdlines {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		args := strings.Split(string(b), "\x00")
		if len(args) > 2 && filepath.Base(args[0]) == "gst-launch-1.0" && slices.Contains(args, "pipewiresrc") &&
			slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "fd=1") }) {
			n++
		}
	}
	return n
}

// TestWaylandCapture records a headless GNOME desktop through Mutter and
// the capture hub: the monitor found, frames at the asked rate although the
// screen is still (the hub repeats them), no input yet, and the screen
// cast gone once the session left.
func TestWaylandCapture(t *testing.T) {
	d := waylandtest.Start(t)
	if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
		t.Skip("gst-launch-1.0 is not installed")
	}
	if exec.Command("gst-inspect-1.0", "pipewiresrc").Run() != nil {
		t.Skip("GStreamer has no pipewiresrc")
	}
	d.Setenv(t)
	t.Setenv("REMOHOP_WAYLAND", "mutter")
	before := gstRunning(t)

	spec, err := discoverCapture(0, 30)
	if err != nil {
		t.Fatal(err)
	}
	if spec.backend != waylandCaptureName || spec.width != d.Width || spec.height != d.Height || len(spec.displays) != 1 {
		t.Fatalf("capture %q %dx%d with %d display(s), want %q %dx%d with 1", spec.backend, spec.width, spec.height, len(spec.displays),
			waylandCaptureName, d.Width, d.Height)
	}
	if spec.noCursor != nil {
		t.Error("the Wayland capture cannot leave the pointer to the client")
	}
	if inj, err := newInjector(spec); err != nil {
		t.Errorf("injector: %v", err)
	} else if _, ok := inj.(*mutterInjector); !ok {
		t.Errorf("injector %T, want the Mutter one", inj)
	}
	if _, err := discoverCapture(2, 30); err == nil {
		t.Error("a second display that does not exist was found")
	}

	r, release, _, err := spec.attach(30, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	size := d.Width * d.Height * 3 / 2
	frame := make([]byte, size)
	start := time.Now()
	frames := 0
	r.SetReadDeadline(time.Now().Add(10 * time.Second))
	for time.Since(start) < 2*time.Second {
		if _, err := io.ReadFull(r, frame); err != nil {
			t.Fatalf("after %d frames: %v", frames, err)
		}
		frames++
	}
	t.Logf("%d frames in 2s", frames)
	// 30 fps for two seconds of a still screen; the first frame may take a
	// moment.
	if frames < 40 {
		t.Errorf("%d frames in 2s at 30 fps", frames)
	}
	if gstRunning(t) != before+1 {
		t.Errorf("%d pipelines while one session watches, want %d", gstRunning(t), before+1)
	}
	release()
	waylandtest.WaitFor(t, "the end of the screen cast after the session left", func() (bool, bool) {
		return true, gstRunning(t) == before
	})
}

// TestWaylandCaptureEndsWithDesktop: when the compositor goes away, the
// session's pipe ends and a new session says why it cannot start.
func TestWaylandCaptureEndsWithDesktop(t *testing.T) {
	d := waylandtest.Start(t)
	if exec.Command("gst-inspect-1.0", "pipewiresrc").Run() != nil {
		t.Skip("GStreamer has no pipewiresrc")
	}
	d.Setenv(t)
	t.Setenv("REMOHOP_WAYLAND", "mutter")
	spec, err := discoverCapture(1, 15)
	if err != nil {
		t.Fatal(err)
	}
	r, release, _, err := spec.attach(15, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	defer r.Close()
	syscall.Kill(-d.Mutter.Process.Pid, syscall.SIGKILL)
	r.SetReadDeadline(time.Now().Add(15 * time.Second))
	if _, err := io.Copy(io.Discard, r); err != nil {
		t.Fatalf("the pipe did not end with the desktop: %v", err)
	}
	if _, err := discoverCapture(1, 15); err == nil {
		t.Error("a capture was found without a compositor")
	}
}

// TestWaylandSession runs a desktop session on the Mutter capture: the
// monitor's size in the hello, view only with the reason, and an H.264
// stream that decodes to the monitor's size.
func TestWaylandSession(t *testing.T) {
	d := waylandtest.Start(t)
	if exec.Command("gst-inspect-1.0", "pipewiresrc").Run() != nil {
		t.Skip("GStreamer has no pipewiresrc")
	}
	if _, err := ffmpegPath(); err != nil {
		t.Skip("no ffmpeg")
	}
	d.Setenv(t)
	t.Setenv("REMOHOP_WAYLAND", "mutter")
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	sess, err := Open(ctx, client, Options{FPS: 30, Codec: codecH264})
	if err != nil {
		if strings.Contains(err.Error(), "no working") {
			t.Skipf("no H.264 encoder here: %v", err)
		}
		t.Fatal(err)
	}
	defer sess.Close()
	h := sess.Hello()
	t.Logf("hello: %dx%d %s %s; input %v (%s)", h.Width, h.Height, h.Codec, h.Encoder, h.Input, h.InputError)
	if h.Width != d.Width || h.Height != d.Height {
		t.Fatalf("geometry %dx%d, want %dx%d", h.Width, h.Height, d.Width, d.Height)
	}
	if !h.Input {
		t.Fatalf("no input: %s", h.InputError)
	}
	path := filepath.Join(t.TempDir(), "out.mp4")
	rec, err := NewRecorder(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.SetStream(h); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for n := 0; n < 30; {
		f, hello := nextFrame(t, ctx, sess)
		if hello != nil {
			t.Fatalf("unexpected hello %+v", hello)
		}
		if n == 0 && !f.Key {
			t.Fatal("first frame is not a key frame")
		}
		if err := rec.WriteFrame(f); err != nil {
			t.Fatal(err)
		}
		n++
	}
	// A still screen: the frames come from the hub's repeats.
	t.Logf("30 frames in %v", time.Since(start))
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	if w, hh, _ := decodeLast(t, path); w != d.Width || hh != d.Height {
		t.Fatalf("decoded %dx%d", w, hh)
	}

	// Input from the viewer reaches Mutter through the session that
	// records the screen: a click in the middle, a key, and typed text,
	// with the characters a US keyboard lacks pasted.
	for _, ev := range []InputEvent{
		{Kind: InputButton, X: 0.5, Y: 0.5, Button: 0, Down: true},
		{Kind: InputButton, X: 0.5, Y: 0.5, Button: 0, Down: false},
		{Kind: InputKey, Code: "KeyQ", Down: true},
		{Kind: InputKey, Code: "KeyQ", Down: false},
	} {
		if err := sess.SendInput(ev); err != nil {
			t.Fatal(err)
		}
	}
	d.WaitMutterLog(t, "", "abs=(640.000000, 360.000000)", "virtual button-press of button 0x110", "virtual button-release of button 0x110",
		"virtual key-press of key 0x10", "virtual key-release of key 0x10")
	if err := sess.TypeText(ctx, "a✓"); err != nil {
		t.Fatal(err)
	}
	// "a" by keysym, then Ctrl+V for the check mark.
	d.WaitMutterLog(t, "virtual key-release of key 0x10", "virtual key-press of key 0x1d", "virtual key-press of key 0x2f")
}
