package desktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// The VideoToolbox encoder on this Mac's hardware. A Mac without a
// hardware encoder (a virtual machine, as some CI runners are) skips,
// unless REMOHOP_TEST_VT=1 says one is expected.

type vtCollect struct {
	mu  sync.Mutex
	out []vtOut
	got chan struct{}
}

func newVTCollect() *vtCollect { return &vtCollect{got: make(chan struct{}, 1024)} }

func (c *vtCollect) put(o vtOut) bool {
	c.mu.Lock()
	c.out = append(c.out, o)
	c.mu.Unlock()
	select {
	case c.got <- struct{}{}:
	default:
	}
	return true
}

func (c *vtCollect) frames() (cfg [][]byte, fr []vtOut) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, o := range c.out {
		if o.config {
			cfg = append(cfg, o.data)
		} else if !o.dropped {
			fr = append(fr, o)
		}
	}
	return
}

func vtTestEncoder(t *testing.T, cfg vtConfig) (*vtEncoder, *vtCollect) {
	t.Helper()
	c := newVTCollect()
	e, err := newVTEncoder(cfg, c.put)
	if err != nil {
		if os.Getenv("REMOHOP_TEST_VT") == "1" {
			t.Fatal(err)
		}
		t.Skipf("no VideoToolbox hardware encoder here: %v", err)
	}
	return e, c
}

// testNV12 is a frame that changes with n: a gradient moving right, and a
// block moving down.
func testNV12(w, h, n int) []byte {
	b := make([]byte, w*h*3/2)
	for y := 0; y < h; y++ {
		row := b[y*w : (y+1)*w]
		for x := range row {
			row[x] = byte(16 + (x+n*8)%220)
		}
	}
	by := (n * 16) % (h - 64)
	for y := by; y < by+64; y++ {
		for x := w / 3; x < w/3+64; x++ {
			b[y*w+x] = 235
		}
	}
	uv := b[w*h:]
	for i := range uv {
		uv[i] = byte(128 + (i/2+n)%32 - 16)
	}
	return b
}

func vtWaitFrames(t *testing.T, c *vtCollect, n int) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		if _, fr := c.frames(); len(fr) >= n {
			return
		}
		select {
		case <-c.got:
		case <-deadline:
			_, fr := c.frames()
			t.Fatalf("VideoToolbox delivered %d frames, want %d", len(fr), n)
		}
	}
}

// avccToAnnexB turns length-prefixed access units and their avcC or hvcC
// record into an Annex B stream ffmpeg can read.
func vtAnnexB(t *testing.T, hevc bool, cfg []byte, frames []vtOut) []byte {
	t.Helper()
	var out bytes.Buffer
	sc := []byte{0, 0, 0, 1}
	if hevc {
		// hvcC: 22 bytes of header, then arrays.
		p := cfg[22:]
		n := int(p[0])
		p = p[1:]
		for i := 0; i < n; i++ {
			cnt := int(binary.BigEndian.Uint16(p[1:]))
			p = p[3:]
			for j := 0; j < cnt; j++ {
				l := int(binary.BigEndian.Uint16(p))
				out.Write(sc)
				out.Write(p[2 : 2+l])
				p = p[2+l:]
			}
		}
	} else {
		// avcC: 5 bytes, SPS count, SPSs, PPS count, PPSs.
		p := cfg[5:]
		for k := 0; k < 2; k++ {
			cnt := int(p[0])
			if k == 0 {
				cnt &= 0x1f
			}
			p = p[1:]
			for j := 0; j < cnt; j++ {
				l := int(binary.BigEndian.Uint16(p))
				out.Write(sc)
				out.Write(p[2 : 2+l])
				p = p[2+l:]
			}
		}
	}
	for _, f := range frames {
		au := f.data
		for len(au) >= 4 {
			l := int(binary.BigEndian.Uint32(au))
			if l <= 0 || 4+l > len(au) {
				t.Fatalf("frame %d: bad NAL length %d of %d bytes", f.seq, l, len(au))
			}
			out.Write(sc)
			out.Write(au[4 : 4+l])
			au = au[4+l:]
		}
	}
	return out.Bytes()
}

// vtDecode decodes the stream with ffmpeg, if there is one, and returns
// how many frames it decoded.
func vtDecode(t *testing.T, hevc bool, stream []byte) int {
	t.Helper()
	ff, err := ffmpegPath()
	if err != nil {
		t.Logf("no ffmpeg to decode with: %v", err)
		return -1
	}
	format := "h264"
	if hevc {
		format = "hevc"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ff, "-hide_banner", "-v", "error", "-f", format, "-i", "pipe:0", "-f", "framemd5", "-")
	cmd.Stdin = bytes.NewReader(stream)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || stderr.Len() > 0 {
		t.Fatalf("ffmpeg decode: %v: %s", err, stderr.String())
	}
	n := 0
	for _, l := range strings.Split(string(out), "\n") {
		if l != "" && !strings.HasPrefix(l, "#") {
			n++
		}
	}
	return n
}

func vtKey(t *testing.T, hevc bool, au []byte) bool {
	t.Helper()
	var k bool
	var err error
	if hevc {
		k, err = hevcIsKey(au, 4)
	} else {
		k, err = avcIsIDR(au, 4)
	}
	if err != nil {
		t.Fatalf("key frame check: %v", err)
	}
	return k
}

func TestVTEncode(t *testing.T) {
	for _, tc := range []struct {
		name             string
		hevc, tenBit     bool
		srcW, srcH, w, h int
		crop             vtRect
	}{
		{name: "h264_1080p", srcW: 1920, srcH: 1080, w: 1920, h: 1080},
		{name: "hevc_1080p", hevc: true, srcW: 1920, srcH: 1080, w: 1920, h: 1080},
		{name: "hevc_main10", hevc: true, tenBit: true, srcW: 1920, srcH: 1080, w: 1920, h: 1080},
		{name: "h264_4k_to_1080p", srcW: 3840, srcH: 2160, w: 1920, h: 1080},
		{name: "h264_crop", srcW: 1920, srcH: 1080, w: 1280, h: 720, crop: vtRect{x: 320, y: 180, w: 1280, h: 720}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const fps, n, forceAt = 60, 90, 45
			cfg := vtConfig{hevc: tc.hevc, tenBit: tc.tenBit, srcW: tc.srcW, srcH: tc.srcH, w: tc.w, h: tc.h, fps: fps,
				bitrate: 8_000_000, burstBytes: 8_000_000 / 8, burstSecs: 1, gop: 600}
			e, c := vtTestEncoder(t, cfg)
			defer e.close()
			if !tc.crop.whole() {
				if err := e.setCrop(tc.crop); err != nil {
					t.Fatal(err)
				}
			}
			var spent time.Duration
			start := time.Now()
			for i := 0; i < n; i++ {
				if i == n/3 {
					e.setBitrate(2_000_000, 2_000_000/8, 1)
				}
				if i == 2*n/3 {
					e.setBitrate(16_000_000, 16_000_000/8, 1)
				}
				f := testNV12(tc.srcW, tc.srcH, i)
				t0 := time.Now()
				if err := e.encode(f, int64(i), start.Add(time.Duration(i)*time.Second/fps).UnixMicro(), i == forceAt); err != nil {
					t.Fatalf("frame %d: %v", i, err)
				}
				spent += time.Since(t0)
				time.Sleep(time.Until(start.Add(time.Duration(i+1) * time.Second / fps)))
			}
			vtWaitAll(t, c, n)
			cfgs, frames := c.frames()
			if len(cfgs) != 1 {
				t.Fatalf("%d configuration records, want 1", len(cfgs))
			}
			if tc.hevc {
				info, err := parseHVCC(cfgs[0])
				if err != nil {
					t.Fatal(err)
				}
				if info.NALLength != 4 || info.Width != tc.w || info.Height != tc.h {
					t.Fatalf("hvcC %+v, want %dx%d with 4-byte lengths", info, tc.w, tc.h)
				}
				if want := map[bool]int{false: 8, true: 10}[tc.tenBit]; info.BitDepth != want {
					t.Fatalf("hvcC bit depth %d, want %d", info.BitDepth, want)
				}
			} else {
				info, err := parseAVCC(cfgs[0])
				if err != nil {
					t.Fatal(err)
				}
				if info.NALLength != 4 || info.Width != tc.w || info.Height != tc.h {
					t.Fatalf("avcC %+v, want %dx%d with 4-byte lengths", info, tc.w, tc.h)
				}
			}
			var lat time.Duration
			for i, f := range frames {
				if f.seq != int64(i) {
					t.Fatalf("frame %d came back as %d: VT reordered or lost frames", i, f.seq)
				}
				key := vtKey(t, tc.hevc, f.data)
				if key != f.key {
					t.Fatalf("frame %d: sample attachments say key=%v, the bitstream %v", i, f.key, key)
				}
				switch {
				case i == 0 || i == forceAt:
					if !key {
						t.Fatalf("frame %d is not a key frame", i)
					}
				case key:
					t.Fatalf("frame %d is a key frame nobody asked for", i)
				}
			}
			c.mu.Lock()
			for _, o := range c.out {
				_ = o
			}
			c.mu.Unlock()
			if d := vtDecode(t, tc.hevc, vtAnnexB(t, tc.hevc, cfgs[0], frames)); d >= 0 && d != n {
				t.Fatalf("ffmpeg decoded %d frames of %d", d, n)
			}
			t.Logf("%s: %d frames, %.2f ms a frame in encode (copy, transfer, enqueue); latency %v", tc.name, n, float64(spent.Microseconds())/1000/n, lat)
		})
	}
}

// TestVTBitrateFollows checks that a lower bitrate in place takes effect
// within a second, without a key frame.
func TestVTBitrateFollows(t *testing.T) {
	const fps = 30
	cfg := vtConfig{srcW: 1920, srcH: 1080, w: 1920, h: 1080, fps: fps, bitrate: 8_000_000, burstBytes: 8_000_000 / 8, burstSecs: 1, gop: 600}
	e, c := vtTestEncoder(t, cfg)
	defer e.close()
	start := time.Now()
	const n = 6 * fps
	for i := 0; i < n; i++ {
		if i == 3*fps {
			e.setBitrate(1_000_000, 1_000_000/8, 1)
		}
		// Noise-like content, so the encoder needs every bit it gets.
		f := testNV12(1920, 1080, i)
		for y := 400; y < 720; y++ {
			for x := 800; x < 1280; x++ {
				f[y*1920+x] = byte(16 + (x*131+y*71+i*977)%219)
			}
		}
		if err := e.encode(f, int64(i), start.Add(time.Duration(i)*time.Second/fps).UnixMicro(), false); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Until(start.Add(time.Duration(i+1) * time.Second / fps)))
	}
	vtWaitFrames(t, c, n-5)
	_, frames := c.frames()
	sum := func(a, b int) (bits int) {
		for _, f := range frames {
			if f.seq >= int64(a) && f.seq < int64(b) {
				bits += 8 * len(f.data)
			}
		}
		return bits
	}
	before := sum(fps, 3*fps) / 2    // seconds 1-3
	after := sum(4*fps, 6*fps) / 2   // seconds 4-6, one second after
	firstSecond := sum(3*fps, 4*fps) // the second of the change
	t.Logf("bits a second: %d before, %d in the second of the change, %d after (asked 8M then 1M)", before, firstSecond, after)
	if after > 2_000_000 {
		t.Fatalf("bitrate after the change %d, asked 1M", after)
	}
	for _, f := range frames[1:] {
		if f.key {
			t.Fatalf("frame %d: a bitrate change made a key frame", f.seq)
		}
	}
}

// TestVTCycles makes and destroys sessions: the callback is made once, and
// nothing is left in vtSessions.
func TestVTCycles(t *testing.T) {
	cfg := vtConfig{srcW: 1280, srcH: 720, w: 1280, h: 720, fps: 30, bitrate: 4_000_000, burstBytes: 250_000, burstSecs: 0.5, gop: 300}
	e, _ := vtTestEncoder(t, cfg)
	e.close()
	cb := vtCallback
	f := testNV12(1280, 720, 1)
	for i := 0; i < 50; i++ {
		c := newVTCollect()
		e, err := newVTEncoder(cfg, c.put)
		if err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
		for j := 0; j < 3; j++ {
			if err := e.encode(f, int64(j), time.Now().UnixMicro(), false); err != nil {
				t.Fatalf("cycle %d: %v", i, err)
			}
		}
		if i%2 == 0 {
			vtWaitFrames(t, c, 3) // the others close with frames in flight
		}
		e.close()
	}
	if vtCallback != cb {
		t.Fatal("the output callback was made again")
	}
	vtMu.Lock()
	left := len(vtSessions)
	vtMu.Unlock()
	if left != 0 {
		t.Fatalf("%d sessions left in vtSessions", left)
	}
}

// vtWaitAll waits until n frames came back, coded or dropped, and fails on
// a dropped one.
func vtWaitAll(t *testing.T, c *vtCollect, n int) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		c.mu.Lock()
		got, dropped := 0, 0
		for _, o := range c.out {
			if !o.config {
				got++
				if o.dropped {
					dropped++
				}
			}
		}
		c.mu.Unlock()
		if got >= n {
			if dropped > 0 {
				var ds []int64
				c.mu.Lock()
				for _, o := range c.out {
					if o.dropped {
						ds = append(ds, o.seq)
					}
				}
				c.mu.Unlock()
				t.Logf("dropped: %v", ds)
				t.Fatalf("VideoToolbox dropped %d of %d frames", dropped, n)
			}
			return
		}
		select {
		case <-c.got:
		case <-deadline:
			t.Fatalf("VideoToolbox answered %d frames (%d dropped), want %d", got, dropped, n)
		}
	}
}
