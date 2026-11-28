package desktop

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jezek/xgb/xproto"

	"github.com/readori/RemoHop/internal/peer/peertest"
)

//go:embed testdata/viewer_script.js
var viewerCheckScript string

// runViewerCheck starts the viewer against the current Xvfb, runs one check
// of testdata/viewer_script.js in headless Chromium and decodes its result
// into out.
func runViewerCheck(t *testing.T, opts Options, check string, out any, env ...string) {
	t.Helper()
	requireBrowser(t)
	client, _ := peertest.Pair(t)
	v, err := newViewer(client, opts, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go v.serve()
	defer v.close()
	dir := t.TempDir()
	script := filepath.Join(dir, "viewer_script.js")
	if err := os.WriteFile(script, []byte(viewerCheckScript), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", script)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "VIEWER_URL="+v.URL(), "CHECK="+check), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("browser script: %v\n%s\n%s", err, stdout.String(), stderr.String())
	}
	for _, l := range strings.Split(stdout.String(), "\n") {
		j, ok := strings.CutPrefix(l, "RESULT ")
		if !ok {
			continue
		}
		var rep struct {
			Fatal  string          `json:"fatal"`
			Errors []string        `json:"errors"`
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal([]byte(j), &rep); err != nil {
			t.Fatalf("report %q: %v", j, err)
		}
		if rep.Fatal != "" {
			t.Fatalf("browser check %s: %s", check, rep.Fatal)
		}
		if len(rep.Errors) > 0 {
			t.Errorf("page errors: %q", rep.Errors)
		}
		if err := json.Unmarshal(rep.Result, out); err != nil {
			t.Fatalf("result %s: %v", rep.Result, err)
		}
		return
	}
	t.Fatalf("no report from the browser script:\n%s\n%s", stdout.String(), stderr.String())
}

// What a browser shows is what the screen showed: the stream says which
// colour matrix and range it was converted with, and WebCodecs in Chromium
// decodes it that way. (An unlabelled BT.601 stream, as the host sent
// before, is decoded as BT.709: pure green came out as 0,216,2.) Tests that
// decode with ffmpeg cannot see this, because ffmpeg assumes BT.601 for an
// unlabelled stream just as its encoder side converts with it.
func TestViewerColorsXvfb(t *testing.T) {
	const w, h = 640, 480
	x := startXvfb(t, w, h)
	colors := []uint32{
		0xff0000, 0x00ff00, 0x0000ff, 0xffffff,
		0x000000, 0x808080, 0xffff00, 0x00ffff,
		0xff00ff, 0xc83c1e, 0x1e90ff, 0x101010,
		0xebebeb, 0x0078d7, 0xf0f0f0, 0x202020,
	}
	var rs []rect
	var points [][2]int
	for i, c := range colors {
		cx, cy := i%4*(w/4), i/4*(h/4)
		rs = append(rs, rect{cx, cy, w / 4, h / 4, c})
		points = append(points, [2]int{cx + w/8, cy + h/8})
	}
	paint(t, x, rs...)
	pts, _ := json.Marshal(points)
	ffmpeg, _ := ffmpegPath()
	// "limited": the conversion used above fullRangeRate; "10bit": 10-bit
	// video (still SDR BT.709), which Chromium decodes in software for AV1.
	cases := []struct{ name, enc string }{{"h264", "libx264"}, {"h264-limited", "libx264"}, {"av1", "libsvtav1"}, {"av1-aom", "libaom-av1"}, {"av1-10bit", "libsvtav1"}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !hasEncoder(t, ffmpeg, c.enc) {
				t.Skip(c.enc + " not available")
			}
			limit := 4
			if strings.HasSuffix(c.name, "-limited") {
				old := fullRangeRate
				fullRangeRate = 0
				t.Cleanup(func() { fullRangeRate = old })
				limit = 13 // Chromium's limited-range decode of saturated primaries
			}
			var res struct {
				Width, Height int
				Codec         string
				Px            [][3]int
			}
			tenBit := strings.HasSuffix(c.name, "-10bit")
			runViewerCheck(t, Options{FPS: 15, Encoder: c.enc, TenBit: tenBit}, "colors", &res, "POINTS="+string(pts))
			if res.Width != w || len(res.Px) != len(colors) {
				t.Fatalf("result %+v", res)
			}
			if tenBit != (codecBitDepth(res.Codec) == 10) {
				t.Fatalf("codec %s for 10-bit %v", res.Codec, tenBit)
			}
			worst := 0
			var report []string
			for i, c := range colors {
				want := [3]int{int(c >> 16), int(c >> 8 & 0xff), int(c & 0xff)}
				got := res.Px[i]
				d := 0
				for k := range 3 {
					d = max(d, abs(got[k]-want[k]))
				}
				worst = max(worst, d)
				report = append(report, fmt.Sprintf("%v->%v", want, got))
			}
			t.Logf("%s (%s): worst error %d levels: %s", c.enc, res.Codec, worst, strings.Join(report, " "))
			if worst > limit {
				t.Errorf("colours in the browser are off by up to %d levels", worst)
			}
		})
	}
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

type sentMsg struct {
	Type   string `json:"type"`
	Button int    `json:"button"`
	Down   bool   `json:"down"`
	Code   string `json:"code"`
}

func buttonsText(ms []sentMsg) string {
	var out []string
	for _, m := range ms {
		switch m.Type {
		case "button":
			out = append(out, fmt.Sprintf("%d %s", m.Button, map[bool]string{true: "down", false: "up"}[m.Down]))
		case "key":
			out = append(out, fmt.Sprintf("%s %s", m.Code, map[bool]string{true: "down", false: "up"}[m.Down]))
		default:
			out = append(out, m.Type)
		}
	}
	return strings.Join(out, ", ")
}

// Overlapping mouse buttons each reach the host (Pointer Events report the
// second button of a chord as a pointermove; the page used to send only
// "move" for it, losing the right press and leaving the left button stuck
// down), and a cancelled pointer lets go of its button.
func TestViewerChordXvfb(t *testing.T) {
	x := startXvfb(t, 640, 480)
	var res struct{ Chord, Cancel []sentMsg }
	runViewerCheck(t, Options{FPS: 15}, "chord", &res)
	if got, want := buttonsText(res.Chord), "0 down, 2 down, 0 up, 2 up"; got != want {
		t.Errorf("chord sent %q, want %q", got, want)
	}
	if got, want := buttonsText(res.Cancel), "0 down, 0 up"; got != want {
		t.Errorf("cancelled pointer sent %q, want %q", got, want)
	}
	root := xproto.Setup(x).DefaultScreen(x).Root
	p, err := xproto.QueryPointer(x, root).Reply()
	if err != nil {
		t.Fatal(err)
	}
	if p.Mask&(xproto.KeyButMaskButton1|xproto.KeyButMaskButton2|xproto.KeyButMaskButton3) != 0 {
		t.Errorf("a button is still held on the host: mask %#x", p.Mask)
	}
}

// Held keys repeat on every host: the page forwards the browser's
// repeated keydowns (except for modifiers), which Windows and macOS hosts
// need because their injected keys never repeat by themselves.
func TestViewerKeyRepeatXvfb(t *testing.T) {
	startXvfb(t, 640, 480)
	var res []sentMsg
	runViewerCheck(t, Options{FPS: 15}, "repeat", &res)
	if got, want := buttonsText(res), "ArrowLeft down, ArrowLeft down, ArrowLeft down, ArrowLeft up, ShiftLeft down, ShiftLeft up"; got != want {
		t.Errorf("sent %q, want %q", got, want)
	}
}

// A decoder that fails on every frame after accepting its configuration
// (hardware decoders do) is moved to software, then the host is asked for
// a smaller size, and with none left the page says so; it used to retry
// forever with a black picture. Key frame requests made less than a second
// apart are both sent.
func TestViewerDecodeFailureXvfb(t *testing.T) {
	x := startXvfb(t, 640, 480)
	animate(t, x, 640, 480)
	type result struct {
		Stats struct {
			Decoded, Errors int
		}
		Toast, Msg string
		Sent       []struct {
			Type      string `json:"type"`
			MaxHeight int    `json:"max_height"`
		}
	}
	t.Run("hardware", func(t *testing.T) {
		var res result
		runViewerCheck(t, Options{FPS: 15}, "decodefail", &res, "FAIL=hw")
		t.Logf("%+v", res)
		if res.Stats.Decoded < 10 || !strings.Contains(res.Toast, "software") {
			t.Errorf("not recovered in software: %+v", res)
		}
	})
	t.Run("all", func(t *testing.T) {
		var res result
		runViewerCheck(t, Options{FPS: 15}, "decodefail", &res, "FAIL=all", "WAIT=10000")
		t.Logf("%+v", res)
		keys := 0
		for _, m := range res.Sent {
			if m.Type == "keyframe" {
				keys++
			}
		}
		if res.Msg == "" || !strings.Contains(res.Msg, "cannot decode") {
			t.Errorf("the page does not say it cannot decode: %+v", res)
		}
		if keys < 2 {
			t.Errorf("%d key frame requests sent", keys)
		}
	})
}

// decoderConfig is one VideoDecoder configuration the page made.
type decoderConfig struct {
	Codec   string
	HW      string
	Desc    []int
	DescLen int
	Refused bool
}

// codecMsg is a caps or decode_error message the page sent.
type codecMsg struct {
	Type     string   `json:"type"`
	Decode   []string `json:"decode"`
	Decode10 []string `json:"decode10"`
	TenBit   bool     `json:"ten_bit"`
	Codec    string   `json:"codec"`
}

// A browser that cannot decode the codec the host picked after all (here
// a decoder that refuses H.264, as one that only claimed it would) asks
// the host for another one instead of showing a black picture: the host
// leaves H.264 out and the page decodes the next codec, AV1. The page also
// told the host it decodes HEVC (WebCodecs faked to say so: headless
// Chromium has no HEVC decoder).
func TestViewerCodecFallbackXvfb(t *testing.T) {
	x := startXvfb(t, 320, 240)
	animate(t, x, 320, 240)
	ffmpeg, _ := ffmpegPath()
	if !hasEncoder(t, ffmpeg, "libx264") || !hasEncoder(t, ffmpeg, "libsvtav1") {
		t.Skip("needs libx264 and libsvtav1")
	}
	var res struct {
		Stats struct {
			Decoded int
			Hello   Hello
		}
		HUD, Toast string
		Configs    []decoderConfig
		Sent       []codecMsg
	}
	runViewerCheck(t, Options{FPS: 15}, "fallback", &res, "FAILCODEC=avc1", "FAKEHEVC=1")
	t.Logf("hello %s (%s), configs %+v, sent %+v, toast %q", res.Stats.Hello.Codec, res.Stats.Hello.Encoder, res.Configs, res.Sent, res.Toast)
	if len(res.Sent) < 2 || res.Sent[0].Type != "caps" || strings.Join(res.Sent[0].Decode, ",") != "av1,hevc,h264" || strings.Join(res.Sent[0].Decode10, ",") != "av1,hevc" {
		t.Fatalf("caps %+v", res.Sent)
	}
	if res.Sent[1].Type != "decode_error" || !strings.HasPrefix(res.Sent[1].Codec, "avc1.") {
		t.Fatalf("no decode_error for H.264: %+v", res.Sent)
	}
	if !strings.HasPrefix(res.Stats.Hello.Codec, "av01.") || res.Stats.Decoded <= 10 {
		t.Fatalf("after the fallback: %s, %d frames decoded", res.Stats.Hello.Codec, res.Stats.Decoded)
	}
	if !strings.Contains(res.HUD, "AV1 (av01.") || !strings.Contains(res.Stats.Hello.Warning, "could not decode H.264") {
		t.Errorf("stats %q, warning %q", res.HUD, res.Stats.Hello.Warning)
	}
	if !strings.Contains(res.Toast, "switches to another codec") {
		t.Errorf("toast %q", res.Toast)
	}
}

// An HEVC stream reaches the browser's decoder as WebCodecs needs it: the
// hvc1 codec string and the hvcC record as description. Headless Chromium
// cannot decode HEVC, so the decoder fails; with the codec forced there is
// nothing to fall back to, and the page says it cannot decode HEVC.
func TestViewerHEVCXvfb(t *testing.T) {
	requireX265(t)
	x := startXvfb(t, 320, 240)
	animate(t, x, 320, 240)
	var res struct {
		Stats struct {
			Hello Hello
		}
		Configs []decoderConfig
		Msg     string
		Sent    []codecMsg
	}
	runViewerCheck(t, Options{FPS: 15, Codec: codecHEVC}, "hevc", &res, "FAKEHEVC=1")
	t.Logf("hello %s, configs %+v, sent %+v, msg %q", res.Stats.Hello.Codec, res.Configs, res.Sent, res.Msg)
	var hevc *decoderConfig
	for i, c := range res.Configs {
		if strings.HasPrefix(c.Codec, "hvc1.") {
			hevc = &res.Configs[i]
			break
		}
	}
	h := res.Stats.Hello
	if hevc == nil || hevc.Codec != h.Codec || hevc.DescLen != len(h.CodecConfig) || len(hevc.Desc) == 0 || hevc.Desc[0] != 1 {
		t.Fatalf("HEVC configuration %+v for hello %s with a %d-byte hvcC", hevc, h.Codec, len(h.CodecConfig))
	}
	if _, err := parseHVCC(h.CodecConfig); err != nil {
		t.Fatalf("hvcC: %v", err)
	}
	sentErr := false
	for _, m := range res.Sent {
		sentErr = sentErr || m.Type == "decode_error" && m.Codec == h.Codec
	}
	if !sentErr || !strings.Contains(res.Msg, "cannot decode the stream (HEVC (hvc1.") {
		t.Errorf("decode_error sent %v, message %q", sentErr, res.Msg)
	}
}

// 10-bit video in the browser: AV1 at 10 bits (Chromium decodes it in
// software), named in Stats, with the quality menu's option on; switched
// off there, the host goes back to 8 bits and the choice is remembered.
func TestViewerTenBitXvfb(t *testing.T) {
	x := startXvfb(t, 320, 240)
	animate(t, x, 320, 240)
	ffmpeg, _ := ffmpegPath()
	if !hasEncoder(t, ffmpeg, "libsvtav1") {
		t.Skip("needs libsvtav1")
	}
	type state struct {
		Hello    Hello
		HUD      string
		Option   string
		Disabled bool
		Stored   string
		Sent     []json.RawMessage
	}
	var res struct{ On, Off state }
	runViewerCheck(t, Options{FPS: 15, Encoder: "libsvtav1"}, "tenbit", &res, "TENBIT=1")
	t.Logf("on: %s %q %q; off: %s %q stored %q", res.On.Hello.Codec, res.On.HUD, res.On.Option, res.Off.Hello.Codec, res.Off.Option, res.Off.Stored)
	if res.On.Hello.BitDepth != 10 || !strings.HasSuffix(res.On.Hello.Codec, ".10") || !strings.Contains(res.On.HUD, "AV1 10-bit (av01.") ||
		res.On.Option != "10-bit colour: on" || res.On.Disabled {
		t.Errorf("10-bit on: %+v", res.On)
	}
	if res.Off.Hello.BitDepth != 0 || !strings.HasSuffix(res.Off.Hello.Codec, ".08") || res.Off.Option != "10-bit colour: off" || res.Off.Stored != "0" {
		t.Errorf("10-bit off: %+v", res.Off)
	}
	var caps codecMsg
	if len(res.Off.Sent) == 0 || json.Unmarshal(res.Off.Sent[0], &caps) != nil || !caps.TenBit || !slices.Contains(caps.Decode10, "av1") {
		t.Errorf("caps %s", res.Off.Sent)
	}
	if last := string(res.Off.Sent[len(res.Off.Sent)-1]); !strings.Contains(last, `"ten_bit":false`) {
		t.Errorf("last message %s", last)
	}
}

// The viewer page's layout at 1280x820, 900x640, 800x600 and a phone's
// 390x760: the picture fills the window and stays in it, every control
// stays in it, and the stats, the "screen unavailable" banner and the Type
// box sit under the toolbar however many rows it wraps to (they used to
// sit at fixed places, under its second row).
func TestViewerLayoutXvfb(t *testing.T) {
	startXvfb(t, 640, 480)
	type box struct{ L, T, R, B float64 }
	var res []struct {
		W, H                               float64
		Picture, Bar, Hud, Paused, Typebox box
		Bars                               []box
		Scroll                             float64
	}
	runViewerCheck(t, Options{FPS: 15}, "layout", &res)
	if len(res) != 4 {
		t.Fatalf("%d sizes checked", len(res))
	}
	inside := func(b box, w, h float64) bool { return b.L >= -1 && b.T >= -1 && b.R <= w+1 && b.B <= h+1 }
	for _, r := range res {
		where := fmt.Sprintf("%vx%v", r.W, r.H)
		p := r.Picture
		if !inside(p, r.W, r.H) || (math.Abs(p.R-p.L-r.W) > 1.5 && math.Abs(p.B-p.T-r.H) > 1.5) {
			t.Errorf("%s: the picture %+v does not fit the window", where, p)
		}
		for _, b := range r.Bars {
			if !inside(b, r.W, r.H) {
				t.Errorf("%s: a control %+v leaves the window", where, b)
			}
		}
		for name, b := range map[string]box{"stats": r.Hud, "banner": r.Paused, "Type box": r.Typebox} {
			if b.T < r.Bar.B || !inside(b, r.W, r.H) {
				t.Errorf("%s: the %s %+v is not under the toolbar %+v, inside the window", where, name, b, r.Bar)
			}
		}
		if r.Scroll > 0 {
			t.Errorf("%s: the page scrolls sideways by %v", where, r.Scroll)
		}
	}
}
