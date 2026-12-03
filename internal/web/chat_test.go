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
