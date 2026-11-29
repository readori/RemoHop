package hostd_test

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
)

// The connection lifecycle at the host daemon that every host kind is
// built on (remohop host, the desktop app's host, the phone's host mode):
// what the owner is asked, what the client is told, and that nothing is
// left waiting. The gateway and the page are covered in internal/mobile
// and internal/web; these are the host's half of the same scenarios.

// askHost is a host that asks its owner about every login, with the
// approvals it was asked about on a channel.
func askHost(t *testing.T, ask time.Duration) (*hostd.Host, chan hostd.Approval) {
	t.Helper()
	asked := make(chan hostd.Approval, 16)
	h := startHost(t, hostd.Config{AskTimeout: ask, OnApproval: func(a hostd.Approval) { asked <- a },
		Overrides: &hostd.Overrides{AskAll: true}})
	return h, asked
}

type dialResult struct {
	conn *peer.Conn
	err  error
}

// loginAsync dials h as the device whose identity lives in dir.
func loginAsync(ctx context.Context, h *hostd.Host, dir, password string) chan dialResult {
	out := make(chan dialResult, 1)
	go func() {
		c, err := dial.Dial(ctx, h.Addr().String(), dial.Options{Dir: dir, Password: password, Locals: noLocals})
		out <- dialResult{c, err}
	}()
	return out
}

func nextApproval(t *testing.T, asked chan hostd.Approval) hostd.Approval {
	t.Helper()
	select {
	case a := <-asked:
		return a
	case <-time.After(10 * time.Second):
		t.Fatal("nobody was asked")
	}
	return hostd.Approval{}
}

func result(t *testing.T, out chan dialResult) dialResult {
	t.Helper()
	select {
	case r := <-out:
		return r
	case <-time.After(15 * time.Second):
		t.Fatal("the login hangs")
	}
	return dialResult{}
}

func waitUntil(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(d); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// A client that gives up while its owner is being asked (the page's
// Cancel, the app closed) takes its request off the owner's screen at
// once, and an answer that comes afterwards is refused rather than letting
// anything in.
func TestLifecycleClientGivesUpMidApproval(t *testing.T) {
	h, asked := askHost(t, 30*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	out := loginAsync(ctx, h, t.TempDir(), h.Password())
	a := nextApproval(t, asked)
	if len(h.Pending()) != 1 {
		t.Fatalf("pending %+v", h.Pending())
	}
	cancel()
	if r := result(t, out); r.err == nil {
		r.conn.Close()
		t.Fatal("a canceled login connected")
	}
	waitUntil(t, "the request to leave the owner's screen", 3*time.Second, func() bool { return len(h.Pending()) == 0 })
	if err := h.Decide(a.N, true); err == nil {
		t.Fatal("an answer to a request whose client left was taken")
	}
	if n := len(h.Sessions()); n != 0 {
		t.Fatalf("%d sessions after the client gave up", n)
	}
}

// An answer after the request timed out is refused, and the client was
// told no at the deadline, not left waiting.
func TestLifecycleLateAnswer(t *testing.T) {
	h, asked := askHost(t, 500*time.Millisecond)
	out := loginAsync(testCtx(t), h, t.TempDir(), h.Password())
	a := nextApproval(t, asked)
	r := result(t, out)
	if auth.CodeOf(r.err) != auth.CodeDenied {
		t.Fatalf("unanswered login: %v", r.err)
	}
	if err := h.Decide(a.N, true); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("late answer: %v", err)
	}
	if len(h.Pending()) != 0 || len(h.Sessions()) != 0 {
		t.Fatalf("after a late answer: pending %d, sessions %d", len(h.Pending()), len(h.Sessions()))
	}
}

// Two requests at once, from the same device or from two: each is its own
// request with its own number; a bare answer is refused while two wait (it
// could land on the wrong one), and each answer reaches exactly the login
// it names.
func TestLifecycleTwoRequestsAtOnce(t *testing.T) {
	for _, same := range []bool{true, false} {
		t.Run(map[bool]string{true: "same device", false: "two devices"}[same], func(t *testing.T) {
			h, asked := askHost(t, 20*time.Second)
			d1, d2 := t.TempDir(), t.TempDir()
			if same {
				d2 = d1
			}
			out1 := loginAsync(testCtx(t), h, d1, h.Password())
			a1 := nextApproval(t, asked)
			out2 := loginAsync(testCtx(t), h, d2, h.Password())
			a2 := nextApproval(t, asked)
			if a1.N == a2.N || (a1.Identity == a2.Identity) != same {
				t.Fatalf("requests %+v and %+v", a1, a2)
			}
			if err := h.Decide(0, true); err == nil {
				t.Fatal("a bare answer was taken while two requests wait")
			}
			if err := h.Decide(a2.N, false); err != nil {
				t.Fatal(err)
			}
			if r := result(t, out2); auth.CodeOf(r.err) != auth.CodeDenied {
				t.Fatalf("the denied one: %v", r.err)
			}
			if p := h.Pending(); len(p) != 1 || p[0].N != a1.N {
				t.Fatalf("still waiting: %+v", p)
			}
			if err := h.Decide(0, true); err != nil {
				t.Fatalf("a bare answer with one request left: %v", err)
			}
			r := result(t, out1)
			if r.err != nil {
				t.Fatal(r.err)
			}
			defer r.conn.Close()
			if ss := h.Sessions(); len(ss) != 1 || auth.Fingerprint(ss[0].Auth.ClientKey) != a1.Identity {
				t.Fatalf("sessions %d", len(ss))
			}
		})
	}
}

// View only, then Request control: allowed widens the session's limit,
// denied keeps it and holds off a new request for a moment; the owner can
// take control away again mid-session; ending the session at the host tells
// the client it was the owner (no reconnection).
func TestLifecycleAccessRevokeEnd(t *testing.T) {
	h, asked := askHost(t, 5*time.Second)
	out := loginAsync(testCtx(t), h, t.TempDir(), h.Password())
	a := nextApproval(t, asked)
	if err := h.DecideWith(a.N, true, []perm.Feature{perm.Screen}); err != nil {
		t.Fatal(err)
	}
	r := result(t, out)
	if r.err != nil {
		t.Fatal(r.err)
	}
	conn := r.conn
	defer conn.Close()
	sess := h.Sessions()[0]
	input := func() bool {
		all, fs := sess.Features()
		return all || slices.Contains(fs, perm.Input)
	}
	if input() {
		t.Fatal("a view-only login has input")
	}

	// Denied: no input, and a second request at once is held off.
	reply := make(chan error, 1)
	go func() { _, err := hostd.RequestAccess(testCtx(t), conn, []perm.Feature{perm.Input}); reply <- err }()
	q := nextApproval(t, asked)
	if q.Session != sess.ID() || !slices.Equal(q.Access, []perm.Feature{perm.Input}) {
		t.Fatalf("access request %+v", q)
	}
	h.Decide(q.N, false)
	if err := <-reply; err == nil || input() {
		t.Fatalf("denied request: %v, input %v", err, input())
	}
	if _, err := hostd.RequestAccess(testCtx(t), conn, []perm.Feature{perm.Input}); err == nil || len(asked) != 0 {
		t.Fatalf("asking again right after a refusal: %v", err)
	}

	// Nobody answers: refused at the deadline, not left hanging.
	time.Sleep(10*time.Second + 100*time.Millisecond) // the cooldown after a refusal
	go func() { _, err := hostd.RequestAccess(testCtx(t), conn, []perm.Feature{perm.Input}); reply <- err }()
	nextApproval(t, asked)
	select {
	case err := <-reply:
		if err == nil || !strings.Contains(err.Error(), "nobody answered") {
			t.Fatalf("unanswered access request: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("an unanswered access request hangs")
	}

	// Allowed.
	go func() { _, err := hostd.RequestAccess(testCtx(t), conn, []perm.Feature{perm.Input}); reply <- err }()
	h.Decide(nextApproval(t, asked).N, true)
	if err := <-reply; err != nil || !input() {
		t.Fatalf("allowed request: %v, input %v", err, input())
	}

	// Taken away again by the owner.
	if err := h.SetSessionFeatures(sess.ID(), false, []perm.Feature{perm.Screen}); err != nil {
		t.Fatal(err)
	}
	if input() {
		t.Fatal("control taken away, but the session keeps input")
	}

	// The owner ends it: the client learns it was on purpose.
	if err := h.Disconnect(sess.ID(), hostd.ReasonDisconnectedAtHost); err != nil {
		t.Fatal(err)
	}
	select {
	case <-conn.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
	if reason, ok := peer.ClosedByPeer(conn); !ok || !hostd.OwnerEnded(reason) {
		t.Fatalf("closed by the host with %q (%v), want an owner's reason", reason, ok)
	}
	waitUntil(t, "no sessions", 5*time.Second, func() bool { return len(h.Sessions()) == 0 })
}

// An access request whose session ends while the owner is asked leaves
// the owner's screen with it.
func TestLifecycleAccessRequestSessionEnds(t *testing.T) {
	h, asked := askHost(t, 20*time.Second)
	out := loginAsync(testCtx(t), h, t.TempDir(), h.Password())
	if err := h.DecideWith(nextApproval(t, asked).N, true, []perm.Feature{perm.Screen}); err != nil {
		t.Fatal(err)
	}
	r := result(t, out)
	if r.err != nil {
		t.Fatal(r.err)
	}
	go hostd.RequestAccess(testCtx(t), r.conn, []perm.Feature{perm.Input})
	nextApproval(t, asked)
	r.conn.Close()
	waitUntil(t, "the access request to leave the owner's screen", 5*time.Second, func() bool { return len(h.Pending()) == 0 })
}

// The host restarts (a new process, the same identity and address): a
// client that pinned its key logs in again, with its pairing token; the
// sessions of the old process ended with a reason that is not an owner's,
// so clients reconnect.
func TestLifecycleHostRestart(t *testing.T) {
	dir, clientDir := t.TempDir(), t.TempDir()
	run := func(listen string) (*hostd.Host, func(), error) {
		h, err := hostd.New(hostd.Config{Dir: dir, Listen: listen, Locals: noLocals, Password: "restart-password-1"})
		if err != nil {
			return nil, nil, err
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- h.Run(ctx) }()
		return h, func() { cancel(); <-done }, nil
	}
	h, stop, err := run("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := h.Addr().String()
	conn, err := dial.Dial(testCtx(t), addr, dial.Options{Dir: clientDir, Password: "restart-password-1", Locals: noLocals})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := hostd.Pair(testCtx(t), conn, hostd.PairRequest{Name: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	if err := dial.SavePairing(dial.InfoOf(conn), tok, "", clientDir); err != nil {
		t.Fatal(err)
	}
	key := h.PublicKey()
	stop()
	select {
	case <-conn.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the session outlived its host")
	}
	if reason, _ := peer.ClosedByPeer(conn); hostd.OwnerEnded(reason) {
		t.Fatalf("a host that stops ends sessions as its owner would (%q): clients would not come back", reason)
	}

	// Same port, as a restarted service has.
	var h2 *hostd.Host
	for i := 0; ; i++ {
		var stop2 func()
		if h2, stop2, err = run(addr); err == nil {
			t.Cleanup(stop2)
			break
		}
		if i == 20 {
			t.Fatalf("the restarted host could not take its address: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !h2.PublicKey().Equal(key) {
		t.Fatal("the restarted host has another identity")
	}
	again, err := dial.Dial(testCtx(t), addr, dial.Options{Dir: clientDir, Locals: noLocals})
	if err != nil {
		t.Fatalf("the paired client after the restart: %v", err)
	}
	defer again.Close()
	if info := dial.InfoOf(again); info.Auth != auth.KindToken {
		t.Fatalf("logged in with %s, want the pairing", info.Auth)
	}
}

// Sessions that end leave no goroutines behind: a host that serves a
// phone all day sees hundreds of logins.
func TestLifecycleNoGoroutineLeak(t *testing.T) {
	h, asked := askHost(t, 5*time.Second)
	dir := t.TempDir()
	cycle := func(allow bool, cancelMid bool) {
		ctx, cancel := context.WithCancel(testCtx(t))
		defer cancel()
		out := loginAsync(ctx, h, dir, h.Password())
		a := nextApproval(t, asked)
		switch {
		case cancelMid:
			cancel()
		default:
			h.Decide(a.N, allow)
		}
		r := result(t, out)
		if r.err == nil {
			hostd.RequestAccess(ctx, r.conn, []perm.Feature{perm.Input})
			r.conn.Close()
		}
	}
	settle := func() int {
		waitUntil(t, "sessions to end", 10*time.Second, func() bool { return len(h.Sessions()) == 0 && len(h.Pending()) == 0 })
		n := 0
		for i := 0; i < 50; i++ {
			runtime.GC()
			time.Sleep(20 * time.Millisecond)
			n = runtime.NumGoroutine()
		}
		return n
	}
	cycle(true, false) // warm up: the first login starts what lives as long as the host
	before := settle()
	for i := 0; i < 6; i++ {
		cycle(i%3 == 0, i%3 == 2)
	}
	after := settle()
	if after > before+4 {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		stacks := string(buf[:n])
		// Only the first lines of each, for the test log.
		var heads []string
		for _, g := range strings.Split(stacks, "\n\n") {
			lines := strings.SplitN(g, "\n", 4)
			heads = append(heads, strings.Join(lines[:min(len(lines), 3)], " | "))
		}
		t.Fatalf("%d goroutines before six logins, %d after:\n%s", before, after, strings.Join(heads, "\n"))
	}
}
