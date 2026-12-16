package desktop

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMKVSize(t *testing.T) {
	for _, c := range []struct {
		n    int
		want []byte
	}{
		{0, []byte{0x80}},
		{126, []byte{0xFE}},
		{127, []byte{0x40, 0x7F}}, // 0xFF alone would mean "unknown"
		{16382, []byte{0x7F, 0xFE}},
		{16383, []byte{0x20, 0x3F, 0xFF}},
		{1920 * 1080 * 3 / 2, []byte{0x10, 0x2F, 0x76, 0x00}}, // 3110400 needs 4 bytes
	} {
		if got := mkvSize(c.n); !bytes.Equal(got, c.want) {
			t.Errorf("mkvSize(%d) = % x, want % x", c.n, got, c.want)
		}
	}
}

func TestMKVStamp(t *testing.T) {
	for _, c := range []struct {
		ms, last int64
		odd      bool
		want     int64
	}{
		{1000, 0, false, 1000},
		{1001, 0, false, 1000},
		{1001, 0, true, 1001},
		{1000, 0, true, 1001},
		{1000, 1000, false, 1002}, // never the same as the last
		{1000, 1001, false, 1002},
		{1000, 1001, true, 1003},
		{990, 1000, true, 1001}, // never back in time
	} {
		if got := mkvStamp(c.ms, c.last, c.odd); got != c.want {
			t.Errorf("mkvStamp(%d, %d, %v) = %d, want %d", c.ms, c.last, c.odd, got, c.want)
		}
	}
}

// An in-band forcer flips the parity for a request, once, and no sooner
// than keyForceGap after the last key frame.
func TestInbandForcerParity(t *testing.T) {
	k := newInbandKeyForcer()
	k.start()
	if !k.connected.Load() || k.filters() != "settb=1/1000" {
		t.Fatalf("connected %v, filters %q", k.connected.Load(), k.filters())
	}
	t0 := time.Unix(1_800_000_000, 0)
	if k.frameParity(t0) {
		t.Fatal("odd before any request")
	}
	n := k.request()
	if !k.frameParity(t0) {
		t.Fatal("the request did not flip the parity")
	}
	if at, ok := k.applied(n); !ok || !at.Equal(t0) {
		t.Fatalf("applied %v %v", at, ok)
	}
	if !k.frameParity(t0.Add(time.Millisecond)) {
		t.Fatal("flipped again without a request")
	}
	n = k.request()
	if !k.frameParity(t0.Add(keyForceGap / 2)) {
		t.Fatal("flipped within keyForceGap of the last key frame")
	}
	if _, ok := k.applied(n); ok {
		t.Fatal("applied before it was sent")
	}
	if k.frameParity(t0.Add(keyForceGap)) {
		t.Fatal("the waiting request did not flip the parity once the gap had passed")
	}
	if _, ok := k.applied(n); !ok {
		t.Fatal("not applied")
	}
	k.close()
}

// Through the capture hub as Matroska, with no zmq filter: the encoder
// reads the stream at its frame rate, makes a key frame for each request
// and no other (but the first), and the frames keep the hub's wall-clock
// timestamps.
func TestCaptureHubKeyFramesInBand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the shared capture is used on macOS hosts; its pipes are tested on Unix")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	if !ffmpegHasDemuxer(ffmpeg, "matroska") || !ffmpegHasEncoder(ffmpeg, "libx264") {
		t.Skip("this ffmpeg has no Matroska demuxer or no libx264")
	}
	const w, h, fps = 160, 120, 30
	input := func(fps int, _ bool) []string {
		return []string{"-re", "-f", "lavfi", "-i", fmt.Sprintf("testsrc=s=%dx%d:r=%d,format=bgr0", w, h, fps)}
	}
	key := fmt.Sprintf("test:%s:%d", t.Name(), time.Now().UnixNano())
	kf := newInbandKeyForcer()
	r, release, err := attachCaptureAs(key, ffmpeg, input, nil, w, h, fps, true, hubOut{mkv: true, kf: kf})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	kf.start()
	args := append([]string{"-hide_banner", "-loglevel", "info", "-fflags", "nobuffer", "-probesize", "32", "-analyzeduration", "0"},
		hubInput(w, h, fps, true)...)
	args = append(args, "-frames:v", "90", "-vf", kf.filters()+","+yuvSource(hubColor)+",format=yuv420p",
		"-copyts", "-fps_mode", "passthrough", "-enc_time_base", "1:1000",
		"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-bf", "0", "-g", "600",
		"-force_key_frames", kfExpr, "-f", "flv", "pipe:1")
	cmd := exec.Command(ffmpeg, args...)
	cmd.Stdin = r
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r.Close()
	// Three requests, a second apart, from 0.7 s on.
	go func() {
		for i := 0; i < 3; i++ {
			time.Sleep(700 * time.Millisecond)
			if i > 0 {
				time.Sleep(300 * time.Millisecond)
			}
			kf.request()
		}
	}()
	flv, _ := io.ReadAll(out)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("session ffmpeg: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), fmt.Sprintf("%d fps", fps)) {
		t.Errorf("the encoder was not told the frame rate:\n%s", stderr.String())
	}
	keys, stamps := flvVideoKeys(t, flv)
	if len(stamps) < 80 {
		t.Fatalf("%d frames came out", len(stamps))
	}
	if len(keys) != 4 {
		t.Errorf("key frames at %v of %d frames, want the first and one per request (3)", keys, len(stamps))
	}
	// FLV carries the low 31 bits of the milliseconds (flvTime), so the
	// difference is taken modulo 2^31: comparing 32 bits failed for the
	// half of every 49.7 days in which bit 31 of the Unix milliseconds is set.
	const span = int64(1) << 31
	d := (int64(stamps[0]) - start.UnixMilli()) % span
	if d > span/2 {
		d -= span
	} else if d < -span/2 {
		d += span
	}
	if d < -2000 || d > 5000 {
		t.Errorf("first timestamp %d ms is %d ms from the session's start at %d (low 31 bits %d): not the hub's wall clock",
			stamps[0], d, start.UnixMilli(), start.UnixMilli()&(span-1))
	}
}

// flvVideoKeys returns the indexes of the key frames among an FLV stream's
// video tags, and every tag's timestamp.
func flvVideoKeys(t *testing.T, b []byte) (keys []int, stamps []uint32) {
	t.Helper()
	if len(b) < 13 || string(b[:3]) != "FLV" {
		t.Fatalf("not FLV (%d bytes)", len(b))
	}
	p := int(b[5])<<24 | int(b[6])<<16 | int(b[7])<<8 | int(b[8])
	p += 4
	for p+11 <= len(b) {
		typ := b[p]
		size := int(b[p+1])<<16 | int(b[p+2])<<8 | int(b[p+3])
		ts := uint32(b[p+4])<<16 | uint32(b[p+5])<<8 | uint32(b[p+6]) | uint32(b[p+7])<<24
		body := p + 11
		if body+size > len(b) {
			break
		}
		// Video tags with an AVC NALU (not the sequence header).
		if typ == 9 && size > 2 && b[body+1] == 1 {
			if b[body]>>4 == 1 {
				keys = append(keys, len(stamps))
			}
			stamps = append(stamps, ts)
		}
		p = body + size + 4
	}
	return keys, stamps
}

// The header and frames as written decode with ffprobe: the size, the pixel
// format, the frame rate and the timestamps come through.
func TestMKVHeaderProbe(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	const w, h = 64, 48
	var b bytes.Buffer
	b.Write(mkvHeader(w, h, 25))
	frame := make([]byte, w*h*3/2)
	for i, ms := range []int64{1_800_000_000_000, 1_800_000_000_040, 1_800_000_000_081} {
		frame[0] = byte(i)
		b.Write(mkvFrameHead(ms, len(frame)))
		b.Write(frame)
	}
	f := t.TempDir() + "/s.mkv"
	if err := os.WriteFile(f, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name,pix_fmt,width,height,avg_frame_rate:packet=pts",
		"-of", "compact=p=0:nk=1", f).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe: %v\n%s", err, out)
	}
	got := strings.Fields(strings.ReplaceAll(string(out), "\n", " "))
	want := []string{"1800000000000", "1800000000040", "1800000000081", "rawvideo|64|48|nv12|25/1"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("ffprobe says %q, want %q", got, want)
	}
}
