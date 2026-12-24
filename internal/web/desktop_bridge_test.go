package web

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/svc/desktop"
	"github.com/readori/RemoHop/internal/wire"
)

// fakeDesktop plays a desktop host: it records the options each session
// asks for, sends hello (and the pointer, to a client that asked for it
// when hello.Cursor is set), and passes on the input it receives.
type fakeDesktop struct {
	hello desktop.Hello
	input chan desktop.Control
	// ctl gets the config and decode_error controls; decode_error is
	// answered with decodeErr.
	ctl       chan desktop.Control
	decodeErr string

	mu   sync.Mutex
	opts []desktop.Options

	// audioErr, when set, is the host's refusal of audio; audioDone is
	// signalled each time an audio stream ends.
	audioErr  string
	audioDone chan struct{}
}

func newFakeDesktop(t *testing.T, hello desktop.Hello) (*fakeDesktop, *peer.Registry) {
	t.Helper()
	hello.Width, hello.Height, hello.Codec = 64, 64, "av01.0.04M.08"
	f := &fakeDesktop{hello: hello, input: make(chan desktop.Control, 64), ctl: make(chan desktop.Control, 64), audioDone: make(chan struct{}, 4)}
	reg := peer.HostServices.Wrapped(func(_ string, h peer.Handler) peer.Handler { return h })
	reg.Handle(desktop.ServiceName, f.serve)
	reg.Handle(desktop.AudioServiceName, f.serveAudio)
	return f, reg
}

func (f *fakeDesktop) serve(ctx context.Context, c *peer.Conn, s peer.Stream, req json.RawMessage) error {
	var o desktop.Options
	if err := peer.DecodeReq(req, &o); err != nil {
		return err
	}
	f.mu.Lock()
	f.opts = append(f.opts, o)
	f.mu.Unlock()
	body, _ := json.Marshal(f.hello)
	if err := wire.WriteFrame(s, 'H', body); err != nil {
		return err
	}
	if o.Cursor && f.hello.Cursor {
		var b bytes.Buffer
		png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 4, 6)))
		m, _ := json.Marshal(map[string]any{"id": 3, "x": 10, "y": 20, "visible": true,
			"shape": desktop.CursorShape{ID: 3, Width: 4, Height: 6, HotX: 1, HotY: 2, PNG: b.Bytes()}})
		if err := wire.WriteFrame(s, 'C', m); err != nil {
			return err
		}
	}
	for {
		var ctl desktop.Control
		if err := wire.ReadJSON(s, &ctl); err != nil {
			return nil
		}
		switch ctl.Type {
		case desktop.InputMove, desktop.InputMoveBy, desktop.InputButton, desktop.InputKey, desktop.InputWheel, desktop.InputReleaseAll:
			f.input <- ctl
		case "type":
			// Typed text, in its place among the input.
			f.input <- ctl
			b, _ := json.Marshal(desktop.Reply{ID: ctl.ID, Type: ctl.Type})
			if err := wire.WriteFrame(s, 'R', b); err != nil {
				return err
			}
		case "config", "roi":
			f.ctl <- ctl
		case "privacy":
			f.ctl <- ctl
			b, _ := json.Marshal(desktop.Reply{ID: ctl.ID, Type: ctl.Type})
			if err := wire.WriteFrame(s, 'R', b); err != nil {
				return err
			}
		case "annotate":
			f.ctl <- ctl
			if ctl.ID == 0 {
				continue
			}
			// Stroke 7 is one too many.
			r := desktop.Reply{ID: ctl.ID, Type: ctl.Type}
			if ctl.Ann != nil && ctl.Ann.ID == 7 {
				r.Error = "annotate: at most 200 strokes can be drawn at once"
			}
			b, _ := json.Marshal(r)
			if err := wire.WriteFrame(s, 'R', b); err != nil {
				return err
			}
		case "decode_error":
			f.ctl <- ctl
			f.mu.Lock()
			refusal := f.decodeErr
			f.mu.Unlock()
			b, _ := json.Marshal(desktop.Reply{ID: ctl.ID, Type: ctl.Type, Error: refusal})
			if err := wire.WriteFrame(s, 'R', b); err != nil {
				return err
			}
		}
	}
}

// serveAudio plays the host's audio service: a hello and two packets,
// or the refusal in audioErr.
func (f *fakeDesktop) serveAudio(ctx context.Context, c *peer.Conn, s peer.Stream, req json.RawMessage) error {
	defer func() { f.audioDone <- struct{}{} }()
	f.mu.Lock()
	refusal := f.audioErr
	f.mu.Unlock()
	if refusal != "" {
		b, _ := json.Marshal(map[string]string{"error": refusal})
		return wire.WriteFrame(s, 'E', b)
	}
	b, _ := json.Marshal(desktop.AudioHello{Codec: "opus", SampleRate: 48000, Channels: 2, FrameMS: 20, Source: "test source"})
	if err := wire.WriteFrame(s, 'H', b); err != nil {
		return err
	}
	for seq := uint32(1); seq <= 2; seq++ {
		p := make([]byte, 12+3)
		binary.BigEndian.PutUint32(p, seq)
		binary.BigEndian.PutUint64(p[4:], uint64(time.Now().UnixMicro()))
		copy(p[12:], "opu")
		if err := wire.WriteFrame(s, 'A', p); err != nil {
			return err
		}
	}
	io.Copy(io.Discard, s) // until the client goes
	return nil
}

func (f *fakeDesktop) asked() []desktop.Options {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]desktop.Options(nil), f.opts...)
}

// next is the next input the host received; ok false if none came.
func (f *fakeDesktop) next(t *testing.T, wait time.Duration) (desktop.Control, bool) {
	t.Helper()
	select {
	case c := <-f.input:
		return c, true
	case <-time.After(wait):
		return desktop.Control{}, false
	}
}

func (f *fakeDesktop) want(t *testing.T, what string, ok func(desktop.Control) bool) {
	t.Helper()
	c, got := f.next(t, 10*time.Second)
	if !got || !ok(c) {
		t.Fatalf("%s: the host got %+v (%v)", what, c, got)
	}
}

// none checks that no input reached the host.
func (f *fakeDesktop) none(t *testing.T, what string) {
	t.Helper()
	if c, got := f.next(t, 400*time.Millisecond); got {
		t.Fatalf("%s: the host got %+v", what, c)
	}
}

func openDesk(t *testing.T, r *rig, params ...string) *websocket.Conn {
	t.Helper()
	ws := r.dialWS(t, "desktop/ws", r.q(append([]string{"decode", "av1"}, params...)...))
	t.Cleanup(func() { ws.Close() })
	return ws
}

// The page's codecs reach the host: every codec it decodes in Codecs, the
// old list without HEVC in Decode for older hosts, the 10-bit ones and
// whether it asks for 10 bits. A decode_error goes to a host that can
// switch codecs and its answer comes back; an older host is not asked.
// The 10-bit switch goes as a config control.
func TestDesktopBridgeCodecs(t *testing.T) {
	f, reg := newFakeDesktop(t, desktop.Hello{Input: true, CodecFallback: true})
	r := newRigServing(t, peertest.Options{}, reg)
	ws := r.dialWS(t, "desktop/ws", r.q("decode", "av1,hevc,vp9,h264", "decode10", "hevc", "ten_bit", "1"))
	t.Cleanup(func() { ws.Close() })
	readControl(t, ws, "hello")
	o := f.asked()
	if len(o) != 1 || strings.Join(o[0].Codecs, ",") != "av1,hevc,h264" || strings.Join(o[0].Decode, ",") != "av1,h264" ||
		strings.Join(o[0].Codecs10, ",") != "hevc" || !o[0].TenBit {
		t.Fatalf("asked %+v", o)
	}
	sendTerm(t, ws, map[string]any{"type": "decode_error", "codec": "av01.0.04M.08"})
	if m := readControl(t, ws, "decode_error"); m["codec"] != "av01.0.04M.08" || m["error"] != nil {
		t.Fatalf("answer %v", m)
	}
	if c := <-f.ctl; c.Type != "decode_error" || c.Codec != "av01.0.04M.08" {
		t.Fatalf("host got %+v", c)
	}
	sendTerm(t, ws, map[string]any{"type": "config", "ten_bit": false})
	if c := <-f.ctl; c.Type != "config" || c.TenBit == nil || *c.TenBit {
		t.Fatalf("host got %+v", c)
	}
	f.mu.Lock()
	f.decodeErr = "no other codec"
	f.mu.Unlock()
	sendTerm(t, ws, map[string]any{"type": "decode_error", "codec": "av01.0.04M.08"})
	if m := readControl(t, ws, "decode_error"); m["error"] == nil || !strings.Contains(m["error"].(string), "no other codec") {
		t.Fatalf("answer %v", m)
	}

	old, reg2 := newFakeDesktop(t, desktop.Hello{Input: true})
	r2 := newRigServing(t, peertest.Options{}, reg2)
	ws2 := openDesk(t, r2)
	readControl(t, ws2, "hello")
	sendTerm(t, ws2, map[string]any{"type": "decode_error", "codec": "av01.0.04M.08"})
	if m := readControl(t, ws2, "decode_error"); m["error"] == nil || !strings.Contains(m["error"].(string), "cannot switch") {
		t.Fatalf("older host: %v", m)
	}
	select {
	case c := <-old.ctl:
		t.Fatalf("an older host was sent %+v", c)
	case <-time.After(200 * time.Millisecond):
	}
	if o := old.asked(); len(o) != 1 || len(o[0].Codecs) != 1 || strings.Join(o[0].Decode, ",") != "av1" {
		t.Fatalf("asked %+v", o)
	}
}

// The page's bitrate: a connect's bitrate parameter within the host's
// range is asked of the host as a fixed bitrate; none, one out of range or
// one that is not a number leaves the host's automatic bitrate. A bitrate
// chosen during the session (-1 for automatic) reaches the host as is.
func TestDesktopBridgeBitrate(t *testing.T) {
	for _, c := range []struct {
		param string
		want  int64
	}{
		{"", 0},
		{"8000000", 8_000_000},
		{fmt.Sprint(desktop.MinBitrate), desktop.MinBitrate},
		{fmt.Sprint(desktop.MaxBitrate), desktop.MaxBitrate},
		{fmt.Sprint(desktop.MinBitrate - 1), 0},
		{fmt.Sprint(desktop.MaxBitrate + 1), 0},
		{"-1", 0},
		{"8M", 0},
		{"99999999999999999999999", 0},
	} {
		f, reg := newFakeDesktop(t, desktop.Hello{Input: true})
		r := newRigServing(t, peertest.Options{}, reg)
		var params []string
		if c.param != "" {
			params = []string{"bitrate", c.param}
		}
		ws := openDesk(t, r, params...)
		readControl(t, ws, "hello")
		if o := f.asked(); len(o) != 1 || o[0].Bitrate != c.want {
			t.Fatalf("bitrate=%q: asked %+v, want bitrate %d", c.param, o, c.want)
		}
		if c.param != "8000000" {
			ws.Close()
			continue
		}
		for _, b := range []int64{4_000_000, -1} {
			sendTerm(t, ws, map[string]any{"type": "config", "bitrate": b})
			if got := <-f.ctl; got.Type != "config" || got.Bitrate != b {
				t.Fatalf("config bitrate %d: host got %+v", b, got)
			}
		}
		ws.Close()
	}
}

// Privacy mode: the page's switch reaches a host that offers it, and the
// answer comes back with the state; to an older host nothing is sent and
// the page is told why.
func TestDesktopBridgePrivacy(t *testing.T) {
	f, reg := newFakeDesktop(t, desktop.Hello{Input: true, Privacy: true})
	r := newRigServing(t, peertest.Options{}, reg)
	ws := openDesk(t, r)
	if m := readControl(t, ws, "hello"); m["privacy"] != true {
		t.Fatalf("hello %v", m)
	}
	for _, on := range []bool{true, false} {
		sendTerm(t, ws, map[string]any{"type": "privacy", "on": on})
		if m := readControl(t, ws, "privacy"); m["on"] != on || m["error"] != nil {
			t.Fatalf("answer %v", m)
		}
		if c := <-f.ctl; c.Type != "privacy" || c.On != on {
			t.Fatalf("host got %+v", c)
		}
	}

	old, reg2 := newFakeDesktop(t, desktop.Hello{Input: true})
	r2 := newRigServing(t, peertest.Options{}, reg2)
	ws2 := openDesk(t, r2)
	readControl(t, ws2, "hello")
	sendTerm(t, ws2, map[string]any{"type": "privacy", "on": true})
	if m := readControl(t, ws2, "privacy"); m["error"] == nil || !strings.Contains(m["error"].(string), "privacy") {
		t.Fatalf("older host: %v", m)
	}
	select {
	case c := <-old.ctl:
		t.Fatalf("an older host was sent %+v", c)
	case <-time.After(200 * time.Millisecond):
	}
}

// Drawing on the host's screen: the pieces of a stroke reach the host in
// order, only the last waiting for an answer; a refusal comes back to the
// page with the stroke's id, and so does a drawing the gateway's session
// finds wrong or a host that does not offer it, which get nothing.
func TestDesktopBridgeAnnotate(t *testing.T) {
	f, reg := newFakeDesktop(t, desktop.Hello{Input: true, Annotate: true})
	r := newRigServing(t, peertest.Options{}, reg)
	ws := openDesk(t, r)
	if m := readControl(t, ws, "hello"); m["annotate"] != true {
		t.Fatalf("hello %v", m)
	}
	piece := func(id int, final bool, pts ...[2]float64) map[string]any {
		return map[string]any{"type": "annotate", "ann": map[string]any{"op": "stroke", "id": id, "tool": "arrow", "color": "#00ff00", "width": 6, "pts": pts, "final": final}}
	}
	sendTerm(t, ws, piece(1, false, [2]float64{0.1, 0.2}, [2]float64{0.3, 0.4}))
	sendTerm(t, ws, piece(1, false, [2]float64{0.5, 0.6}))
	sendTerm(t, ws, piece(1, true))
	sendTerm(t, ws, map[string]any{"type": "annotate", "ann": map[string]any{"op": "undo"}})
	for i, want := range []string{"stroke 1 [[0.1 0.2] [0.3 0.4]] false", "stroke 1 [[0.5 0.6]] false", "stroke 1 [] true", "undo 0 [] false"} {
		c := <-f.ctl
		if c.Type != "annotate" || c.Ann == nil {
			t.Fatalf("host got %+v", c)
		}
		a := c.Ann
		got := fmt.Sprintf("%s %d %v %v", a.Op, a.ID, a.Pts, a.Final)
		if a.Pts == nil {
			got = fmt.Sprintf("%s %d [] %v", a.Op, a.ID, a.Final)
		}
		if got != want {
			t.Errorf("control %d: %s, want %s", i, got, want)
		}
		if answered := c.ID != 0; answered != (a.Final || a.Op != "stroke") {
			t.Errorf("control %d (%s) answered: %v", i, got, answered)
		}
		if a.Op == "stroke" && (a.Tool != "arrow" || a.Color != "#00ff00" || a.Width != 6) {
			t.Errorf("control %d: %+v", i, a)
		}
	}
	sendTerm(t, ws, piece(7, true, [2]float64{0.5, 0.5}))
	<-f.ctl
	if m := readControl(t, ws, "annotate"); m["id"] != float64(7) || !strings.Contains(fmt.Sprint(m["error"]), "200 strokes") {
		t.Fatalf("refusal %v", m)
	}
	// Wrong in the gateway's session: not sent.
	bad := piece(8, true, [2]float64{0.5, 1.5})
	sendTerm(t, ws, bad)
	if m := readControl(t, ws, "annotate"); m["id"] != float64(8) || m["error"] == nil {
		t.Fatalf("a point off the screen: %v", m)
	}
	select {
	case c := <-f.ctl:
		t.Fatalf("the host was sent %+v", c)
	case <-time.After(200 * time.Millisecond):
	}

	old, reg2 := newFakeDesktop(t, desktop.Hello{Input: true})
	r2 := newRigServing(t, peertest.Options{}, reg2)
	ws2 := openDesk(t, r2)
	readControl(t, ws2, "hello")
	sendTerm(t, ws2, piece(1, true, [2]float64{0.5, 0.5}))
	if m := readControl(t, ws2, "annotate"); m["error"] == nil || !strings.Contains(m["error"].(string), "drawing") {
		t.Fatalf("older host: %v", m)
	}
	select {
	case c := <-old.ctl:
		t.Fatalf("an older host was sent %+v", c)
	case <-time.After(200 * time.Millisecond):
	}
}

// A page that draws the pointer asks for it and gets it (shape and state)
// apart from the video; relative input from a locked mouse reaches a
// host that takes it, and is dropped while the session is view only.
func TestDesktopBridgePointerAndRelative(t *testing.T) {
	f, reg := newFakeDesktop(t, desktop.Hello{Input: true, Relative: true, Cursor: true, ScreenWidth: 640, ScreenHeight: 480})
	r := newRigServing(t, peertest.Options{}, reg)
	ws := openDesk(t, r, "cursor", "1")
	h := readControl(t, ws, "hello")
	if h["cursor"] != true || h["relative"] != true || h["screen_width"] != 640.0 {
		t.Fatalf("hello %v", h)
	}
	if o := f.asked(); len(o) != 1 || !o[0].Cursor {
		t.Fatalf("the host was not asked for the pointer: %+v", o)
	}
	c := readControl(t, ws, "cursor")
	shapes, _ := c["shapes"].([]any)
	st, _ := c["state"].(map[string]any)
	if len(shapes) != 1 || st["id"] != 3.0 || st["x"] != 10.0 || st["y"] != 20.0 || st["visible"] != true {
		t.Fatalf("cursor %v", c)
	}
	if sh := shapes[0].(map[string]any); sh["hot_x"] != 1.0 || sh["hot_y"] != 2.0 || sh["png"] == "" {
		t.Fatalf("shape %v", sh)
	}

	sendTerm(t, ws, map[string]any{"type": "move_by", "dx": 3, "dy": -2})
	f.want(t, "move_by", func(c desktop.Control) bool { return c.Type == "move_by" && c.DX == 3 && c.DY == -2 })
	sendTerm(t, ws, map[string]any{"type": "button", "button": 0, "down": true, "rel": true})
	f.want(t, "rel button", func(c desktop.Control) bool { return c.Type == "button" && c.Rel && c.Down })

	// View only: what is held is let go, relative input goes nowhere.
	sendTerm(t, ws, map[string]any{"type": "view_only", "on": true})
	f.want(t, "view only", func(c desktop.Control) bool { return c.Type == "release_all" })
	sendTerm(t, ws, map[string]any{"type": "move_by", "dx": 5, "dy": 5})
	sendTerm(t, ws, map[string]any{"type": "button", "button": 0, "down": true, "rel": true})
	f.none(t, "relative input while view only")
	sendTerm(t, ws, map[string]any{"type": "view_only", "on": false})
	sendTerm(t, ws, map[string]any{"type": "move_by", "dx": 7, "dy": 0})
	f.want(t, "move_by after view only", func(c desktop.Control) bool { return c.Type == "move_by" && c.DX == 7 })
}

// Text and keys reach the host in the order the page sent them. A phone's
// keyboard sends Backspaces, then the text that replaces what they took
// away, then more keys: text that came after the keys that followed it
// left sentences doubled and overwritten.
func TestDesktopBridgeTextOrder(t *testing.T) {
	f, reg := newFakeDesktop(t, desktop.Hello{Input: true})
	r := newRigServing(t, peertest.Options{}, reg)
	ws := openDesk(t, r)
	readControl(t, ws, "hello")
	for round := 0; round < 5; round++ {
		const n = 30
		for i := 0; i < n; i++ {
			sendTerm(t, ws, map[string]any{"type": "text", "text": fmt.Sprintf("t%d.%d", round, i)})
			sendTerm(t, ws, map[string]any{"type": "key", "code": fmt.Sprintf("K%d.%d", round, i), "down": true})
		}
		for i := 0; i < n; i++ {
			text, code := fmt.Sprintf("t%d.%d", round, i), fmt.Sprintf("K%d.%d", round, i)
			f.want(t, "text "+text, func(c desktop.Control) bool { return c.Type == "type" && c.Text == text })
			f.want(t, "key "+code, func(c desktop.Control) bool { return c.Type == "key" && c.Code == code })
		}
	}
	// View only: nothing is typed.
	sendTerm(t, ws, map[string]any{"type": "view_only", "on": true})
	f.want(t, "view only", func(c desktop.Control) bool { return c.Type == "release_all" })
	sendTerm(t, ws, map[string]any{"type": "text", "text": "x"})
	f.none(t, "text while view only")
}

// A region the page asks for reaches a host that takes regions
// (hello.roi), in screen pixels, and the whole screen (w 0) too; a host
// that does not take them (an older one) is not sent any.
func TestDesktopBridgeROI(t *testing.T) {
	for _, roi := range []bool{true, false} {
		f, reg := newFakeDesktop(t, desktop.Hello{Input: true, ROI: roi, ScreenWidth: 3840, ScreenHeight: 2160})
		r := newRigServing(t, peertest.Options{}, reg)
		ws := openDesk(t, r)
		if h := readControl(t, ws, "hello"); (h["roi"] == true) != roi {
			t.Fatalf("hello %v", h)
		}
		sendTerm(t, ws, map[string]any{"type": "roi", "x": 960, "y": 540, "w": 1920, "h": 1080})
		sendTerm(t, ws, map[string]any{"type": "roi", "x": 0, "y": 0, "w": 0, "h": 0})
		for i, want := range []desktop.Control{{X: 960, Y: 540, W: 1920, H: 1080}, {}} {
			select {
			case c := <-f.ctl:
				if !roi || c.Type != "roi" || c.X != want.X || c.Y != want.Y || c.W != want.W || c.H != want.H {
					t.Errorf("host with roi %v got %+v, want %+v", roi, c, want)
				}
			case <-time.After(time.Second):
				if roi {
					t.Errorf("region %d did not reach the host", i)
				}
			}
		}
	}
}

// An older page does not ask for the pointer: the host is not asked, and
// keeps it in the video.
func TestDesktopBridgeOldPage(t *testing.T) {
	f, reg := newFakeDesktop(t, desktop.Hello{Input: true, Relative: true})
	r := newRigServing(t, peertest.Options{}, reg)
	ws := openDesk(t, r)
	if h := readControl(t, ws, "hello"); h["cursor"] == true {
		t.Fatalf("hello %v", h)
	}
	if o := f.asked(); len(o) != 1 || o[0].Cursor {
		t.Fatalf("the host was asked for the pointer by a page that does not draw it: %+v", o)
	}
}

// Relative input needs what any input needs: a session opened view only,
// a host that takes no input, and a host without relative input get none.
func TestDesktopBridgeRelativeRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hello  desktop.Hello
		params []string
	}{
		{"opened view only", desktop.Hello{Input: true, Relative: true}, []string{"view_only", "1"}},
		{"host input off", desktop.Hello{Input: false, Relative: true}, nil},
		{"host without relative input", desktop.Hello{Input: true}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, reg := newFakeDesktop(t, tc.hello)
			r := newRigServing(t, peertest.Options{}, reg)
			ws := openDesk(t, r, tc.params...)
			readControl(t, ws, "hello")
			sendTerm(t, ws, map[string]any{"type": "move_by", "dx": 3, "dy": 3})
			sendTerm(t, ws, map[string]any{"type": "button", "button": 0, "down": true, "rel": true})
			if tc.hello.Input && len(tc.params) == 0 {
				// Absolute input still goes: only relative is refused.
				sendTerm(t, ws, map[string]any{"type": "move", "x": 0.5, "y": 0.5})
				f.want(t, "absolute move", func(c desktop.Control) bool { return c.Type == "move" })
			}
			f.none(t, "relative input")
		})
	}
}

// The host's sound reaches the page when it asks: the stream's hello, then
// each packet as an 'A' message; asking it off ends the host's stream. A
// host that refuses says why.
func TestDesktopBridgeAudio(t *testing.T) {
	f, reg := newFakeDesktop(t, desktop.Hello{Input: true})
	r := newRigServing(t, peertest.Options{}, reg)
	ws := openDesk(t, r)
	readControl(t, ws, "hello")
	sendTerm(t, ws, map[string]any{"type": "audio", "on": true})
	m := readControl(t, ws, "audio")
	if a, _ := m["audio"].(map[string]any); m["on"] != true || a["codec"] != "opus" || a["source"] != "test source" {
		t.Fatalf("audio %v", m)
	}
	for n := 0; n < 2; {
		ws.SetReadDeadline(time.Now().Add(10 * time.Second))
		var msg []byte
		if err := websocket.Message.Receive(ws, &msg); err != nil {
			t.Fatalf("waiting for audio packets: %v", err)
		}
		if len(msg) == 0 || msg[0] != 'A' {
			continue
		}
		n++
		if len(msg) != 21+3 || binary.BigEndian.Uint32(msg[1:]) != uint32(n) || string(msg[21:]) != "opu" ||
			binary.BigEndian.Uint64(msg[5:]) == 0 || binary.BigEndian.Uint64(msg[13:]) == 0 {
			t.Fatalf("audio packet %d: %x", n, msg)
		}
	}
	sendTerm(t, ws, map[string]any{"type": "audio", "on": false})
	select {
	case <-f.audioDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the host's audio stream did not end when the page asked it off")
	}

	const off = "audio forwarding is switched off on this host"
	f.mu.Lock()
	f.audioErr = off
	f.mu.Unlock()
	sendTerm(t, ws, map[string]any{"type": "audio", "on": true})
	if m := readControl(t, ws, "audio"); m["on"] == true || m["error"] != off {
		t.Fatalf("refused audio: %v", m)
	}
}

// slowDesktop plays a host that does not start its screen: it says why
// (stats before any hello, as a phone does until its owner allows screen
// recording) and waits. ended is signalled when a session's stream ends.
func slowDesktop(why desktop.HostStats) (*peer.Registry, chan struct{}) {
	ended := make(chan struct{}, 8)
	reg := peer.HostServices.Wrapped(func(_ string, h peer.Handler) peer.Handler { return h })
	reg.Handle(desktop.ServiceName, func(ctx context.Context, c *peer.Conn, s peer.Stream, req json.RawMessage) error {
		defer func() { ended <- struct{}{} }()
		if why.Paused != "" {
			b, _ := json.Marshal(why)
			if err := wire.WriteFrame(s, 'S', b); err != nil {
				return err
			}
		}
		io.Copy(io.Discard, s) // until the client goes
		return nil
	})
	return reg, ended
}

// A host that does not start its screen: the page is told what the gateway
// waits for (the session being opened, then the host's own words, and that
// someone at the host must allow it), and once the gateway's limit is up
// it gets an "end" with code "timeout", and the host's stream is closed.
func TestDesktopBridgeOpenTimeout(t *testing.T) {
	const why = "the phone's owner has not started screen sharing yet"
	reg, ended := slowDesktop(desktop.HostStats{Paused: why, WaitingOwner: true})
	r := newRigConfig(t, peertest.Options{}, reg, func(c *Config) { c.desktopOpen = 1500 * time.Millisecond })
	start := time.Now()
	ws := openDesk(t, r)
	if m := readControl(t, ws, "waiting"); m["reason"] != "screen" {
		t.Fatalf("first waiting %v", m)
	}
	if m := readControl(t, ws, "waiting"); m["reason"] != "approval" || m["detail"] != why {
		t.Fatalf("second waiting %v", m)
	}
	m := readControl(t, ws, "end")
	if m["code"] != "timeout" || !strings.Contains(m["error"].(string), "did not start") || time.Since(start) < time.Second {
		t.Fatalf("end %v after %v", m, time.Since(start))
	}
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the host's stream stayed open after the timeout")
	}
}

// A page that goes away while the host has not started its screen ends the
// wait at once, closing the host's stream (the gateway waited on before).
func TestDesktopBridgePageLeavesWhileWaiting(t *testing.T) {
	reg, ended := slowDesktop(desktop.HostStats{Paused: "Windows is showing a secure screen"})
	r := newRigServing(t, peertest.Options{}, reg)
	ws := openDesk(t, r)
	readControl(t, ws, "waiting")
	if m := readControl(t, ws, "waiting"); m["reason"] != "host" || m["detail"] != "Windows is showing a secure screen" {
		t.Fatalf("waiting %v", m)
	}
	ws.Close()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the host's stream stayed open after the page went away")
	}
}

// The host session ending under the desktop says so to the page: code
// host_disconnected when someone at the host ended it, and a page that
// opens the desktop of a session that is gone gets an "end" on the socket
// (code "disconnected") rather than a refused upgrade it cannot read.
func TestDesktopBridgeHostEnded(t *testing.T) {
	reg, _ := slowDesktop(desktop.HostStats{})
	r := newRigServing(t, peertest.Options{}, reg)
	ws := openDesk(t, r)
	readControl(t, ws, "waiting")
	r.d.mu.Lock()
	host := r.d.hosts[len(r.d.hosts)-1]
	r.d.mu.Unlock()
	host.CloseWithReason(hostd.ReasonDisconnectedOnPhone)
	m := readControl(t, ws, "end")
	if m["code"] != "host_disconnected" || !strings.Contains(m["error"].(string), hostd.ReasonDisconnectedOnPhone) {
		t.Fatalf("end %v", m)
	}
	ws2 := openDesk(t, r)
	if m := readControl(t, ws2, "end"); m["code"] != "disconnected" {
		t.Fatalf("a session that is gone: %v", m)
	}
}
