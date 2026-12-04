package desktop

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/readori/RemoHop/internal/svc/chat"
)

// Chat with the viewers (docs/design/session-chat.md). The page state
// carries a summary of each thread (no message text: the state is sent to
// the page whenever anything changes, every second while someone is
// connected); the page fetches a thread's messages with /api/chat/messages
// when its summary says there are new ones, and answers with
// /api/chat/send. Messages stay in memory (the chat hub); nothing here is
// saved or logged.

// ChatThread is a conversation with one connected (or recently connected)
// viewer, as the page state carries it: without its messages.
type ChatThread = chat.Thread

// ChatState is the page's chat section.
type ChatState struct {
	Threads []ChatThread `json:"threads"`
	// Max is the length cap of one message, in characters.
	Max int `json:"max"`
}

// chatHub is the hub this process's host serves.
func (a *App) chatHub() *chat.Hub { return chat.Default }

func (a *App) chatState() ChatState {
	return ChatState{Threads: a.chatHub().Summaries(), Max: chat.MaxRunes}
}

// ChatMessages returns the messages of session's thread after after.
func (a *App) ChatMessages(session int, after uint64) ([]chat.Message, error) {
	ms, err := a.chatHub().Messages(session, after)
	if err != nil {
		return nil, Errorf("gone", "no such conversation")
	}
	return ms, nil
}

// watchChat refreshes the page when a thread changes, and tells the shell
// when a viewer writes while the window is hidden: once per thread, until
// the window is shown or the thread is read (chatNoticed).
func (a *App) watchChat() {
	hub := a.chatHub()
	ch, cancel := hub.Subscribe()
	stop := hub.OnMessage(func(t chat.Thread, _ chat.Message) {
		if a.hidden == nil || !a.hidden() {
			return
		}
		a.mu.Lock()
		hook := a.hooks.Chat
		first := !a.chatNoticed[t.Session]
		if hook != nil {
			a.chatNoticed[t.Session] = true
		}
		a.mu.Unlock()
		if hook != nil && first {
			hook(t.Name)
		}
	})
	tick := time.NewTicker(time.Second)
	go func() {
		defer cancel()
		defer stop()
		defer tick.Stop()
		for {
			select {
			case <-a.ctx.Done():
				return
			case <-ch:
				a.wake()
			case <-tick.C:
			}
			a.chatForget()
		}
	}()
}

// chatForget clears the record of tray notices for threads read since,
// and for all of them once the window is up.
func (a *App) chatForget() {
	visible := a.hidden == nil || !a.hidden()
	unread := map[int]bool{}
	if !visible {
		for _, t := range a.chatHub().Summaries() {
			unread[t.Session] = t.Unread > 0
		}
	}
	a.mu.Lock()
	for id := range a.chatNoticed {
		if visible || !unread[id] {
			delete(a.chatNoticed, id)
		}
	}
	a.mu.Unlock()
}

// SendChat sends the person's text to session's viewer.
func (a *App) SendChat(session int, text string) error {
	_, err := a.chatHub().Send(session, text)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, chat.ErrNoThread):
		return Errorf("gone", "no such conversation")
	case errors.Is(err, chat.ErrNotListening):
		return Errorf("chat_closed", "the viewer has no chat open")
	case errors.Is(err, chat.ErrTooLong):
		return Errorf("chat_too_long", "the message is too long")
	case errors.Is(err, chat.ErrEmpty):
		return Errorf("chat_empty", "the message is empty")
	case errors.Is(err, chat.ErrBadUTF8):
		return Errorf("chat_bad_utf8", "the message is not valid text")
	}
	return err
}

// ReadChat marks what session's viewer wrote so far as read. Not while
// the window is hidden: a page cannot always tell that it is (a WebView
// that was not told), and a message nobody saw is not read.
func (a *App) ReadChat(session int) error {
	if a.hidden != nil && a.hidden() {
		return Errorf("not_visible", "the window is hidden")
	}
	if err := a.chatHub().MarkRead(session); err != nil {
		return Errorf("gone", "no such conversation")
	}
	return nil
}

func (s *Server) chatRoutes() {
	type req struct {
		ID   int    `json:"id"`
		Text string `json:"text"`
	}
	post := func(path string, h func(q req) error) {
		s.Post(path, true, func(_ *http.Request, b json.RawMessage) (any, error) {
			var q req
			if err := decode(b, &q); err != nil {
				return nil, err
			}
			return nil, h(q)
		})
	}
	post("/api/chat/send", func(q req) error { return s.app.SendChat(q.ID, q.Text) })
	post("/api/chat/read", func(q req) error { return s.app.ReadChat(q.ID) })
	s.Post("/api/chat/messages", true, func(_ *http.Request, b json.RawMessage) (any, error) {
		var q struct {
			ID    int    `json:"id"`
			After uint64 `json:"after"`
		}
		if err := decode(b, &q); err != nil {
			return nil, err
		}
		ms, err := s.app.ChatMessages(q.ID, q.After)
		if err != nil {
			return nil, err
		}
		return map[string]any{"messages": ms}, nil
	})
}
