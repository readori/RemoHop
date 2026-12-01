package desktop

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// Key frames on demand on a real Windows (REMOHOP_DESKTOP_E2E=1). The
// tests' names put them in the Windows E2E's encoder and session steps.
//
// They run with the ffmpeg of REMOHOP_FFMPEG. Whether a Unix socket is
// tried in earnest depends on it: the libzmq of Gyan's builds has no ipc
// transport on Windows ("Protocol not supported"), that of BtbN's (RemoHop's
// pinned build, and the test PC 761's) has.

// winLine is s on one line, cut to max bytes.
func winLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		s = s[:max] + "…"
	}
	return s
}

// winRun runs a command and returns what it wrote, on one line.
func winRun(name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	s := winLine(string(out), 500)
	if err != nil {
		s += " [" + err.Error() + "]"
	}
	return s
}

// winAttrs names the attributes of path that matter to a socket there.
func winAttrs(path string) string {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err.Error()
	}
	a, err := syscall.GetFileAttributes(p)
	if err != nil {
		return err.Error()
	}
	var f []string
	for _, b := range []struct {
		bit  uint32
		name string
	}{{0x400, "reparse point"}, {0x800, "compressed"}, {0x4000, "encrypted"}} {
		if a&b.bit != 0 {
			f = append(f, b.name)
		}
	}
	if len(f) == 0 {
		return "plain"
	}
	return strings.Join(f, ", ")
}

// winLongPath is p without short (8.3) names, as far as it exists.
func winLongPath(p string) string {
	in, err := syscall.UTF16FromString(p)
	if err != nil {
		return p
	}
	out := make([]uint16, 1024)
	n, err := syscall.GetLongPathName(&in[0], &out[0], uint32(len(out)))
	if err != nil || n == 0 || int(n) > len(out) {
		return p
	}
	return syscall.UTF16ToString(out[:n])
}

// winUnixSocket binds a Unix socket in a new directory under base with
// Go's own net package, connects to it, and says what happened, a file a
// failed bind left and a directory that cannot be removed included.
func winUnixSocket(base string) string {
	dir, err := os.MkdirTemp(base, "remohop-socktest-")
	if err != nil {
		return "no directory: " + err.Error()
	}
	sock := filepath.Join(dir, "s")
	res := ""
	ln, err := net.Listen("unix", sock)
	if err != nil {
		res = "bind fails: " + err.Error()
		if ents, _ := os.ReadDir(dir); len(ents) > 0 {
			_, serr := os.Lstat(sock)
			res += fmt.Sprintf("; the failed bind left a file (%s; lstat: %v; cipher /c: %s)", winAttrs(sock), serr, winLine(winRun("cipher.exe", "/c", sock), 200))
		}
	} else {
		res = "binds (the socket's file: " + winAttrs(sock) + ")"
		go func() {
			if c, err := ln.Accept(); err == nil {
				c.Close()
			}
		}()
		if c, err := net.DialTimeout("unix", sock, 2*time.Second); err != nil {
			res += "; connect fails: " + err.Error()
		} else {
			c.Close()
			res += "; connects"
		}
		ln.Close()
	}
	if err := removeKFDir(dir); err != nil {
		res += "; CANNOT BE REMOVED: " + err.Error()
	}
	return res
}

// kfNoneLeft waits for the socket directories in dir to go (close removes
// one in the background if it cannot at once) and fails the test if any
// stays. It also says what else is there: ffmpeg's libzmq makes a
// directory of its own in the temporary directory for a Unix socket it
// signals itself through, and leaves it where that socket failed.
func kfNoneLeft(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(kfRemoveTries*kfRemoveWait + time.Second)
	for len(kfDirsIn(dir)) > 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	left := kfDirsIn(dir)
	var other []string
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), "remohop-kf-") && len(other) < 6 {
			other = append(other, e.Name())
		}
	}
	t.Logf("RESULT socket directories left in %s: %d %v; other entries there: %d %v", dir, len(left), left, len(ents)-len(left), other)
	if len(left) > 0 {
		t.Errorf("%d socket directories left in %s", len(left), dir)
	}
}

// winVolume names the file system of path's volume and what it has of
// what a socket's file needs.
func winVolume(path string) string {
	root, err := syscall.UTF16PtrFromString(filepath.VolumeName(path) + `\`)
	if err != nil {
		return err.Error()
	}
	var flags uint32
	fs := make([]uint16, 64)
	if err := windows.GetVolumeInformation(root, nil, 0, nil, nil, &flags, &fs[0], uint32(len(fs))); err != nil {
		return err.Error()
	}
	s := syscall.UTF16ToString(fs)
	if flags&windows.FILE_SUPPORTS_REPARSE_POINTS == 0 {
		s += ", no reparse points"
	}
	if flags&windows.FILE_SUPPORTS_ENCRYPTION != 0 {
		s += ", EFS"
	}
	return s
}

// winHold opens path so that nothing can delete it until the test ends.
func winHold(t *testing.T, path string) {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { windows.CloseHandle(h) })
}

// kfHomeGone waits for the socket directory in the home directory to go
// with its last forcer, and fails the test if it stays.
func kfHomeGone(t *testing.T) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	base := filepath.Join(home, ".remohop-kf")
	deadline := time.Now().Add(kfRemoveTries*kfRemoveWait + time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(base); err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Errorf("%s stayed behind with %v", base, kfDirsIn(base))
}

// kfSweepAgain makes the next forcer in the temporary directory look at
// what earlier ones left there again (it does once per process), now and
// after the test.
func kfSweepAgain(t *testing.T) {
	t.Helper()
	again := func() {
		kfSwept.Delete("")
		kfBad.Delete("")
	}
	again()
	t.Cleanup(again)
}

// winKeyForceSockets is TestWinEncodersKeyForceSockets with ffmpeg.
func winKeyForceSockets(t *testing.T, ffmpeg string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	// Its own temporary directory: what is left in it is this test's.
	temp := filepath.Join(winLongPath(os.TempDir()), fmt.Sprintf("rhkf-%d", os.Getpid()))
	if err := os.MkdirAll(temp, 0o700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(temp)
	t.Logf("RESULT %s; temporary directory %s (%s) on %s", winRun("cmd.exe", "/c", "ver"), os.TempDir(), winAttrs(os.TempDir()), winVolume(os.TempDir()))
	for _, env := range []string{"APPDATA", "LOCALAPPDATA"} {
		t.Logf("RESULT %%%s%% is %s (%s)", env, os.Getenv(env), winAttrs(os.Getenv(env)))
	}

	// Where Windows binds a Unix socket for this process at all: the
	// temporary directory, and places outside AppData. (Where a bind fails
	// and leaves its file, as under 761's AppData, the line says what each
	// way of deleting it got, and that file stays.)
	bases := []struct{ name, dir string }{{"the temporary directory", os.TempDir()}}
	for _, env := range []string{"USERPROFILE", "ProgramData", "PUBLIC"} {
		if d := os.Getenv(env); d != "" {
			bases = append(bases, struct{ name, dir string }{"%" + env + "%", d})
		}
	}
	for _, b := range bases {
		t.Logf("RESULT a Unix socket of this process in %s (%s, %s): %s", b.name, b.dir, winAttrs(b.dir), winUnixSocket(b.dir))
	}

	setTempDir(t, temp)
	kfSweepAgain(t)
	forgetKeyForce(t, ffmpeg)
	names := kfKindNames()
	var tempErr error
	for i, m := range kfMakers() {
		start := time.Now()
		_, err := kfProbeRun(ctx, ffmpeg, m, "info")
		t.Logf("RESULT key frames on demand through the %s: %v (%v)", names[i], err, time.Since(start).Round(time.Millisecond))
		if i == 0 {
			tempErr = err
		}
	}
	if !keyForceWorks(ctx, ffmpeg) {
		kfProbeMu.Lock()
		err := kfProbeCache[ffmpeg].err
		kfProbeMu.Unlock()
		if err != nil && strings.Contains(err.Error(), "No such filter") {
			t.Skipf("this ffmpeg has no zmq filter: %v", err)
		}
		t.Fatalf("no key frames on demand through any kind of socket: %v", err)
	}
	kfProbeMu.Lock()
	kind := kfKind[ffmpeg]
	kfProbeMu.Unlock()
	t.Logf("RESULT the probe settles on the %s", names[kind])
	if err := kfProbe(ctx, ffmpeg, func() (*keyForcer, error) { return newKeyForcerFor(ffmpeg) }); err != nil {
		t.Errorf("an encoder's forcer of the kind the probe chose (%s) failed: %v", names[kind], err)
	}
	if tempErr != nil {
		// The temporary directory takes no socket here (761): each try
		// there left a socket file Windows will not delete ("The file
		// cannot be accessed by the system"), which the sweep then finds
		// and stops using the directory for (see the session's own run:
		// no new ones). Those are the test's own tries, not leftovers of
		// an encoder that ran.
		t.Logf("RESULT the temporary directory takes no socket here, so its tries' files may stay: %d in %s", len(kfDirsIn(temp)), temp)
	} else {
		kfNoneLeft(t, temp)
	}
	kfHomeGone(t)
}

// TestWinEncodersKeyForceSockets reports where this Windows binds a Unix
// socket at all (for this process: the temporary directory and the places
// outside AppData a socket could go), what the probe finds with each kind
// of socket and why, with the zmq filter's own line, and checks that the
// kind the probe settles on carries a command for an encoder's forcer and
// that no socket directory stays behind. Its RESULT lines are what to read
// on a PC where key frames take restarts.
func TestWinEncodersKeyForceSockets(t *testing.T) {
	winKeyForceSockets(t, winDesktopE2E(t))
}

// TestWinEncodersKeyForceRemove: each way removeSocketFile has of deleting
// a Unix socket's file deletes one (on a Windows that is in order the
// first does; the others are for one that is not: 761).
func TestWinEncodersKeyForceRemove(t *testing.T) {
	winDesktopE2E(t)
	socket := func(t *testing.T) string {
		sock := filepath.Join(shortDir(t), "s")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Skipf("this Windows binds no Unix socket in the temporary directory: %v", err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		ln.Close()
		if a := winAttrs(sock); !strings.Contains(a, "reparse point") {
			t.Fatalf("the socket's file is %s, want a reparse point", a)
		}
		return sock
	}
	gone := func(t *testing.T, sock string) {
		if _, err := os.Lstat(sock); err == nil {
			t.Errorf("the socket's file is still there (%s)", winAttrs(sock))
		}
	}
	t.Run("delete", func(t *testing.T) {
		sock := socket(t)
		if err := removeSocketFile(sock); err != nil {
			t.Fatal(err)
		}
		gone(t, sock)
	})
	t.Run("delete at close", func(t *testing.T) {
		sock := socket(t)
		if err := winDeleteAtClose(sock); err != nil {
			t.Fatal(err)
		}
		gone(t, sock)
	})
	t.Run("without the reparse point", func(t *testing.T) {
		sock := socket(t)
		if err := winDropReparse(sock); err != nil {
			t.Fatal(err)
		}
		if a := winAttrs(sock); strings.Contains(a, "reparse point") {
			t.Errorf("the file is still a reparse point (%s)", a)
		}
		if err := os.Remove(sock); err != nil {
			t.Fatal(err)
		}
		gone(t, sock)
	})
	// One that nothing deletes: the error names every way tried.
	t.Run("held", func(t *testing.T) {
		sock := filepath.Join(shortDir(t), "s")
		if err := os.WriteFile(sock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		winHold(t, sock)
		err := removeSocketFile(sock)
		t.Logf("RESULT deleting a file that is held open: %v", err)
		if err == nil || !strings.Contains(err.Error(), "delete at close") || !strings.Contains(err.Error(), "reparse point") {
			t.Errorf("removeSocketFile of a held file: %v", err)
		}
	})
}

// winEFSDir makes a directory in base whose files Windows encrypts (EFS:
// cipher /e), and reports whether it is encrypted.
func winEFSDir(t *testing.T, base string) (string, bool) {
	t.Helper()
	dir, err := os.MkdirTemp(base, "remohop-efs-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	out := winRun("cipher.exe", "/e", dir)
	f := filepath.Join(dir, "probe")
	os.WriteFile(f, []byte("x"), 0o600)
	ok := strings.Contains(winAttrs(dir), "encrypted") && strings.Contains(winAttrs(f), "encrypted")
	os.Remove(f)
	t.Logf("RESULT a directory encrypted with EFS (cipher /e), %s: %v (%s)", dir, ok, winLine(out, 200))
	return dir, ok
}

// winKeyForceHostile is TestWinDesktopE2EKeyForceHostile with ffmpeg.
func winKeyForceHostile(t *testing.T, ffmpeg string) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	if !hasZMQ(ffmpeg) {
		t.Skip("this ffmpeg has no zmq filter")
	}
	t.Setenv("REMOHOP_FFMPEG", ffmpeg)
	// Nothing of a session belongs under %ProgramData%: RemoHop's
	// directory there is the Windows service's.
	pd := t.TempDir()
	t.Setenv("ProgramData", pd)
	names := kfKindNames()
	// session runs one with temp as the temporary directory and returns
	// the kind of socket its key frames went through.
	session := func(t *testing.T, temp string) string {
		setTempDir(t, temp)
		kfSweepAgain(t)
		forgetKeyForce(t, ffmpeg)
		if !keyForceWorks(ctx, ffmpeg) {
			t.Fatal("no key frames on demand through any kind of socket")
		}
		kfProbeMu.Lock()
		kind := names[kfKind[ffmpeg]]
		kfProbeMu.Unlock()
		st := winKeyframe(t)
		t.Logf("RESULT a session there: key frames through the %s, %d forced, %d encoder restarts %v", kind, st.ForcedKeys, st.Restarts, st.RestartCounts)
		if st.Restarts != 0 || st.ForcedKeys < 2 {
			t.Errorf("key frames took encoder restarts: %d restarts %v, %d forced", st.Restarts, st.RestartCounts, st.ForcedKeys)
		}
		return kind
	}
	t.Run("encrypted", func(t *testing.T) {
		efs, ok := winEFSDir(t, winLongPath(os.Getenv("LOCALAPPDATA")))
		if !ok {
			t.Skip("RESULT RUNNER LIMIT: this Windows encrypts no directory (no EFS)")
		}
		session(t, efs)
		kfNoneLeft(t, efs)
		kfHomeGone(t)
	})
	t.Run("stuck", func(t *testing.T) {
		temp := shortDir(t)
		stuck := filepath.Join(temp, "remohop-kf-stuck")
		if err := os.Mkdir(stuck, 0o700); err != nil {
			t.Fatal(err)
		}
		sock := filepath.Join(stuck, "s")
		if err := os.WriteFile(sock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		winHold(t, sock) // held open: Windows deletes no such file
		past := time.Now().Add(-kfStale - time.Minute)
		os.Chtimes(stuck, past, past)
		kind := session(t, temp)
		if kind == "temporary directory" {
			t.Error("the session's sockets went next to one that cannot be removed")
		}
		if _, err := newKeyForcer(); err == nil || !strings.Contains(err.Error(), "cannot be removed") {
			t.Errorf("a forcer in that temporary directory: %v", err)
		}
		left := kfDirsIn(temp)
		t.Logf("RESULT socket directories in %s after the session: %v (the one that was there)", temp, left)
		if len(left) != 1 {
			t.Errorf("%d socket directories next to the one that cannot be removed", len(left)-1)
		}
		kfHomeGone(t)
	})
	t.Run("nosocket", func(t *testing.T) {
		deep := filepath.Join(t.TempDir(), strings.Repeat("d", 50), strings.Repeat("e", 50))
		if err := os.MkdirAll(deep, 0o700); err != nil {
			t.Fatal(err)
		}
		setHomeDir(t, deep)
		if kind := session(t, deep); kind != "loopback TCP" {
			t.Errorf("the probe chose the %s, want the loopback TCP", kind)
		}
		kfNoneLeft(t, deep)
	})
	if ents, _ := os.ReadDir(pd); len(ents) != 0 {
		t.Errorf("a session made %s under %%ProgramData%%", ents[0].Name())
	}
}

// TestWinDesktopE2EKeyForceHostile runs sessions where a Unix socket for
// key frames is in doubt or out, and checks that a viewer's key frames are
// forced, without one encoder restart, and that no socket directory stays
// behind:
//   - with the temporary directory encrypted (EFS). 761's AppData is
//     marked so, and its Windows (Home) binds no Unix socket under it;
//     Windows 11 26200 and Windows Server 2025 do in a directory they
//     encrypt, so here this shows the sockets working where they can;
//   - with a socket directory in the temporary directory that an earlier
//     run left and that cannot be removed, which is what 761's temporary
//     directory holds: no socket may go there, and none is added; the
//     sockets go to the home directory (an ffmpeg whose libzmq has the ipc
//     transport) or a loopback TCP port;
//   - with a temporary and a home directory that can hold no Unix socket
//     at all (their paths leave no room in a socket address): the probe
//     must settle on the loopback TCP port.
//
// Nothing may be made under %ProgramData% meanwhile.
func TestWinDesktopE2EKeyForceHostile(t *testing.T) {
	winKeyForceHostile(t, winDesktopE2E(t))
}
