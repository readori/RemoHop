package desktop

import (
	"bytes"
	"fmt"
	"math"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// TestDDAGrabGraph: ddagrab is asked for a frame 1000 times a second and
// pollPick brings that back to the session's frame rate.
// REMOHOP_WIN_DDA_POLL=0, or any rate that is not above the session's,
// asks once a frame as hosts did before; another rate up to 1000 is taken
// as it is; anything else changes nothing.
func TestDDAGrabGraph(t *testing.T) {
	const pick60 = "setpts='if(isnan(PREV_INT)+gt(floor(T*60),floor(PREV_INT*60)),st(0,ld(0)+1),ld(0)+1)/(60*TB)',fps=60,settb=AVTB"
	if got := pollPick(60); got != pick60 {
		t.Fatalf("pollPick(60) = %q, want %q", got, pick60)
	}
	for _, c := range []struct {
		poll       string
		fps, mouse int
		want       string
	}{
		{"", 60, 1, "ddagrab=output_idx=1:framerate=1000:draw_mouse=1," + pick60},
		{"", 36, 0, "ddagrab=output_idx=1:framerate=1000:draw_mouse=0," + pollPick(36)},
		{"250", 60, 1, "ddagrab=output_idx=1:framerate=250:draw_mouse=1," + pick60},
		{"1000", 60, 1, "ddagrab=output_idx=1:framerate=1000:draw_mouse=1," + pick60},
		{"0", 60, 1, "ddagrab=output_idx=1:framerate=60:draw_mouse=1"},
		{"60", 60, 1, "ddagrab=output_idx=1:framerate=60:draw_mouse=1"},
		{"30", 60, 0, "ddagrab=output_idx=1:framerate=60:draw_mouse=0"},
		{"-1", 60, 1, "ddagrab=output_idx=1:framerate=60:draw_mouse=1"},
		{"2000", 60, 1, "ddagrab=output_idx=1:framerate=1000:draw_mouse=1," + pick60},
		{"fast", 60, 1, "ddagrab=output_idx=1:framerate=1000:draw_mouse=1," + pick60},
	} {
		t.Setenv("REMOHOP_WIN_DDA_POLL", c.poll)
		if got := ddagrabGraph(1, c.fps, c.mouse); got != c.want {
			t.Errorf("REMOHOP_WIN_DDA_POLL=%q at %d frames a second: %q, want %q", c.poll, c.fps, got, c.want)
		}
	}
}

// pollFrames runs graph through ffmpeg and returns the checksum of every
// frame that comes out, in order.
func pollFrames(t *testing.T, ffmpeg, graph string) []string {
	t.Helper()
	cmd := exec.Command(ffmpeg, "-hide_banner", "-nostdin", "-loglevel", "error",
		"-f", "lavfi", "-i", graph, "-copyts", "-fps_mode", "passthrough", "-f", "framecrc", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffmpeg with %q: %v\n%s", graph, err, stderr.String())
	}
	var sums []string
	for _, l := range strings.Split(string(out), "\n") {
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		f := strings.Split(l, ",")
		sums = append(sums, strings.TrimSpace(f[len(f)-1]))
	}
	return sums
}

// TestDDAGrabPollPick runs pollPick in a real ffmpeg, behind a made-up
// source in ddagrab's place: frames with a counter in the picture, 1000 a
// second, which the test thins out the way polls of a screen come.
func TestDDAGrabPollPick(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	const fps = 60
	// In microseconds, as ddagrab stamps its frames.
	polls := func(rate int, seconds string) string {
		return fmt.Sprintf("testsrc2=r=%d:s=64x64:d=%s,settb=AVTB", rate, seconds)
	}
	// gap: ffmpeg did not ask for frames from 0.5 s to 1.5 s.
	const gap = ",select='not(between(t,0.5,1.5))'"
	for _, c := range []struct {
		name, graph string
		want        int
	}{
		{"a poll every millisecond for 3 s", polls(1000, "3") + "," + pollPick(fps), 3 * fps},
		{"the same with a second without polls", polls(1000, "3") + gap + "," + pollPick(fps), 2 * fps},
		// Where ffmpeg sleeps as coarsely as the Windows timer: eight
		// polls at once, then nothing for 8 ms.
		{"polls in bursts", polls(1000, "3") + ",select='lt(mod(n,16),8)'," + pollPick(fps), 3 * fps},
		// Fewer polls than frames: every poll once, and no copies.
		{"a poll every 20 ms", polls(50, "3") + "," + pollPick(fps), 150},
	} {
		got := pollFrames(t, ffmpeg, c.graph)
		if d := len(got) - c.want; d < -1 || d > 1 {
			t.Errorf("%s: %d frames, want %d", c.name, len(got), c.want)
		}
		seen := map[string]bool{}
		for _, s := range got {
			if seen[s] {
				t.Errorf("%s: a frame came out twice", c.name)
				break
			}
			seen[s] = true
		}
	}
	// What the fps filter alone does with that second: it fills it with
	// copies of the frame before it.
	if got := pollFrames(t, ffmpeg, polls(1000, "3")+gap+fmt.Sprintf(",fps=%d", fps)); len(got) < 3*fps-1 {
		t.Errorf("the fps filter alone gave %d frames over a second without polls: this test's gap is none", len(got))
	}

	// Which poll comes out: the first of every frame period. 997 polls a
	// second, so that no poll falls on the edge between two periods.
	const rate = 997
	index := map[string]int{}
	for i, s := range pollFrames(t, ffmpeg, polls(rate, "0.9")) {
		index[s] = i
	}
	out := pollFrames(t, ffmpeg, polls(rate, "0.9")+","+pollPick(fps))
	if len(out) < 53 || len(out) > 54 {
		t.Fatalf("%d frames of 0.9 s, want 54", len(out))
	}
	for k, s := range out {
		i, ok := index[s]
		if want := int(math.Ceil(float64(k) * rate / fps)); !ok || i != want {
			t.Fatalf("frame %d is poll %d (known: %v), want poll %d, the first of its period", k, i, ok, want)
		}
	}

	// What the stream says about itself: the session's frame rate, which
	// the hardware encoders' rate control goes by, and microseconds for
	// the wall-clock stamps.
	said, _ := exec.Command(ffmpeg, "-hide_banner", "-nostdin", "-f", "lavfi", "-i", polls(1000, "1")+","+pollPick(fps),
		"-frames:v", "1", "-f", "null", "-").CombinedOutput()
	m := regexp.MustCompile(`Stream #0:0.*, (\S+) fps, .*?(\S+) tbn`).FindSubmatch(said)
	if m == nil {
		t.Fatalf("ffmpeg did not describe the stream:\n%s", said)
	}
	if string(m[1]) != fmt.Sprint(fps) || string(m[2]) != "1000k" {
		t.Errorf("the stream says %s frames a second in a time base of 1/%s s, want %d and 1/1000k", m[1], m[2], fps)
	}
}
