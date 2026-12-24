package service

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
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
	if g := wait(1); !g[0].Equal(unattended.Public{Signal: "nas.local", Pin: "KEY"}) {
		t.Errorf("first: %+v", g[0])
	}
	status(os.Getpid(), "123456789", true)
	g := wait(2)
	if !g[1].Equal(unattended.Public{ID: "123456789", Online: true, Signal: "nas.local", Pin: "KEY"}) {
		t.Errorf("registered: %+v", g[1])
	}
	time.Sleep(50 * time.Millisecond)
	if g := wait(2); len(g) != 2 {
		t.Errorf("published again without a change: %+v", g)
	}

	// A device connects: it is published by name, at once and once; when
	// it leaves, so is that. Names come from the other side: they are
	// made one plain line, and only so many are listed.
	clients := func(list string) {
		body := fmt.Sprintf(`{"pid":%d,"id":"123456789","online":true,"signal":"nas.local","signal_pin":"KEY","clients":[%s]}`, os.Getpid(), list)
		if err := os.WriteFile(filepath.Join(dir, hostStatusFile), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	clients(`{"peer":"key ab12:cd34","device":"Ann's\tlaptop\u001b[2J\n","identity":"ab12:cd34","since":"2026-12-24T10:00:00Z","from":"203.0.113.9:1"}`)
	g = wait(3)
	want := unattended.Public{ID: "123456789", Online: true, Signal: "nas.local", Pin: "KEY",
		Sessions: []unattended.PublicSession{{Name: "Ann's laptop[2J", Identity: "ab12:cd34", Since: 1798106400}}}
	if !g[2].Equal(want) {
		t.Errorf("a device connected: %+v, want %+v", g[2], want)
	}
	time.Sleep(50 * time.Millisecond)
	if g := wait(3); len(g) != 3 {
		t.Errorf("published again without a change: %+v", g)
	}
	var many []string
	for i := 0; i < unattended.MaxPublicSessions+3; i++ {
		many = append(many, fmt.Sprintf(`{"peer":"key k%d","identity":"k%d"}`, i, i))
	}
	clients(strings.Join(many, ","))
	g = wait(4)
	if len(g[3].Sessions) != unattended.MaxPublicSessions || g[3].More != 3 || g[3].Sessions[0].Name != "k0" {
		t.Errorf("many devices: %+v", g[3])
	}
	clients("")
	if g = wait(5); len(g[4].Sessions) != 0 || g[4].More != 0 {
		t.Errorf("everyone left: %+v", g[4])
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

// From a real login to the public file: a device that logs in to the
// service's host with its fixed password (unattended access) is published
// by name, and is gone from the file when it leaves. TestPublishStatus
// writes the host's status file itself; on a real computer the host did
// not rewrite that file when a session opened, and nothing was published.
func TestPublishStatusOfRealSession(t *testing.T) {
	dir := t.TempDir()
	h, release, err := hostd.StartExclusive(hostd.Config{Dir: dir, Listen: "127.0.0.1:0", Password: "a-fixed-password",
		Locals: func() []netip.Addr { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	hostDone := make(chan error, 1)
	go func() { hostDone <- h.Run(ctx) }()
	var mu sync.Mutex
	var last unattended.Public
	pubDone := make(chan struct{})
	go func() {
		defer close(pubDone)
		publishStatus(ctx, dir, 10*time.Millisecond, func(p unattended.Public) error {
			mu.Lock()
			last = p
			mu.Unlock()
			return nil
		})
	}()
	defer func() {
		cancel()
		<-pubDone
		if err := <-hostDone; err != nil {
			t.Errorf("host: %v", err)
		}
		release()
	}()
	sessions := func() []unattended.PublicSession {
		mu.Lock()
		defer mu.Unlock()
		return last.Sessions
	}
	wait := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s: %+v", what, sessions())
			}
		}
	}
	dctx, dcancel := context.WithTimeout(ctx, 20*time.Second)
	defer dcancel()
	conn, err := dial.Dial(dctx, h.Addr().String(), dial.Options{Dir: t.TempDir(), Password: "a-fixed-password",
		Locals: func() []netip.Addr { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	wait("the session to be published", func() bool { return len(sessions()) == 1 })
	if s := sessions()[0]; s.Name == "" || s.Identity == "" || s.Since == 0 {
		t.Errorf("published session: %+v", s)
	}
	conn.Close()
	wait("the session to leave the public file", func() bool { return len(sessions()) == 0 })
}
