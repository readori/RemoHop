package desktop

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

// The fixtures are three frames (IDR, P, IDR) of ffmpeg's testsrc2 at
// 98x50, which HEVC codes as 104x56 with a conformance window, encoded by
// libx265 3.5 (ffmpeg 6.1):
//
//	ffmpeg -f lavfi -i testsrc2=s=98x50:r=30 -frames:v 3 -pix_fmt yuv420p \
//	  -c:v libx265 -preset ultrafast -tune zerolatency \
//	  -x265-params info=0:log-level=error:keyint=2:open-gop=0 \
//	  -color_range pc -colorspace bt709 -color_primaries bt709 -color_trc bt709 \
//	  -f hevc hevc_main.hevc
//
// hevc_main10.hevc the same with -pix_fmt yuv420p10le, and
// hevc_main10.flv that one written as enhanced FLV (-f flv), as the host
// reads it from ffmpeg.

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// An hvcC record built from the parameter sets of an Annex B stream is
// what ffmpeg itself writes for the same stream, and says what the stream
// is.
func TestHVCCFromAnnexB(t *testing.T) {
	for _, c := range []struct {
		file    string
		depth   int
		profile int
		codec   string
	}{
		{"hevc_main.hevc", 8, 1, "hvc1.1.6.L30.90"},
		{"hevc_main10.hevc", 10, 2, "hvc1.2.4.L30.90"},
	} {
		t.Run(c.file, func(t *testing.T) {
			cfg, err := hvccFromNALs(splitAnnexB(readFixture(t, c.file)))
			if err != nil {
				t.Fatal(err)
			}
			info, err := parseHVCC(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if info.Width != 98 || info.Height != 50 || info.BitDepth != c.depth || info.Profile != c.profile || info.NALLength != 4 {
				t.Errorf("info %+v", info)
			}
			if got := info.Codec(); got != c.codec {
				t.Errorf("codec %q, want %q", got, c.codec)
			}
			if !codecRE.MatchString(info.Codec()) || codecBitDepth(info.Codec()) != c.depth || codecFamily(info.Codec()) != codecHEVC {
				t.Errorf("codec string %q not taken as HEVC at %d bits", info.Codec(), c.depth)
			}
		})
	}
	// The same as ffmpeg's record for the same encode, byte for byte.
	fr, err := newFLVReader(bytes.NewReader(readFixture(t, "hevc_main10.flv")))
	if err != nil {
		t.Fatal(err)
	}
	pkt, err := fr.next()
	if err != nil || !pkt.config {
		t.Fatalf("first packet %+v: %v", pkt, err)
	}
	built, err := hvccFromNALs(splitAnnexB(readFixture(t, "hevc_main10.hevc")))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(built, pkt.data) {
		t.Errorf("built hvcC\n%x\nffmpeg's\n%x", built, pkt.data)
	}
}

// The FLV reader takes enhanced FLV: the hvcC record, then frames, which
// hevcIsKey classifies. The parameter sets in band in front of a key frame
// (here those of the Annex B stream, as length-prefixed NAL units) are
// enough to build the record when the encoder sent none.
func TestFLVReaderHEVC(t *testing.T) {
	fr, err := newFLVReader(bytes.NewReader(readFixture(t, "hevc_main10.flv")))
	if err != nil {
		t.Fatal(err)
	}
	var cfg []byte
	var keys []bool
	for {
		pkt, err := fr.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if pkt.config {
			cfg = pkt.data
			continue
		}
		info, err := parseHVCC(cfg)
		if err != nil {
			t.Fatal(err)
		}
		key, err := hevcIsKey(pkt.data, info.NALLength)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	if len(keys) != 3 || !keys[0] || keys[1] || !keys[2] {
		t.Fatalf("key frames %v, want [true false true]", keys)
	}
	sample := lengthPrefixed(splitAnnexB(readFixture(t, "hevc_main10.hevc")))
	nals, err := splitLengthPrefixed(sample, 4)
	if err != nil {
		t.Fatal(err)
	}
	inBand, err := hvccFromNALs(nals)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(inBand, cfg) {
		t.Errorf("record from the in-band parameter sets\n%x\nwant\n%x", inBand, cfg)
	}
	// Truncated input is an error, not a panic.
	if _, err := hevcIsKey([]byte{0, 0, 0, 9, 0x26}, 4); err == nil {
		t.Error("short NAL unit accepted")
	}
	if _, err := hvccFromNALs([][]byte{{0x40, 0x01}}); err == nil {
		t.Error("record built without an SPS")
	}
	cfgCopy := append([]byte(nil), cfg...)
	for n := range cfgCopy {
		if _, err := parseHVCC(cfgCopy[:n]); err == nil {
			t.Fatalf("hvcC truncated to %d bytes accepted", n)
		}
	}
}

// An FLV with another enhanced codec is refused.
func TestFLVReaderOtherFourCC(t *testing.T) {
	b := readFixture(t, "hevc_main10.flv")
	i := bytes.Index(b, []byte("hvc1"))
	if i < 0 {
		t.Fatal("no hvc1 in the fixture")
	}
	b = bytes.Clone(b)
	copy(b[i:], "vp09")
	fr, err := newFLVReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fr.next(); err == nil || !strings.Contains(err.Error(), "vp09") {
		t.Fatalf("got %v", err)
	}
}

func TestHEVCLevelAndCodecString(t *testing.T) {
	for _, c := range []struct{ w, h, fps, want int }{
		{98, 50, 30, 30},
		{1280, 720, 30, 93},
		{1280, 720, 60, 120},
		{1920, 1080, 30, 120},
		{1920, 1080, 60, 123},
		{2560, 1440, 60, 150},
		{3840, 2160, 30, 150},
		{3840, 2160, 60, 153},
		{3840, 2160, 120, 156},
		{7680, 4320, 60, 183},
		{16384, 16384, 60, 0},
		{8192, 64, 30, 150}, // a very wide picture needs a higher level for its width
	} {
		if got := hevcLevelFor(c.w, c.h, c.fps); got != c.want {
			t.Errorf("%dx%d@%d: level %d, want %d", c.w, c.h, c.fps, got, c.want)
		}
	}
	i := HEVCInfo{ProfileSpace: 1, HighTier: true, Profile: 4, Compat: 0x08000000, Constraints: [6]byte{0x98, 0, 0x01}, Level: 153}
	if got, want := i.Codec(), "hvc1.A4.10.H153.98.0.1"; got != want {
		t.Errorf("codec %q, want %q", got, want)
	}
	for _, c := range []struct {
		codec string
		fam   string
		depth int
	}{
		{"av01.0.08M.10", codecAV1, 10},
		{"av01.0.08M.08", codecAV1, 8},
		{"avc1.640028", codecH264, 8},
		{"hvc1.2.4.L123.90", codecHEVC, 10},
		{"hev1.1.6.L93.B0", codecHEVC, 8},
		{"vp09.00.10.08", "", 8},
		{"hvc1", "", 8},
	} {
		if f, d := codecFamily(c.codec), codecBitDepth(c.codec); f != c.fam || d != c.depth {
			t.Errorf("%s: %q %d bits, want %q %d", c.codec, f, d, c.fam, c.depth)
		}
	}
}

// The client takes HEVC Hellos (with their hvcC record) from a host it
// asked for HEVC, and nothing that only looks like a codec string.
func TestValidateHelloHEVC(t *testing.T) {
	ok := Hello{Width: 1920, Height: 1080, Codec: "hvc1.2.4.L123.90", CodecConfig: []byte{1}}
	if err := validateHello(&ok); err != nil {
		t.Fatal(err)
	}
	for _, codec := range []string{"hvc1.2.4.L123.90.", "hvc1.2.4.X123", "hvc1.2.4.L123.90.0.0.0.0.0.0", "hvc1..4.L1", "hvc1.2.4.L123<script>"} {
		h := ok
		h.Codec = codec
		if validateHello(&h) == nil {
			t.Errorf("codec %q accepted", codec)
		}
	}
	h := ok
	h.CodecConfig = nil
	if validateHello(&h) == nil {
		t.Error("HEVC without its hvcC accepted")
	}
}

// What a client that decodes HEVC sends is still a valid request for a
// host that predates HEVC (which refuses any codec name it does not know
// in Decode and ignores fields it does not know), and a host that knows
// Codecs uses it.
func TestOptionsCompatibility(t *testing.T) {
	var o Options
	o.SetDecodable([]string{"av1", "hevc", "vp9", "h264", "hevc"}, []string{"hevc", "h264x", "av1"})
	if strings.Join(o.Codecs, ",") != "av1,hevc,h264" || strings.Join(o.Decode, ",") != "av1,h264" || strings.Join(o.Codecs10, ",") != "hevc,av1" {
		t.Fatalf("codecs %v, decode %v, 10-bit %v", o.Codecs, o.Decode, o.Codecs10)
	}
	b, _ := json.Marshal(o)
	// An older host's view of the request.
	var old struct {
		Codec  string   `json:"codec"`
		Decode []string `json:"decode"`
	}
	if err := json.Unmarshal(b, &old); err != nil {
		t.Fatal(err)
	}
	for _, c := range old.Decode {
		if c != codecAV1 && c != codecH264 {
			t.Fatalf("an older host gets %q in decode: %s", c, b)
		}
	}
	var back Options
	if err := json.Unmarshal(b, &back); err != nil || back.normalize() != nil {
		t.Fatalf("%s: %v", b, err)
	}
	if d := back.decodable(); strings.Join(d, ",") != "av1,hevc,h264" || !back.decodes10(codecHEVC) || back.decodes10(codecH264) {
		t.Fatalf("decodable %v", d)
	}
	// An older client: Decode only, or nothing.
	if d := (Options{Decode: []string{"h264"}}).decodable(); strings.Join(d, ",") != "h264" {
		t.Fatalf("old client decodable %v", d)
	}
	if d := (Options{}).decodable(); d != nil {
		t.Fatalf("silent client decodable %v", d)
	}
	// 10-bit without a list: any codec (the Go API, which decodes nothing).
	if !(Options{TenBit: true}).decodes10(codecAV1) || (Options{}).decodes10(codecAV1) {
		t.Fatal("decodes10 without a list")
	}
	for _, bad := range []Options{{Codecs: []string{"vp9"}}, {Codecs10: []string{"x"}}, {Codec: "vp9"}} {
		if bad.normalize() == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

// A client asks only a host that says it can switch codecs.
func TestDecodeFailedOldHost(t *testing.T) {
	s := &Session{hello: Hello{Codec: "avc1.640028"}}
	if err := s.DecodeFailed(t.Context(), "avc1.640028"); !errors.Is(err, ErrNoCodecFallback) {
		t.Fatalf("got %v", err)
	}
}
