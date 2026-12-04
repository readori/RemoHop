package desktop

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/svc/chat"
)

// TestChatViewOnly: a device let in to watch only can still chat; the app
// shows its messages, answers it, counts what is unread, and tells the
// shell who wrote (never what) while the window is hidden.
func TestChatViewOnly(t *testing.T) {
	sig := testSignal(t)
	a, _ := startApp(t, "")
	var hidden atomic.Bool
	hidden.Store(true)
	a.hidden = hidden.Load
	var mu sync.Mutex
	var notes []string
	a.SetHooks(Hooks{Chat: func(name string) { mu.Lock(); notes = append(notes, name); mu.Unlock() }})
	if err := a.FinishSetup(serverCustom, sig, "en"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "an ID", func() bool { return a.State().Incoming.Phase == PhaseReady })
	in := a.State().Incoming
	id := strings.ReplaceAll(in.ID, " ", "")
	config.Set(hostd.SettingName, "helper")
	done := make(chan error, 1)
	connc := make(chan *peer.Conn, 1)
	go func() {
		c, err := dial.Dial(context.Background(), id, dial.Options{Dir: t.TempDir(), Password: in.Password, Signal: sig})
		if err == nil {
			connc <- c
		}
		done <- err
	}()
	waitFor(t, "a request", func() bool { return len(a.State().Incoming.Requests) == 1 })
	if err := a.Decide(a.State().Incoming.Requests[0].N, true, false, false, false); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	conn := <-connc
	defer conn.Close()
	if _, fs := sessionFeatures(t, a); !slices.Contains(fs, perm.Chat) || slices.Contains(fs, perm.Input) {
		t.Fatalf("view-only features: %v", fs)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := chat.Open(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Send(ctx, "can you see my screen?"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the message on the page", func() bool {
		ts := a.State().Chat.Threads
		return len(ts) == 1 && ts[0].Last != 0 && ts[0].Unread == 1
	})
	th := a.State().Chat.Threads[0]
	if th.Name != "helper" || th.Messages != nil || a.State().Chat.Max != chat.MaxRunes {
		t.Fatalf("thread in the page state (no text there): %+v", th)
	}
	ms, err := a.ChatMessages(th.Session, 0)
	if err != nil || len(ms) != 1 || ms[0].Text != "can you see my screen?" || ms[0].N != th.Last {
		t.Fatalf("messages: %+v %v", ms, err)
	}
	if ms, _ := a.ChatMessages(th.Session, th.Last); len(ms) != 0 {
		t.Fatalf("messages after the last: %+v", ms)
	}
	// Another message while still hidden and unread: no second notice.
	if err := c.Send(ctx, "hello?"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(notes) != 1 || notes[0] != "helper" {
		t.Fatalf("notices: %q", notes)
	}
	mu.Unlock()
	if note := chatNote(a, "helper"); strings.Contains(note, "screen") || !strings.Contains(note, "helper") {
		t.Fatalf("notice text %q", note)
	}

	// Hidden, the page cannot mark it read, whatever it thinks.
	if err := a.ReadChat(th.Session); err == nil || !strings.Contains(err.Error(), "hidden") {
		t.Fatalf("read while hidden: %v", err)
	}
	if u := a.State().Chat.Threads[0].Unread; u == 0 {
		t.Fatal("marked read while the window is hidden")
	}
	hidden.Store(false)
	if err := a.ReadChat(th.Session); err != nil {
		t.Fatal(err)
	}
	hidden.Store(true)
	if u := a.State().Chat.Threads[0].Unread; u != 0 {
		t.Fatalf("unread after reading: %d", u)
	}
	// Read: the next message, still hidden, is told of again.
	a.chatForget()
	if err := c.Send(ctx, "one more"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(notes) != 2 {
		t.Fatalf("notices after reading: %q", notes)
	}
	mu.Unlock()
	a.ReadChat(th.Session)
	if err := a.SendChat(th.Session, "yes, go on"); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-c.Messages():
		if m.Text != "yes, go on" {
			t.Fatalf("viewer got %q", m.Text)
		}
	case <-ctx.Done():
		t.Fatal("the answer did not arrive")
	}
	if err := a.SendChat(th.Session, strings.Repeat("x", chat.MaxRunes+1)); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("long answer: %v", err)
	}
	if err := a.SendChat(th.Session+99, "x"); err == nil {
		t.Fatal("answer to no one went through")
	}

	// Visible window: no notice.
	hidden.Store(false)
	if err := c.Send(ctx, "thanks"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(notes) != 2 {
		t.Fatalf("notices with the window up: %q", notes)
	}
	mu.Unlock()
}
