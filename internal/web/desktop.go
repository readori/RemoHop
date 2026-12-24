package web

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/net/websocket"

	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/svc/desktop"
)

// Desktop WebSocket protocol (the page-facing half of internal/svc/desktop's
// own browser viewer, re-implemented here because that package's viewer is
// unexported).
//
//	query: c, t, decode (the codecs the page decodes: av1, hevc, h264),
//	    decode10 (those it decodes at 10 bits), ten_bit=1 (it asks for
//	    10-bit video), view_only, fps, max_height, bitrate (a fixed
//	    bitrate in bits per second; none or out of range: automatic),
//	    display, cursor=1:
//	    the page draws the host's pointer itself (see below), and
//	    transport: auto, realtime or stream (how the video travels; see
//	    internal/svc/desktop/realtime.go), and capture: auto or compatible
//	    (desktop.Options.Capture)
//	server -> page, text JSON:
//	    {"type":"hello", ...desktop.Hello, "view_only":bool}
//	    {"type":"cursor","shapes":[desktop.CursorShape],"state":desktop.CursorState}
//	    {"type":"stats","host":HostStats,"rtt_ms","local_drops","realtime":desktop.RealtimeStats}
//	    {"type":"waiting","reason":"screen"}: the session is being opened (sent
//	        first); then, while the host cannot start its screen yet, "host"
//	        with the host's words in "detail", or "approval" when someone at
//	        the host must still allow it (see desktop.Options.Waiting)
//	    {"type":"end","error":"...","code":"...","refused":bool}: code is the
//	        classified error (connect.go's classify): "timeout" when the host
//	        did not start within desktopOpenTimeout, "conn_lost" when the
//	        connection to the host ended, "host_disconnected" when someone
//	        at the host ended it, and the codes of an acquire that failed
//	        (the session is gone, or reconnecting); older gateways sent none
//	server -> page, binary: 'V' flags(1, bit0 key) seq(4) pts_us(8) capture_us(8)
//	    arrival_us(8) payload (big endian; capture and arrival on the gateway
//	    clock, which the page treats as its own)
//	page -> server, text JSON: ack{seq}, keyframe, roi{x,y,w,h} (the part of
//	    the host's screen the page shows, in its pixels, w 0 for all of it;
//	    only to a host whose hello sets roi: the hellos that follow say
//	    which part the video shows in "region"), config{fps,bitrate,max_height,ten_bit,capture}
//	    (bitrate in bits per second, -1 back to automatic; capture only
//	    to a host whose hello sets capture_mode),
//	    display{display}, view_only{on}, and input: move{x,y}, button{button,down,x,y,rel},
//	    wheel{dx,dy}, key{code,down}, release_all, move_by{dx,dy} (a locked
//	    mouse; host pixels), and text{text}: type any Unicode text on the
//	    host (phones and input methods send this); audio{on}: the host's
//	    sound, answered and sent as desktop_audio.go says; decode_error{codec}:
//	    the page cannot decode the stream, answered with
//	    {"type":"decode_error","codec","error"} (no error: a new hello follows);
//	    transport{transport}: switch the video's transport, answered with
//	    {"type":"transport","transport","error"}; privacy{on}: privacy mode
//	    (docs/design/privacy-mode.md; only to a host whose hello sets
//	    privacy), answered with {"type":"privacy","on","error"}, where on is
//	    the state asked for when there is no error; annotate{ann}: draw on
//	    the host's screen (desktop.Annotation; only to a host whose hello
//	    sets annotate), answered only when it fails, with
//	    {"type":"annotate","op","id","error"}; host_files{on}: tell the
//	    page about files copied on the host while on, answered with
//	    {"type":"host_files","files":[{name,path,size,dir}]} at each change
//	    or {"type":"host_files","error","code"} once (see clipfiles.go);
//	    talk{on,sample_rate,channels}: the page's microphone on the host's
//	    speakers, answered as desktop_talk.go says
//	page -> server, binary: 'T' and one Opus packet of a talk that is on
//	    (desktop_talk.go); nothing else
//
// The pointer. A page that asks with cursor=1 draws it (a CSS cursor that
// moves at the local mouse's rate): a host that can then leaves it out of
// the video, says so with hello.cursor and sends "cursor" messages. An
// older page does not ask and keeps the pointer in the video. Relative
// input (move_by, rel buttons) is input like the rest: dropped while the
// session is view-only, and refused by the session to a host without
// input or without hello.relative.

const frameVideoTag = 'V'

// desktopOpenTimeout bounds the wait for the host's first hello, so that
// a host that never answers does not leave the page connecting for ever:
// the page is told so (code "timeout") and can try again. It is longer than the
// phone apps' and the desktop app's approval timeouts (60 s), and than the
// page's own limit (desktop.js), which says so first.
const desktopOpenTimeout = 80 * time.Second

type deskCtl struct {
	Type      string  `json:"type"`
	Seq       uint32  `json:"seq"`
	FPS       int     `json:"fps"`
	Bitrate   int64   `json:"bitrate"`
	MaxHeight int     `json:"max_height"`
	Display   *int    `json:"display"`
	On        bool    `json:"on"`
	X         float64 `json:"x"`
	Y         float64 `json:"y"`
	Button    int     `json:"button"`
	Down      bool    `json:"down"`
	DX        float64 `json:"dx"`
	DY        float64 `json:"dy"`
	Code      string  `json:"code"`
	Text      string  `json:"text"`
	Rel       bool    `json:"rel"`
	TenBit    *bool   `json:"ten_bit"`
	Codec     string  `json:"codec"`
	Transport string  `json:"transport"`
	Capture   string  `json:"capture"`
	W         float64 `json:"w"`
	H         float64 `json:"h"`
	// Ann is an "annotate" message's drawing.
	Ann *desktop.Annotation `json:"ann"`
	// SampleRate and Channels describe a "talk" message's sound.
	SampleRate int `json:"sample_rate"`
	Channels   int `json:"channels"`
}

type deskHello struct {
	Type string `json:"type"`
	desktop.Hello
	ViewOnly bool `json:"view_only"`
}

// deskCursor is the host's pointer, for a page that draws it.
type deskCursor struct {
	Type   string                `json:"type"` // "cursor"
	Shapes []desktop.CursorShape `json:"shapes,omitempty"`
	State  desktop.CursorState   `json:"state"`
}

func (s *Server) handleDesktopWS(w http.ResponseWriter, r *http.Request) {
	ws := s.ticketAuth(w, r, "ws", true)
	if ws == nil {
		return
	}
	q := r.URL.Query()
	p, release, aerr := ws.acquire(q.Get("c"), s.now)
	if aerr != nil && !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		writeErr(w, aerr)
		return
	}
	if aerr == nil {
		defer release()
	}
	opts := desktop.Options{ManualAck: true, ViewOnly: q.Get("view_only") == "1", Cursor: q.Get("cursor") == "1"}
	opts.FPS, _ = strconv.Atoi(q.Get("fps"))
	opts.MaxHeight, _ = strconv.Atoi(q.Get("max_height"))
	// A fixed bitrate in bits per second (the page's quality menu). None,
	// or one out of the host's range, leaves the host's automatic bitrate,
	// which it adapts to the connection.
	if b, err := strconv.ParseInt(q.Get("bitrate"), 10, 64); err == nil && b >= desktop.MinBitrate && b <= desktop.MaxBitrate {
		opts.Bitrate = b
	}
	opts.Display, _ = strconv.Atoi(q.Get("display"))
	list := func(k string) []string {
		var out []string
		for _, c := range strings.Split(q.Get(k), ",") {
			if c = strings.TrimSpace(c); c != "" {
				out = append(out, c)
			}
		}
		return out
	}
	opts.SetDecodable(list("decode"), list("decode10"))
	opts.TenBit = q.Get("ten_bit") == "1"
	switch t := q.Get("transport"); t {
	case desktop.TransportAuto, desktop.TransportRealtime, desktop.TransportStream:
		opts.Transport = t
	}
	switch c := q.Get("capture"); c {
	case desktop.CaptureAuto, desktop.CaptureCompatible:
		opts.Capture = c
	}
	websocket.Server{
		Handshake: func(*websocket.Config, *http.Request) error { return nil },
		Handler: func(c *websocket.Conn) {
			defer c.Close()
			c.MaxPayloadBytes = 64 << 10 // the page sends small JSON and Opus packets only
			wc := &wsConn{ws: c}
			if aerr != nil {
				// Said on the socket, which the page reads, rather than
				// as an HTTP status, which a browser hides from it: the
				// host ended the session, or it is being re-established.
				wc.sendJSON(map[string]any{"type": "end", "error": aerr.Message, "code": aerr.Code})
				return
			}
			s.bridgeDesktop(p.current(), wc, opts)
		},
	}.ServeHTTP(w, r)
}

func (s *Server) bridgeDesktop(conn *peer.Conn, c *wsConn, opts desktop.Options) {
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	stopParent := context.AfterFunc(conn.Context(), cancel)
	defer stopParent()

	// The page is read from the start: one that goes away while the host
	// is still starting cancels the wait (Open went on waiting for the
	// host before). What it sends before the session is open waits for it.
	// Binary messages are the page's talk packets, which go to the host
	// as they come, once a talk is open (desktop_talk.go).
	in := make(chan string, 64)
	var talk atomic.Pointer[deskTalk]
	go func() {
		defer cancel()
		for {
			m, err := c.recv()
			if err != nil {
				return
			}
			if m.binary {
				if t := talk.Load(); t != nil && len(m.data) > 1 && m.data[0] == frameTalkTag {
					t.push(m.data[1:])
				}
				continue
			}
			select {
			case in <- string(m.data):
			case <-ctx.Done():
				return
			}
		}
	}()

	started := time.Now()
	sess, err := s.openDesktop(ctx, conn, c, opts)
	// What the remote desktop came to goes into the log, and so into the
	// app's diagnostic report: a screen that never came showed only the
	// page's "waiting for the host to share its screen" before, without
	// what the host answered or whether the page left first.
	after := time.Since(started).Round(time.Millisecond)
	if err != nil {
		_, refused := errors.AsType[*peer.RemoteError](err)
		_, answered := errors.AsType[*apiError](err)
		switch {
		case conn.Context().Err() != nil || ctx.Err() == nil && !refused && !answered && connEnding(conn):
			s.log.Info("web: remote desktop did not open: the connection to the host ended", "target", conn.RemoteID(), "after", after)
			c.sendJSON(connEnded(conn))
		case ctx.Err() == nil:
			ae := classify(err)
			s.log.Info("web: remote desktop did not open", "target", conn.RemoteID(), "after", after, "code", ae.Code, "err", ae.Message)
			c.sendJSON(map[string]any{"type": "end", "error": ae.Message, "code": ae.Code, "refused": refused})
		default:
			s.log.Info("web: remote desktop: the page left before the host's screen came", "target", conn.RemoteID(), "after", after)
		}
		return
	}
	h := sess.Hello()
	s.log.Info("web: remote desktop open", "target", conn.RemoteID(), "after", after, "size", fmt.Sprintf("%dx%d", h.Width, h.Height), "encoder", h.Encoder)
	defer sess.Close()
	var viewOnly atomic.Bool
	viewOnly.Store(opts.ViewOnly)
	if c.sendJSON(deskHello{Type: "hello", Hello: sess.Hello(), ViewOnly: opts.ViewOnly}) != nil {
		return
	}

	aud := newDeskAudio(ctx, conn, sess, c)
	tk := newDeskTalk(ctx, conn, c, viewOnly.Load)
	talk.Store(tk)
	hostFiles := &hostFilesWatch{ctx: ctx, conn: conn, send: c.sendJSON}
	// Drawing on the host's screen: the pieces of a stroke must reach
	// the host in order, and its last piece waits for the host's answer,
	// so they all go through one goroutine.
	anns := make(chan desktop.Annotation, 64)
	go func() {
		for {
			var a desktop.Annotation
			select {
			case a = <-anns:
			case <-ctx.Done():
				return
			}
			actx, acancel := context.WithTimeout(ctx, 15*time.Second)
			err := sess.Annotate(actx, a)
			acancel()
			if err != nil {
				c.sendJSON(map[string]any{"type": "annotate", "op": a.Op, "id": a.ID, "error": cli.Sanitize(err.Error())})
			}
		}
	}()

	go func() { // page -> host
		for {
			var msg string
			select {
			case msg = <-in:
			case <-ctx.Done():
				return
			}
			var m deskCtl
			if json.Unmarshal([]byte(msg), &m) != nil {
				continue
			}
			switch m.Type {
			case "ack":
				sess.Ack(m.Seq)
			case "keyframe":
				sess.RequestKeyframe()
			case "roi":
				// The part of the host's screen the page shows, zoomed
				// in (hello.roi); w 0 for the whole screen.
				sess.SetRegion(m.X, m.Y, m.W, m.H)
			case "behind":
				// The page's decoder cannot keep up: besides a key frame,
				// the host lowers the frame rate (it only asked for a key
				// frame before, so a slow decoder kept falling behind).
				sess.ReportBehind()
			case "config":
				var capture string
				switch m.Capture {
				case desktop.CaptureAuto, desktop.CaptureCompatible:
					capture = m.Capture
				}
				sess.Configure(desktop.Config{FPS: m.FPS, Bitrate: m.Bitrate, MaxHeight: m.MaxHeight, TenBit: m.TenBit, Capture: capture})
			case "decode_error":
				// The page cannot decode the stream: the host moves to
				// another codec (or back to 8 bits) if it can.
				codec := m.Codec
				go func() {
					dctx, dcancel := context.WithTimeout(ctx, 15*time.Second)
					defer dcancel()
					msg := map[string]any{"type": "decode_error", "codec": codec}
					if err := sess.DecodeFailed(dctx, codec); err != nil {
						msg["error"] = cli.Sanitize(err.Error())
					}
					c.sendJSON(msg)
				}()
			case "transport":
				tr := m.Transport
				go func() {
					tctx, tcancel := context.WithTimeout(ctx, 15*time.Second)
					defer tcancel()
					msg := map[string]any{"type": "transport", "transport": tr}
					if err := sess.SetTransport(tctx, tr); err != nil {
						msg["error"] = cli.Sanitize(err.Error())
					}
					c.sendJSON(msg)
				}()
			case "privacy":
				on := m.On
				go func() {
					pctx, pcancel := context.WithTimeout(ctx, 15*time.Second)
					defer pcancel()
					msg := map[string]any{"type": "privacy", "on": on}
					if err := sess.Privacy(pctx, on); err != nil {
						msg["error"] = cli.Sanitize(err.Error())
					}
					c.sendJSON(msg)
				}()
			case "annotate":
				if m.Ann == nil || viewOnly.Load() {
					continue
				}
				select {
				case anns <- *m.Ann:
				default:
					c.sendJSON(map[string]any{"type": "annotate", "op": m.Ann.Op, "id": m.Ann.ID, "error": "too many drawing messages at once"})
				}
			case "display":
				if m.Display != nil && *m.Display >= desktop.DisplayAll && *m.Display <= 64 {
					sess.Configure(desktop.Config{Display: m.Display})
				}
			case "audio":
				aud.request(m.On)
			case "talk":
				tk.request(m.On, desktop.TalkOptions{SampleRate: m.SampleRate, Channels: m.Channels})
			case "host_files":
				hostFiles.set(m.On)
			case "view_only":
				viewOnly.Store(m.On)
				if m.On {
					// Talking is input: a view-only session does not.
					tk.request(false, desktop.TalkOptions{})
				}
				// The session refuses input too (and lets go of what is
				// held), whatever reaches SendInput.
				sess.SetViewOnly(m.On)
			case "text":
				// Typed through the host's Unicode path, so accents, CJK input
				// and non-US host layouts work, unlike synthesised key codes.
				if viewOnly.Load() || m.Text == "" {
					continue
				}
				// Sent from this loop, as keys are, so the host gets text
				// and keys in the order the page typed them: a phone sends
				// Backspaces, then the text that replaces what they took
				// away, then more keys. Sent from a goroutine of its own,
				// as before, the text could come after the keys that
				// followed it. Only the wait for the host's answer is left
				// to a goroutine.
				wait, err := sess.StartTypeText(m.Text)
				if err != nil {
					s.log.Debug("web: desktop text input failed", "err", err)
					continue
				}
				go func() {
					tctx, tcancel := context.WithTimeout(ctx, 30*time.Second)
					defer tcancel()
					if err := wait(tctx); err != nil {
						s.log.Debug("web: desktop text input failed", "err", err)
					}
				}()
			case desktop.InputMove, desktop.InputButton, desktop.InputWheel, desktop.InputKey, desktop.InputReleaseAll,
				desktop.InputMoveBy:
				if viewOnly.Load() && m.Type != desktop.InputReleaseAll {
					continue
				}
				if len(m.Code) > 40 {
					continue
				}
				// The session itself refuses input to a host that takes
				// none, and relative input (move_by, rel buttons) to one
				// without hello.relative (desktop.ErrNoRelative).
				sess.SendInput(desktop.InputEvent{Kind: m.Type, X: m.X, Y: m.Y, Button: m.Button, Down: m.Down,
					DX: m.DX, DY: m.DY, Code: m.Code, Rel: m.Rel})
			}
		}
	}()

	for {
		ev, err := sess.Next(ctx)
		if err != nil {
			if conn.Context().Err() != nil || ctx.Err() == nil && connEnding(conn) {
				c.sendJSON(connEnded(conn))
			} else if ctx.Err() == nil {
				reason := "the remote session ended"
				if e := sess.Err(); e != nil {
					reason = cli.Sanitize(e.Error())
				}
				c.sendJSON(map[string]any{"type": "end", "error": reason})
			}
			return
		}
		switch {
		case ev.Hello != nil:
			err = c.sendJSON(deskHello{Type: "hello", Hello: *ev.Hello, ViewOnly: viewOnly.Load()})
		case ev.Cursor != nil:
			err = c.sendJSON(deskCursor{Type: "cursor", Shapes: ev.Cursor.Shapes, State: ev.Cursor.State})
		case ev.Stats != nil:
			err = c.sendJSON(map[string]any{"type": "stats", "host": ev.Stats,
				"rtt_ms": float64(sess.RTT().Microseconds()) / 1000, "local_drops": sess.LocalDrops(), "realtime": sess.Realtime()})
		case ev.Frame != nil:
			err = c.send(videoMessage(sess, ev.Frame))
		}
		if err != nil {
			return
		}
	}
}

// openDesktop opens the desktop session, telling the page what it waits
// for meanwhile, within desktopOpenTimeout.
func (s *Server) openDesktop(ctx context.Context, conn *peer.Conn, c *wsConn, opts desktop.Options) (*desktop.Session, error) {
	c.sendJSON(map[string]any{"type": "waiting", "reason": "screen"})
	// The latest of what the host says before its hello; Waiting must not
	// block the session's reader.
	waits := make(chan desktop.HostStats, 1)
	opts.Waiting = func(st desktop.HostStats) {
		select {
		case <-waits:
		default:
		}
		waits <- st
	}
	limit := desktopOpenTimeout
	if s.cfg.desktopOpen > 0 {
		limit = s.cfg.desktopOpen
	}
	octx, ocancel := context.WithTimeout(ctx, limit)
	defer ocancel()
	type result struct {
		sess *desktop.Session
		err  error
	}
	done := make(chan result, 1)
	go func() {
		sess, err := desktop.Open(octx, conn, opts)
		done <- result{sess, err}
	}()
	var last map[string]any
	for {
		select {
		case st := <-waits:
			m := waitingMessage(st)
			if m != nil && (last == nil || m["reason"] != last["reason"] || m["detail"] != last["detail"]) {
				last = m
				c.sendJSON(m)
			}
		case r := <-done:
			if r.err != nil && ctx.Err() == nil && errors.Is(octx.Err(), context.DeadlineExceeded) {
				r.err = &apiError{Status: http.StatusGatewayTimeout, Code: "timeout",
					Message: fmt.Sprintf("the host did not start the remote desktop within %v", limit)}
			}
			return r.sess, r.err
		}
	}
}

// waitingMessage is what the page is told of a report the host sent
// before its hello: nil when it says nothing about waiting.
func waitingMessage(st desktop.HostStats) map[string]any {
	switch {
	case st.WaitingOwner:
		return map[string]any{"type": "waiting", "reason": "approval", "detail": cli.Sanitize(st.Paused)}
	case st.Paused != "":
		return map[string]any{"type": "waiting", "reason": "host", "detail": cli.Sanitize(st.Paused)}
	}
	return nil
}

// connEndGrace is how long a desktop stream that failed waits for its
// connection to say whether it ended too (connEnding).
const connEndGrace = time.Second

// connEnding reports whether the connection to the host ended, waiting a
// moment for it to say so: when the connection drops, the desktop stream
// on it can fail a little before the connection itself is marked closed,
// and the page must be told the connection was lost (it comes back by
// itself), not that the remote session ended.
func connEnding(conn *peer.Conn) bool {
	t := time.NewTimer(connEndGrace)
	defer t.Stop()
	select {
	case <-conn.Context().Done():
		return true
	case <-t.C:
		return false
	}
}

// connEnded is the page's "end" when the connection to the host ended
// under the desktop session: code host_disconnected when someone at the
// host ended it (the gateway does not reconnect then, keep.go), conn_lost
// otherwise.
func connEnded(conn *peer.Conn) map[string]any {
	if reason, ok := peer.ClosedByPeer(conn); ok && hostd.OwnerEnded(reason) {
		return map[string]any{"type": "end", "error": "the host ended the session: " + cli.Sanitize(reason), "code": "host_disconnected"}
	}
	return map[string]any{"type": "end", "error": "the connection to the host ended", "code": "conn_lost"}
}

const videoHeaderLen = 30

func videoMessage(sess *desktop.Session, f *desktop.Frame) []byte {
	msg := make([]byte, videoHeaderLen+len(f.Data))
	msg[0] = frameVideoTag
	if f.Key {
		msg[1] = 1
	}
	binary.BigEndian.PutUint32(msg[2:], f.Seq)
	binary.BigEndian.PutUint64(msg[6:], uint64(f.PTS.Microseconds()))
	var capture int64
	if !f.Capture.IsZero() {
		capture = sess.HostToLocal(f.Capture).UnixMicro()
	}
	binary.BigEndian.PutUint64(msg[14:], uint64(capture))
	binary.BigEndian.PutUint64(msg[22:], uint64(f.Received.UnixMicro()))
	copy(msg[videoHeaderLen:], f.Data)
	return msg
}
