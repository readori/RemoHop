package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/unattended"
)

// The Windows service publishes its host's ID, online state and server
// whenever they change, from the host's status file, only the one of its
// own host; a write that fails is tried again; the file goes when the
// service stops, and one left by an earlier run goes when it starts.
func TestPublishStatus(t *testing.T) {
	dir := t.TempDir()
	public := filepath.Join(dir, unattended.PublicFile)
	if err := os.WriteFile(public, []byte(`{"id":"999999999"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	status := func(pid int, id string, online bool) {
		body := fmt.Sprintf(`{"pid":%d,"id":%q,"online":%v,"signal":"nas.local","signal_pin":"KEY","password":"secret"}`, pid, id, online)
		if err := os.WriteFile(filepath.Join(dir, hostStatusFile), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	var got []unattended.Public
	fail := 0
	write := func(p unattended.Public) error {
		mu.Lock()
		defer mu.Unlock()
		if fail > 0 {
			fail--
			return errors.New("in use")
		}
		got = append(got, p)
		return nil
	}
	wait := func(n int) []unattended.Public {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			mu.Lock()
			g := append([]unattended.Public(nil), got...)
			mu.Unlock()
			if len(g) >= n {
				return g
			}
		}
		t.Fatalf("%d writes, want %d", len(got), n)
		return nil
	}

	status(os.Getpid()+1, "111111111", true) // an earlier run's
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); publishStatus(ctx, dir, 10*time.Millisecond, write) }()
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Stat(public); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an earlier run's public file is still there: %v", err)
	}
	if g := wait(0); len(g) != 0 {
		t.Fatalf("published another process's status: %+v", g)
	}

	mu.Lock()
	fail = 2
	mu.Unlock()
	status(os.Getpid(), "", false)
	if g := wait(1); g[0] != (unattended.Public{Signal: "nas.local", Pin: "KEY"}) {
		t.Errorf("first: %+v", g[0])
	}
	status(os.Getpid(), "123456789", true)
	g := wait(2)
	if g[1] != (unattended.Public{ID: "123456789", Online: true, Signal: "nas.local", Pin: "KEY"}) {
		t.Errorf("registered: %+v", g[1])
	}
	time.Sleep(50 * time.Millisecond)
	if g := wait(2); len(g) != 2 {
		t.Errorf("published again without a change: %+v", g)
	}

	if err := os.WriteFile(public, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cancel()
	<-done
	if _, err := os.Stat(public); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the public file is still there after the service stopped: %v", err)
	}
}
