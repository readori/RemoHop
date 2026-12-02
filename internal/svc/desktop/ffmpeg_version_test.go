package desktop

import (
	"os"
	"path/filepath"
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
