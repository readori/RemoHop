package wayland

import (
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestMonitorsFrom(t *testing.T) {
	cur := map[string]dbus.Variant{"is-current": dbus.MakeVariant(true)}
	mode := func(w, h int32, props map[string]dbus.Variant) dcMode {
		return dcMode{ID: fmt.Sprintf("%dx%d", w, h), Width: w, Height: h, Props: props}
	}
	mons := []dcMonitor{
		{Spec: dcSpec{Connector: "HDMI-1"}, Modes: []dcMode{mode(1920, 1080, cur), mode(1280, 720, nil)}},
		{Spec: dcSpec{Connector: "eDP-1"}, Modes: []dcMode{mode(3840, 2160, nil), mode(2560, 1600, cur)}},
		{Spec: dcSpec{Connector: "DP-2"}, Modes: []dcMode{mode(1920, 1080, cur)}},
	}
	logical := []dcLogical{
		{X: 1280, Y: 0, Scale: 1, Monitors: []dcSpec{{Connector: "HDMI-1"}}},
		{X: 0, Y: 0, Scale: 2, Primary: true, Monitors: []dcSpec{{Connector: "eDP-1"}}},
		{X: 3200, Y: 0, Scale: 1, Transform: 1, Monitors: []dcSpec{{Connector: "DP-2"}}},
		{X: 9999, Y: 0, Scale: 1}, // no monitor: skipped
	}
	got := monitorsFrom(mons, logical)
	want := []Monitor{
		{Connector: "eDP-1", X: 0, Y: 0, Width: 2560, Height: 1600, Scale: 2, Primary: true},
		{Connector: "HDMI-1", X: 1280, Y: 0, Width: 1920, Height: 1080, Scale: 1},
		{Connector: "DP-2", X: 3200, Y: 0, Width: 1080, Height: 1920, Scale: 1},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("monitors\n got %+v\nwant %+v", got, want)
	}
}

// headless is a private desktop for one test: a session bus, PipeWire,
// WirePlumber and a headless Mutter with one 1280x720 virtual monitor.
type headless struct {
	bus    *dbus.Conn
	env    []string
	mutter *exec.Cmd
}

func startHeadless(t *testing.T) *headless {
	t.Helper()
	if testing.Short() {
		t.Skip("starts a headless desktop")
	}
	for _, p := range []string{"dbus-daemon", "pipewire", "wireplumber", "mutter"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skipf("%s is not installed", p)
		}
	}
	dir, err := os.MkdirTemp("", "rhwl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	run := filepath.Join(dir, "run")
	home := filepath.Join(dir, "home")
	for _, d := range []string{run, home} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	addr := "unix:path=" + filepath.Join(run, "bus")
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "XDG_RUNTIME_DIR=" + run,
		"DBUS_SESSION_BUS_ADDRESS=" + addr, "XDG_SESSION_TYPE=wayland", "LANG=C.UTF-8"}
	h := &headless{env: env}
	start := func(name string, args ...string) *exec.Cmd {
		cmd := exec.Command(name, args...)
		cmd.Env = env
		cmd.Dir = dir
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		log, err := os.Create(filepath.Join(dir, name+".log"))
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Start(); err != nil {
			t.Fatalf("start %s: %v", name, err)
		}
		t.Cleanup(func() {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			cmd.Wait()
			log.Close()
			if t.Failed() {
				b, _ := os.ReadFile(log.Name())
				t.Logf("%s's last output:\n%s", name, tail(b, 1500))
			}
		})
		return cmd
	}
	start("dbus-daemon", "--session", "--nofork", "--nopidfile", "--address="+addr)
	h.bus = waitFor(t, "the session bus", func() (*dbus.Conn, bool) {
		c, err := connect(addr)
		return c, err == nil
	})
	t.Cleanup(func() { h.bus.Close() })
	start("pipewire")
	waitFor(t, "PipeWire", func() (bool, bool) {
		_, err := os.Stat(filepath.Join(run, "pipewire-0"))
		return true, err == nil
	})
	start("wireplumber")
	h.mutter = start("mutter", "--headless", "--wayland", "--no-x11", "--virtual-monitor", "1280x720")
	waitFor(t, "Mutter's API", func() (bool, bool) { return true, HasMutter(h.bus) })
	return h
}

func tail(b []byte, n int) []byte {
	if len(b) > n {
		return b[len(b)-n:]
	}
	return b
}

func waitFor[T any](t *testing.T, what string, f func() (T, bool)) T {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		v, ok := f()
		if ok {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not come up", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestMutterSession(t *testing.T) {
	h := startHeadless(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	mons, err := MutterMonitors(ctx, h.bus)
	if err != nil {
		t.Fatal(err)
	}
	if len(mons) != 1 || mons[0].Width != 1280 || mons[0].Height != 720 || !mons[0].Primary || mons[0].Connector == "" {
		t.Fatalf("monitors: %+v", mons)
	}

	s, err := StartMutter(ctx, h.bus, Capture{Connector: mons[0].Connector, Cursor: true})
	if err != nil {
		t.Fatal(err)
	}
	st := s.Stream()
	if st.Node == 0 || st.Width != 1280 || st.Height != 720 || st.X != 0 || st.Y != 0 {
		t.Fatalf("stream: %+v", st)
	}
	for _, err := range []error{
		s.Pointer(100, 100),
		s.Button(BtnLeft, true), s.Button(BtnLeft, false),
		s.Wheel(AxisVert, 1), s.Wheel(AxisHoriz, -1),
		s.Key(30, true), s.Key(30, false),
		s.Keysym('a', true), s.Keysym('a', false),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Pointer(0, nanValue()); err == nil {
		t.Fatal("a NaN position was sent")
	}
	framesFollowPointer(t, h, s)

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
	default:
		t.Fatal("Done is open after Close")
	}
	if s.Err() != nil || s.Close() != nil {
		t.Fatalf("after Close: Err %v", s.Err())
	}
	if err := s.Pointer(1, 1); err == nil {
		t.Fatal("input after Close did not fail")
	}
}

func nanValue() float64 {
	var zero float64
	return zero / zero
}

// framesFollowPointer reads the stream with GStreamer while the pointer
// moves: Mutter sends a frame only when the picture changes, so frames
// arriving show both that the stream carries the screen and that the
// pointer moved on it.
func framesFollowPointer(t *testing.T, h *headless, s *MutterSession) {
	if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
		t.Log("no gst-launch-1.0: frames not checked")
		return
	}
	if exec.Command("gst-inspect-1.0", "pipewiresrc").Run() != nil {
		t.Log("no pipewiresrc: frames not checked")
		return
	}
	const frames = 5
	st := s.Stream()
	cmd := exec.Command("gst-launch-1.0", "-q", "pipewiresrc", fmt.Sprintf("path=%d", st.Node), fmt.Sprintf("num-buffers=%d", frames),
		"always-copy=true", "!", "videoconvert", "!", "video/x-raw,format=NV12", "!", "fdsink", "fd=1")
	cmd.Env = h.env
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(30 * time.Millisecond):
			}
			s.Pointer(float64(50+(i*37)%1100), float64(50+(i*23)%600))
		}
	}()
	got := make(chan error, 1)
	go func() {
		n, err := io.Copy(io.Discard, out)
		if want := int64(frames * st.Width * st.Height * 3 / 2); err == nil && n != want {
			err = fmt.Errorf("read %d bytes, want %d (%d frames)", n, want, frames)
		}
		got <- err
	}()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatalf("gst-launch: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no frames while the pointer moved")
	}
}

func TestMutterArea(t *testing.T) {
	h := startHeadless(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := StartMutter(ctx, h.bus, Capture{Area: image.Rect(100, 60, 740, 540)})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if st := s.Stream(); st.Node == 0 || st.X != 100 || st.Y != 60 || st.Width != 640 || st.Height != 480 {
		t.Fatalf("stream: %+v", st)
	}
}

func TestMutterSessionEndsWithCompositor(t *testing.T) {
	h := startHeadless(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := StartMutter(ctx, h.bus, Capture{})
	if err != nil {
		t.Fatal(err)
	}
	syscall.Kill(-h.mutter.Process.Pid, syscall.SIGKILL)
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not end with the compositor")
	}
	if s.Err() == nil || errors.Is(s.Err(), ErrEnded) {
		t.Fatalf("Err: %v", s.Err())
	}
	if err := s.Key(30, true); err == nil {
		t.Fatal("input after the end did not fail")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
