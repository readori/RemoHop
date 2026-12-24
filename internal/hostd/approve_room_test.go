package hostd

import (
	"context"
	"log/slog"
	"testing"
	"time"
)

// TestApprovalRoomForLogins: the requests of connected sessions cannot
// take every place in the queue for the owner's answer. One session
// whose grant asks each time used to fill all of them with commands, and
// every login that needed an answer was refused at once.
func TestApprovalRoomForLogins(t *testing.T) {
	h := &Host{log: slog.New(slog.DiscardHandler)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := func() int {
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.approvals)
	}
	// ask queues a request and reports whether it waits (true) or was
	// turned away as busy at once (false).
	ask := func(s *Session) bool {
		t.Helper()
		before := waiting()
		out := make(chan string, 1)
		go func() {
			o, _, _ := h.wait(ctx, nil, &Approval{decide: make(chan decision, 1), sess: s})
			out <- o
		}()
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
			select {
			case o := <-out:
				if o != "busy" {
					t.Fatalf("a request ended as %q", o)
				}
				return false
			default:
			}
			if waiting() > before {
				return true
			}
		}
		t.Fatal("a request neither waits nor was turned away")
		return false
	}
	count := func(s *Session, n int) (queued int) {
		for range n {
			if ask(s) {
				queued++
			}
		}
		return queued
	}

	if got := count(&Session{}, 20); got != maxSessionApprovals {
		t.Fatalf("%d requests of one session wait, want its share of %d", got, maxSessionApprovals)
	}
	// All sessions together leave room for logins.
	for waiting() < maxSessionsApprovals {
		if count(&Session{}, 20) == 0 {
			t.Fatalf("sessions hold %d places, and another session gets none below their share of %d", waiting(), maxSessionsApprovals)
		}
	}
	if got := count(&Session{}, 3); got != 0 {
		t.Fatalf("%d more requests of sessions wait beyond their share", got)
	}
	if got, want := count(nil, 20), maxApprovals-maxSessionsApprovals; got != want {
		t.Fatalf("%d logins wait, want the %d places kept for them", got, want)
	}
	if waiting() != maxApprovals {
		t.Fatalf("%d requests wait, want %d", waiting(), maxApprovals)
	}
}
