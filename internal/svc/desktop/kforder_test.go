package desktop

import (
	"os/exec"
	"strings"
	"testing"
)

// The filters for key frames on demand go ahead of a GPU chain, except
// one that gives the frames timestamps of its own (Quick Sync's video
// processor): after that one, so that the encoder sees the parity they
// set.
func TestKeyFiltersAfterRetimingChain(t *testing.T) {
	k, err := newKeyForcer()
	if err != nil {
		t.Fatal(err)
	}
	defer k.close()
	gpu := func(e *encoder, w, h int, _ Region) (string, bool) {
		return map[string]string{"h264_qsv": qsvVPPChainForTest, "hevc_qsv": qsvDirectChain, "h264_nvenc": ""}[e.name], true
	}
	for _, c := range []struct {
		enc   string
		after bool
	}{{"h264_qsv", true}, {"hevc_qsv", false}, {"h264_nvenc", false}} {
		h := &hostSession{enc: lookupEncoder(c.enc), opts: Options{Scale: 1}, fps: 60, bitrate: 4_000_000}
		h.spec = captureSpec{width: 1920, height: 1080}
		h.kfArgs = k
		args := strings.Join(h.argsFor(captureSpec{filter: "hwdownload,format=bgra", gpu: gpu}), " ")
		_, rest, _ := strings.Cut(args, " -vf ")
		vf, _, _ := strings.Cut(rest, " ")
		kf := strings.Index(vf, kfFilterName)
		if kf < 0 {
			t.Errorf("%s: -vf %q has no filters for key frames", c.enc, vf)
			continue
		}
		hw := strings.Index(vf, "hwmap")
		if after := hw >= 0 && kf > hw; after != c.after {
			t.Errorf("%s: -vf %q: the key frame filters after the GPU chain %v, want %v", c.enc, vf, after, c.after)
		}
	}
}

// What went wrong behind Quick Sync's video processor, with a filter that
// does to the time base what it does: the parity set ahead of it is lost
// and half the frames or so become key frames; set after it, it holds.
func TestKeyParityAfterRetiming(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !ffmpegHasEncoder(ffmpeg, "libx264") {
		t.Skip("no libx264")
	}
	keys := func(vf string) (keys, frames int) {
		t.Helper()
		out := t.TempDir() + "/k.flv"
		b, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=s=160x120:r=60", "-t", "3",
			"-vf", vf, "-copyts", "-fps_mode", "passthrough", "-enc_time_base", "1:1000",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "600", "-bf", "0", "-force_key_frames", kfExpr, "-f", "flv", "-y", out).CombinedOutput()
		if err != nil {
			t.Fatalf("ffmpeg: %v\n%s", err, b)
		}
		flags, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v", "-show_entries", "packet=flags", "-of", "csv=p=0", out).Output()
		if err != nil {
			t.Skip("no ffprobe")
		}
		for _, f := range strings.Fields(string(flags)) {
			frames++
			if strings.HasPrefix(f, "K") {
				keys++
			}
		}
		return keys, frames
	}
	parity := "settb=1/1000,setpts=" + kfPTS(false)
	if k, n := keys(parity + ",settb=1/60"); k < n/4 {
		t.Errorf("ahead of the 1/60 time base: %d key frames of %d; this test no longer shows the cause", k, n)
	}
	if k, n := keys("settb=1/60," + parity); n < 150 || k != 1 {
		t.Errorf("after the 1/60 time base: %d key frames of %d, want the first only", k, n)
	}
}
