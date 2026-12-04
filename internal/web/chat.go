package web

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/svc/chat"
)

// Chat with the person at a host (docs/design/session-chat.md). The gateway
// keeps one chat stream per host session, opened the first time the
// console asks, and the last messages in memory; the console long-polls
// for new ones. Nothing here is logged or stored.

const (
	// chatKeep is how many messages the gateway keeps per host session.
	chatKeep = 100
	// chatPoll is how long a poll waits for a message.
	chatPoll = 25 * time.Second
	// chatRetry is how long a refused chat (switched off, not offered) is
	// not asked for again on the same connection.
	chatRetry = 30 * time.Second
)

// chatMsg is a message as the console gets it.
type chatMsg struct {
	N    uint64 `json:"n"`
	From string `json:"from"` // "host" or "me"
	Text string `json:"text"`
	At   int64  `json:"at"` // Unix milliseconds
}

// gwChat is the chat of one host session.
type gwChat struct {
	mu      sync.Mutex
	conn    *peer.Conn   // the connection cl (or the refusal) is for
	cl      *chat.Client // nil: not open
	state   string       // "open", or why not: a code
	refused time.Time    // when the host refused (state is a code)
	max     int
	seq     uint64
	msgs    []chatMsg
	changed chan struct{} // closed and replaced at every change
}

var gwChats sync.Map // *pooled -> *gwChat

// chatOf returns p's chat, made on first use and dropped when p ends.
func chatOf(p *pooled) *gwChat {
	if v, ok := gwChats.Load(p); ok {
		return v.(*gwChat)
	}
	g := &gwChat{changed: make(chan struct{}), max: chat.MaxRunes}
	v, loaded := gwChats.LoadOrStore(p, g)
	if !loaded {
		go func() {
			<-p.stopped
			gwChats.Delete(p)
			g.mu.Lock()
			if g.cl != nil {
				g.cl.Close()
			}
			g.mu.Unlock()
		}()
	}
	return v.(*gwChat)
}

// changedLocked wakes the polls. g.mu is held.
func (g *gwChat) changedLocked() {
	close(g.changed)
	g.changed = make(chan struct{})
}

func (g *gwChat) addLocked(from, text string, at time.Time) chatMsg {
	g.seq++
	m := chatMsg{N: g.seq, From: from, Text: text, At: at.UnixMilli()}
	g.msgs = append(g.msgs, m)
	if len(g.msgs) > chatKeep {
		g.msgs = slices.Delete(g.msgs, 0, len(g.msgs)-chatKeep)
	}
	g.changedLocked()
	return m
}

// ensure opens the chat stream on conn unless it is open, or was refused
// on that connection a moment ago. It returns the client, or the code that
// says why there is none.
func (g *gwChat) ensure(ctx context.Context, conn *peer.Conn) (*chat.Client, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conn == conn && conn != nil {
		if g.cl != nil {
			select {
			case <-g.cl.Done():
			default:
				return g.cl, ""
			}
		} else if g.state != "" && g.state != "open" && time.Since(g.refused) < chatRetry {
			return nil, g.state
		}
	}
	if conn == nil {
		return nil, "not_connected"
	}
	octx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cl, err := chat.Open(octx, conn)
	g.conn, g.cl = conn, nil
	if err != nil {
		code := chatCode(err)
		if code == "" {
			// A passing failure: try again at the next request.
			return nil, "chat_failed"
		}
		g.state, g.refused = code, time.Now()
		g.changedLocked()
		return nil, code
	}
	g.cl, g.state, g.max = cl, "open", cl.Max()
	g.changedLocked()
	go g.pump(cl)
	return cl, ""
}

// pump moves the host's messages into the list until cl ends.
func (g *gwChat) pump(cl *chat.Client) {
	for m := range cl.Messages() {
		g.mu.Lock()
		g.addLocked("host", m.Text, m.At)
		g.mu.Unlock()
	}
	g.mu.Lock()
	if g.cl == cl {
		g.cl = nil
		if errors.Is(cl.Err(), chat.ErrOff) {
			g.state, g.refused = "chat_off", time.Now()
		} else {
			g.state = "closed"
		}
		g.changedLocked()
	}
	g.mu.Unlock()
}

// chatCode is the console's code for a chat that could not be opened, ""
// for a failure that is worth retrying.
func chatCode(err error) string {
	switch {
	case errors.Is(err, chat.ErrOff):
		return "chat_off"
	case errors.Is(err, chat.ErrUnsupported):
		return "no_chat"
	}
	if _, ok := errors.AsType[*peer.RemoteError](err); ok {
		return "chat_refused"
	}
	return ""
}

type chatPage struct {
	State    string    `json:"state"`
	Max      int       `json:"max"`
	Last     uint64    `json:"last"`
	Messages []chatMsg `json:"messages"`
}

// pageLocked is what the console gets: the messages after after. g.mu is
// held.
func (g *gwChat) pageLocked(after uint64) chatPage {
	pg := chatPage{State: g.state, Max: g.max, Last: g.seq, Messages: []chatMsg{}}
	for _, m := range g.msgs {
		if m.N > after {
			pg.Messages = append(pg.Messages, m)
		}
	}
	return pg
}

// handleChatPoll answers GET /api/v1/chat?c=KEY&after=N: the messages after
// N, waiting for one if there are none. after greater than the last number
// (the gateway restarted) counts from the start.
func (s *Server) handleChatPoll(w http.ResponseWriter, r *http.Request, ws *webSession) {
	q := r.URL.Query()
	after, _ := strconv.ParseUint(q.Get("after"), 10, 64)
	p, release, ok := s.conn(w, ws, q.Get("c"))
	if !ok {
		return
	}
	defer release()
	g := chatOf(p)
	g.ensure(r.Context(), p.current())
	timer := time.NewTimer(chatPoll)
	defer timer.Stop()
	for {
		g.mu.Lock()
		if after > g.seq {
			after = 0
		}
		pg := g.pageLocked(after)
		changed := g.changed
		g.mu.Unlock()
		if len(pg.Messages) > 0 || q.Get("wait") == "0" {
			writeJSON(w, http.StatusOK, pg)
			return
		}
		select {
		case <-changed:
			g.mu.Lock()
			st := g.state
			g.mu.Unlock()
			if st != pg.State {
				g.mu.Lock()
				pg = g.pageLocked(after)
				g.mu.Unlock()
				writeJSON(w, http.StatusOK, pg)
				return
			}
		case <-timer.C:
			writeJSON(w, http.StatusOK, pg)
			return
		case <-r.Context().Done():
			return
		}
	}
}

// handleChatSend answers POST /api/v1/chat {c, text}.
func (s *Server) handleChatSend(w http.ResponseWriter, r *http.Request, ws *webSession) {
	var req struct {
		C    string `json:"c"`
		Text string `json:"text"`
	}
	if aerr := readJSON(w, r, &req, chat.MaxMessage); aerr != nil {
		writeErr(w, aerr)
		return
	}
	text, err := chat.Clean(req.Text)
	if err != nil {
		writeErr(w, chatSendError(err))
		return
	}
	p, release, ok := s.conn(w, ws, req.C)
	if !ok {
		return
	}
	defer release()
	g := chatOf(p)
	cl, code := g.ensure(r.Context(), p.current())
	if cl == nil {
		writeErr(w, chatStateError(code))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := cl.Send(ctx, text); err != nil {
		writeErr(w, chatSendError(err))
		return
	}
	g.mu.Lock()
	m := g.addLocked("me", text, time.Now())
	g.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "n": m.N})
}

func chatStateError(code string) *apiError {
	switch code {
	case "chat_off":
		return &apiError{Status: http.StatusForbidden, Code: code, Message: "the host's owner switched chat off"}
	case "no_chat":
		return &apiError{Status: http.StatusConflict, Code: code, Message: "this host does not offer chat"}
	case "not_connected":
		return &apiError{Status: http.StatusConflict, Code: code, Message: "not connected to the host"}
	case "chat_refused":
		return &apiError{Status: http.StatusForbidden, Code: code, Message: "the host refused chat"}
	}
	return &apiError{Status: http.StatusBadGateway, Code: "chat_failed", Message: "chat with the host is not available right now"}
}

func chatSendError(err error) *apiError {
	mk := func(status int, code, msg string) *apiError {
		return &apiError{Status: status, Code: code, Message: msg}
	}
	switch {
	case errors.Is(err, chat.ErrEmpty):
		return mk(http.StatusBadRequest, "chat_empty", "the message is empty")
	case errors.Is(err, chat.ErrTooLong):
		return mk(http.StatusBadRequest, "chat_too_long", "a message can be at most "+strconv.Itoa(chat.MaxRunes)+" characters")
	case errors.Is(err, chat.ErrBadUTF8):
		return mk(http.StatusBadRequest, "chat_bad_utf8", "the message is not valid text")
	case errors.Is(err, chat.ErrTooFast):
		return mk(http.StatusTooManyRequests, "chat_too_fast", "too many messages; wait a moment")
	case errors.Is(err, chat.ErrOff):
		return chatStateError("chat_off")
	case errors.Is(err, chat.ErrClosed):
		return mk(http.StatusConflict, "chat_closed", "the host ended the chat")
	}
	if _, ok := errors.AsType[*chat.RefusedError](err); ok {
		return chatStateError("chat_refused")
	}
	return classify(err)
}
