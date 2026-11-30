package desktop

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/svc/desktop/h264test"
)

// codecSource is a fakeSource that also takes the codec and logs the order
// of its calls.
type codecSource struct {
	*fakeSource
	lmu sync.Mutex
	log []string
}

func (c *codecSource) note(s string) {
	c.lmu.Lock()
	c.log = append(c.log, s)
	c.lmu.Unlock()
}

func (c *codecSource) SetScreenCodec(codec string) { c.note("codec:" + codec) }

func (c *codecSource) StartScreen(maxSize, fps int, bitrate int64) error {
	c.note("start")
	return c.fakeSource.StartScreen(maxSize, fps, bitrate)
}

func (c *codecSource) events() []string {
	c.lmu.Lock()
	defer c.lmu.Unlock()
	return slices.Clone(c.log)
}

// plainSource is a ScreenSource without SetScreenCodec.
type plainSource struct{ *fakeSource }

func hevcAnnexB(t *testing.T, key bool) []byte {
	t.Helper()
	var out []byte
	for _, n := range splitAnnexB(readFixture(t, "hevc_main.hevc")) {
		typ := hevcNALType(n)
		irap := typ >= hevcBLAWLP && typ <= hevcCRA
		param := typ >= hevcNALVPS && typ <= hevcNALPPS
		if param && key || (irap || typ < hevcBLAWLP) && (irap == key) && !param {
			out = append(out, 0, 0, 0, 1)
			out = append(out, n...)
			if !param {
				return out
			}
		}
	}
	return out
}

func newCodecScreen(src ScreenSource, codecs ...string) *Screen {
	sc := NewScreen(ScreenConfig{Source: src, Encoder: "test-enc", OS: "android", Codecs: codecs})
	sc.SetScreenInfo(1080, 2400, 0)
	return sc
}

func hevcViewer() Options {
	o := Options{FPS: 30, Bitrate: 4_000_000}
	o.SetDecodable([]string{"hevc", "h264"}, nil)
	return o
}

func TestProvidedCodecDefaultIsH264(t *testing.T) {
	src := &codecSource{fakeSource: newFakeSource()}
	sc := newCodecScreen(src)
	v := openPViewer(t, sc, hevcViewer())
	waitStart(t, src.fakeSource)
	sc.PushFrame(h264test.AnnexB(h264test.SPS(640, 1280), h264test.PPS(), h264test.IDR(10)), 0)
	if h := v.hello(); !strings.HasPrefix(h.Codec, "avc1.") {
		t.Fatalf("codec %q", h.Codec)
	}
	for _, e := range src.events() {
		if e == "codec:hevc" {
			t.Fatalf("events %v", src.events())
		}
	}
}

func TestProvidedCodecHEVC(t *testing.T) {
	src := &codecSource{fakeSource: newFakeSource()}
	sc := newCodecScreen(src, "hevc", "h264")
	v := openPViewer(t, sc, hevcViewer())
	waitStart(t, src.fakeSource)
	if ev := src.events(); !slices.Equal(ev, []string{"codec:hevc", "start"}) {
		t.Fatalf("events %v", ev)
	}
	if err := sc.PushFrame(hevcAnnexB(t, true), 0); err != nil {
		t.Fatal(err)
	}
	h := v.hello()
	if !strings.HasPrefix(h.Codec, "hvc1.") || len(h.CodecConfig) == 0 || h.CodecConfig[0] != 1 {
		t.Fatalf("hello %+v", h)
	}
	if _, err := parseHVCC(h.CodecConfig); err != nil {
		t.Fatal(err)
	}
	if hdr, data := v.video(); !hdr.key || len(data) == 0 {
		t.Fatalf("frame %+v", hdr)
	}
}

func TestProvidedCodecFallbackAndReturn(t *testing.T) {
	src := &codecSource{fakeSource: newFakeSource()}
	sc := newCodecScreen(src, "hevc", "h264")
	v1 := openPViewer(t, sc, hevcViewer())
	waitStart(t, src.fakeSource)
	sc.PushFrame(hevcAnnexB(t, true), 0)
	if h := v1.hello(); !strings.HasPrefix(h.Codec, "hvc1.") {
		t.Fatalf("codec %q", h.Codec)
	}
	old := hevcAnnexB(t, true)

	o := Options{FPS: 30, Bitrate: 4_000_000}
	o.SetDecodable([]string{"h264"}, nil)
	v2 := openPViewer(t, sc, o)
	waitStart(t, src.fakeSource) // the restart
	if ev := src.events(); !slices.Equal(ev, []string{"codec:hevc", "start", "codec:h264", "start"}) {
		t.Fatalf("events %v", ev)
	}
	// A stale HEVC frame is dropped; the H.264 one reaches both.
	sc.PushFrame(old, 0)
	sc.mu.Lock()
	stale := sc.conf != nil
	sc.mu.Unlock()
	if stale {
		t.Fatal("a stale HEVC frame configured the stream")
	}
	sc.PushFrame(h264test.AnnexB(h264test.SPS(640, 1280), h264test.PPS(), h264test.IDR(10)), 0)
	for _, v := range []*pviewer{v1, v2} {
		if h := v.hello(); !strings.HasPrefix(h.Codec, "avc1.") {
			t.Fatalf("codec %q", h.Codec)
		}
	}

	// The H.264-only viewer leaves: back to HEVC.
	v2.conn.Close()
	waitStart(t, src.fakeSource)
	if ev := src.events(); ev[len(ev)-2] != "codec:hevc" || ev[len(ev)-1] != "start" {
		t.Fatalf("events %v", ev)
	}
	sc.PushFrame(hevcAnnexB(t, true), 0)
	if h := v1.hello(); !strings.HasPrefix(h.Codec, "hvc1.") {
		t.Fatalf("codec %q", h.Codec)
	}
}

func TestProvidedCodecPlainSourceAndRefusal(t *testing.T) {
	// A source without SetScreenCodec still runs.
	src := plainSource{newFakeSource()}
	sc := newCodecScreen(src, "hevc", "h264")
	openPViewer(t, sc, hevcViewer())
	waitStart(t, src.fakeSource)

	// A viewer that decodes neither codec is refused.
	sc2 := newCodecScreen(newFakeSource(), "hevc", "h264")
	o := Options{FPS: 10}
	o.SetDecodable([]string{"av1"}, nil)
	v := openPViewer(t, sc2, o)
	var m errorMsg
	json.Unmarshal(v.next(frameError).payload, &m)
	if !strings.Contains(m.Error, "cannot decode") {
		t.Fatalf("refusal %q", m.Error)
	}

	// The probe lists every codec.
	v3 := openPViewer(t, sc2, Options{Probe: true})
	var info HostInfo
	json.Unmarshal(v3.next(frameInfo).payload, &info)
	if info.Encoders[codecHEVC] != "test-enc" || info.Encoders[codecH264] != "test-enc" {
		t.Fatalf("probe %+v", info)
	}
}

// pSlice is an H.264 P slice with nal_ref_idc 2 (first byte 0x41), whose
// header bytes read as an HEVC VPS (type 32, second byte 0x9a).
func pSlice(n int) []byte {
	out := []byte{0x41, 0x9a}
	for i := 0; i < n; i++ {
		out = append(out, byte(0x10+i))
	}
	return out
}

// H.264 P slices that look like HEVC NAL headers are delivered, whether or
// not the source could encode HEVC.
func TestProvidedCodecH264DeltasLookingLikeHEVC(t *testing.T) {
	h264Only := Options{FPS: 30, Bitrate: 4_000_000}
	h264Only.SetDecodable([]string{"h264"}, nil)
	for _, tc := range []struct {
		name   string
		codecs []string
		opts   Options
	}{
		{"h264 source", nil, hevcViewer()},
		{"hevc source, h264 viewer", []string{"hevc", "h264"}, h264Only},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &codecSource{fakeSource: newFakeSource()}
			sc := newCodecScreen(src, tc.codecs...)
			v := openPViewer(t, sc, tc.opts)
			waitStart(t, src.fakeSource)
			if err := sc.PushFrame(h264test.AnnexB(h264test.SPS(640, 1280), h264test.PPS(), h264test.IDR(10)), 0); err != nil {
				t.Fatal(err)
			}
			if h := v.hello(); !strings.HasPrefix(h.Codec, "avc1.") {
				t.Fatalf("codec %q", h.Codec)
			}
			if hdr, _ := v.video(); !hdr.key {
				t.Fatalf("frame %+v", hdr)
			}
			for i := range 3 {
				if err := sc.PushFrame(h264test.AnnexB(pSlice(20+i)), 0); err != nil {
					t.Fatal(err)
				}
				hdr, data := v.video()
				if hdr.key || len(data) != 4+22+i || data[4] != 0x41 || data[5] != 0x9a {
					t.Fatalf("delta %d: %+v % x", i, hdr, data)
				}
			}
		})
	}
}

// After a switch to HEVC, the old encoder's H.264 frames are dropped without
// an error, even those whose header bytes read as HEVC parameter sets, until
// the first HEVC key frame.
func TestProvidedCodecSwitchDropsStale(t *testing.T) {
	src := &codecSource{fakeSource: newFakeSource()}
	sc := newCodecScreen(src, "hevc", "h264")
	v := openPViewer(t, sc, hevcViewer())
	waitStart(t, src.fakeSource)
	for _, b := range [][]byte{
		h264test.AnnexB(pSlice(20)),
		h264test.AnnexB(pSlice(2000)), // an oversized "VPS"
		h264test.AnnexB(h264test.SPS(640, 1280), h264test.PPS(), h264test.IDR(10)),
		hevcAnnexB(t, false), // HEVC, but no key frame yet
	} {
		if err := sc.PushFrame(b, 0); err != nil {
			t.Fatalf("% x: %v", b[:6], err)
		}
		sc.mu.Lock()
		conf, vps := sc.conf, sc.vps
		sc.mu.Unlock()
		if conf != nil || vps != nil {
			t.Fatalf("% x configured the stream", b[:6])
		}
	}
	if err := sc.PushFrame(hevcAnnexB(t, true), 0); err != nil {
		t.Fatal(err)
	}
	if h := v.hello(); !strings.HasPrefix(h.Codec, "hvc1.") {
		t.Fatalf("codec %q", h.Codec)
	}
	if err := sc.PushFrame(hevcAnnexB(t, false), 0); err != nil {
		t.Fatal(err)
	}
	if hdr, _ := v.video(); !hdr.key {
		t.Fatalf("frame %+v", hdr)
	}
	if hdr, _ := v.video(); hdr.key {
		t.Fatalf("frame %+v", hdr)
	}
}

// A viewer that decodes H.264 only and joins while HEVC runs never gets an
// HEVC hello, not even from a frame already on its way to it.
func TestProvidedCodecNoHEVCForH264Viewer(t *testing.T) {
	src := &codecSource{fakeSource: newFakeSource()}
	sc := newCodecScreen(src, "hevc", "h264")
	v1 := openPViewer(t, sc, hevcViewer())
	waitStart(t, src.fakeSource)
	sc.PushFrame(hevcAnnexB(t, true), 0)
	if h := v1.hello(); !strings.HasPrefix(h.Codec, "hvc1.") {
		t.Fatalf("codec %q", h.Codec)
	}
	sc.mu.Lock()
	hevcConf := sc.conf
	sc.mu.Unlock()

	o := Options{FPS: 30, Bitrate: 4_000_000}
	o.SetDecodable([]string{"h264"}, nil)
	v2 := openPViewer(t, sc, o)
	var s2 *providedSession
	waitFor(t, "the second session", func() bool {
		sc.mu.Lock()
		defer sc.mu.Unlock()
		for s := range sc.subs {
			if !s.hevcOK {
				s2 = s
			}
		}
		return s2 != nil
	})
	// An HEVC key frame pushed just before the hub switched.
	s2.offer(providedFrame{conf: hevcConf, key: true, data: []byte{0, 0, 0, 2, 0x26, 0x01}, at: time.Now()})
	waitStart(t, src.fakeSource) // the restart in H.264
	sc.PushFrame(h264test.AnnexB(h264test.SPS(640, 1280), h264test.PPS(), h264test.IDR(10)), 0)
	if h := v2.hello(); !strings.HasPrefix(h.Codec, "avc1.") {
		t.Fatalf("codec %q", h.Codec)
	}
}
