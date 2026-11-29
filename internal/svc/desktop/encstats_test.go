package desktop

import (
	"bytes"
	"context"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// The per-frame lines are taken out of the encoder's standard error and
// noted with their arrival time, also when they arrive in pieces; every
// other line reaches the error buffer as before.
func TestEncTimes(t *testing.T) {
	var rest bytes.Buffer
	e := newEncTimes(&rest)
	t0 := time.Unix(1_800_000_000, 0)
	now := t0
	e.now = func() time.Time { return now }
	e.Write([]byte("remohop-enc 1000\n[h264] some error\nremohop-e"))
	now = t0.Add(5 * time.Millisecond)
	e.Write([]byte("nc 1016\nlast line without a newline"))
	if got := rest.String(); got != "[h264] some error\n" {
		t.Fatalf("passed on %q", got)
	}
	if at, ok := e.at(1000_000); !ok || !at.Equal(t0) {
		t.Errorf("frame at 1000 ms: %v %v", at, ok)
	}
	if at, ok := e.at(1016_000); !ok || !at.Equal(t0.Add(5*time.Millisecond)) {
		t.Errorf("frame at 1016 ms (split line): %v %v", at, ok)
	}
	if _, ok := e.at(1032_000); ok {
		t.Error("a frame that was never noted was found")
	}
	if _, ok := e.at(1000_500); ok {
		t.Error("a timestamp that is not whole milliseconds matched")
	}
	// Only the latest frames are kept.
	for ms := 2000; ms < 2000+2*len(e.ring); ms++ {
		e.Write([]byte("remohop-enc " + strconv.Itoa(ms) + "\n"))
	}
	if _, ok := e.at(1000_000); ok {
		t.Error("an old frame was still kept")
	}
	if _, ok := e.at(int64(2000+2*len(e.ring)-1) * 1000); !ok {
		t.Error("the latest frame was not kept")
	}
}

// The ffmpeg here (6.1 or newer in CI) writes the lines.
func TestEncStatsWorks(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !encStatsWorks(context.Background(), ffmpeg) {
		t.Skip("this ffmpeg predates -stats_enc_pre")
	}
	if encStatsWorks(context.Background(), "/nonexistent/ffmpeg") {
		t.Error("a missing ffmpeg works")
	}
}
