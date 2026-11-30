package desktop

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeFFmpeg writes a stand-in ffmpeg that lists the given encoders, lets a
// test encode succeed for those in works, and prints SVT-AV1's banner for
// svtVersion ("" prints none).
func fakeFFmpeg(t *testing.T, listed, works []string, svtVersion string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	var list strings.Builder
	for _, e := range listed {
		list.WriteString(" V....D " + e + " some encoder\n")
	}
	script := "#!/bin/sh\n" +
		"case \"$*\" in *-encoders*) cat <<'LIST'\nEncoders:\n ------\n" + list.String() + "LIST\nexit 0;; esac\n" +
		"enc=; prev=\nfor a in \"$@\"; do [ \"$prev\" = -c:v ] && enc=$a; prev=$a; done\n" +
		"case \" " + strings.Join(works, " ") + " \" in *\" $enc \"*) ;; *) echo \"$enc: cannot initialise\" >&2; exit 1;; esac\n"
	if svtVersion != "" {
		script += "[ \"$enc\" = libsvtav1 ] && printf 'Svt[info]: SVT [version]:\\tSVT-AV1 Encoder Lib v" + svtVersion + "\\n' >&2\n"
	}
	script += "exit 0\n"
	path := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSelectEncoderBySVTVersion(t *testing.T) {
	all := []string{"av1_nvenc", "libsvtav1", "libaom-av1"}
	sw := []string{"libsvtav1", "libaom-av1"}
	p := encParams{fps: 60, bitrate: 8_000_000, gop: 120, pixels: 1920 * 1080}
	cases := []struct {
		name          string
		listed, works []string
		svt, forced   string
		want, preset  string
		warn          string // substring of the warning, "" for none
	}{
		{"hardware first", all, all, "2.3.0", "", "av1_nvenc", "", ""},
		{"svt 1.7 fast", all, sw, "1.7.0", "", "libsvtav1", "13", ""},
		{"svt 2.3 demoted below libaom", all, sw, "2.3.0", "", "libaom-av1", "", "using libaom-av1 instead"},
		{"svt 3.0 demoted below libaom", all, sw, "3.0.2", "", "libaom-av1", "", "SVT-AV1 3.0.2"},
		{"svt 2.3 alone runs slow preset", []string{"libsvtav1"}, sw, "2.3.0", "", "libsvtav1", "7", "slow preset 7"},
		{"svt 2.3 forced runs slow preset", all, sw, "2.3.0", "libsvtav1", "libsvtav1", "7", "slow preset 7"},
		{"svt 2.3, libaom broken", all, []string{"libsvtav1"}, "2.3.0", "", "libsvtav1", "7", "slow preset 7"},
		{"svt 3.1 fast", all, sw, "3.1.2", "", "libsvtav1", "13", ""},
		{"svt 4.3 fast", all, sw, "4.3.0", "", "libsvtav1", "13", ""},
		{"svt unknown version demoted", all, sw, "", "", "libaom-av1", "", "SVT-AV1 (unknown version)"},
		{"svt 2.3 never probed when x264 works", append([]string{"libx264"}, sw...), append([]string{"libx264"}, sw...), "2.3.0", "", "libx264", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, err := selectEncoder(context.Background(), fakeFFmpeg(t, c.listed, c.works, c.svt), encRequest{forced: c.forced})
			if err != nil {
				t.Fatal(err)
			}
			if e.name != c.want {
				t.Fatalf("selected %s, want %s", e.name, c.want)
			}
			if (c.warn == "") != (e.warning == "") || !strings.Contains(e.warning, c.warn) {
				t.Errorf("warning %q, want it to contain %q", e.warning, c.warn)
			}
			if c.preset != "" {
				if args := e.args(p); args[3] != c.preset {
					t.Errorf("preset %s, want %s (%v)", args[3], c.preset, args)
				}
			}
			if c.want == "libsvtav1" && e.version != c.svt {
				t.Errorf("version %q, want %q", e.version, c.svt)
			}
		})
	}
	if _, err := selectEncoder(context.Background(), fakeFFmpeg(t, all, nil, ""), encRequest{}); err == nil || !strings.Contains(err.Error(), "no working AV1 or H.264 encoder") {
		t.Fatalf("nothing works: %v", err)
	}
}

// TestSelectCodec covers the choice between AV1 and H.264: hardware AV1
// first, then H.264 (hardware, then libx264), software AV1 only for a
// viewer that decodes only AV1 or a forced AV1, never a codec the viewer
// cannot decode.
func TestSelectCodec(t *testing.T) {
	everything := []string{"av1_nvenc", "libsvtav1", "libaom-av1", "h264_nvenc", "h264_vaapi", "libx264", "libopenh264"}
	sw := []string{"libsvtav1", "libaom-av1", "libx264", "libopenh264"}
	both, av1, h264 := []string{"av1", "h264"}, []string{"av1"}, []string{"h264"}
	cases := []struct {
		name   string
		works  []string
		svt    string
		req    encRequest
		want   string
		warn   string // substring of the warning, "" for none
		errHas string
	}{
		{"gpu av1 wins", everything, "1.7.0", encRequest{decode: both}, "av1_nvenc", "", ""},
		{"gpu av1 wins over gpu h264 for an unknown viewer", everything, "1.7.0", encRequest{}, "av1_nvenc", "", ""},
		{"viewer without av1 gets gpu h264", everything, "1.7.0", encRequest{decode: h264}, "h264_nvenc", "", ""},
		{"x264 before fast svt", sw, "1.7.0", encRequest{decode: both}, "libx264", "", ""},
		{"gpu h264 before fast svt", append([]string{"h264_vaapi"}, sw...), "4.3.0", encRequest{decode: both}, "h264_vaapi", "", ""},
		{"affected svt: x264, no svt warning", sw, "2.3.0", encRequest{decode: both}, "libx264", "", ""},
		{"affected svt, unknown viewer: x264", sw, "2.3.0", encRequest{}, "libx264", "", ""},
		{"av1-only viewer, fast svt", sw, "4.3.0", encRequest{decode: av1}, "libsvtav1", "", ""},
		{"av1-only viewer, affected svt: libaom", sw, "2.3.0", encRequest{decode: av1}, "libaom-av1", "SVT-AV1 2.3.0", ""},
		{"forced av1, fast svt", sw, "1.7.0", encRequest{codec: "av1", decode: both}, "libsvtav1", "", ""},
		{"forced av1, affected svt: libaom", sw, "2.3.0", encRequest{codec: "av1", decode: both}, "libaom-av1", "using libaom-av1 instead", ""},
		{"forced av1, affected svt, no libaom: slow svt", []string{"libsvtav1", "libx264"}, "2.3.0", encRequest{codec: "av1"}, "libsvtav1", "slow preset 7", ""},
		{"forced h264 on a gpu av1 host", everything, "1.7.0", encRequest{codec: "h264", decode: both}, "h264_nvenc", "", ""},
		{"no h264 at all: fast svt", []string{"libsvtav1", "libaom-av1"}, "1.7.0", encRequest{decode: both}, "libsvtav1", "", ""},
		{"no h264, affected svt: libaom with warning", []string{"libsvtav1", "libaom-av1"}, "2.3.0", encRequest{decode: both}, "libaom-av1", "SVT-AV1 2.3.0", ""},
		{"openh264 only as last resort", []string{"libaom-av1", "libopenh264"}, "", encRequest{decode: both}, "libaom-av1", "", ""},
		{"openh264 when it is all there is", []string{"libopenh264"}, "", encRequest{decode: both}, "libopenh264", "", ""},
		{"viewer decodes h264 only, host has av1 only", []string{"libaom-av1"}, "", encRequest{decode: h264}, "", "", "no working H.264 encoder"},
		{"forced codec the viewer cannot decode", sw, "1.7.0", encRequest{codec: "av1", decode: h264}, "", "", "cannot decode"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, err := selectEncoder(context.Background(), fakeFFmpeg(t, everything, c.works, c.svt), c.req)
			if c.errHas != "" {
				if err == nil || !strings.Contains(err.Error(), c.errHas) {
					t.Fatalf("error %v, want %q", err, c.errHas)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if e.name != c.want {
				t.Fatalf("selected %s, want %s", e.name, c.want)
			}
			if (c.warn == "") != (e.warning == "") || !strings.Contains(e.warning, c.warn) {
				t.Errorf("warning %q, want it to contain %q", e.warning, c.warn)
			}
		})
	}
}

// Above 60 fps each further frame counts half.
func TestAutoBitrateHighFrameRate(t *testing.T) {
	px := 1920 * 1080
	if got, want := autoBitrate(px, 60, pathFast), int64(float64(px)*60*0.12); got != want {
		t.Fatalf("1080p60 fast: %d, want %d", got, want)
	}
	if got, want := autoBitrate(px, 120, pathFast), int64(float64(px)*90*0.12); got != want {
		t.Fatalf("1080p120 fast: %d, want %d", got, want)
	}
	if a, b := autoBitrate(px, 120, pathWAN), autoBitrate(px, 144, pathWAN); b <= a {
		t.Fatalf("144 fps (%d) not above 120 fps (%d)", b, a)
	}
	if got := autoBitrate(3840*2160, 144, pathFast); got != maxAutoBitrate {
		t.Fatalf("4K144 fast: %d, want the cap", got)
	}
}

// TestSelectCodecHEVC covers HEVC in the choice: a GPU HEVC encoder after
// a GPU AV1 one and before H.264, only for a viewer that says it decodes
// HEVC (an older viewer, or one that does not say, gets exactly what it
// got before), libx265 only when nothing better qualifies.
func TestSelectCodecHEVC(t *testing.T) {
	everything := []string{"av1_nvenc", "libsvtav1", "libaom-av1", "hevc_nvenc", "hevc_vaapi", "libx265", "h264_nvenc", "h264_vaapi", "libx264"}
	noAV1HW := []string{"libsvtav1", "libaom-av1", "hevc_nvenc", "hevc_vaapi", "libx265", "h264_nvenc", "h264_vaapi", "libx264"}
	sw := []string{"libsvtav1", "libaom-av1", "libx265", "libx264"}
	all, legacy := []string{"av1", "hevc", "h264"}, []string{"av1", "h264"}
	cases := []struct {
		name   string
		works  []string
		req    encRequest
		want   string
		errHas string
	}{
		{"gpu av1 first", everything, encRequest{decode: all}, "av1_nvenc", ""},
		{"gpu hevc before gpu h264", noAV1HW, encRequest{decode: all}, "hevc_nvenc", ""},
		{"second gpu hevc encoder", []string{"hevc_vaapi", "h264_nvenc", "libx264"}, encRequest{decode: all}, "hevc_vaapi", ""},
		{"old viewer: gpu h264 as before", noAV1HW, encRequest{decode: legacy}, "h264_nvenc", ""},
		{"silent viewer: gpu h264 as before", noAV1HW, encRequest{}, "h264_nvenc", ""},
		{"viewer without hevc", noAV1HW, encRequest{decode: []string{"h264"}}, "h264_nvenc", ""},
		{"cpu only: x264 before x265", sw, encRequest{decode: all}, "libx264", ""},
		{"cpu only, no h264 decoder: fast svt before x265", sw, encRequest{decode: []string{"av1", "hevc"}}, "libsvtav1", ""},
		{"hevc-only viewer: x265", sw, encRequest{decode: []string{"hevc"}}, "libx265", ""},
		{"forced hevc, silent viewer (the Go API)", noAV1HW, encRequest{codec: "hevc"}, "hevc_nvenc", ""},
		{"forced hevc in software", sw, encRequest{codec: "hevc", decode: all}, "libx265", ""},
		{"forced hevc the viewer cannot decode", sw, encRequest{codec: "hevc", decode: legacy}, "", "cannot decode"},
		{"after h264 failed in the viewer", noAV1HW, encRequest{decode: []string{"av1", "hevc"}, exclude: []string{"hevc_nvenc"}}, "hevc_vaapi", ""},
		{"nothing works", nil, encRequest{decode: all}, "", "no working AV1, HEVC or H.264 encoder"},
		{"nothing works, hevc only", nil, encRequest{decode: []string{"hevc"}}, "", "no working HEVC encoder"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, err := selectEncoder(context.Background(), fakeFFmpeg(t, everything, c.works, "1.7.0"), c.req)
			if c.errHas != "" {
				if err == nil || !strings.Contains(err.Error(), c.errHas) {
					t.Fatalf("error %v, want %q", err, c.errHas)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if e.name != c.want {
				t.Fatalf("selected %s, want %s", e.name, c.want)
			}
		})
	}
}

// Each HEVC encoder runs for low delay: no B-frames, CBR with the
// session's buffer, the key frame interval asked for, IDR key frames where
// the encoder has a switch for them, and Main 10 with a 10-bit input
// format when asked.
func TestHEVCEncoderArgs(t *testing.T) {
	p := encParams{fps: 60, bitrate: 8_000_000, gop: 600, pixels: 1920 * 1080}
	want := map[string][]string{
		"hevc_nvenc":        {"-preset p1", "-tune ull", "-zerolatency 1", "-delay 0", "-rc cbr", "-bf 0", "-forced-idr 1", "-g 600", "-bufsize 800000"},
		"hevc_qsv":          {"-preset veryfast", "-low_delay_brc 1", "-async_depth 1", "-bf 0", "-forced_idr 1", "-g 600"},
		"hevc_vaapi":        {"-rc_mode CBR", "-async_depth 1", "-bf 0", "-g 600"},
		"hevc_amf":          {"-usage ultralowlatency", "-quality speed", "-rc cbr", "-bf 0", "-header_insertion_mode idr", "-g 600"},
		"hevc_videotoolbox": {"-realtime 1", "-allow_sw 0", "-bf 0", "-g 600"},
		"libx265":           {"-preset ultrafast", "-tune zerolatency", "-forced-idr 1", "-g 600", "-keyint_min 600", "-bufsize 2000000"},
	}
	for name, parts := range want {
		e := lookupEncoder(name)
		if e == nil || e.codec != codecHEVC || e.pixFmt == "" || e.pixFmt10 == "" || e.hw != (name != "libx265") {
			t.Fatalf("%s: %+v", name, e)
		}
		for _, tenBit := range []bool{false, true} {
			p.tenBit = tenBit
			args := strings.Join(e.args(p), " ")
			if !strings.HasPrefix(args, "-c:v "+name+" ") || !strings.Contains(args, "-b:v 8000000") {
				t.Errorf("%s: %s", name, args)
			}
			for _, w := range parts {
				if !strings.Contains(args, w) {
					t.Errorf("%s: no %q in %s", name, w, args)
				}
			}
			if name == "libx265" {
				// x265 takes its profile from the input format.
				for _, w := range []string{"frame-threads=1", "rc-lookahead=0", "bframes=0", "open-gop=0", "scenecut=0", "repeat-headers=1", "fps=60/1"} {
					if !strings.Contains(args, w) {
						t.Errorf("libx265: no %q in %s", w, args)
					}
				}
				continue
			}
			profile := "-profile:v main"
			if tenBit {
				profile = "-profile:v main10"
			}
			if !strings.HasSuffix(args, profile) {
				t.Errorf("%s (10-bit %v): %s, want %s", name, tenBit, args, profile)
			}
		}
	}
	if e := lookupEncoder("hevc_vaapi"); e.preInput == nil || !strings.HasSuffix(e.pixFmt10, "hwupload") || !strings.Contains(e.pixFmt10, "p010") {
		t.Errorf("hevc_vaapi: %+v", e)
	}
	// 10-bit modes: GPU AV1 encoders and SVT-AV1 too, never H.264.
	for _, e := range encoders {
		if ten := e.pixFmt10 != ""; ten != (e.codec == codecHEVC || e.codec == codecAV1 && e.name != "libaom-av1") {
			t.Errorf("%s: 10-bit mode %q", e.name, e.pixFmt10)
		}
	}
}

// fakeFFmpeg10 is fakeFFmpeg whose test encodes of 10-bit video (a 10-bit
// pixel format in the arguments) succeed only for works10, and which
// counts the 10-bit test encodes in a file next to it.
func fakeFFmpeg10(t *testing.T, listed, works, works10 []string) (ffmpeg, count string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	dir := t.TempDir()
	count = filepath.Join(dir, "count10")
	var list strings.Builder
	for _, e := range listed {
		list.WriteString(" V....D " + e + " some encoder\n")
	}
	script := "#!/bin/sh\n" +
		"case \"$*\" in *-encoders*) cat <<'LIST'\nEncoders:\n ------\n" + list.String() + "LIST\nexit 0;; esac\n" +
		"enc=; prev=\nfor a in \"$@\"; do [ \"$prev\" = -c:v ] && enc=$a; prev=$a; done\n" +
		"ok=\" " + strings.Join(works, " ") + " \"\n" +
		"case \"$*\" in *p010*|*10le*) echo x >> '" + count + "'; ok=\" " + strings.Join(works10, " ") + " \";; esac\n" +
		"case \"$ok\" in *\" $enc \"*) exit 0;; esac\necho \"$enc: cannot initialise\" >&2\nexit 1\n"
	ffmpeg = filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(ffmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return ffmpeg, count
}

// 10-bit video is offered where the session's encoder has a 10-bit mode
// that works here and the viewer decodes the codec at 10 bits; the test
// encode runs once per binary.
func TestTenBitAvailable(t *testing.T) {
	listed := []string{"hevc_nvenc", "hevc_qsv", "h264_nvenc", "libx264"}
	cases := []struct {
		name    string
		works   []string
		works10 []string
		opts    Options
		want    bool
	}{
		{"hevc main 10", listed, []string{"hevc_nvenc"}, Options{Codecs: []string{"hevc", "h264"}, Codecs10: []string{"hevc"}}, true},
		{"asked for, without a list (the Go API)", listed, []string{"hevc_nvenc"}, Options{Codec: "hevc", TenBit: true}, true},
		{"viewer decodes hevc at 8 bits only", listed, []string{"hevc_nvenc"}, Options{Codecs: []string{"hevc", "h264"}, Codecs10: []string{"av1"}}, false},
		{"viewer says nothing about 10 bits", listed, []string{"hevc_nvenc"}, Options{Codecs: []string{"hevc", "h264"}}, false},
		{"encoder has no 10-bit mode here", listed, nil, Options{Codecs: []string{"hevc", "h264"}, Codecs10: []string{"hevc"}}, false},
		{"h264 has no 10-bit mode", []string{"libx264"}, []string{"libx264"}, Options{Codecs: []string{"h264"}, Codecs10: []string{"h264"}, TenBit: true}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ffmpeg, count := fakeFFmpeg10(t, listed, c.works, c.works10)
			h := &hostSession{ffmpeg: ffmpeg, opts: c.opts, decode: c.opts.decodable(), tenBitWant: c.opts.TenBit}
			var err error
			if h.enc, err = selectEncoder(context.Background(), ffmpeg, h.request()); err != nil {
				t.Fatal(err)
			}
			h.updateTenBit(context.Background())
			if h.tenBitOK != c.want {
				t.Fatalf("encoder %s: 10-bit available %v, want %v", h.enc.name, h.tenBitOK, c.want)
			}
			h.updateTenBit(context.Background())
			if b, _ := os.ReadFile(count); len(b) > 2 {
				t.Errorf("%d 10-bit test encodes, want at most one", len(b)/2)
			}
		})
	}
}

// The real ffmpeg's libx265 passes its test encodes, 8 and 10-bit, into
// FLV as a session writes it (ffmpeg 6.1 and newer).
func TestProbeHEVCRealFFmpeg(t *testing.T) {
	ffmpeg, err := ffmpegPath()
	if err != nil {
		t.Skip("no ffmpeg")
	}
	names, err := listEncoders(context.Background(), ffmpeg)
	if err != nil || !names["libx265"] {
		t.Skip("ffmpeg has no libx265")
	}
	e, err := selectEncoder(context.Background(), ffmpeg, encRequest{decode: []string{"hevc"}})
	if err != nil {
		if strings.Contains(err.Error(), "flv") {
			t.Skipf("this ffmpeg cannot write HEVC into FLV (before 6.1): %v", err)
		}
		t.Fatal(err)
	}
	if e.codec != codecHEVC {
		t.Fatalf("selected %s", e.name)
	}
	if err := probeTenBit(context.Background(), ffmpeg, lookupEncoder("libx265")); err != nil {
		t.Errorf("libx265 Main 10: %v", err)
	}
}

// TestQSVBuffer: Quick Sync's rate-control buffer, which ffmpeg also makes
// the buffer each coded frame is written to, has a floor that holds a key
// frame (qsvVBV); the other encoders keep vbv.
func TestQSVBuffer(t *testing.T) {
	bufsize := func(e *encoder, p encParams) string {
		args := e.args(p)
		for i, a := range args {
			if a == "-bufsize" {
				return args[i+1]
			}
		}
		t.Fatalf("%s: no -bufsize in %q", e.name, args)
		return ""
	}
	low := encParams{fps: 10, bitrate: 622080, gop: 100, pixels: 2560 * 1440, fast: true}
	high := encParams{fps: 60, bitrate: 23514624, gop: 600, pixels: 2560 * 1440, fast: true}
	small := encParams{fps: 10, bitrate: 622080, gop: 100, pixels: 640 * 480}
	for _, name := range []string{"hevc_qsv", "h264_qsv", "av1_qsv"} {
		var e *encoder
		for _, c := range encoders {
			if c.name == name {
				e = c
			}
		}
		if e == nil {
			t.Fatalf("no encoder %s", name)
		}
		if got := bufsize(e, low); got != "1843200" {
			t.Errorf("%s at 0.6 Mbit/s, 1440p: -bufsize %s, want 1843200 (half a bit per pixel)", name, got)
		}
		if got := bufsize(e, small); got != "1000000" {
			t.Errorf("%s at 0.6 Mbit/s, 480p: -bufsize %s, want 1000000 (the floor)", name, got)
		}
		if got, want := bufsize(e, high), vbv(high); got != want {
			t.Errorf("%s at 23.5 Mbit/s: -bufsize %s, want %s (vbv)", name, got, want)
		}
	}
	for _, e := range encoders {
		if strings.HasSuffix(e.name, "_qsv") || e.args == nil {
			continue
		}
		args := e.args(low)
		for j, a := range args {
			if a == "-bufsize" && args[j+1] != vbv(low) {
				t.Errorf("%s: -bufsize %s, want %s", e.name, args[j+1], vbv(low))
			}
		}
	}
}
