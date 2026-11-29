package desktop

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
)

// The desktop app's host through a session's life, as its window and tray
// see it: the request hook (which brings the window up) for a login and
// for Request control, the "being controlled" names for the banner and the
// tray as sessions come and go, view only then control (denied, allowed),
// control taken away, and incoming connections switched off and on again
// (the same identity): the remembered device comes back by itself with
// what it was given, the others are asked.
func TestLifecycleAppHooks(t *testing.T) {
	sig := testSignal(t)
	a, _ := startApp(t, "", func(c *Config) { c.AskTimeout = 10 * time.Second })
	var mu sync.Mutex
	var requests []Request
	var names [][]string
	a.SetHooks(Hooks{
		Request:  func(r Request) { mu.Lock(); requests = append(requests, r); mu.Unlock() },
		Sessions: func(n []string) { mu.Lock(); names = append(names, append([]string{}, n...)); mu.Unlock() },
	})
	lastNames := func() []string {
		mu.Lock()
		defer mu.Unlock()
		if len(names) == 0 {
			return nil
		}
		return names[len(names)-1]
	}
	nextRequest := func(what string, n int) Request {
		t.Helper()
		waitFor(t, what, func() bool { mu.Lock(); defer mu.Unlock(); return len(requests) >= n })
		mu.Lock()
		defer mu.Unlock()
		return requests[n-1]
	}
	if err := a.FinishSetup(serverCustom, sig, "en"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "an ID", func() bool { return a.State().Incoming.Phase == PhaseReady })
	in := a.State().Incoming
	id, pw := strings.ReplaceAll(in.ID, " ", ""), in.Password
	helperDir := t.TempDir()
	config.Set(hostd.SettingName, "helper")
	login := func() chan dialResult {
		out := make(chan dialResult, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			c, err := dial.Dial(ctx, id, dial.Options{Dir: helperDir, Password: pw, Signal: sig})
			out <- dialResult{c, err}
		}()
		return out
	}

	// A login: the window is asked to come up, with the request's deadline.
	out := login()
	r := nextRequest("the request hook", 1)
	if r.Device != "helper" || r.Left < 8 || r.Left > 10 {
		t.Fatalf("request %+v", r)
	}
	if err := a.Decide(r.N, true, false, false, true); err != nil { // view only, remembered
		t.Fatal(err)
	}
	res := <-out
	if res.err != nil {
		t.Fatal(res.err)
	}
	waitFor(t, "the banner's names", func() bool { return slices.Equal(lastNames(), []string{"helper"}) })

	// Request control: the hook again, for an access request.
	asked := make(chan error, 1)
	go func() {
		_, err := hostd.RequestAccess(context.Background(), res.conn, []perm.Feature{perm.Input})
		asked <- err
	}()
	r = nextRequest("the access request hook", 2)
	if !slices.Equal(r.Access, []string{"input"}) || r.Session == 0 {
		t.Fatalf("access request %+v", r)
	}
	if err := a.Decide(r.N, false, false, false, false); err != nil {
		t.Fatal(err)
	}
	if err := <-asked; err == nil {
		t.Fatal("a denied Request control succeeded")
	}
	if s := a.State().Incoming.Sessions; len(s) != 1 || s[0].Control {
		t.Fatalf("after a denied request: %+v", s)
	}
	time.Sleep(10*time.Second + 200*time.Millisecond) // the host's cooldown after a refusal
	go func() {
		_, err := hostd.RequestAccess(context.Background(), res.conn, []perm.Feature{perm.Input})
		asked <- err
	}()
	r = nextRequest("the second access request hook", 3)
	if err := a.Decide(r.N, true, false, false, false); err != nil {
		t.Fatal(err)
	}
	if err := <-asked; err != nil {
		t.Fatal(err)
	}
	s := a.State().Incoming.Sessions
	if len(s) != 1 || !s[0].Control {
		t.Fatalf("after an allowed request: %+v", s)
	}
	// Taken away again.
	if err := a.SetSessionAccess(s[0].ID, false, false); err != nil {
		t.Fatal(err)
	}
	if s := a.State().Incoming.Sessions; len(s) != 1 || s[0].Control {
		t.Fatalf("after control was taken away: %+v", s)
	}

	// The client leaves: the banner goes.
	res.conn.Close()
	waitFor(t, "no names once the client left", func() bool { return len(lastNames()) == 0 && len(a.State().Incoming.Sessions) == 0 })

	// Switched off and on (the same identity): the remembered device is let
	// in by itself, view only as remembered; nothing is asked.
	if err := a.SetIncoming(false); err != nil {
		t.Fatal(err)
	}
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the ID again", func() bool { return a.State().Incoming.Phase == PhaseReady })
	in = a.State().Incoming
	if strings.ReplaceAll(in.ID, " ", "") != id {
		t.Fatalf("the ID changed across a restart: %s, was %s", in.ID, id)
	}
	pw = in.Password
	out = login()
	res = <-out
	if res.err != nil {
		t.Fatalf("the remembered device after a restart: %v", res.err)
	}
	defer res.conn.Close()
	mu.Lock()
	n := len(requests)
	mu.Unlock()
	if n != 3 {
		t.Fatalf("the window was asked to come up for a remembered device (%d requests)", n)
	}
	waitFor(t, "the banner's names again", func() bool { return slices.Equal(lastNames(), []string{"helper"}) })
	if s := a.State().Incoming.Sessions; len(s) != 1 || s[0].Control || !s[0].Trusted {
		t.Fatalf("the remembered device's session: %+v", s)
	}
	// Ended at the host: the banner goes, the client is told it was on
	// purpose.
	if err := a.Disconnect(0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "no names once the host ended it", func() bool { return len(lastNames()) == 0 })
	select {
	case <-res.conn.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end at the client")
	}
}

type dialResult struct {
	conn *peer.Conn
	err  error
}

// A request's countdown follows the host's deadline (which moves when the
// host extends it), not the ask timeout counted from its start.
func TestRequestLeftFollowsDeadline(t *testing.T) {
	a := &App{cfg: Config{AskTimeout: 60 * time.Second}, firstSeen: map[int]bool{}}
	now := time.Now()
	p := hostd.Approval{N: 1, Since: now.Add(-50 * time.Second), Deadline: now.Add(25 * time.Second)}
	if r := a.requestOf(p, now); r.Left != 25 {
		t.Fatalf("left %d s, want the deadline's 25", r.Left)
	}
	p.Deadline = time.Time{}
	if r := a.requestOf(p, now); r.Left != 10 {
		t.Fatalf("left %d s without a deadline, want 10", r.Left)
	}
}
