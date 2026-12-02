// Package waylandtest starts a private headless GNOME desktop for tests: a
// session bus, PipeWire, WirePlumber and Mutter with one virtual monitor.
// It is used by the tests of internal/wayland and of the desktop service.
package waylandtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// Desktop is a private desktop for one test.
type Desktop struct {
	// Bus is a connection to the desktop's session bus.
	Bus *dbus.Conn
	// Env is the environment of a program on this desktop: its runtime
	// directory and session bus.
	Env []string
	// Mutter is the compositor's process.
	Mutter *exec.Cmd
	// Width and Height are the virtual monitor's size.
	Width, Height int
}

// Start starts a desktop with a 1280x720 monitor, stopped when the test
// ends. It skips the test with -short, or when one of the programs is not
// installed.
func Start(t testing.TB) *Desktop {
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
	d := &Desktop{Env: env, Width: 1280, Height: 720}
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
	d.Bus = WaitFor(t, "the session bus", func() (*dbus.Conn, bool) {
		c, err := dbus.Connect(addr)
		return c, err == nil
	})
	t.Cleanup(func() { d.Bus.Close() })
	start("pipewire")
	WaitFor(t, "PipeWire", func() (bool, bool) {
		_, err := os.Stat(filepath.Join(run, "pipewire-0"))
		return true, err == nil
	})
	start("wireplumber")
	d.Mutter = start("mutter", "--headless", "--wayland", "--no-x11", "--virtual-monitor", "1280x720")
	WaitFor(t, "Mutter's API", func() (bool, bool) {
		var has bool
		err := d.Bus.BusObject().Call("org.freedesktop.DBus.NameHasOwner", 0, "org.gnome.Mutter.ScreenCast").Store(&has)
		return true, err == nil && has
	})
	return d
}

// Setenv makes the desktop this process's own for the rest of the test:
// what it starts finds the desktop's session bus and PipeWire.
func (d *Desktop) Setenv(t testing.TB) {
	t.Helper()
	for _, kv := range d.Env {
		if k, v, _ := strings.Cut(kv, "="); k != "PATH" && k != "HOME" && k != "LANG" {
			t.Setenv(k, v)
		}
	}
}

// WaitFor calls f until it reports true, for up to 20 seconds, and returns
// its value; the test fails if it never does.
func WaitFor[T any](t testing.TB, what string, f func() (T, bool)) T {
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

func tail(b []byte, n int) []byte {
	if len(b) > n {
		return b[len(b)-n:]
	}
	return b
}
