package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/svc/desktop"
)

// desktopPage is the desktop panel of index.html with desktop.js, a stub
// window.SD and a fake WebSocket that records what the page sends: text
// messages in window.__sent, binary ones (Talk's packets) in window.__bin.
func desktopPage(t *testing.T) string {
	t.Helper()
	index, err := os.ReadFile("assets/index.html")
	if err != nil {
		t.Fatal(err)
	}
	s := string(index)
	i := strings.Index(s, `<div role="tabpanel" id="panel-desktop"`)
	j := strings.Index(s[i+1:], `<div role="tabpanel"`)
	if i < 0 || j < 0 {
		t.Fatal("no desktop panel in index.html")
	}
	panel := strings.Replace(s[i:i+1+j], " hidden>", ">", 1)
	// The panel in the console's workspace with the Desktop tab showing
	// (html.fill): the picture takes the window's height.
	return `<!doctype html><html class="fill"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><link rel="stylesheet" href="/style.css"></head><body><main><section id="workspace">` + panel + `</section></main>
<script>
window.__sent = []; window.__bin = []; window.__wss = [];
// The toolbar's less-used controls are folded behind More at first. These tests click them, so the page starts
// with More open, as it does for a user who opened it once ("?fold=1" leaves it as a first visit finds it:
// testdata/desktop_more.js).
if (!/[?&]fold=1/.test(location.search)) { try { localStorage.setItem('sd.more', '1'); } catch (e) { /* storage off */ } }
window.WebSocket = class { constructor(url) { this.url = url; this.readyState = 1; this.bufferedAmount = 0; window.__wss.push(this); }
  send(d) { if (this !== window.__wss[window.__wss.length - 1]) return; if (typeof d === 'string') window.__sent.push(JSON.parse(d)); else window.__bin.push(Array.from(new Uint8Array(d.buffer || d, d.byteOffset || 0, d.byteLength))); } close() { this.readyState = 3; } };
window.SD = {tabs: {}, t: k => k, ticket: async () => 'tk', errVar: e => String(e),
  wsURL: (p, q) => 'ws://gw/' + p + '?' + new URLSearchParams(q),
  say: (el, k, v) => { if (!el) return; el.textContent = !k ? '' : k === 'raw' ? v.s : k + (v ? ' ' + JSON.stringify(v) : ''); },
  sayAttr: (el, a, k) => { if (el) el.setAttribute(a, k); }};
</script><script src="/i18n.js"></script><script src="/pointer.js"></script><script src="/audio.js"></script><script src="/talk.js"></script><script src="/xfer.js"></script><script src="/desktop.js"></script></body></html>`
}

// The web console's desktop tab in a real browser: view-only and the
// monitor menu do not carry over from one host to the next, overlapping
// mouse buttons and a cancelled pointer each reach the host, held keys
// repeat (modifiers excepted), the host's "screen unavailable" state shows,
// "Actual size" is sharp on a HiDPI screen, the quality menu reaches 1440p
// and 2160p and offers the bitrates, and an ended session keeps its technical detail under Details.
func TestDesktopTabBrowser(t *testing.T) {
	j := runDesktopScript(t, "desktop_js.js")
	type state struct {
		ViewOnly, ViewOnlyDisabled bool
		Monitors                   int
		MonitorsHidden             bool
		URL                        string
	}
	var res struct {
		Fatal                       string
		Errors                      []string
		Quality                     []string
		First, SecondBefore, Second state
		Input                       []struct {
			Type, Code string
			Button     int
			Down       bool
		}
		Paused struct {
			Hidden bool
			Text   string
		}
		Unpaused bool
		Actual   string
		Ended    struct{ Text, Details string }

		AskedCursor    bool
		PointerInside  pagePointer
		PointerOutside struct {
			Hidden                                     bool
			Left, Top, Width, CanvasLeft, CanvasTop, K float64
		}
		HiddenEarly string
		NoCode      []string
		Inserted    struct {
			Sent  []string
			Value string
		}
		HiddenPointer struct {
			CSS, Toast   string
			LockDisabled bool
		}
		Locked struct {
			Locked          bool
			Req             []map[string]any
			Button, Pressed string
		}
		LockedSent []sentMsg
		Unlocked   bool
		IMELock    []bool
		IMESent    int
		Auto       struct {
			Locked  bool
			Stored  string
			Buttons int
		}
		ViewOnly struct {
			LockDisabled, Overlay bool
			CSS                   string
			Sent                  int
		}
		NoRelative struct {
			Disabled bool
			Title    string
		}
		KbdElsewhere         bool
		KbdFocus, KbdRefocus string
		KbdValue, KbdTap     string
		KbdSent              []string
		Strings              struct {
			Missing          []string
			Count            int
			ZhLock, ZhLocked string
		}

		AudioCodec                                    string
		AudioAsked                                    []map[string]any
		AudioOn, AudioMuted, AudioEnded, AudioRefused pageAudio
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	t.Logf("%+v", res)
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("page: %s %q", res.Fatal, res.Errors)
	}
	if strings.Join(res.Quality, ",") != "0,2160,1440,1080,720,480,tenbit,crisp,transport,br:0,br:2000000,br:4000000,br:8000000,br:16000000,br:30000000" {
		t.Errorf("quality menu %v", res.Quality)
	}
	if f := res.First; !f.ViewOnly || !f.ViewOnlyDisabled || f.Monitors != 3 || f.MonitorsHidden {
		t.Errorf("host without input, two monitors: %+v", f)
	}
	if s := res.SecondBefore; s.ViewOnly || s.Monitors != 0 || !s.MonitorsHidden || !strings.Contains(s.URL, "view_only=0") {
		t.Errorf("next host, before its hello: %+v (view-only or the monitor menu carried over)", s)
	}
	if s := res.Second; s.ViewOnly || s.ViewOnlyDisabled || !s.MonitorsHidden {
		t.Errorf("next host with input, one monitor: %+v", s)
	}
	var got []string
	for _, m := range res.Input {
		what := fmt.Sprint(m.Button)
		if m.Type == "key" {
			what = m.Code
		}
		got = append(got, fmt.Sprintf("%s %v", what, m.Down))
	}
	want := "0 true, 2 true, 0 false, 2 false, 0 true, 0 false, Backspace true, Backspace true, Backspace false, ShiftLeft true, ShiftLeft false"
	if strings.Join(got, ", ") != want {
		t.Errorf("input sent\n%s\nwant\n%s", strings.Join(got, ", "), want)
	}
	// Windows' secure screen is said in the page's own words (d.paused.secure).
	if res.Paused.Hidden || res.Paused.Text != "d.paused.secure" || !res.Unpaused {
		t.Errorf("paused banner %+v, hidden again %v", res.Paused, res.Unpaused)
	}
	if res.Actual != "320px" {
		t.Errorf("actual size of a 640-pixel stream at devicePixelRatio 2: %s, want 320px", res.Actual)
	}
	if res.HiddenEarly != "" {
		t.Errorf("the mouse lock was offered for a pointer hidden for a moment: %q", res.HiddenEarly)
	}
	if got, want := strings.Join(res.NoCode, ","), "KeyC+,KeyC-,text :,Enter+,Enter-"; got != want {
		t.Errorf("keys without a code sent %q, want %q", got, want)
	}
	if got := strings.Join(res.Inserted.Sent, ","); got != "text 你好😀" || res.Inserted.Value != "" {
		t.Errorf("text without keys: sent %q, left in the field %q", got, res.Inserted.Value)
	}
	checkPagePointer(t, res.AskedCursor, res.PointerInside, res.HiddenPointer.CSS, res.HiddenPointer.Toast, res.HiddenPointer.LockDisabled)
	if o := res.PointerOutside; o.Hidden || math.Abs(o.Left-(o.CanvasLeft+(640-4)*o.K)) > 1.5 || math.Abs(o.Top-(o.CanvasTop+(480-6)*o.K)) > 1.5 ||
		math.Abs(o.Width-16*o.K) > 1.5 {
		t.Errorf("pointer drawn while the mouse is outside, at host 640,480 with hotspot 4,6: %+v", o)
	}
	if l := res.Locked; !l.Locked || len(l.Req) == 0 || l.Req[0]["unadjustedMovement"] != true || l.Button != "d.punlock" || l.Pressed != "true" {
		t.Errorf("Ctrl+Alt+Shift+M did not lock the mouse asking for raw movement: %+v", l)
	}
	var sent []string
	for _, m := range res.LockedSent {
		sent = append(sent, m.String())
	}
	// The modifiers reach the host (they go down before M does), M does not.
	mods := "key ControlLeft true, key AltLeft true, key ShiftLeft true, key ShiftLeft false, key AltLeft false, key ControlLeft false"
	if got, want := strings.Join(sent, ", "), mods+", move_by 3,-2, button 0 true rel, button 0 false rel, "+mods; got != want || !res.Unlocked {
		t.Errorf("sent while locked (unlocked again: %v)\n%s\nwant\n%s", res.Unlocked, got, want)
	}
	if !res.KbdElsewhere {
		t.Error("the key field shows outside the desktop app on Windows")
	}
	if res.KbdFocus != "d-kbd" || res.KbdRefocus != "d-kbd" || res.KbdValue != "" {
		t.Errorf("desktop app on Windows: focus after a click %q, after focusing the picture %q, field holds %q (want the key field, empty)", res.KbdFocus, res.KbdRefocus, res.KbdValue)
	}
	if got := strings.Join(res.KbdSent, " "); got != "KeyA+ KeyA- Enter+ Enter- ShiftLeft+ ShiftLeft-" {
		t.Errorf("desktop app on Windows: keys sent %q", got)
	}
	if res.KbdTap != "d-canvas" {
		t.Errorf("desktop app on Windows: a tap moved the focus to %q (want the canvas: no on-screen keyboard)", res.KbdTap)
	}
	if got := fmt.Sprint(res.IMELock); got != "[true false true false true false]" || res.IMESent != 0 {
		t.Errorf("Ctrl+Alt+Shift+M with an input method, without a code, and from a toolbar button: locked after each %s (want lock, release, three times), M sent %d times", got, res.IMESent)
	}
	if a := res.Auto; !a.Locked || a.Stored != "1" || a.Buttons != 0 {
		t.Errorf("auto lock: %+v", a)
	}
	if v := res.ViewOnly; !v.LockDisabled || !v.Overlay || v.CSS != "default" || v.Sent != 0 {
		t.Errorf("view only: %+v", v)
	}
	if n := res.NoRelative; !n.Disabled || n.Title != "d.plock.norel" {
		t.Errorf("host without relative input: %+v", n)
	}
	if s := res.Strings; len(s.Missing) > 0 || s.Count < 40 || s.ZhLock != "锁定鼠标" || !strings.Contains(s.ZhLocked, "Esc") {
		t.Errorf("strings: %+v", s)
	}
	checkPageAudio(t, res.AudioCodec, res.AudioAsked, res.AudioOn, res.AudioMuted, res.AudioEnded, res.AudioRefused)
	if strings.Contains(res.Ended.Text, "DISPLAY is not set") || res.Ended.Details != "DISPLAY is not set; X display :0: refused" {
		t.Errorf("ended: %+v", res.Ended)
	}
}

// The console's codecs in a real browser: it tells the gateway it decodes
// HEVC, Main 10 too, where WebCodecs says so (faked here: headless
// Chromium has no HEVC decoder); an HEVC stream it then cannot decode
// makes it ask the host for another codec instead of showing a black
// picture, and an older host, which cannot switch, gets the old message.
// A 10-bit stream shows in Stats, and "10-bit colour" in the quality menu
// asks for it, now and in the next session, keeping the size limit; so
// does "Compatible capture", offered only by a host with a choice.
func TestDesktopTabCodecs(t *testing.T) {
	j := runDesktopScript(t, "desktop_codecs.js")
	var res struct {
		Fatal                  string
		Errors                 []string
		URL, URL2              string
		DecodeError            struct{ Codec string }
		Toast, HUD             string
		OptionBefore, OptionOn struct {
			Text     string
			Disabled bool
			Quality  string
		}
		Configs     []map[string]any
		Stored      string
		OldHost     string
		OldHostSent []map[string]any

		CaptureNone, CaptureOff, CaptureOn, CaptureOldHost string
		CaptureConfigs                                     []map[string]any
		CaptureStored, CaptureQuality                      string
	}
	if err := json.Unmarshal([]byte(j), &res); err != nil {
		t.Fatalf("%v: %s", err, j)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("%s %v", res.Fatal, res.Errors)
	}
	t.Logf("%+v", res)
	q, _ := url.Parse(res.URL)
	if d := q.Query(); d.Get("decode") != "av1,hevc,h264" || d.Get("decode10") != "av1,hevc" || d.Has("ten_bit") {
		t.Errorf("first session %s", res.URL)
	}
	if res.DecodeError.Codec != "hvc1.1.6.L30.90" || !strings.HasPrefix(res.Toast, "d.fallback ") {
		t.Errorf("fallback: %+v, toast %q", res.DecodeError, res.Toast)
	}
	if !strings.Contains(res.HUD, "AV1 d.hud.10bit (av01.0.04M.10)") {
		t.Errorf("stats %q", res.HUD)
	}
	if res.OptionBefore.Text != "d.q.tenbit.off" || res.OptionBefore.Disabled || res.OptionOn.Text != "d.q.tenbit.on" || res.OptionOn.Quality != "720" {
		t.Errorf("option %+v then %+v", res.OptionBefore, res.OptionOn)
	}
	if len(res.Configs) != 2 || res.Configs[1]["ten_bit"] != true || res.Stored != "1" {
		t.Errorf("configs %v, stored %q", res.Configs, res.Stored)
	}
	if res.CaptureNone != "" || res.CaptureOff != "d.q.capture.off" || res.CaptureOn != "d.q.capture.on" || res.CaptureOldHost != "" {
		t.Errorf("compatible capture option: none %q, off %q, on %q, older host %q", res.CaptureNone, res.CaptureOff, res.CaptureOn, res.CaptureOldHost)
	}
	if len(res.CaptureConfigs) != 1 || res.CaptureConfigs[0]["capture"] != "compatible" || res.CaptureStored != "compatible" || res.CaptureQuality != "720" {
		t.Errorf("compatible capture: configs %v, stored %q, quality %q", res.CaptureConfigs, res.CaptureStored, res.CaptureQuality)
	}
	if q, _ := url.Parse(res.URL2); q.Query().Get("ten_bit") != "1" || q.Query().Get("max_height") != "720" || q.Query().Get("capture") != "compatible" {
		t.Errorf("next session %s", res.URL2)
	}
	if !strings.HasPrefix(res.OldHost, "d.cannot") || len(res.OldHostSent) > 0 {
		t.Errorf("older host: %q, sent %v", res.OldHost, res.OldHostSent)
	}
}

// The quality menu's "Bitrate" in a real browser (testdata/desktop_bitrate.js):
// Auto at first, with no bitrate asked; a fixed bitrate goes to the host
// as a config message in bits per second, keeps the size limit, and is
// checked in the menu and named in Stats; Auto goes as -1; the choice is
// asked for at the next connect and after a reload, and a remembered value
// the menu does not offer is ignored.
func TestDesktopTabBitrate(t *testing.T) {
	j := runDesktopScript(t, "desktop_bitrate.js")
	type choice struct {
		Configs []map[string]any
		Quality string
		Stored  string
		Options []string
	}
	var res struct {
		Fatal                 string
		Errors                []string
		URL, URL2, URL3, URL4 string
		OptionsAuto, Options3 []string
		HUDAuto, HUDFixed     string
		Fixed, Auto           choice
		Strings               map[string]string
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("%v: %s", err, j)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("%s %v", res.Fatal, res.Errors)
	}
	t.Logf("%+v", res)
	const auto, chosenAuto = "d.q.br.auto", `d.q.br.chosen {"s":{"k":"d.q.br.auto"}}`
	mbps := func(n int) string { return fmt.Sprintf(`d.q.br.mbps {"n":%d}`, n) }
	chosen := func(n int) string { return fmt.Sprintf(`d.q.br.chosen {"s":{"k":"d.q.br.mbps","v":{"n":%d}}}`, n) }
	menu := func(sel int) string {
		var o []string
		for _, n := range []int{0, 2, 4, 8, 16, 30} {
			switch {
			case n == 0 && sel == 0:
				o = append(o, chosenAuto)
			case n == 0:
				o = append(o, auto)
			case n == sel:
				o = append(o, chosen(n))
			default:
				o = append(o, mbps(n))
			}
		}
		return strings.Join(o, " | ")
	}
	query := func(u string) url.Values { p, _ := url.Parse(u); return p.Query() }
	if q := query(res.URL); q.Has("bitrate") || strings.Join(res.OptionsAuto, " | ") != menu(0) {
		t.Errorf("first session: %s, menu %q", res.URL, res.OptionsAuto)
	}
	if !strings.Contains(res.HUDAuto, "d.hud.br.auto") || !strings.Contains(res.HUDFixed, "d.hud.br.fixed") {
		t.Errorf("stats: auto %q, fixed %q", res.HUDAuto, res.HUDFixed)
	}
	if f := res.Fixed; len(f.Configs) != 1 || f.Configs[0]["bitrate"] != float64(8000000) || len(f.Configs[0]) != 2 ||
		f.Quality != "720" || f.Stored != "8000000" || strings.Join(f.Options, " | ") != menu(8) {
		t.Errorf("8 Mbit/s: %+v", f)
	}
	if a := res.Auto; len(a.Configs) != 1 || a.Configs[0]["bitrate"] != float64(-1) || a.Quality != "720" || a.Stored != "0" ||
		strings.Join(a.Options, " | ") != menu(0) {
		t.Errorf("auto: %+v", a)
	}
	if q := query(res.URL2); q.Get("bitrate") != "16000000" || q.Get("max_height") != "720" {
		t.Errorf("next session %s", res.URL2)
	}
	if q := query(res.URL3); q.Get("bitrate") != "4000000" || strings.Join(res.Options3, " | ") != menu(4) {
		t.Errorf("after a reload: %s, menu %q", res.URL3, res.Options3)
	}
	if q := query(res.URL4); q.Has("bitrate") {
		t.Errorf("a remembered bitrate the menu does not offer was asked for: %s", res.URL4)
	}
	want := map[string]string{"enLabel": "Bitrate", "enAuto": "Auto ✓", "enHUD": "bitrate 8 Mbit/s (fixed)",
		"zhLabel": "码率", "zhAuto": "自动 ✓", "zhMbps": "8 Mbit/s", "zhHUD": "码率 8 Mbit/s（自动）"}
	for k, v := range want {
		if res.Strings[k] != v {
			t.Errorf("string %s: %q, want %q", k, res.Strings[k], v)
		}
	}
}

// runDesktopScript serves the desktop panel (desktopPage) and runs a
// Playwright script of testdata against it, returning its RESULT.
func runDesktopScript(t *testing.T, script string) string {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	if err := exec.Command("node", "-e", "require('playwright')").Run(); err != nil {
		t.Skip("the playwright module is not available to node (NODE_PATH)")
	}
	page := desktopPage(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/desktop.js", "/style.css", "/i18n.js", "/xfer.js", "/chat.js", "/print.js", "/talk.js", "/talk_worklet.js":
			http.ServeFile(w, r, filepath.Join("assets", r.URL.Path[1:]))
		case "/pointer.js", "/audio.js":
			w.Header().Set("Content-Type", "text/javascript")
			if r.URL.Path == "/audio.js" {
				w.Write(desktop.AudioJS)
			} else {
				w.Write(desktop.PointerJS)
			}
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, page)
		}
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", filepath.Join("testdata", script))
	cmd.Env = append(os.Environ(), "PAGE_URL=http://"+ln.Addr().String()+"/")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("browser script: %v\n%s\n%s", err, stdout.String(), stderr.String())
	}
	_, j, ok := strings.Cut(stdout.String(), "RESULT ")
	if !ok {
		t.Fatalf("no result:\n%s\n%s", stdout.String(), stderr.String())
	}
	return j
}

// appSwipe is what remohop-mobile.js sent for a swipe of 200 px up, and
// the page's view after it.
type appSwipe struct {
	First          string // the first message's type
	Buttons        int
	DX, DY         float64
	Zoom, X, Y     float64
	HostPxPerCSSPx float64 `json:"hostPxPerCssPx"`
}

// pagePointer is window.remohopDesktop.cursor().
type pagePointer struct {
	On      bool
	CSS     string
	Decoded int
	Inside  bool
	Overlay *struct{ X, Y float64 }
}

// sentMsg is an input message the page sent.
type sentMsg struct {
	Type, Code string
	Button     int
	Down, Rel  bool
	DX, DY     float64
}

func (m sentMsg) String() string {
	switch m.Type {
	case "key":
		return fmt.Sprintf("key %s %v", m.Code, m.Down)
	case "move_by":
		return fmt.Sprintf("move_by %g,%g", m.DX, m.DY)
	case "button":
		s := fmt.Sprintf("button %d %v", m.Button, m.Down)
		if m.Rel {
			s += " rel"
		}
		return s
	}
	return m.Type
}

// checkPagePointer: the page asked for the pointer, shows the host's shape
// as a sharp CSS cursor over the picture (devicePixelRatio 2), no overlay
// while the mouse is there, none at all while the host hides it, and
// offers the mouse lock then.
func checkPagePointer(t *testing.T, asked bool, in pagePointer, hiddenCSS, toast string, lockDisabled bool) {
	t.Helper()
	if !asked {
		t.Error("the page did not ask to draw the pointer (cursor=1)")
	}
	if !in.On || in.Decoded != 1 || !in.Inside || in.Overlay != nil || !strings.HasPrefix(in.CSS, "image-set(url(\"data:image/png") {
		t.Errorf("pointer over the picture: %+v", in)
	}
	if hiddenCSS != "none" || toast != "d.hidden" || lockDisabled {
		t.Errorf("hidden remote pointer: css %q, toast %q, lock disabled %v", hiddenCSS, toast, lockDisabled)
	}
}

// pageAudio is the Audio and Mute buttons' state.
type pageAudio struct {
	On, Mute, Muted bool
	Pressed, Toast  string
}

// checkPageAudio: Audio asks the gateway for the sound, its answer turns
// the sound on and shows Mute, which mutes; an ended stream and a refusal
// turn it off and say why.
func checkPageAudio(t *testing.T, codec string, asked []map[string]any, on, muted, ended, refused pageAudio) {
	t.Helper()
	if codec != "ok" {
		// Without an Opus decoder the page says so instead of asking.
		if len(asked) != 0 || on.Toast != "d.audio."+codec {
			t.Errorf("audio without a decoder (%s): asked %v, %+v", codec, asked, on)
		}
		return
	}
	if len(asked) != 1 || asked[0]["on"] != true {
		t.Errorf("audio asked: %v", asked)
	}
	if !on.On || on.Pressed != "true" || !on.Mute || on.Muted {
		t.Errorf("audio on: %+v", on)
	}
	if !muted.Muted || !muted.On {
		t.Errorf("muted: %+v", muted)
	}
	if ended.On || ended.Mute || ended.Pressed != "false" || !strings.HasPrefix(ended.Toast, "d.audio.ended") || !strings.Contains(ended.Toast, "stopped capturing") {
		t.Errorf("audio ended: %+v", ended)
	}
	if refused.On || refused.Pressed != "false" || !strings.HasPrefix(refused.Toast, "d.audio.failed") || !strings.Contains(refused.Toast, "switched off") {
		t.Errorf("audio refused: %+v", refused)
	}
}

// The Desktop tab's own zoom in a real browser, on a desktop
// (devicePixelRatio 2) and a phone (3, touch), with a stand-in decoder
// whose frames say in each pixel which stream pixel it is: zoomed in, the
// canvas holds the box's device pixels and shows the stream's pixels at
// their place, sharp; a click or a tap at 2x and 4x reaches the host at
// the stream pixel under it; a pinch (a trackpad's on the desktop) zooms
// the picture, not the page, and sends nothing; Fit shows the whole
// picture again; the page says when the view changes. Regions, with a 4K
// screen sent as a 1080p stream: zoomed in, the page asks for the part it
// shows once the view settles (and at once when the view leaves it), draws
// the region's frame where it covers the view at one screen pixel per
// screen pixel with the whole picture around it, maps clicks to the screen
// pixel shown, shows the region in the HUD, and asks for the whole screen
// after Fit.
func TestDesktopTabZoom(t *testing.T) { testDesktopTabZoom(t) }

// The same in a browser that draws as WebKit does: it ignores the source
// rectangle of a VideoFrame, which showed the iPhone the whole picture
// stretched when zoomed in. The page has to notice and crop a copy
// (desktop.js croppable). Chromium honours the rectangle, so the test
// makes it draw like WebKit.
func TestDesktopTabZoomWebKitCrop(t *testing.T) {
	t.Setenv("WEBKIT_CROP", "1")
	testDesktopTabZoom(t)
}

func testDesktopTabZoom(t *testing.T) {
	const W, H = 1920, 1080
	j := runDesktopScript(t, "desktop_zoom.js")
	type px struct{ X, Y float64 }
	type look struct {
		Box     struct{ L, T, W, H float64 }
		Backing struct{ W, H float64 }
		DPR     float64
		View    struct {
			Zoom float64
			Rect struct{ X, Y, W, H float64 }
		}
		Smooth    bool
		Px        []px
		PageScale float64
		ScrollW   float64
	}
	type zoomed struct {
		Look   look
		Clicks []*px
	}
	type run struct {
		Errors       []string
		Fitted       look
		Zoom2, Zoom4 zoomed
		SmoothOption bool
		AfterFit     struct{ Zoom float64 }
		Pinch        *struct {
			Before, After px
			Zoom          float64
			PageScale     float64
			ScrollW       float64
			Sent          []map[string]any
		}
		Trackpad *struct {
			Zoom float64
			Sent int
		}
		Views   int
		Reshown *struct {
			Px                       px
			Keyframes, ModeKeyframes int
		}
		Pointer struct {
			At      []float64
			Overlay *struct{ X, Y float64 }
			Cell    float64 // one stream pixel, in CSS pixels
		}
		PointerOutside *struct{ X, Y float64 }
	}
	type sp struct{ X, Y float64 }
	type rgn struct{ X, Y, W, H float64 }
	var res struct {
		Fatal string
		Roi   struct {
			Errors                        []string
			WhileZooming, Asked, PanAsked []rgn
			FitAsked                      []rgn
			View                          struct{ Screen rgn }
			PanView                       struct{ Screen rgn }
			Region                        rgn
			ShownRegion                   *rgn
			KeyAsked                      int
			WholeRow, RegionRow           []sp
			PanRowLeft, PanRowRight       []sp
			RegionPx, PanPx               []sp
			RegionClicks, PanClicks       []*sp
			HUD                           string
		}
		Desktop, Phone run
		App            struct {
			App              bool
			Zoom, MobileZoom float64
			Transform        string
			PageScale        float64
			Errors           []string
			// A swipe of 200 px on the fitted picture and on the zoomed
			// one: what the app's script sent, and the view after it.
			FittedSwipe, ZoomedSwipe appSwipe
			ZoomedBefore             struct{ X, Y float64 }
		}
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	if res.Fatal != "" {
		t.Fatal(res.Fatal)
	}
	for name, r := range map[string]run{"desktop": res.Desktop, "phone": res.Phone} {
		if len(r.Errors) > 0 {
			t.Errorf("%s: page errors %q", name, r.Errors)
		}
		for z, zr := range map[int]zoomed{2: r.Zoom2, 4: r.Zoom4} {
			l := zr.Look
			if math.Abs(l.View.Zoom-float64(z)) > 0.01 {
				t.Errorf("%s at %dx: zoom %v", name, z, l.View.Zoom)
			}
			// The backing store: the box's device pixels.
			if math.Abs(l.Backing.W-math.Round(l.Box.W*l.DPR)) > 1 || math.Abs(l.Backing.H-math.Round(l.Box.H*l.DPR)) > 1 {
				t.Errorf("%s at %dx: backing %+v for a box of %+v at devicePixelRatio %v", name, z, l.Backing, l.Box, l.DPR)
			}
			if l.Smooth {
				t.Errorf("%s at %dx: smoothed past one stream pixel per device pixel", name, z)
			}
			// What the canvas shows at a point, and where a click there
			// reaches the host, are the same stream pixel.
			for i, p := range l.Px {
				c := zr.Clicks[i]
				if c == nil || math.Abs(c.X-p.X) > 1.5 || math.Abs(c.Y-p.Y) > 1.5 {
					t.Errorf("%s at %dx: point %d shows stream pixel %+v, a click there reached %+v", name, z, i, p, c)
				}
			}
		}
		if !r.SmoothOption {
			t.Errorf("%s: the quality menu did not switch to smooth pixels", name)
		}
		if r.AfterFit.Zoom != 1 {
			t.Errorf("%s: Fit left the zoom at %v", name, r.AfterFit.Zoom)
		}
		if r.Views < 3 {
			t.Errorf("%s: %d remohop-view events", name, r.Views)
		}
	}
	// Fitted on the desktop the canvas holds the device pixels too (the
	// stream is smaller than the box).
	if l := res.Desktop.Fitted; math.Abs(l.Backing.W-math.Round(l.Box.W*2)) > 1 {
		t.Errorf("desktop fitted: backing %+v for a box of %+v", l.Backing, l.Box)
	}
	// Fitted on the phone the stream has more pixels than the box: the
	// canvas holds the stream's, which the browser scales down.
	if l := res.Phone.Fitted; l.Backing.W < 1900 {
		t.Errorf("phone fitted: backing %+v", l.Backing)
	}
	if p := res.Phone.Pinch; p == nil || p.Zoom < 2 || p.PageScale != 1 || p.ScrollW > 0 || len(p.Sent) > 0 ||
		math.Abs(p.Before.X-p.After.X) > 12 || math.Abs(p.Before.Y-p.After.Y) > 12 {
		t.Errorf("pinch on the phone: %+v", p)
	}
	// The picture shown again after its tab was hidden (black until
	// Refresh in the desktop app), and after a change of mode.
	if r := res.Desktop.Reshown; r == nil || math.Abs(r.Px.X-W/2) > 4 || math.Abs(r.Px.Y-H/2) > 4 || r.Keyframes < 1 || r.ModeKeyframes < 1 {
		t.Errorf("shown again: %+v (want the middle of the picture drawn, key frames asked for)", r)
	}
	// The point asked about lies somewhere in its stream pixel, which at
	// 4x spans more than one CSS pixel: within a pixel of it.
	if p := res.Desktop.Pointer; p.Overlay == nil || math.Abs(p.Overlay.X-p.At[0]) > math.Max(1.5, p.Cell+0.5) || math.Abs(p.Overlay.Y-p.At[1]) > math.Max(1.5, p.Cell+0.5) || res.Desktop.PointerOutside != nil {
		t.Errorf("remote pointer at 4x: drawn at %+v, want %v (a stream pixel is %v CSS pixels); outside the part shown: %+v", p.Overlay, p.At, p.Cell, res.Desktop.PointerOutside)
	}
	if a := res.App; !a.App || a.Zoom < 2 || a.MobileZoom != a.Zoom || a.Transform != "" || a.PageScale != 1 || len(a.Errors) > 0 {
		t.Errorf("pinch in the phone apps (remohop-mobile.js): %+v", a)
	}
	// In the phone apps a swipe scrolls the host, zoomed in or not (zoomed
	// in, nothing did), under the finger, and what scrolls keeps up with
	// the finger: a notch of the wheel for each 100 of the host's pixels
	// that the finger passed, after the 20 px that tell a swipe from a tap.
	for name, sw := range map[string]appSwipe{"fitted": res.App.FittedSwipe, "zoomed": res.App.ZoomedSwipe} {
		want := 180 * sw.HostPxPerCSSPx / 100
		if sw.First != "move" || sw.Buttons != 0 || sw.DX != 0 || math.Abs(sw.DY-want) > 0.3 || want < 0.5 {
			t.Errorf("a swipe on the %s picture in the phone apps: %+v, want the pointer moved, no button and %.2f notches down", name, sw, want)
		}
	}
	if a, sw := res.App, res.App.ZoomedSwipe; sw.Zoom != a.Zoom || sw.X != a.ZoomedBefore.X || sw.Y != a.ZoomedBefore.Y || a.FittedSwipe.DY < 2*sw.DY {
		t.Errorf("a swipe on the zoomed picture moved the view, or scrolled as far as on the fitted one: %+v (zoom %v, view before %+v, fitted %+v)",
			sw, a.Zoom, a.ZoomedBefore, a.FittedSwipe)
	}
	if tp := res.Desktop.Trackpad; tp == nil || tp.Zoom < 1.5 || tp.Sent > 0 {
		t.Errorf("trackpad pinch: %+v", tp)
	}
	// Regions: nothing asked while zooming, one region once the view
	// settled, another at once when the view left it, the whole screen (w
	// 0) after Fit.
	r := res.Roi
	if len(r.Errors) > 0 {
		t.Errorf("regions: page errors %q", r.Errors)
	}
	if len(r.WhileZooming) != 0 || len(r.Asked) != 1 || r.Asked[0].W <= 0 {
		t.Errorf("regions asked while zooming %+v, once settled %+v (want none, then one)", r.WhileZooming, r.Asked)
	}
	if len(r.PanAsked) != 1 || r.PanAsked[0].W <= 0 {
		t.Errorf("regions asked within 60 ms of the view leaving the region: %+v (want one)", r.PanAsked)
	}
	if len(r.FitAsked) != 1 || r.FitAsked[0].W != 0 {
		t.Errorf("regions asked after Fit: %+v (want the whole screen, w 0)", r.FitAsked)
	}
	// Asked for once the view settled: the view grown by a quarter on
	// each side.
	if len(r.Asked) == 1 {
		a, v := r.Asked[0], r.View.Screen
		if math.Abs(a.X-(v.X-v.W/4)) > 2 || math.Abs(a.Y-(v.Y-v.H/4)) > 2 || math.Abs(a.W-v.W*1.5) > 3 || math.Abs(a.H-v.H*1.5) > 3 {
			t.Errorf("region asked %+v for a view of %+v", a, v)
		}
	}
	if r.ShownRegion == nil || *r.ShownRegion != r.Region || r.KeyAsked != 0 {
		t.Errorf("after the hello with region %+v: shown %+v, %d key frames asked for (want none: the region's comes)", r.Region, r.ShownRegion, r.KeyAsked)
	}
	// Steps of one screen pixel between neighbouring device pixels where
	// the region shows, of two where the whole picture does.
	finest := func(row []sp) float64 {
		d := math.Inf(1)
		for i := 1; i < len(row); i++ {
			if s := row[i].X - row[i-1].X; s > 0 {
				d = min(d, s)
			}
		}
		return d
	}
	if finest(r.WholeRow) != 2 || finest(r.RegionRow) != 1 || finest(r.PanRowLeft) != 2 || finest(r.PanRowRight) != 1 {
		t.Errorf("finest steps: whole %v, region %v, panned outside the region %v, inside %v (want 2, 1, 2, 1)",
			finest(r.WholeRow), finest(r.RegionRow), finest(r.PanRowLeft), finest(r.PanRowRight))
	}
	// What the canvas shows at a point and where a click there reaches
	// are the same screen pixel, inside and outside the region.
	for i, p := range append(append([]sp(nil), r.RegionPx...), r.PanPx...) {
		c := append(append([]*sp(nil), r.RegionClicks...), r.PanClicks...)[i]
		if c == nil || math.Abs(c.X-p.X) > 2 || math.Abs(c.Y-p.Y) > 2 {
			t.Errorf("region, point %d: shows screen pixel %+v, a click there reached %+v", i, p, c)
		}
	}
	if !strings.Contains(r.HUD, "d.hud.region") {
		t.Errorf("the HUD does not show the region: %q", r.HUD)
	}
}

// The Desktop tab connecting and switching hosts in a real browser (see
// testdata/desktop_connect.js): shown for another host, hidden first or
// not, it keeps nothing of the last one (no picture, no Stats lines, no
// monitors, no paused banner, no zoom) and shows the new connect on an
// empty stage; connecting says what it waits for, offers Retry, Cancel
// and ⓘ after a while, Retry opens again, and it gives up in the end; a
// drop keeps the same host's picture under the message; after the host
// ended the session the tab says so with Reconnect, which connects to the
// host again, and never shows "connecting".
func TestDesktopTabConnect(t *testing.T) {
	j := runDesktopScript(t, "desktop_connect.js")
	type look struct {
		Red            int
		Msg            string
		Buttons        []string
		Why            bool
		HUD            string
		Monitors       int
		MonitorsHidden bool
		Paused         bool
		Zoom           float64
		Reconnect      bool
	}
	var res struct {
		Fatal  string
		Errors []string

		AOpening, AScreen, A, B, BStreaming, C look
		Approval, HostWait                     look
		Early, Slow, WhyOpen                   look
		Retried                                struct {
			Sockets   int
			Look      look
			OldClosed bool
		}
		GaveUp, Canceled             look
		GaveUpClosed, CanceledClosed bool
		Dropped, Reopened            look
		HostEnded                    look
		Again                        struct {
			Again []string
			Beats int
		}
		EndedHook, EndedLater look
		Strings               struct {
			Missing    []string
			Connecting bool
		}
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("page: %s %q", res.Fatal, res.Errors)
	}
	t.Logf("%+v", res)
	connecting := func(l look, stage string) bool {
		return strings.HasPrefix(l.Msg, "d.st."+stage) && l.Red == 0
	}
	if !connecting(res.AOpening, "opening") || !connecting(res.AScreen, "screen") {
		t.Errorf("connecting to the first host: %+v, then %+v", res.AOpening, res.AScreen)
	}
	if a := res.A; a.Red < 20 || a.Msg != "" || !strings.Contains(a.HUD, "mediacodec") || a.Monitors != 3 || !a.Paused || a.Zoom < 1.9 {
		t.Fatalf("host A streaming: %+v", a)
	}
	for name, l := range map[string]look{"hidden, then shown for B": res.B, "shown for C without hiding": res.C} {
		if !connecting(l, "opening") || l.HUD != "" || l.Monitors != 0 || !l.MonitorsHidden || l.Paused || l.Zoom != 1 {
			t.Errorf("%s: %+v (want an empty stage saying it opens the desktop, no Stats, monitors, paused banner or zoom)", name, l)
		}
	}
	// The host's capture timings, restarts by cause and this end's decode.
	for _, k := range []string{"d.hud.restartCounts", "d.hud.capture", "d.hud.capDropped", "d.hud.local"} {
		if !strings.Contains(res.A.HUD, k) {
			t.Errorf("host A's HUD lacks %s: %q", k, res.A.HUD)
		}
	}
	if b := res.BStreaming; b.Red < 20 || !strings.Contains(b.HUD, "libx264") {
		t.Errorf("host B streaming: %+v", b)
	}
	if !strings.HasPrefix(res.Approval.Msg, "d.st.approval") || !strings.HasPrefix(res.HostWait.Msg, "d.st.host") ||
		!strings.Contains(res.HostWait.Msg, "secure screen") {
		t.Errorf("waiting for the host: %q, %q", res.Approval.Msg, res.HostWait.Msg)
	}
	if len(res.Early.Buttons) != 0 || strings.Join(res.Slow.Buttons, ",") != "d.retry,d.cancel,d.why.btn" || res.Slow.Why || !res.WhyOpen.Why {
		t.Errorf("slow connect: buttons %v at first, %v later, explanation %v, after ⓘ %v", res.Early.Buttons, res.Slow.Buttons, res.Slow.Why, res.WhyOpen.Why)
	}
	if r := res.Retried; r.Sockets != 1 || !r.OldClosed || !connecting(r.Look, "opening") || len(r.Look.Buttons) != 0 {
		t.Errorf("retry: %+v", r)
	}
	if g := res.GaveUp; g.Msg != "d.timeout" || strings.Join(g.Buttons, ",") != "d.reconnect,d.why.btn" || !g.Reconnect || !res.GaveUpClosed {
		t.Errorf("gave up: %+v, socket closed %v", g, res.GaveUpClosed)
	}
	if c := res.Canceled; c.Msg != "d.canceled" || strings.Join(c.Buttons, ",") != "d.reconnect" || !c.Reconnect || !res.CanceledClosed {
		t.Errorf("cancelled: %+v, socket closed %v", c, res.CanceledClosed)
	}
	// Decided: a drop keeps the same host's last picture, dimmed under the
	// message, until the desktop is back.
	if d := res.Dropped; d.Msg != "d.connlost" || d.Red < 20 || !d.Reconnect {
		t.Errorf("dropped: %+v", d)
	}
	if r := res.Reopened; !strings.HasPrefix(r.Msg, "d.st.opening") || r.Red < 20 {
		t.Errorf("reopened after the drop: %+v", r)
	}
	if h := res.HostEnded; !strings.HasPrefix(h.Msg, "d.gone") || !strings.Contains(h.Msg, "disconnected on the phone") || h.Red != 0 || !h.Reconnect || h.HUD != "" {
		t.Errorf("host ended the session: %+v", h)
	}
	if a := res.Again; strings.Join(a.Again, ",") != "E" || a.Beats < 1 {
		t.Errorf("Reconnect after the host ended it: connected again to %v (want E), state asked %d times", a.Again, a.Beats)
	}
	for name, l := range map[string]look{"at once": res.EndedHook, "later": res.EndedLater} {
		if l.Msg != "d.hostended" || !l.Reconnect || l.Red != 0 {
			t.Errorf("the app said the host ended the session, %s: %+v", name, l)
		}
	}
	if len(res.Strings.Missing) > 0 || !res.Strings.Connecting {
		t.Errorf("strings: %+v", res.Strings)
	}
}

// The Desktop tab's toolbar in a real browser (Playwright,
// testdata/desktop_more.js): the controls used less are folded behind More
// at first, so the toolbar is one row; More opens them on a row of their
// own and remembers the choice; one that is switched on stays in reach
// while the rest is folded; and a phone app's page shows them all, without
// More.
func TestDesktopTabMore(t *testing.T) {
	j := runDesktopScript(t, "desktop_more.js")
	type look struct {
		Expanded string
		Shown    []string
		Rows     int
		MoreRow  bool
		Stored   string
	}
	var res struct {
		Fatal                                                       string
		Errors                                                      []string
		First, Open, StatsOn, StatsOff, Reloaded, FoldedReload, App look
		Texts                                                       map[string][]string
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("page: %s %q", res.Fatal, res.Errors)
	}
	t.Logf("%+v", res)
	has := func(l look, id string) bool { return slices.Contains(l.Shown, id) }
	often := []string{"d-viewonly", "d-fit", "d-fs", "d-quality", "d-audio", "d-more"}
	less := []string{"d-key", "d-cad", "d-plock", "d-plauto", "d-fps", "d-stats"}
	for _, id := range often {
		if !has(res.First, id) || !has(res.Open, id) {
			t.Errorf("%s does not show in the toolbar: first %v, open %v", id, res.First.Shown, res.Open.Shown)
		}
	}
	// A first visit: folded, one row.
	if res.First.Expanded != "false" || res.First.Rows != 1 {
		t.Errorf("first visit: expanded %q, %d rows; want folded in one row", res.First.Expanded, res.First.Rows)
	}
	for _, id := range less {
		if has(res.First, id) {
			t.Errorf("first visit: %s shows though More is closed (%v)", id, res.First.Shown)
		}
		if !has(res.Open, id) {
			t.Errorf("More open: %s does not show (%v)", id, res.Open.Shown)
		}
	}
	// Open: on a row of their own, and remembered.
	if res.Open.Expanded != "true" || !res.Open.MoreRow || res.Open.Stored != "1" {
		t.Errorf("More open: expanded %q, own row %v, stored %q", res.Open.Expanded, res.Open.MoreRow, res.Open.Stored)
	}
	// Stats on, then folded: Stats stays, the rest goes; off, it goes too.
	if !has(res.StatsOn, "d-stats") || has(res.StatsOn, "d-key") || has(res.StatsOn, "d-fps") || res.StatsOn.Expanded != "false" {
		t.Errorf("folded with Stats on: %+v; want Stats alone of the folded controls", res.StatsOn)
	}
	if has(res.StatsOff, "d-stats") {
		t.Errorf("folded with Stats off again: it still shows (%v)", res.StatsOff.Shown)
	}
	if res.StatsOff.Stored != "0" {
		t.Errorf("folded: stored %q, want 0", res.StatsOff.Stored)
	}
	// The choice holds over a page load, both ways.
	if res.Reloaded.Expanded != "true" || !has(res.Reloaded, "d-key") {
		t.Errorf("a new page after More was opened: %+v", res.Reloaded)
	}
	if res.FoldedReload.Expanded != "false" || has(res.FoldedReload, "d-key") {
		t.Errorf("a new page after More was closed: %+v", res.FoldedReload)
	}
	// The phone apps: every control in the row, and no More.
	if has(res.App, "d-more") {
		t.Errorf("a phone app's page shows More (%v)", res.App.Shown)
	}
	for _, id := range less {
		if !has(res.App, id) {
			t.Errorf("a phone app's page does not show %s (%v)", id, res.App.Shown)
		}
	}
	// The button's words, in both languages.
	if got := res.Texts["en"]; len(got) != 2 || got[0] != "More" || !strings.Contains(got[1], "Ctrl+Alt+Del") {
		t.Errorf("English: %q", got)
	}
	if got := res.Texts["zh"]; len(got) != 2 || got[0] != "更多" || !strings.Contains(got[1], "Ctrl+Alt+Del") {
		t.Errorf("Chinese: %q", got)
	}
}

// A session the host lets only watch, on a phone-sized page (see
// testdata/desktop_viewonly.js): the picture itself says "View only", with
// Request control (a full-size button inside the stage and the window)
// and the reason behind ⓘ; Request control asks the gateway and reopens
// the desktop, and a hello with input removes the bar. A host that cannot
// be controlled at all says why, with nothing to ask; a session the user
// chose to only watch shows no bar.
func TestDesktopTabViewOnlyBar(t *testing.T) {
	j := runDesktopScript(t, "desktop_viewonly.js")
	type box struct{ X, Y, W, H float64 }
	type look struct {
		Bar        bool
		BarBox     box
		Stage      box
		Ask        bool
		AskBox     box
		AskText    string
		Why        bool
		WhyText    string
		ToolbarAsk bool
		FontPx     float64
		Inner      struct{ W, H float64 }
	}
	var res struct {
		Fatal                                                    string
		Errors                                                   []string
		Before, Limited, LimitedWhy, Controlling, Cannot, Chosen look
		API                                                      []struct {
			Method, Path string
			Body         struct {
				C        string
				Features []string
			}
		}
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("page: %s %q", res.Fatal, res.Errors)
	}
	t.Logf("%+v", res)
	if res.Before.Bar {
		t.Errorf("the bar shows before the host's hello: %+v", res.Before)
	}
	l := res.Limited
	inside := func(in, out box) bool {
		return in.X >= out.X-0.5 && in.Y >= out.Y-0.5 && in.X+in.W <= out.X+out.W+0.5 && in.Y+in.H <= out.Y+out.H+0.5
	}
	if !l.Bar || !l.Ask || !l.ToolbarAsk || l.Why || l.AskText == "" {
		t.Fatalf("admitted view-only: %+v", l)
	}
	if !inside(l.AskBox, l.BarBox) || !inside(l.BarBox, l.Stage) || !inside(l.AskBox, box{0, 0, l.Inner.W, l.Inner.H}) {
		t.Errorf("Request control is not on the picture in the window: button %+v, bar %+v, stage %+v, window %+v", l.AskBox, l.BarBox, l.Stage, l.Inner)
	}
	if l.AskBox.H < 40 || l.FontPx < 14 {
		t.Errorf("Request control too small on a phone: %.0f px high, text %.1f px", l.AskBox.H, l.FontPx)
	}
	if w := res.LimitedWhy; !w.Why || w.WhyText != "d.viewwhy.ask" {
		t.Errorf("ⓘ on a limited session: %+v", w)
	}
	if len(res.API) != 1 || res.API[0].Method != "POST" || res.API[0].Path != "access" || res.API[0].Body.C != "P" ||
		strings.Join(res.API[0].Body.Features, ",") != "input" {
		t.Errorf("Request control asked %+v", res.API)
	}
	if c := res.Controlling; c.Bar || c.ToolbarAsk {
		t.Errorf("with control: %+v", c)
	}
	if c := res.Cannot; !c.Bar || c.Ask || c.ToolbarAsk || !c.Why || !strings.Contains(c.WhyText, "cannot be controlled, only viewed") {
		t.Errorf("a host that cannot be controlled: %+v", c)
	}
	if c := res.Chosen; c.Bar || c.ToolbarAsk {
		t.Errorf("view only by the user's choice: %+v", c)
	}
}

// The Privacy button (docs/design/privacy-mode.md): offered only by a host
// whose hello sets privacy, to a session with input; it sends the switch,
// follows the answer and each hello's privacy_on, stays while privacy mode
// is on even in view only, and says why when the host refuses.
func TestDesktopTabPrivacy(t *testing.T) {
	j := runDesktopScript(t, "desktop_privacy.js")
	type look struct {
		Shown, Pressed, Disabled bool
		Text, Toast              string
		Sent                     []struct {
			Type string
			On   bool
		}
	}
	var res struct {
		Fatal                                                                   string
		Errors                                                                  []string
		Older, Offered, Asking, On, ViewOnlyOn, ViewOnlyOff, FromHello, Refused look
		NoInput, Locked                                                         look
		EndedByStats, RefusedLocked, RefusedSecure                              look
		RefusedZh                                                               []string
		Paused, PausedOther, PausedZh                                           string
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("page: %s %q", res.Fatal, res.Errors)
	}
	if res.Older.Shown {
		t.Errorf("offered by a host that did not say it can: %+v", res.Older)
	}
	if o := res.Offered; !o.Shown || o.Pressed || o.Disabled || o.Text != "d.privacy" {
		t.Errorf("offered: %+v", o)
	}
	if a := res.Asking; len(a.Sent) != 1 || !a.Sent[0].On || !a.Disabled {
		t.Errorf("switching on: %+v", a)
	}
	if o := res.On; !o.Shown || !o.Pressed || o.Disabled || o.Text != "d.privacy.on" || !strings.Contains(o.Toast, "d.privacy.covered") {
		t.Errorf("on: %+v", o)
	}
	if v := res.ViewOnlyOn; !v.Shown || !v.Pressed {
		t.Errorf("view only with privacy on: the switch must stay to take it down: %+v", v)
	}
	if v := res.ViewOnlyOff; v.Shown || v.Pressed || len(v.Sent) != 2 || v.Sent[1].On {
		t.Errorf("switched off in view only: %+v", v)
	}
	if f := res.FromHello; !f.Shown || !f.Pressed {
		t.Errorf("hello with privacy_on: %+v", f)
	}
	if r := res.Refused; r.Pressed || r.Disabled || !strings.Contains(r.Toast, "d.privacy.fail") || !strings.Contains(r.Toast, "cannot hide the cover") {
		t.Errorf("refused: %+v", r)
	}
	if l := res.Locked; !l.Shown || l.Pressed || !strings.Contains(l.Toast, "d.privacy.ended.locked") {
		t.Errorf("after the host locked: %+v", l)
	}
	if e := res.EndedByStats; e.Pressed || !strings.Contains(e.Toast, "d.privacy.ended.secure") {
		t.Errorf("ended in a stats message: %+v", e)
	}
	if r := res.RefusedLocked; r.Pressed || r.Disabled || r.Toast != "d.privacy.refused.locked" {
		t.Errorf("refused while locked: %+v", r)
	}
	if r := res.RefusedSecure; r.Pressed || r.Toast != "d.privacy.refused.secure" {
		t.Errorf("refused on a secure screen: %+v", r)
	}
	if strings.Join(res.RefusedZh, "|") != "被控端已锁屏，解锁后才能开启隐私模式|被控端正在显示安全界面，结束后才能开启隐私模式" {
		t.Errorf("zh refusals: %q", res.RefusedZh)
	}
	if res.Paused != "d.paused.secure" || !strings.Contains(res.PausedOther, "something else") {
		t.Errorf("paused banner: secure %q, other %q", res.Paused, res.PausedOther)
	}
	if res.PausedZh != "被控端正在显示安全界面（锁屏、登录、Ctrl+Alt+Del 或 UAC），结束后画面会恢复。" {
		t.Errorf("zh secure-screen line: %q", res.PausedZh)
	}
	if n := res.NoInput; n.Shown || n.Pressed {
		t.Errorf("without input: %+v", n)
	}
}

// "Restart this computer…" (docs/design/restart-reconnect.md): offered only
// to a session that may control the host; the confirmation warns when the
// host runs as an app under a user account (it comes back only after a
// login); nothing is sent until the user confirms; then the stage shows
// the waiting state, counting up, until the session is back. A refusal is
// in the page's words, in Chinese too.
func TestDesktopTabRestart(t *testing.T) {
	j := runDesktopScript(t, "desktop_restart.js")
	type call struct {
		Method, Path string
		Body         map[string]any
		Params       map[string]any
	}
	type look struct {
		Shown, Disabled bool
		Text, Toast     string
		Msg             string
		Asked           *struct {
			Title, Message, Ok string
			Destructive        bool
		}
		API []call
	}
	var res struct {
		Fatal                                                    string
		Errors                                                   []string
		BeforeHello, Offered, NoInput, ViewOnly                  look
		AppCancelled, Confirmed, Counting, Resumed, Back, Forced look
		NotPermitted                                             look
		Zh                                                       map[string]string
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("page: %s %q", res.Fatal, res.Errors)
	}
	if res.BeforeHello.Shown {
		t.Errorf("offered before the host said what this session may do: %+v", res.BeforeHello)
	}
	if o := res.Offered; !o.Shown || o.Disabled || o.Text != "Restart this computer…" {
		t.Errorf("offered: %+v", o)
	}
	if res.NoInput.Shown || res.ViewOnly.Shown {
		t.Errorf("offered without control: input off %+v, view only %+v", res.NoInput, res.ViewOnly)
	}
	a := res.AppCancelled
	if a.Asked == nil || a.Asked.Message != "d.restart.msg.app" || !a.Asked.Destructive || a.Asked.Ok != "d.restart.ok" {
		t.Errorf("dialog for a host under a user account: %+v", a.Asked)
	}
	if len(a.API) != 1 || a.API[0].Method != "GET" || a.API[0].Path != "restart" || a.API[0].Params["c"] != "P" {
		t.Errorf("cancelled: the page asked %+v, want only the host's query", a.API)
	}
	if a.Msg != "" {
		t.Errorf("cancelled, yet the stage says %q", a.Msg)
	}
	c := res.Confirmed
	if c.Asked == nil || c.Asked.Message != "d.restart.msg" {
		t.Errorf("dialog for an unattended host: %+v", c.Asked)
	}
	if len(c.API) != 2 || c.API[1].Method != "POST" || c.API[1].Path != "restart" || c.API[1].Body["c"] != "P" {
		t.Errorf("confirmed: the page sent %+v", c.API)
	}
	if !strings.HasPrefix(c.Msg, "d.restarting") || !strings.Contains(c.Msg, `"0:00"`) {
		t.Errorf("waiting state right after the restart: %q", c.Msg)
	}
	if !strings.Contains(res.Counting.Msg, `"0:01"`) {
		t.Errorf("the waiting state does not count: %q", res.Counting.Msg)
	}
	if !strings.Contains(res.Resumed.Msg, `"1:05"`) {
		t.Errorf("waiting state 65 s in: %q", res.Resumed.Msg)
	}
	if strings.Contains(res.Back.Msg, "d.restarting") {
		t.Errorf("still counting after the session came back: %q", res.Back.Msg)
	}
	f := res.Forced
	if f.Asked == nil || f.Asked.Message != "d.restart.msg d.restart.msg.force d.restart.msg.newpw" {
		t.Errorf("dialog for a locked host and a password that will change: %+v", f.Asked)
	}
	if len(f.API) != 2 || f.API[1].Body["force"] != true {
		t.Errorf("forced restart: the page sent %+v, want force", f.API)
	}
	if c.API[1].Body["force"] != false {
		t.Errorf("a gentle restart asked for force: %+v", c.API[1].Body)
	}
	n := res.NotPermitted
	if n.Asked != nil || len(n.API) != 1 || !strings.Contains(n.Toast, "d.restart.fail") {
		t.Errorf("a host that may not restart: %+v", n)
	}
	want := map[string]string{
		"item":         "重启这台电脑…",
		"waiting":      "正在重启…等待电脑重新上线（1:05）",
		"notPermitted": "被控端运行所用的账户无权重启这台电脑。",
		"timeout":      "重启后 10 分钟内电脑没有重新上线。",
	}
	for k, v := range want {
		if res.Zh[k] != v {
			t.Errorf("zh %s: %q, want %q", k, res.Zh[k], v)
		}
	}
	for k, want := range map[string]string{"timeoutAttended": "无人值守", "polkit": "polkit", "automation": "自动化", "privilege": "关机", "force": "不保存", "newpw": "新密码", "noRelogin": "新密码"} {
		if !strings.Contains(res.Zh[k], want) {
			t.Errorf("zh %s lacks %q: %q", k, want, res.Zh[k])
		}
	}
	if !strings.Contains(res.Zh["app"], "无人值守") {
		t.Errorf("zh warning lacks unattended access: %q", res.Zh["app"])
	}
}
