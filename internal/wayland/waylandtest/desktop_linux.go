// Package waylandtest starts a private headless GNOME desktop for tests: a
// session bus, PipeWire, WirePlumber and Mutter with one virtual monitor.
// It is used by the tests of internal/wayland and of the desktop service.
package waylandtest

import (
	"fmt"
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
	// mutterLog is Mutter's output, with its input debugging on.
	mutterLog string
}

// Start starts a desktop with a 1280x720 monitor, stopped when the test
// ends. It skips the test with -short, or when one of the programs is not
// installed.
func Start(t testing.TB) *Desktop {
	t.Helper()
	return StartSize(t, 1280, 720)
}

// StartSize is Start with a monitor of width×height.
func StartSize(t testing.TB, width, height int) *Desktop {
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
	d := &Desktop{Env: env, Width: width, Height: height}
	start := func(name string, args ...string) *exec.Cmd {
		cmd := exec.Command(name, args...)
		cmd.Env = env
		if name == "mutter" {
			// The input it receives, for MutterLog.
			cmd.Env = append(append([]string(nil), env...), "MUTTER_DEBUG=input,input-events")
		}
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
	d.mutterLog = filepath.Join(dir, "mutter.log")
	d.Mutter = start("mutter", "--headless", "--wayland", "--no-x11", "--virtual-monitor", fmt.Sprintf("%dx%d", width, height))
	WaitFor(t, "Mutter's API", func() (bool, bool) {
		var has bool
		err := d.Bus.BusObject().Call("org.freedesktop.DBus.NameHasOwner", 0, "org.gnome.Mutter.ScreenCast").Store(&has)
		return true, err == nil && has
	})
	return d
}

// WaitMutterLog waits until Mutter's output has a line containing each of
// want, in that order, after the first line that contains after (or from
// the start, if after is ""). Mutter writes a line for each input event it
// emits from a remote desktop session ("Emitting virtual key-press of key
// 0x1e"). A bare Mutter, without GNOME Shell, does not hand that input on
// to the windows of programs (seen with Mutter 46), so tests check what
// Mutter received.
func (d *Desktop) WaitMutterLog(t testing.TB, after string, want ...string) {
	t.Helper()
	WaitFor(t, fmt.Sprintf("Mutter's log lines %q", want), func() (bool, bool) {
		b, _ := os.ReadFile(d.mutterLog)
		log := string(b)
		if after != "" {
			i := strings.Index(log, after)
			if i < 0 {
				return false, false
			}
			log = log[i+len(after):]
		}
		for _, w := range want {
			i := strings.Index(log, w)
			if i < 0 {
				return false, false
			}
			log = log[i+len(w):]
		}
		return true, true
	})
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
