package web

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/svc/chat"
)

func chatRig(t *testing.T, o peertest.Options) (*rig, *chat.Hub) {
	t.Helper()
	hub := chat.NewHub()
	reg := peer.NewRegistry()
	reg.Handle(chat.Service, hub.Handler())
	return newRigServing(t, o, reg), hub
}

func (r *rig) chatPoll(t *testing.T, after uint64, wait bool) chatPage {
	t.Helper()
	w := "0"
	if wait {
		w = "1"
	}
	var pg chatPage
	if code := r.jsonCall("GET", "api/v1/chat?"+r.q("after", itoa(after), "wait", w), nil, &pg); code != 200 {
		t.Fatalf("chat poll: %d %+v", code, pg)
	}
	return pg
}

func itoa(n uint64) string { b, _ := json.Marshal(n); return string(b) }

func (r *rig) chatSend(t *testing.T, text any) (int, string) {
	t.Helper()
	var body []byte
	switch v := text.(type) {
	case []byte:
		body = v
	default:
		body, _ = json.Marshal(map[string]any{"c": r.key, "text": v})
	}
	code, b := r.do("POST", "api/v1/chat", strings.NewReader(string(body)), map[string]string{"Content-Type": "application/json"})
	var e struct{ Error apiError }
	json.Unmarshal(b, &e)
	return code, e.Error.Code
}

func TestChatAPI(t *testing.T) {
	r, hub := chatRig(t, peertest.Options{})
	pg := r.chatPoll(t, 0, false)
	if pg.State != "open" || pg.Max != chat.MaxRunes || len(pg.Messages) != 0 {
		t.Fatalf("first poll: %+v", pg)
	}
	if code, ec := r.chatSend(t, "hello from the console"); code != 200 {
		t.Fatalf("send: %d %s", code, ec)
	}
	ts := hub.Threads()
	if len(ts) != 1 || len(ts[0].Messages) != 1 || ts[0].Messages[0].Text != "hello from the console" {
		t.Fatalf("host's threads: %+v", ts)
	}
	pg = r.chatPoll(t, 0, false)
	if len(pg.Messages) != 1 || pg.Messages[0].From != "me" || pg.Last != 1 {
		t.Fatalf("own message: %+v", pg)
	}

	// A long poll wakes when the host writes.
	got := make(chan chatPage, 1)
	go func() {
		var pg chatPage
		r.jsonCall("GET", "api/v1/chat?"+r.q("after", "1"), nil, &pg)
		got <- pg
	}()
	time.Sleep(200 * time.Millisecond)
	if _, err := hub.Send(ts[0].Session, "hi <b>there</b>"); err != nil {
		t.Fatal(err)
	}
	select {
	case pg := <-got:
		if len(pg.Messages) != 1 || pg.Messages[0].From != "host" || pg.Messages[0].Text != "hi <b>there</b>" || pg.Messages[0].N != 2 {
			t.Fatalf("long poll: %+v", pg)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the long poll did not wake")
	}

	// The caps.
	if code, ec := r.chatSend(t, strings.Repeat("é", chat.MaxRunes+1)); code != 400 || ec != "chat_too_long" {
		t.Fatalf("too long: %d %s", code, ec)
	}
	if code, ec := r.chatSend(t, "  "); code != 400 || ec != "chat_empty" {
		t.Fatalf("empty: %d %s", code, ec)
	}
	raw := []byte(`{"c":"` + r.key + "\",\"text\":\"bad \xff byte\"}")
	if code, ec := r.chatSend(t, raw); code != 400 || ec != "chat_bad_utf8" {
		t.Fatalf("invalid UTF-8: %d %s", code, ec)
	}
	sawTooFast := false
	for range 8 {
		code, ec := r.chatSend(t, "spam")
		if code == 429 && ec == "chat_too_fast" {
			sawTooFast = true
			break
		}
		if code != 200 {
			t.Fatalf("spam: %d %s", code, ec)
		}
	}
	if !sawTooFast {
		t.Fatal("eight messages at once were all taken")
	}
}

func TestChatOffAndAbsent(t *testing.T) {
	r, _ := chatRig(t, peertest.Options{Authorize: func(service string) error {
		if service == chat.Service {
			return errors.New(`the host does not allow chat (feature "chat" is switched off; its owner can allow it with ` + "`remohop config feature chat on`)")
		}
		return nil
	}})
	if pg := r.chatPoll(t, 0, false); pg.State != "chat_off" {
		t.Fatalf("switched off: %+v", pg)
	}
	if code, ec := r.chatSend(t, "anyone?"); code != 403 || ec != "chat_off" {
		t.Fatalf("send with chat off: %d %s", code, ec)
	}

	r2 := newRigServing(t, peertest.Options{}, peer.NewRegistry())
	if pg := r2.chatPoll(t, 0, false); pg.State != "no_chat" {
		t.Fatalf("no chat service: %+v", pg)
	}
	if code, ec := r2.chatSend(t, "anyone?"); code != 409 || ec != "no_chat" {
		t.Fatalf("send to a host without chat: %d %s", code, ec)
	}
}

// The console's chat panel (chat.js) in a real browser: see
// testdata/desktop_chat.js.
func TestDesktopTabChat(t *testing.T) {
	j := runDesktopScript(t, "desktop_chat.js")
	type item struct{ Cls, Text string }
	type look struct {
		Button, Expanded, Open, Markup, InputDisabled bool
		Label, Badge, State, Err, Input, Focus        string
		Items                                         []item
		Sent                                          []struct{ C, Text string }
	}
	var res struct {
		Fatal                             string
		Errors                            []string
		Shown, Unread, Unread2, Opened    look
		Multiline, Sent, TooLong, TooFast look
		ClosedUnread, Tapped, Back, Other look
		XSS                               bool
		Polls                             struct{ Inflight, Max, Aborted int }
		PollsHidden                       int
		ChatDrop                          struct{ Hint, Panel bool }
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("page: %s %q", res.Fatal, res.Errors)
	}
	if l := res.Shown; !l.Button || l.Badge != "" || l.Open {
		t.Errorf("a host with chat: %+v", l)
	}
	if l := res.Unread; l.Badge != "1" || !strings.HasPrefix(l.Label, "d.chat.unread") || l.Open {
		t.Errorf("one unread: %+v", l)
	}
	if l := res.Opened; !l.Open || !l.Expanded || l.Badge != "" || l.Focus != "d-chatin" || len(l.Items) != 2 {
		t.Errorf("opened: %+v", l)
	}
	if l := res.Opened; l.Markup || res.XSS || l.Items[1].Text != `<img src=x onerror="window.__xss=1"><b>bold</b>` || l.Items[0].Cls != "ctheirs" {
		t.Errorf("the host's text is not shown as text: %+v (script ran: %v)", l.Items, res.XSS)
	}
	if l := res.Multiline; l.Input != "first line\nsecond line" || len(l.Sent) != 0 {
		t.Errorf("Shift+Enter: %+v", l)
	}
	if l := res.Sent; len(l.Sent) != 1 || l.Sent[0].C != "P" || l.Sent[0].Text != "first line\nsecond line" || l.Input != "" ||
		l.Items[2].Cls != "cmine" || l.Items[2].Text != "first line\nsecond line" {
		t.Errorf("sent: %+v", l)
	}
	if l := res.TooLong; len(l.Sent) != 1 || !strings.HasPrefix(l.Err, "d.chat.toolong") {
		t.Errorf("too long: %+v", l)
	}
	if l := res.TooFast; len(l.Sent) != 2 || !strings.HasPrefix(l.Err, "d.chat.toofast") || l.Input != "again" {
		t.Errorf("too fast: %+v", l)
	}
	if l := res.ClosedUnread; l.Open || l.Badge != "1" {
		t.Errorf("a message with the panel closed: %+v", l)
	}
	if l := res.Tapped; !l.Open || l.Focus != "d-chatin" || l.Badge != "" {
		t.Errorf("a tap on the text box: %+v", l)
	}
	if l := res.Back; len(l.Items) != 4 || l.Badge != "" || !l.Button {
		t.Errorf("back from another tab: %+v", l)
	}
	if p := res.Polls; p.Inflight > 1 || p.Max > 1 || p.Aborted < 1 || res.PollsHidden != 0 {
		t.Errorf("polls in flight across tab switches: %+v, %d after hiding", p, res.PollsHidden)
	}
	if d := res.ChatDrop; d.Hint || d.Panel {
		t.Errorf("a file dropped on the chat panel: %+v", d)
	}
	if l := res.Other; !l.Button || !strings.HasPrefix(l.State, "d.chat.off") || !l.InputDisabled || len(l.Items) != 0 || l.Badge != "" || l.Open {
		t.Errorf("another host with chat off: %+v", l)
	}
}
