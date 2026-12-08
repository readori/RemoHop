package web

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/svc/desktop"
)

// Talking to the host on the desktop WebSocket (docs/design/talk.md; see
// the protocol in desktop.go): the page asks with
// talk{on, sample_rate, channels}; the gateway opens the host's talk
// service (desktop.OpenTalk, which the host allows only to a session that
// may control it) and answers
//
//	{"type":"talk","on":true,"talk":desktop.TalkHello}, or
//	{"type":"talk","on":false,"error":"...","code":"..."}
//
// then the page sends each Opus packet as a binary message: 'T' and the
// packet. talk{on:false} ends the talk; {"type":"talk_end","error","code"}
// says the host ended it. code is a desktop.Talk* code (no_control, off,
// unsupported, busy, failed); a session the page made view-only is
// refused with no_control by the gateway itself.

const frameTalkTag = 'T'

// deskTalkMsg answers a talk request.
type deskTalkMsg struct {
	Type  string             `json:"type"` // "talk" or "talk_end"
	On    bool               `json:"on,omitempty"`
	Talk  *desktop.TalkHello `json:"talk,omitempty"`
	Error string             `json:"error,omitempty"`
	Code  string             `json:"code,omitempty"`
}

type talkRequest struct {
	on   bool
	opts desktop.TalkOptions
}

// deskTalk passes the page's microphone to the host while the page wants
// it. Requests are applied in order by one goroutine (run), the latest
// winning, since opening waits on the host.
type deskTalk struct {
	ctx      context.Context
	conn     *peer.Conn
	c        *wsConn
	viewOnly func() bool

	kick chan talkRequest

	mu  sync.Mutex
	cur *desktop.TalkSession
}

func newDeskTalk(ctx context.Context, conn *peer.Conn, c *wsConn, viewOnly func() bool) *deskTalk {
	t := &deskTalk{ctx: ctx, conn: conn, c: c, viewOnly: viewOnly, kick: make(chan talkRequest, 1)}
	go t.run()
	return t
}

// request asks for the talk on (with the page's sound format) or off.
func (t *deskTalk) request(on bool, opts desktop.TalkOptions) {
	r := talkRequest{on: on, opts: opts}
	for {
		select {
		case t.kick <- r:
			return
		default:
		}
		select {
		case <-t.kick: // replaced by the newer request
		default:
		}
	}
}

// push passes one Opus packet from the page to the host; without a talk
// open it is dropped.
func (t *deskTalk) push(pkt []byte) {
	t.mu.Lock()
	cur := t.cur
	t.mu.Unlock()
	if cur != nil {
		cur.Send(pkt)
	}
}

func (t *deskTalk) run() {
	defer t.set(talkRequest{})
	for {
		select {
		case <-t.ctx.Done():
			return
		case r := <-t.kick:
			t.set(r)
		}
	}
}

func (t *deskTalk) set(r talkRequest) {
	t.mu.Lock()
	old := t.cur
	t.cur = nil
	t.mu.Unlock()
	if old != nil {
		old.Close()
	}
	if !r.on || t.ctx.Err() != nil {
		return
	}
	if t.viewOnly() {
		t.c.sendJSON(deskTalkMsg{Type: "talk", Code: desktop.TalkNoControl, Error: "this session is view-only"})
		return
	}
	ctx, cancel := context.WithTimeout(t.ctx, 20*time.Second)
	defer cancel()
	ts, err := desktop.OpenTalk(ctx, t.conn, r.opts)
	if err != nil {
		if t.ctx.Err() == nil {
			msg, code := talkError(err)
			t.c.sendJSON(deskTalkMsg{Type: "talk", Error: msg, Code: code})
		}
		return
	}
	t.mu.Lock()
	t.cur = ts
	t.mu.Unlock()
	h := ts.Hello()
	t.c.sendJSON(deskTalkMsg{Type: "talk", On: true, Talk: &h})
	go func() {
		<-ts.Done()
		t.mu.Lock()
		current := t.cur == ts
		if current {
			t.cur = nil
		}
		t.mu.Unlock()
		if current && t.ctx.Err() == nil {
			msg, code := talkError(ts.Err())
			t.c.sendJSON(deskTalkMsg{Type: "talk_end", Error: msg, Code: code})
		}
	}()
}

// talkError is what the page is told: the host's words and code where it
// gave them.
func talkError(err error) (msg, code string) {
	if e, ok := errors.AsType[*desktop.TalkError](err); ok {
		return e.Message, e.Code
	}
	m := classify(err).Message
	for _, p := range []string{"desktop: talk: ", "desktop: "} {
		m = strings.TrimPrefix(m, p)
	}
	return m, desktop.TalkFailed
}
