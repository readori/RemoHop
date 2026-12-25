package desktop

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// keepProbesIn makes the tests' results be kept in a file in dir, as a
// host's are in its settings, for a system named system. It returns the
// file.
func keepProbesIn(t *testing.T, dir, system string) string {
	t.Helper()
	file := filepath.Join(dir, "encoder-tests.json")
	// A session of an earlier test may still be trying its failed
	// encoders again in the background (refreshProbes), and reads both
	// variables when it keeps what it found: wait for it, and change them
	// under the lock it reads them under (loadStore).
	set := func(file func() string, key func() string) (oldFile func() string, oldKey func() string) {
		t.Helper()
		waitRefreshed(t)
		storeMu.Lock()
		oldFile, oldKey = probeStoreFile, systemKey
		probeStoreFile, systemKey = file, key
		storeMu.Unlock()
		restart()
		return oldFile, oldKey
	}
	oldFile, oldKey := set(func() string { return file }, func() string { return system })
	t.Cleanup(func() { set(oldFile, oldKey) })
	return file
}

// waitRefreshed waits until no encoders are being tried again in the
// background. That starts five seconds after a session did, unless a test
// has set refreshDelay.
func waitRefreshed(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for refreshing.Load() {
		if time.Now().After(deadline) {
			t.Fatal("encoders are still being tried again in the background")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// restart forgets what this process knows about encoders, as a host that
// starts does.
func restart() {
	probeMu.Lock()
	clear(probeCache)
	clear(listCache)
	clear(retested)
	probeMu.Unlock()
	storeMu.Lock()
	store, storeFrom = nil, ""
	storeMu.Unlock()
	keptFailure.Store(false)
}

// waitRuns waits until ffmpeg has run want times and nothing runs in the
// background any more.
func waitRuns(t *testing.T, runs string, want int, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for refreshing.Load() || countRuns(runs) != want {
		if time.Now().After(deadline) {
			t.Fatalf("%s: ffmpeg ran %d times, want %d", what, countRuns(runs), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A host that starts uses what an earlier one found for the GPU encoders,
// the failures too, without a test run; the failures are tried again in
// the background; the software encoders are tested as always.
func TestEncoderTestsAreKept(t *testing.T) {
	dir := t.TempDir()
	ffmpeg, runs := countingFFmpeg(t, dir, []string{"h264_nvenc", "h264_qsv", "libx264"}, []string{"h264_qsv", "libx264"})
	file := keepProbesIn(t, dir, "system A")
	ctx := context.Background()
	req := encRequest{codec: codecH264}
	if e, err := selectEncoder(ctx, ffmpeg, req); err != nil || e.name != "h264_qsv" {
		t.Fatalf("first host: %v %v", e, err)
	}
	if n := countRuns(runs); n != 3 { // the listing, h264_nvenc, h264_qsv
		t.Fatalf("first host: %d runs of ffmpeg", n)
	}
	kept, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(kept), `"h264_qsv"`) || !strings.Contains(string(kept), `"h264_nvenc"`) {
		t.Fatalf("kept: %v\n%s", err, kept)
	}
	if strings.Contains(string(kept), "libx264") {
		t.Fatalf("a software encoder's test was kept:\n%s", kept)
	}

	// The next host: the listing only.
	restart()
	os.Remove(runs)
	if e, err := selectEncoder(ctx, ffmpeg, req); err != nil || e.name != "h264_qsv" {
		t.Fatalf("second host: %v %v", e, err)
	}
	if n := countRuns(runs); n != 1 {
		t.Fatalf("second host: %d runs of ffmpeg, want the listing only", n)
	}
	if !keptFailure.Load() {
		t.Fatal("the failure of h264_nvenc was not taken from the file")
	}

	// A kept failure is as old as it is: tried again in the background,
	// which is how a driver installed meanwhile is found.
	probeMu.Lock()
	p := probeCache[probeKey{ffmpeg, "h264_nvenc"}]
	p.at = p.at.Add(-3 * failedProbeLife)
	probeCache[probeKey{ffmpeg, "h264_nvenc"}] = p
	probeMu.Unlock()
	defer func(old int64) { refreshDelay.Store(old) }(refreshDelay.Load())
	refreshDelay.Store(0)
	for refreshing.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	refreshProbes(ffmpeg)
	waitRuns(t, runs, 2, "the kept failure, tried again")

	// Another system (a new driver, a new version of this program): all
	// of it is tested again.
	keepProbesIn(t, dir, "system B")
	os.Remove(runs)
	if e, err := selectEncoder(ctx, ffmpeg, req); err != nil || e.name != "h264_qsv" {
		t.Fatalf("after the system changed: %v %v", e, err)
	}
	if n := countRuns(runs); n != 3 {
		t.Fatalf("after the system changed: %d runs of ffmpeg, want 3", n)
	}

	// And another ffmpeg at the same path.
	restart()
	os.Remove(runs)
	ffmpeg, runs = countingFFmpeg(t, dir, []string{"h264_nvenc", "h264_qsv", "libx264", "libopenh264"}, []string{"h264_nvenc", "libx264"})
	if e, err := selectEncoder(ctx, ffmpeg, req); err != nil || e.name != "h264_nvenc" {
		t.Fatalf("after ffmpeg changed: %v %v", e, err)
	}
	if n := countRuns(runs); n != 2 { // the listing, h264_nvenc
		t.Fatalf("after ffmpeg changed: %d runs of ffmpeg, want 2", n)
	}
}

// A kept success that no longer holds: the session that finds it out has
// the encoder tested again, and the failure replaces what was kept, for
// this host and the next.
func TestKeptSuccessIsCorrected(t *testing.T) {
	dir := t.TempDir()
	ffmpeg, runs := countingFFmpeg(t, dir, []string{"h264_qsv", "libx264"}, []string{"h264_qsv", "libx264"})
	keepProbesIn(t, dir, "system A")
	ctx := context.Background()
	req := encRequest{codec: codecH264}
	if e, err := selectEncoder(ctx, ffmpeg, req); err != nil || e.name != "h264_qsv" {
		t.Fatalf("first host: %v %v", e, err)
	}
	defer func(old int64) { refreshDelay.Store(old) }(refreshDelay.Load())
	refreshDelay.Store(0)

	// A session whose size the encoder refuses: the test passes again,
	// nothing changes, and it is not made a second time.
	os.Remove(runs)
	retestEncoder(ffmpeg, "h264_qsv")
	waitRuns(t, runs, 1, "the test after a session's failure")
	retestEncoder(ffmpeg, "h264_qsv")
	time.Sleep(100 * time.Millisecond)
	if n := countRuns(runs); n != 1 {
		t.Fatalf("the encoder was tested %d times after sessions failed, want once", n)
	}
	if e, err := selectEncoder(ctx, ffmpeg, req); err != nil || e.name != "h264_qsv" {
		t.Fatalf("after a test that passed: %v %v", e, err)
	}

	// The next host, and the GPU is gone. The file keeps ffmpeg's size
	// and time, so the stand-in is rewritten in place with both.
	restart()
	fi, err := os.Stat(ffmpeg)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(ffmpeg)
	broken := strings.Replace(string(b), `" h264_qsv libx264 "`, `" h264_xxx libx264 "`, 1)
	if broken == string(b) || len(broken) != len(b) {
		t.Fatal("the stand-in for ffmpeg is not what this test expects")
	}
	if err := os.WriteFile(ffmpeg, []byte(broken), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(ffmpeg, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	os.Remove(runs)
	if e, err := selectEncoder(ctx, ffmpeg, req); err != nil || e.name != "h264_qsv" {
		t.Fatalf("the kept success was not used: %v %v", e, err)
	}
	if n := countRuns(runs); n != 1 {
		t.Fatalf("second host: %d runs of ffmpeg, want the listing only", n)
	}
	retestEncoder(ffmpeg, "h264_qsv") // the session found that it produces nothing
	deadline := time.Now().Add(10 * time.Second)
	for {
		e, err := selectEncoder(ctx, ffmpeg, req)
		if err == nil && e.name == "libx264" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the test failed, sessions still get %v %v", e, err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The host after that knows without a test run.
	restart()
	os.Remove(runs)
	if e, err := selectEncoder(ctx, ffmpeg, req); err != nil || e.name != "libx264" {
		t.Fatalf("third host: %v %v", e, err)
	}
	if n := countRuns(runs); n != 2 { // the listing, libx264
		t.Fatalf("third host: %d runs of ffmpeg, want 2", n)
	}
}

// A test run that ran out of time is not kept, and takes what was kept
// with it; a file that cannot be read, or that is of another kind, counts
// as none.
func TestKeptTestsThatAreNotToBeTrusted(t *testing.T) {
	dir := t.TempDir()
	ffmpeg, _ := countingFFmpeg(t, dir, []string{"h264_qsv"}, []string{"h264_qsv"})
	file := keepProbesIn(t, dir, "system A")
	bin := stampOf(ffmpeg)
	e := lookupEncoder("h264_qsv")
	keepProbe(ffmpeg, bin, e, e.name, probed{enc: e, at: time.Now(), bin: bin})
	if _, ok := storedProbe(ffmpeg, bin, e, e.name); !ok {
		t.Fatal("a success was not kept")
	}
	keepProbe(ffmpeg, bin, e, e.name, probed{enc: e, err: context.DeadlineExceeded, at: time.Now(), bin: bin})
	if p, ok := storedProbe(ffmpeg, bin, e, e.name); ok {
		t.Fatalf("after a test that ran out of time, kept: %+v", p)
	}

	// Too old.
	keepProbe(ffmpeg, bin, e, e.name, probed{enc: e, at: time.Now().Add(-storedProbeLife - time.Hour), bin: bin})
	if _, ok := storedProbe(ffmpeg, bin, e, e.name); ok {
		t.Fatal("a result older than storedProbeLife was used")
	}

	// From a clock that was wrong.
	keepProbe(ffmpeg, bin, e, e.name, probed{enc: e, at: time.Now().Add(48 * time.Hour), bin: bin})
	if _, ok := storedProbe(ffmpeg, bin, e, e.name); ok {
		t.Fatal("a result from the future was used")
	}

	for _, content := range []string{"", "{", `{"version":2,"system":"system A","ffmpeg":{}}`, `[1,2]`} {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		restart()
		if _, ok := storedProbe(ffmpeg, bin, e, e.name); ok {
			t.Fatalf("something was taken from a file that reads %q", content)
		}
		keepProbe(ffmpeg, bin, e, e.name, probed{enc: e, at: time.Now(), bin: bin})
		restart()
		if _, ok := storedProbe(ffmpeg, bin, e, e.name); !ok {
			t.Fatalf("nothing could be kept over a file that read %q", content)
		}
	}

	// A result found by a test run with other arguments (another version
	// of this program tests the encoder in another way) is not used.
	args := e.args
	e.args = func(p encParams) []string { return append(args(p), "-another", "option") }
	_, other := storedProbe(ffmpeg, bin, e, e.name)
	e.args = args
	if other {
		t.Fatal("a result was used for a test run with other arguments")
	}
	if _, ok := storedProbe(ffmpeg, bin, e, e.name); !ok {
		t.Fatal("the result is gone for the arguments it was found with")
	}

	// Software encoders and the ones in this process are not kept.
	x := lookupEncoder("libx264")
	keepProbe(ffmpeg, bin, x, x.name, probed{enc: x, at: time.Now(), bin: bin})
	if _, ok := storedProbe(ffmpeg, bin, x, x.name); ok {
		t.Fatal("a software encoder's result was kept")
	}

	// The GPU chain that worked is kept by encoder and output, and
	// dropped when a session finds it failing.
	keepGPUChain(ffmpeg, bin, "h264_qsv", 1, "a chain", "its run")
	restart()
	if c, run, ok := storedGPUChain(ffmpeg, bin, "h264_qsv", 1); !ok || c != "a chain" || run != "its run" {
		t.Fatalf("kept chain: %q %q %v", c, run, ok)
	}
	if _, _, ok := storedGPUChain(ffmpeg, bin, "h264_qsv", 0); ok {
		t.Fatal("a chain was kept for an output that was not tested")
	}
	forgetStoredGPUChain(ffmpeg, "h264_qsv", 1)
	restart()
	if _, _, ok := storedGPUChain(ffmpeg, bin, "h264_qsv", 1); ok {
		t.Fatal("a chain that failed in a session is still kept")
	}
}

// What the kept results depend on can be read on this system, and reads
// the same twice. The names of the drivers are not printed: the log of the
// tests is public.
func TestGraphicsDriversSystemKey(t *testing.T) {
	drivers := graphicsDrivers()
	if (runtime.GOOS == "windows" || runtime.GOOS == "linux") && drivers == "" {
		t.Errorf("nothing could be read about the graphics drivers of this %s system", runtime.GOOS)
	}
	t.Logf("%d characters about the graphics drivers; the test runs are made in context %q", len(drivers), probeContext())
	a, b := systemKey(), systemKey()
	if a != b || len(a) != 32 {
		t.Errorf("the system's key reads %q, then %q", a, b)
	}
}
