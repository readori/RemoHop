package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/wire"
)

const (
	// keepMessages is how many messages a thread keeps.
	keepMessages = 100
	// keepThreads is how many threads the hub keeps; past it, the oldest
	// thread of an ended session goes.
	keepThreads = 16
	// rateBurst and rateEvery are the per-session rate limit: a bucket of
	// rateBurst messages refilled at one per rateEvery.
	rateBurst = 5
	rateEvery = time.Second
	// outQueue is how many messages may wait for a slow viewer before its
	// stream is dropped.
	outQueue = 64
	// keepBytes bounds the text the hub keeps in all; past it, the oldest
	// messages go, whatever thread they are in.
	keepBytes = 1 << 20
)

// From says who wrote a message.
const (
	FromViewer = "viewer"
	FromHost   = "host"
)

// Message is one message of a thread.
type Message struct {
	// N numbers the hub's messages from 1, across threads.
	N    uint64 `json:"n"`
	From string `json:"from"`
	Text string `json:"text"`
	// At is when the hub took it, in Unix milliseconds.
	At int64 `json:"at"`
}

// Thread is the conversation with one viewer session.
type Thread struct {
	// Session is the host's ID of the viewer's session.
	Session int    `json:"session"`
	Name    string `json:"name"`
	// Open: the viewer has a chat stream open, so it can be written to.
	Open bool `json:"open"`
	// Ended: the session is over.
	Ended bool `json:"ended"`
	// Unread counts the viewer's messages the person at the host has not
	// marked read (MarkRead).
	Unread int `json:"unread"`
	// Last and LastAt are the number and time of the newest message kept
	// (0 when there is none).
	Last   uint64 `json:"last"`
	LastAt int64  `json:"last_at"`
	// Messages is left out of Summaries (see Hub.Messages).
	Messages []Message `json:"messages,omitempty"`
}

// Errors of Hub.Send.
var (
	ErrNoThread     = errors.New("chat: no such session")
	ErrNotListening = errors.New("chat: that viewer has no chat open")
)

// Hub holds a host's conversations, in memory only.
type Hub struct {
	now func() time.Time

	mu      sync.Mutex
	seq     uint64
	bytes   int // the text kept, in bytes
	nextID  int
	threads []*thread
	subs    map[chan struct{}]struct{}
	hooks   map[int]func(Thread, Message)
	hookN   int
}

type thread struct {
	Thread
	conn    *peer.Conn
	read    uint64 // the last N marked read
	streams map[*hostStream]struct{}
	tokens  float64
	filled  time.Time
}

type hostStream struct {
	out  chan message
	stop func()
}

// Default is the hub of this process's host, served as the "chat" service.
var Default = NewHub()

func init() { peer.Handle(Service, Default.Handler()) }

// NewHub returns an empty hub.
func NewHub() *Hub {
	return &Hub{now: time.Now, subs: map[chan struct{}]struct{}{}, hooks: map[int]func(Thread, Message){}}
}

// Subscribe returns a channel that receives whenever a thread changed, and
// a function that ends the subscription.
func (h *Hub) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

// OnMessage calls fn for every message a viewer sends, after the hub took
// it, with the thread as it is then (without its messages). fn must be
// quick. stop ends it.
func (h *Hub) OnMessage(fn func(t Thread, m Message)) (stop func()) {
	h.mu.Lock()
	h.hookN++
	n := h.hookN
	h.hooks[n] = fn
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		delete(h.hooks, n)
		h.mu.Unlock()
	}
}

// wakeLocked notifies the subscribers. h.mu is held.
func (h *Hub) wakeLocked() {
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Summaries returns the threads, oldest first, without their messages.
func (h *Hub) Summaries() []Thread {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Thread, 0, len(h.threads))
	for _, t := range h.threads {
		out = append(out, t.snapshot(false))
	}
	return out
}

// Messages returns the messages of session's thread numbered after after.
func (h *Hub) Messages(session int, after uint64) ([]Message, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.findLocked(session)
	if t == nil {
		return nil, ErrNoThread
	}
	out := []Message{}
	for _, m := range t.Messages {
		if m.N > after {
			out = append(out, m)
		}
	}
	return out, nil
}

// Threads returns a copy of the threads, oldest first, with their messages.
func (h *Hub) Threads() []Thread {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Thread, 0, len(h.threads))
	for _, t := range h.threads {
		out = append(out, t.snapshot(true))
	}
	return out
}

// snapshot copies t. h.mu is held.
func (t *thread) snapshot(messages bool) Thread {
	c := t.Thread
	c.Open = len(t.streams) > 0
	c.Unread = 0
	for _, m := range t.Messages {
		if m.From == FromViewer && m.N > t.read {
			c.Unread++
		}
	}
	c.Last, c.LastAt = 0, 0
	if n := len(t.Messages); n > 0 {
		c.Last, c.LastAt = t.Messages[n-1].N, t.Messages[n-1].At
	}
	c.Messages = nil
	if messages {
		c.Messages = slices.Clone(t.Messages)
		if c.Messages == nil {
			c.Messages = []Message{}
		}
	}
	return c
}

// MarkRead marks everything session's viewer wrote so far as read.
func (h *Hub) MarkRead(session int) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.findLocked(session)
	if t == nil {
		return ErrNoThread
	}
	t.read = h.seq
	h.wakeLocked()
	return nil
}

// findLocked finds session's thread, the newest if there are several (a
// restarted host numbers its sessions from 1 again). h.mu is held.
func (h *Hub) findLocked(session int) *thread {
	for i := len(h.threads) - 1; i >= 0; i-- {
		if t := h.threads[i]; t.Session == session {
			return t
		}
	}
	return nil
}

// Send writes text from the person at the host to session's viewer.
func (h *Hub) Send(session int, text string) (Message, error) {
	text, err := Clean(text)
	if err != nil {
		return Message{}, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.findLocked(session)
	switch {
	case t == nil:
		return Message{}, ErrNoThread
	case t.Ended || len(t.streams) == 0:
		return Message{}, ErrNotListening
	}
	at := h.now()
	out := message{Msg: &wireMsg{Text: text, At: at.UnixMilli()}}
	took := 0
	for st := range t.streams {
		select {
		case st.out <- out:
			took++
		default:
			// A viewer that does not read: drop its stream rather
			// than queue without bound.
			st.stop()
		}
	}
	if took == 0 {
		// Not recorded: the viewer never got it.
		return Message{}, ErrNotListening
	}
	m := h.addLocked(t, FromHost, text)
	// What the host wrote counts as read with it.
	t.read = m.N
	h.wakeLocked()
	return m, nil
}

// addLocked appends a message to t. h.mu is held.
func (h *Hub) addLocked(t *thread, from, text string) Message {
	h.seq++
	m := Message{N: h.seq, From: from, Text: text, At: h.now().UnixMilli()}
	t.Messages = append(t.Messages, m)
	h.bytes += len(text)
	if len(t.Messages) > keepMessages {
		h.bytes -= len(t.Messages[0].Text)
		t.Messages = slices.Delete(t.Messages, 0, 1)
	}
	for h.bytes > keepBytes {
		h.dropOldestLocked()
	}
	return m
}

// forgetLocked takes the text of a thread that goes off the hub's count.
// h.mu is held.
func (h *Hub) forgetLocked(t *thread) {
	for _, m := range t.Messages {
		h.bytes -= len(m.Text)
	}
}

// dropOldestLocked removes the oldest message the hub keeps. h.mu is held.
func (h *Hub) dropOldestLocked() {
	var oldest *thread
	for _, t := range h.threads {
		if len(t.Messages) > 0 && (oldest == nil || t.Messages[0].N < oldest.Messages[0].N) {
			oldest = t
		}
	}
	if oldest == nil {
		h.bytes = 0
		return
	}
	h.bytes -= len(oldest.Messages[0].Text)
	oldest.Messages = slices.Delete(oldest.Messages, 0, 1)
}

// join finds or makes c's thread and adds st to it.
func (h *Hub) join(c *peer.Conn, st *hostStream) *thread {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, t := range h.threads {
		if t.conn == c && !t.Ended {
			t.streams[st] = struct{}{}
			h.wakeLocked()
			return t
		}
	}
	id, name := viewer(c)
	if id == 0 {
		h.nextID++
		id = 100000 + h.nextID
	}
	t := &thread{Thread: Thread{Session: id, Name: name}, conn: c, streams: map[*hostStream]struct{}{st: {}},
		tokens: rateBurst, filled: h.now(), read: h.seq}
	// A restarted host numbers its sessions from 1 again: an ended
	// thread with this number is from an earlier run, and would be
	// mistaken for this one.
	h.threads = slices.DeleteFunc(h.threads, func(o *thread) bool {
		if o.Ended && o.Session == id {
			h.forgetLocked(o)
			return true
		}
		return false
	})
	h.threads = append(h.threads, t)
	if len(h.threads) > keepThreads {
		for i, o := range h.threads {
			if o.Ended {
				h.forgetLocked(o)
				h.threads = slices.Delete(h.threads, i, i+1)
				break
			}
		}
	}
	h.wakeLocked()
	if c != nil {
		context.AfterFunc(c.Context(), func() {
			h.mu.Lock()
			t.Ended = true
			h.wakeLocked()
			h.mu.Unlock()
		})
	}
	return t
}

func (h *Hub) leave(t *thread, st *hostStream) {
	h.mu.Lock()
	delete(t.streams, st)
	h.wakeLocked()
	h.mu.Unlock()
}

// viewer names c's session: its host ID, and the name the page shows.
func viewer(c *peer.Conn) (int, string) {
	s := hostd.SessionOf(c)
	if s == nil {
		if c == nil {
			return 0, ""
		}
		return 0, auth.CleanText(c.RemoteID(), auth.MaxTokenName)
	}
	name := auth.CleanText(s.Auth.ClientName, auth.MaxTokenName)
	if name == "" {
		name = auth.CleanText(s.Auth.TokenName, auth.MaxTokenName)
	}
	if name == "" {
		name = auth.Fingerprint(s.Auth.ClientKey)
	}
	return s.ID(), name
}

// take records a message from t's viewer, or says why not.
func (h *Hub) take(t *thread, text string, badUTF8 bool) (string, Message) {
	if badUTF8 {
		return CodeBadUTF8, Message{}
	}
	text, err := Clean(text)
	if err != nil {
		return Code(err), Message{}
	}
	h.mu.Lock()
	now := h.now()
	t.tokens = min(rateBurst, t.tokens+float64(now.Sub(t.filled))/float64(rateEvery))
	t.filled = now
	if t.tokens < 1 {
		h.mu.Unlock()
		return CodeTooFast, Message{}
	}
	t.tokens--
	m := h.addLocked(t, FromViewer, text)
	snap := t.snapshot(false)
	hooks := make([]func(Thread, Message), 0, len(h.hooks))
	for _, fn := range h.hooks {
		hooks = append(hooks, fn)
	}
	h.wakeLocked()
	h.mu.Unlock()
	for _, fn := range hooks {
		fn(snap, m)
	}
	return "", m
}

// Handler serves the chat service with h.
func (h *Hub) Handler() peer.Handler {
	return func(ctx context.Context, c *peer.Conn, s peer.Stream, raw json.RawMessage) error {
		var req request
		if err := peer.DecodeReq(raw, &req); err != nil || req.V < 1 {
			return wire.WriteJSON(s, message{Error: CodeBadRequest})
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		st := &hostStream{out: make(chan message, outQueue), stop: cancel}
		t := h.join(c, st)
		defer h.leave(t, st)
		slog.Debug("chat: a viewer opened chat", "session", t.Session)
		if err := wire.WriteJSON(s, message{Hello: &hello{Max: MaxRunes}}); err != nil {
			return err
		}
		// One writer: acks and the host's messages, in order.
		werr := make(chan error, 1)
		acks := make(chan message, 4)
		go func() {
			for {
				var m message
				select {
				case m = <-acks:
				case m = <-st.out:
				case <-ctx.Done():
					werr <- nil
					return
				}
				if err := wire.WriteJSON(s, m); err != nil {
					cancel()
					werr <- err
					return
				}
			}
		}()
		rerr := make(chan error, 1)
		go func() {
			for {
				m, bad, err := readMessage(s)
				if err != nil {
					rerr <- err
					return
				}
				if m.ID == 0 || m.Text == nil {
					rerr <- fmt.Errorf("chat: malformed message from the viewer")
					return
				}
				if ctx.Err() != nil {
					// Chat was switched off (or the stream is ending)
					// while this message was on its way: not taken.
					rerr <- nil
					return
				}
				code, _ := h.take(t, *m.Text, bad)
				if code == "" {
					slog.Debug("chat: message from a viewer", "session", t.Session)
				}
				select {
				case acks <- message{Ack: m.ID, Error: code}:
				case <-ctx.Done():
					rerr <- nil
					return
				}
			}
		}()
		select {
		case err := <-rerr:
			withdrawn := false
			if _, ok := perm.Withdrawn(context.Cause(ctx)); ok {
				withdrawn = true
			}
			cancel()
			<-werr
			if withdrawn {
				s.SetWriteDeadline(time.Now().Add(time.Second))
				wire.WriteJSON(s, message{Error: CodeOff})
				return nil
			}
			return ignoreEOF(err)
		case err := <-werr:
			if err == nil {
				// ctx ended: the session, a slow viewer, or chat
				// switched off.
				if _, ok := perm.Withdrawn(context.Cause(ctx)); ok {
					s.SetWriteDeadline(time.Now().Add(time.Second))
					wire.WriteJSON(s, message{Error: CodeOff})
				}
			}
			return err
		}
	}
}
