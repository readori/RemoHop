package web

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/svc/hint"
)

// A phone host has no clipboard service: text sent to its clipboard goes
// as a text note instead, and reading its clipboard says it has none.
func TestClipToPhoneSendsNote(t *testing.T) {
	var (
		mu    sync.Mutex
		notes []string
		on    atomic.Bool
	)
	on.Store(true)
	reg := peer.HostServices.Wrapped(func(name string, h peer.Handler) peer.Handler {
		if name == "clip" {
			return nil
		}
		return h
	})
	reg.Handle(hint.ServiceName, hint.Handler(func(_ *peer.Conn, text string) error {
		mu.Lock()
		notes = append(notes, text)
		mu.Unlock()
		return nil
	}, on.Load))
	r := newRigServing(t, peertest.Options{}, reg)

	var ok struct {
		OK bool
		As string
	}
	if code := r.jsonCall("POST", "api/v1/clip/set", map[string]any{"c": r.key, "text": "在吗"}, &ok); code != 200 || ok.As != "hint" {
		t.Fatalf("clip set to a phone: %d %+v", code, ok)
	}
	mu.Lock()
	got := strings.Join(notes, "|")
	mu.Unlock()
	if got != "在吗" {
		t.Fatalf("notes %q", got)
	}

	var e struct{ Error apiError }
	if code := r.jsonCall("POST", "api/v1/clip/get", map[string]any{"c": r.key}, &e); code != 409 || e.Error.Code != "no_clipboard" {
		t.Fatalf("clip get from a phone: %d %+v", code, e)
	}
	if code := r.jsonCall("POST", "api/v1/clip/set", map[string]any{"c": r.key, "text": strings.Repeat("长", hint.MaxRunes+1)}, &e); code != 400 || e.Error.Code != "hint_too_long" {
		t.Fatalf("a long note: %d %+v", code, e)
	}
	on.Store(false)
	if code := r.jsonCall("POST", "api/v1/clip/set", map[string]any{"c": r.key, "text": "hi"}, &e); code != 409 || e.Error.Code != "hints_off" {
		t.Fatalf("notes turned off: %d %+v", code, e)
	}
}
