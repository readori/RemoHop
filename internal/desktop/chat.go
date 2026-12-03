package desktop

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/readori/RemoHop/internal/svc/chat"
)

// Chat with the viewers (docs/design/session-chat.md): the page shows the
// host's chat threads from the page state, and answers with /api/chat/send.
// Messages stay in memory (the chat hub); nothing here is saved or logged.

// ChatThread is a conversation with one connected (or recently connected)
// viewer, as the page shows it.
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
	return ChatState{Threads: a.chatHub().Threads(), Max: chat.MaxRunes}
}

// watchChat refreshes the page when a thread changes, and tells the shell
// when a viewer writes (the tray notice when the window is hidden).
func (a *App) watchChat() {
	hub := a.chatHub()
	ch, cancel := hub.Subscribe()
	stop := hub.OnMessage(func(t chat.Thread, _ chat.Message) {
		a.mu.Lock()
		hook := a.hooks.Chat
		a.mu.Unlock()
		if hook != nil && a.hidden != nil && a.hidden() {
			hook(t.Name)
		}
	})
	go func() {
		defer cancel()
		defer stop()
		for {
			select {
			case <-a.ctx.Done():
				return
			case <-ch:
				a.wake()
			}
		}
	}()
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

// ReadChat marks what session's viewer wrote so far as read.
func (a *App) ReadChat(session int) error {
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
}
