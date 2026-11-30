package mobile

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/svc/hint"
)

type hintRec struct {
	mu         sync.Mutex
	from, text string
	n          int
}

func (h *hintRec) HostHint(from, text string) {
	h.mu.Lock()
	h.from, h.text = from, text
	h.n++
	h.mu.Unlock()
}

func (h *hintRec) get() (string, string, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.from, h.text, h.n
}

func TestHintSetting(t *testing.T) {
	initDir(t)
	if !HostHintsOn() || !hostDocNow(t).Hints {
		t.Fatal("hints are not on by default")
	}
	if err := SetHostHints(false); err != nil {
		t.Fatal(err)
	}
	if HostHintsOn() || hostDocNow(t).Hints {
		t.Fatal("hints still on")
	}
	if err := SetHostHints(true); err != nil {
		t.Fatal(err)
	}
	if !HostHintsOn() || !hostDocNow(t).Hints {
		t.Fatal("hints not back on")
	}
}

func hintLogin(t *testing.T) (dialed, hostRequest) {
	t.Helper()
	_, _, l, addr := startPhoneHost(t)
	pw := hostDocNow(t).Password
	req, out := login(t, l, addr, pw, t.TempDir())
	if err := DecideHostRequest(req.N, true, false); err != nil {
		t.Fatal(err)
	}
	r := <-out
	if r.err != nil {
		t.Fatal(r.err)
	}
	t.Cleanup(func() { r.conn.Close() })
	return r, req
}

func TestHintReachesListener(t *testing.T) {
	d, _ := hintLogin(t)
	rec := &hintRec{}
	SetHintListener(rec)
	t.Cleanup(func() { SetHintListener(nil) })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := hint.Send(ctx, d.conn, "tap the blue button"); err != nil {
		t.Fatal(err)
	}
	from, text, n := rec.get()
	if n != 1 || text != "tap the blue button" || from == "" {
		t.Fatalf("got from=%q text=%q n=%d", from, text, n)
	}
}

func TestHintNoListener(t *testing.T) {
	d, _ := hintLogin(t)
	SetHintListener(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := hint.Send(ctx, d.conn, "hello"); !errors.Is(err, hint.ErrOff) {
		t.Fatalf("got %v, want ErrOff", err)
	}
}
