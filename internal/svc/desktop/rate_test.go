//go:build !windows

package desktop

import (
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A frame rate goes to the filter that drops frames as its own command, without a
// key frame and without waiting for the gap between key frames; one sent
// to filters that were set up anew since goes again; and a filter that
// refuses it leaves key frames on demand as they were.
func TestKeyForcerRate(t *testing.T) {
	k, err := newKeyForcer()
	if err != nil {
		t.Fatal(err)
	}
	defer k.close()
	cmds := fakeZMQ(t, k.sock, func(conn int, cmd string) string {
		if conn == 0 && strings.HasSuffix(cmd, "+1") {
			return "" // the first connection breaks on the first key frame
		}
		return "0 Success"
	})
	k.start()
	rate := func(fps float64) string { return rateFilterName + " enable " + rateExpr(fps) }
	n := k.setRate(30)
	if c := nextCmd(t, cmds); c != rate(30) {
		t.Fatalf("command %q, want %q", c, rate(30))
	}
	for deadline := time.Now().Add(5 * time.Second); k.rateDone.Load() < n; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the frame rate was not noted as taken")
		}
	}
	// A key frame, on which the connection breaks: the frame rate goes
	// again on the next one, with the key frame.
	k.request()
	if c := nextCmd(t, cmds); !strings.HasPrefix(c, kfFilterName) {
		t.Fatalf("command %q, want the key frame's", c)
	}
	if c := nextCmd(t, cmds); c != rate(30) {
		t.Fatalf("after reconnecting: %q, want the frame rate again", c)
	}
	if c := nextCmd(t, cmds); !strings.HasPrefix(c, kfFilterName) {
		t.Fatalf("after reconnecting: %q, want the key frame's", c)
	}
	// Right after a key frame: a frame rate does not wait for the gap.
	start := time.Now()
	k.setRate(0)
	if c := nextCmd(t, cmds); c != rate(0) || c != rateFilterName+" enable 0" {
		t.Fatalf("command %q, want every frame", c)
	}
	if d := time.Since(start); d > keyForceGap/2 {
		t.Errorf("the frame rate waited %v", d)
	}
	if k.broken.Load() || k.rateBroken.Load() {
		t.Error("forcer broken")
	}
}

func TestKeyForcerRateRefused(t *testing.T) {
	k, err := newKeyForcer()
	if err != nil {
		t.Fatal(err)
	}
	defer k.close()
	k.quiet = true
	cmds := fakeZMQ(t, k.sock, func(_ int, cmd string) string {
		if strings.HasPrefix(cmd, rateFilterName) {
			return "-22 Invalid argument"
		}
		return "0 Success"
	})
	k.start()
	k.setRate(30)
	nextCmd(t, cmds)
	for deadline := time.Now().Add(5 * time.Second); !k.rateBroken.Load(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a refused frame rate was not noted")
		}
	}
	n := k.request()
	if c := nextCmd(t, cmds); !strings.HasPrefix(c, kfFilterName) {
		t.Fatalf("command %q, want the key frame's", c)
	}
	for deadline := time.Now().Add(5 * time.Second); k.appliedSeq.Load() < n; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no key frame after a refused frame rate")
		}
	}
	if k.broken.Load() || k.rateDone.Load() != 0 {
		t.Errorf("broken %v, frame rates taken %d", k.broken.Load(), k.rateDone.Load())
	}
}

// The filter that drops frames leaves the frame rate the encoder is told
// as it was: the encoders budget bits per frame from it, and Quick Sync's
// refused to run, or ignored forced key frames, when framestep's division
// of it by a thousand million told them next to 0 fps.
func TestRateFilterKeepsFrameRate(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !ffmpegHasEncoder(ffmpeg, "libx264") {
		t.Skip("no libx264")
	}
	out := filepath.Join(t.TempDir(), "o.flv")
	b, err := exec.Command(ffmpeg, "-hide_banner", "-f", "lavfi", "-i", "testsrc=s=160x120:r=60", "-t", "2",
		"-vf", "settb=1/1000,"+rateFilter(30), "-fps_mode", "passthrough", "-enc_time_base", "1:1000",
		"-c:v", "libx264", "-preset", "ultrafast", "-f", "flv", "-y", out).CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, b)
	}
	var enc string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, "Video: h264") {
			enc = l
		}
	}
	if !strings.Contains(enc, " 60 fps") {
		t.Errorf("the encoder was not told 60 fps: %q", enc)
	}
	pkts, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v", "-count_packets", "-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", out).Output()
	if err != nil {
		t.Skip("no ffprobe")
	}
	if n, _ := strconv.Atoi(strings.TrimSpace(string(pkts))); n < 55 || n > 65 {
		t.Errorf("%d frames of 120 passed at 30 fps", n)
	}
}
