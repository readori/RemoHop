package desktop

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// zmqFFmpeg is an ffmpeg with the zmq filter, or the test is skipped.
func zmqFFmpeg(t *testing.T) string {
	t.Helper()
	ffmpeg, err := ffmpegPath()
	if err != nil {
		t.Skip("no ffmpeg")
	}
	if !hasZMQ(ffmpeg) {
		t.Skip("this ffmpeg has no zmq filter")
	}
	return ffmpeg
}

func hasZMQ(ffmpeg string) bool {
	out, _ := exec.Command(ffmpeg, "-hide_banner", "-filters").Output()
	return strings.Contains(string(out), " zmq ")
}

// shortDir is a new directory with a short path, gone after the test: a
// socket's path must fit a socket address, which t.TempDir's does not
// under every test's name and temporary directory (Windows).
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "kf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// kfDirsIn lists the socket directories in dir.
func kfDirsIn(dir string) []string {
	var left []string
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "remohop-kf-") {
			left = append(left, e.Name())
		}
	}
	return left
}

// forgetKeyForce drops what the probe found for ffmpeg, now and when the
// test ends: a test that changes where sockets go probes anew, and leaves
// nothing of it to the tests after it.
func forgetKeyForce(t *testing.T, ffmpeg string) {
	t.Helper()
	forget := func() {
		kfProbeMu.Lock()
		delete(kfProbeCache, ffmpeg)
		delete(kfKind, ffmpeg)
		kfProbeMu.Unlock()
	}
	forget()
	t.Cleanup(forget)
}

// setTempDir makes dir the temporary directory of this process for the
// test.
func setTempDir(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Setenv("TMP", dir)
		t.Setenv("TEMP", dir)
		return
	}
	t.Setenv("TMPDIR", dir)
}

// setHomeDir makes dir the user's home directory for the test.
func setHomeDir(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", dir)
		return
	}
	t.Setenv("HOME", dir)
}

// TestKeyForceKinds: a command reaches ffmpeg's zmq filter through every
// kind of socket kfMakers offers (on Windows the Unix socket only where
// ffmpeg's libzmq and the system take one: TestWinEncodersKeyForceSockets
// says), and a forcer that cannot reach its encoder fails a probe at once,
// not when ffmpeg ends.
func TestKeyForceKinds(t *testing.T) {
	ffmpeg := zmqFFmpeg(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	names := kfKindNames()
	makers := kfMakers()
	if len(names) != len(makers) {
		t.Fatalf("%d names for %d kinds", len(names), len(makers))
	}
	for i, m := range makers {
		start := time.Now()
		switch err := kfProbe(ctx, ffmpeg, m); {
		case err == nil:
			t.Logf("%s: a command reached the filter in %v", names[i], time.Since(start).Round(time.Millisecond))
		case runtime.GOOS == "windows" && names[i] != "loopback TCP":
			t.Logf("%s: %v", names[i], err)
		default:
			t.Errorf("%s: %v", names[i], err)
		}
	}

	// A port nothing binds: the forcer gives up after its dial wait.
	start := time.Now()
	err := kfProbe(ctx, ffmpeg, func() (*keyForcer, error) {
		k, err := newTCPKeyForcer()
		if err != nil {
			return nil, err
		}
		other, err := newTCPKeyForcer()
		if err != nil {
			return nil, err
		}
		k.sock = other.sock
		return k, nil
	})
	if err == nil {
		t.Fatal("a probe whose forcer dials a port nobody binds passed")
	}
	if d := time.Since(start); d > kfProbeDial+3*time.Second {
		t.Errorf("the failing probe took %v (ffmpeg's -t is 15 s): %v", d, err)
	}
	if !strings.Contains(err.Error(), "cannot send") || !strings.Contains(err.Error(), "dial") {
		t.Errorf("the failing probe does not say why the forcer could not connect: %v", err)
	}
}

// TestKeyForceFallback: where the temporary directory can hold no Unix
// socket (here: its path leaves no room for one in a socket address), the
// probe settles on the loopback TCP port, an encoder's forcer is made of
// that kind, and a command reaches the filter through it.
func TestKeyForceFallback(t *testing.T) {
	ffmpeg := zmqFFmpeg(t)
	deep := filepath.Join(t.TempDir(), strings.Repeat("d", 60), strings.Repeat("e", 60))
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	setTempDir(t, deep)
	setHomeDir(t, deep) // Windows has a second place for a Unix socket there
	forgetKeyForce(t, ffmpeg)
	if _, err := newKeyForcer(); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("a forcer in %s: %v, want its socket path too long", deep, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if !keyForceWorks(ctx, ffmpeg) {
		t.Fatal("no key frames on demand where the temporary directory holds no socket")
	}
	kfProbeMu.Lock()
	kind := kfKind[ffmpeg]
	kfProbeMu.Unlock()
	if name := kfKindNames()[kind]; name != "loopback TCP" {
		t.Fatalf("the probe chose %q", name)
	}
	k, err := newKeyForcerFor(ffmpeg)
	if err != nil {
		t.Fatal(err)
	}
	k.close()
	if k.network != "tcp" || !strings.HasPrefix(k.addr, "tcp://127.0.0.1:") {
		t.Errorf("the encoder's forcer is on %s %s", k.network, k.addr)
	}
	if err := kfProbe(ctx, ffmpeg, func() (*keyForcer, error) { return newKeyForcerFor(ffmpeg) }); err != nil {
		t.Errorf("through the kind the probe chose: %v", err)
	}
	// (On Windows an ffmpeg whose libzmq has the ipc transport leaves a
	// directory of its own there: libzmq tries a Unix socket for its
	// internal signalling first and does not remove the directory it made
	// for one that failed.)
	if left := kfDirsIn(deep); len(left) != 0 {
		t.Errorf("socket directories left in the temporary directory: %v", left)
	}
	if _, err := os.Stat(filepath.Join(deep, ".remohop-kf")); err == nil {
		t.Error("the socket directory in the home directory stayed, empty")
	}
}

// TestKeyForceHome: the second place for a Unix socket (Windows only, in
// kfMakers): a directory in the home directory that is there while a
// forcer uses it and gone with the last one.
func TestKeyForceHome(t *testing.T) {
	home := shortDir(t)
	setHomeDir(t, home)
	base := filepath.Join(home, ".remohop-kf")
	a, err := newHomeKeyForcer()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newHomeKeyForcer()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []*keyForcer{a, b} {
		if filepath.Dir(k.dir) != base || k.network != "unix" || k.addr != "ipc://"+k.sock {
			t.Errorf("a forcer in the home directory: dir %s, %s %s", k.dir, k.network, k.addr)
		}
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(base); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, %v; want it private", base, fi, err)
		}
	}
	a.close()
	if _, err := os.Stat(base); err != nil {
		t.Errorf("the directory went with a forcer still in it: %v", err)
	}
	b.close()
	if _, err := os.Stat(base); !os.IsNotExist(err) {
		t.Errorf("the directory stayed after the last forcer closed: %v", err)
	}
}

// TestKeyForceStuck: an earlier socket directory that still has its
// socket's file and cannot be removed (the test PC 761: Windows keeps the
// file a failed bind leaves under AppData, one more at each start of the
// app) stops the use of the directory it is in: a forcer there fails,
// saying why, and makes nothing new.
func TestKeyForceStuck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("on Windows with a session: TestWinDesktopE2EKeyForceHostile")
	}
	if os.Geteuid() == 0 {
		t.Skip("root removes anything")
	}
	base := shortDir(t)
	stuck := filepath.Join(base, "remohop-kf-stuck")
	sock := filepath.Join(stuck, "s")
	if err := os.MkdirAll(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-kfStale - time.Minute)
	os.Chtimes(stuck, past, past)
	// Make it one that cannot be removed.
	os.Chmod(stuck, 0o500)
	defer os.Chmod(stuck, 0o700)
	for i := 0; i < 2; i++ {
		k, err := newKeyForcerIn(base)
		if err == nil {
			k.close()
			t.Fatal("a forcer was made next to a socket that cannot be removed")
		}
		if !strings.Contains(err.Error(), "cannot be removed") || !strings.Contains(err.Error(), stuck) {
			t.Errorf("the forcer's error: %v", err)
		}
	}
	if ents, _ := os.ReadDir(base); len(ents) != 1 {
		t.Errorf("%d entries next to the stuck socket, want it alone", len(ents))
	}
}

// TestKeyForceUnixCheck: what the log says of this process's own Unix
// socket when ffmpeg's failed.
func TestKeyForceUnixCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows binds a Unix socket on some systems only (TestWinEncodersKeyForceSockets)")
	}
	base := shortDir(t)
	setTempDir(t, base)
	if got := kfUnixCheck(); got != "this process binds and reaches a Unix socket there" {
		t.Errorf("kfUnixCheck: %s", got)
	}
	if ents, _ := os.ReadDir(base); len(ents) != 0 {
		t.Errorf("kfUnixCheck left %d entries", len(ents))
	}
}

// TestKeyForceWhy: of what ffmpeg writes when its zmq filter cannot bind,
// the probe reports the filter's line, not the lines after it that only
// say something failed (all that the test PC 761's log had).
func TestKeyForceWhy(t *testing.T) {
	out := "[Parsed_zmq_0 @ 000001dcd22bddc0] Could not bind ZMQ socket to address 'ipc://C:\\Temp\\remohop-kf-1\\s': Invalid argument\r\n" +
		"[AVFilterGraph @ 0000024ea3360c00] Error initializing filters\r\n" +
		"Error opening output file -.\r\n" +
		"Error opening output files: Generic error in an external library\r\n"
	if got := kfWhy(out, "exit status 1"); !strings.Contains(got, "Could not bind ZMQ socket") || strings.Contains(got, "Error opening") {
		t.Errorf("kfWhy: %s", got)
	}
	out = "[in#0 @ 0x1] something else\n[out#0/null @ 0x2] Nothing was written into output file, because at least one of its streams received no packets.\n"
	if got := kfWhy(out, "exit status 1"); !strings.Contains(got, "something else") || !strings.Contains(got, "Nothing was written") {
		t.Errorf("kfWhy without a line of the filter's: %s", got)
	}
	if got := kfWhy(" \n", "exit status 1"); got != "exit status 1" {
		t.Errorf("kfWhy of nothing: %s", got)
	}
}

// TestKeyForceSweep: socket directories an earlier run left are removed
// when old, a fresh one (another encoder's) is kept, and close removes
// the forcer's directory with a file named like its socket in it.
func TestKeyForceSweep(t *testing.T) {
	base := shortDir(t)
	old := filepath.Join(base, "remohop-kf-old")
	fresh := filepath.Join(base, "remohop-kf-fresh")
	other := filepath.Join(base, "unrelated")
	for _, d := range []string{old, fresh, other} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(d, "s"), nil, 0o600)
	}
	past := time.Now().Add(-kfStale - time.Hour)
	// An old one whose socket someone listens on: an encoder that has run
	// for long.
	live := filepath.Join(base, "remohop-kf-live")
	if err := os.MkdirAll(live, 0o700); err != nil {
		t.Fatal(err)
	}
	ln, lerr := net.Listen("unix", filepath.Join(live, "s"))
	if lerr == nil {
		defer ln.Close()
		os.Chtimes(live, past, past)
	}
	os.Chtimes(old, past, past)
	os.Chtimes(other, past, past)
	k, err := newKeyForcerIn(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("an old socket directory is still there: %v", err)
	}
	if _, err := os.Stat(live); err != nil && lerr == nil {
		t.Errorf("the directory of a socket that is listened on went: %v", err)
	}
	for _, d := range []string{fresh, other} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s went: %v", d, err)
		}
	}
	os.WriteFile(k.sock, nil, 0o600)
	k.close()
	if _, err := os.Stat(k.dir); !os.IsNotExist(err) {
		t.Errorf("close left %s: %v", k.dir, err)
	}
}

// TestKeyForceCloseRetries: a socket directory that cannot be removed when
// the forcer closes (Windows may still hold the socket's file) does not
// keep close waiting, and is removed a moment later.
func TestKeyForceCloseRetries(t *testing.T) {
	k, err := newKeyForcerIn(shortDir(t))
	if err != nil {
		t.Fatal(err)
	}
	var fails atomic.Int32
	fails.Store(2)
	k.remove = func(dir string) error {
		if fails.Add(-1) >= 0 {
			return errors.New("the file is in use")
		}
		return removeKFDir(dir)
	}
	os.WriteFile(k.sock, nil, 0o600)
	start := time.Now()
	k.close()
	if d := time.Since(start); d > kfRemoveWait/2 {
		t.Errorf("close took %v", d)
	}
	if _, err := os.Stat(k.dir); err != nil {
		t.Fatalf("the directory went although removing it failed: %v", err)
	}
	for deadline := time.Now().Add(10 * kfRemoveWait); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(k.dir); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the directory was not removed after close")
		}
	}
	k.close() // again: nothing more to do
}
