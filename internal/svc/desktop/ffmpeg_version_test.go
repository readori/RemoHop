package desktop

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestInputQueueOption(t *testing.T) {
	for _, c := range []struct {
		in   string
		want bool
	}{
		{"ffmpeg version n9.0.2-39-g7adfbe40dc-20261031", true},
		{"6.1.1-3ubuntu5", true},
		{"4.4.2-0ubuntu0.22.04.1", true},
		{"n9.1", false},
		{"9.1.1", false},
		{"10.0", false},
		{"N-118000-gabcdef", false},
		{"", false},
		{"garbage", false},
	} {
		if got := inputQueueOption(c.in); got != c.want {
			t.Errorf("inputQueueOption(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestInputQueueOptionForCaches(t *testing.T) {
	old := ffmpegVersion
	defer func() { ffmpegVersion = old }()
	n := 0
	ffmpegVersion = func(string) string { n++; return "ffmpeg version 6.0" }
	for range 3 {
		if !inputQueueOptionFor("/fake/ffmpeg-cache-test") {
			t.Fatal("want true")
		}
	}
	if n != 1 {
		t.Fatalf("version looked up %d times, want 1", n)
	}
}

// An ffmpeg upgraded in place (same path, new file) is asked again.
func TestInputQueueOptionForUpgradeInPlace(t *testing.T) {
	old := ffmpegVersion
	defer func() { ffmpegVersion = old }()
	path := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(path, []byte("9.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	version := "ffmpeg version 9.0.2"
	ffmpegVersion = func(string) string { return version }
	if !inputQueueOptionFor(path) {
		t.Fatal("9.0: want true")
	}
	if err := os.WriteFile(path, []byte("9.1.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	version = "ffmpeg version 9.1"
	if inputQueueOptionFor(path) {
		t.Fatal("after the upgrade to 9.1: want false")
	}
}

// The answer comes from ffmpeg itself where it can: an ffmpeg that refuses
// the option is not given it whatever its version says, and one that runs
// with it is.
func TestInputQueueOptionProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script in place of ffmpeg")
	}
	old := ffmpegVersion
	defer func() { ffmpegVersion = old }()
	ffmpegVersion = func(string) string { return "ffmpeg version 9.0" } // says it takes it
	dir := t.TempDir()
	refuses := filepath.Join(dir, "ffmpeg-refuses")
	script := "#!/bin/sh\n" +
		"echo 'Option thread_queue_size (set the maximum number of queued packets per stream on the muxer) cannot be applied to input url nullsrc -- you are trying to apply an input option to an output file or vice versa. Move this option before the file it belongs to.' >&2\n" +
		"exit 1\n"
	if err := os.WriteFile(refuses, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if inputQueueOptionFor(refuses) {
		t.Error("an ffmpeg that refuses the option gets it")
	}
	// One that fails for another reason: the version decides.
	broken := filepath.Join(dir, "ffmpeg-broken")
	if err := os.WriteFile(broken, []byte("#!/bin/sh\necho 'No such filter: nullsrc' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !inputQueueOptionFor(broken) {
		t.Error("an ffmpeg whose test failed otherwise is not judged by its version")
	}
	if real, err := exec.LookPath("ffmpeg"); err == nil {
		accepts, known := ffmpegQueueProbe(real)
		t.Logf("this machine's ffmpeg (%s): takes the option %v, known %v", old(real), accepts, known)
		if !known {
			t.Error("the test run of this machine's ffmpeg told nothing")
		}
	}
}

func TestQueueOptionRefused(t *testing.T) {
	// As a Mac host with ffmpeg 9.1 reported it.
	msg := "ffmpeg: Option thread_queue_size (set the maximum number of queued packets per stream on the muxer) cannot be applied to input url Capture screen 0:none -- you are trying to apply an input option to an output file or vice versa. Move this option before the file it belongs to."
	if !queueOptionRefused(msg) {
		t.Error("not recognised")
	}
	if queueOptionRefused("Error opening input file nosuch: No such file or directory") {
		t.Error("another error taken for it")
	}
}
