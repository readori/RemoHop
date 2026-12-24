package hostd_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
)

// frontPair is a serving host (as the service is one: a fixed password, and
// it lends its ID) and its front end (as the desktop app is one: only the
// temporary password, and every login is asked about).
type frontPair struct {
	serving, front *hostd.Host
	servingDir     string
	frontDir       string
	asked          chan hostd.Approval
	stopFront      func()
}

const frontFixed = "the-services-own-password"

// generous is a login limiter that does not lock a test out for its wrong
// guesses.
var generous = auth.LimiterConfig{FreeFailures: 1000, GlobalBurst: 1000}

func runHostIn(t *testing.T, cfg hostd.Config) (h *hostd.Host, stop func()) {
	t.Helper()
	cfg.Locals = noLocals
	h, err := hostd.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-done; err != nil {
			t.Errorf("host: %v", err)
		}
	}
	t.Cleanup(stop)
	return h, stop
}

// quickFrontRetry makes front ends attach again at once. Call it before a
// host is started: the hosts of a test stop before the old wait is put back.
func quickFrontRetry(t *testing.T) {
	t.Cleanup(hostd.SetFrontRetry(20 * time.Millisecond))
}

func startFrontPair(t *testing.T) *frontPair {
	t.Helper()
	quickFrontRetry(t)
	p := &frontPair{servingDir: t.TempDir(), frontDir: t.TempDir(), asked: make(chan hostd.Approval, 16)}
	p.serving, _ = runHostIn(t, hostd.Config{Dir: p.servingDir, Listen: "127.0.0.1:0", Password: frontFixed, Front: true, Limiter: generous})
	p.startFront(t)
	return p
}

func (p *frontPair) startFront(t *testing.T) {
	t.Helper()
	p.front, p.stopFront = runHostIn(t, hostd.Config{Dir: p.frontDir, FrontOf: p.servingDir, NoPairing: true,
		OnApproval: func(a hostd.Approval) { p.asked <- a },
		Overrides:  &hostd.Overrides{AskAll: true, TempPasswordOnly: true}})
	waitUntil(t, "the front end is attached", 10*time.Second, func() bool { return p.front.Front().Attached })
}

// login dials the serving host with password, as the device of dir.
func (p *frontPair) login(ctx context.Context, dir, password string) chan dialResult {
	return loginAsync(ctx, p.serving, dir, password)
}

// A client that proves the front end's temporary password on the serving
// host's address is asked about at the front end and served by it; a client
// with the serving host's own password is served by that host, unasked.
func TestFrontEndServesItsPassword(t *testing.T) {
	p := startFrontPair(t)
	ctx := testCtx(t)
	if p.front.Front().ID != p.serving.ID() {
		t.Fatalf("the front end shows ID %q, the serving host has %q", p.front.Front().ID, p.serving.ID())
	}
	temp := p.front.Password()
	if temp == "" || temp == auth.NormalizePassword(frontFixed) {
		t.Fatalf("front end's password %q", temp)
	}

	// The temporary password: asked at the front end, served there.
	clientDir := t.TempDir()
	out := p.login(ctx, clientDir, temp)
	a := nextApproval(t, p.asked)
	id, err := auth.LoadIdentity(clientDir)
	if err != nil {
		t.Fatal(err)
	}
	if a.Identity != auth.Fingerprint(id.Public()) || a.Auth != auth.KindPassword || !a.From.Addr().IsLoopback() {
		t.Fatalf("the front end was asked about %+v", a)
	}
	if len(p.serving.Sessions()) != 0 || len(p.front.Sessions()) != 0 {
		t.Fatal("a session exists before the person answered")
	}
	if err := p.front.Decide(a.N, true); err != nil {
		t.Fatal(err)
	}
	r := result(t, out)
	if r.err != nil {
		t.Fatalf("login with the front end's password: %v", r.err)
	}
	defer r.conn.Close()
	waitUntil(t, "the front end has the session", 10*time.Second, func() bool { return len(p.front.Sessions()) == 1 })
	if n := len(p.serving.Sessions()); n != 0 {
		t.Fatalf("the serving host has %d sessions of its own for the front end's client", n)
	}
	s := p.front.Sessions()[0]
	if !bytes.Equal(s.Auth.ClientKey, id.Public()) || s.Path() != "lan" || !s.Remote.Addr().IsLoopback() {
		t.Fatalf("the front end's session: key %s path %q from %v", auth.Fingerprint(s.Auth.ClientKey), s.Path(), s.Remote)
	}
	// The session works, and it is the front end's: the handler runs there.
	rep, err := probe(t, r.conn)
	if err != nil || !rep.Session {
		t.Fatalf("a service on the relayed session: %+v %v", rep, err)
	}
	// It has no QUIC path of its own to measure, and no datagrams.
	if peer.QUICConn(hostd.ConnOf(s)) != nil {
		t.Fatal("the front end's session shows the local hop as its path")
	}

	// The serving host's own password: its session, and nobody is asked.
	own, err := dialHost(t, p.serving, frontFixed)
	if err != nil {
		t.Fatalf("login with the serving host's password: %v", err)
	}
	defer own.Close()
	waitUntil(t, "the serving host has its session", 10*time.Second, func() bool { return len(p.serving.Sessions()) == 1 })
	if len(p.front.Sessions()) != 1 {
		t.Fatalf("the front end has %d sessions", len(p.front.Sessions()))
	}
	select {
	case a := <-p.asked:
		t.Fatalf("the front end was asked about the serving host's own client: %+v", a)
	default:
	}

	// The front end's owner ends its session with words; the client hears
	// them.
	if err := p.front.Disconnect(s.ID(), "enough for today"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.conn.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the client's session did not end")
	}
	if reason, ok := peer.ClosedByPeer(r.conn); !ok || reason != "enough for today" {
		t.Fatalf("the client heard %q (%v)", reason, ok)
	}
	waitUntil(t, "the front end's session is gone", 10*time.Second, func() bool { return len(p.front.Sessions()) == 0 })
	// The serving host's own session is untouched.
	if _, err := probe(t, own); err != nil {
		t.Fatalf("the serving host's session after the front end's ended: %v", err)
	}
}

// The person at the front end says no, or nothing: the client is refused,
// and no session exists anywhere.
func TestFrontEndRefuses(t *testing.T) {
	p := startFrontPair(t)
	ctx := testCtx(t)
	out := p.login(ctx, t.TempDir(), p.front.Password())
	a := nextApproval(t, p.asked)
	if err := p.front.Decide(a.N, false); err != nil {
		t.Fatal(err)
	}
	if r := result(t, out); auth.CodeOf(r.err) != auth.CodeDenied {
		t.Fatalf("after a no: %v", r.err)
	}
	// A wrong password is nobody's.
	if r := result(t, p.login(ctx, t.TempDir(), "neither-of-the-two")); auth.CodeOf(r.err) != auth.CodeAuthFailed {
		t.Fatalf("a wrong password: %v", r.err)
	}
	if len(p.serving.Sessions()) != 0 || len(p.front.Sessions()) != 0 {
		t.Fatal("a session after refusals")
	}
	select {
	case a := <-p.asked:
		t.Fatalf("asked about a wrong password: %+v", a)
	default:
	}
}

// The serving host follows the front end's password: a replaced password
// stops working, the new one works; and when the front end goes, so do its
// password and its sessions.
func TestFrontEndPasswordFollows(t *testing.T) {
	p := startFrontPair(t)
	ctx := testCtx(t)
	old := p.front.Password()
	if err := p.front.RotatePassword(); err != nil {
		t.Fatal(err)
	}
	now := p.front.Password()
	if now == old {
		t.Fatal("the password did not change")
	}
	// The new password reaches the serving host in a moment.
	var r dialResult
	waitUntil(t, "the new password works", 10*time.Second, func() bool {
		out := p.login(ctx, t.TempDir(), now)
		select {
		case a := <-p.asked:
			p.front.Decide(a.N, true)
			r = result(t, out)
			return r.err == nil
		case r = <-out:
			return false // not known there yet
		}
	})
	defer r.conn.Close()
	if res := result(t, p.login(ctx, t.TempDir(), old)); auth.CodeOf(res.err) != auth.CodeAuthFailed {
		t.Fatalf("the replaced password: %v", res.err)
	}

	// The front end stops (the app is closed): its client is told, and
	// its password is no password any more.
	p.stopFront()
	select {
	case <-r.conn.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the client's session outlived the front end")
	}
	if reason, ok := peer.ClosedByPeer(r.conn); !ok || reason != "host shutting down" {
		t.Fatalf("the client heard %q (%v)", reason, ok)
	}
	waitUntil(t, "the front end's password is refused", 10*time.Second, func() bool {
		return auth.CodeOf(result(t, p.login(ctx, t.TempDir(), now)).err) == auth.CodeAuthFailed
	})
	// The serving host's own password works as ever.
	own, err := dialHost(t, p.serving, frontFixed)
	if err != nil {
		t.Fatalf("the serving host's password after the front end left: %v", err)
	}
	own.Close()

	// A front end that starts again is attached again, with a password of
	// its own.
	p.startFront(t)
	out := p.login(ctx, t.TempDir(), p.front.Password())
	a := nextApproval(t, p.asked)
	p.front.Decide(a.N, true)
	if res := result(t, out); res.err != nil {
		t.Fatalf("login after the front end came back: %v", res.err)
	} else {
		res.conn.Close()
	}
}

// The two-step check of a login with the front end's password is the front
// end's: its secret, checked by it. The serving host's own check is for the
// serving host's password.
func TestFrontEndTwoStepCheck(t *testing.T) {
	quickFrontRetry(t)
	p := &frontPair{servingDir: t.TempDir(), frontDir: t.TempDir(), asked: make(chan hostd.Approval, 16)}
	theirs, own := bytes.Repeat([]byte{0x11, 0x22, 0x33, 0x44}, 5), bytes.Repeat([]byte{0x99, 0x88, 0x77, 0x66}, 5)
	if err := auth.OpenTOTPStore(p.frontDir).Enable(theirs); err != nil {
		t.Fatal(err)
	}
	if err := auth.OpenTOTPStore(p.servingDir).Enable(own); err != nil {
		t.Fatal(err)
	}
	p.serving, _ = runHostIn(t, hostd.Config{Dir: p.servingDir, Listen: "127.0.0.1:0", Password: frontFixed, Front: true, Limiter: generous})
	p.startFront(t)
	ctx := testCtx(t)
	try := func(password, code string) chan dialResult {
		out := make(chan dialResult, 1)
		go func() {
			c, err := dial.Dial(ctx, p.serving.Addr().String(), dial.Options{Dir: t.TempDir(), Password: password, TOTPCode: code, Locals: noLocals})
			out <- dialResult{c, err}
		}()
		return out
	}
	// The serving host's code is not the front end's.
	if r := result(t, try(p.front.Password(), auth.TOTPCode(own, time.Now()))); auth.CodeOf(r.err) != auth.CodeTOTPFailed {
		t.Fatalf("the front end's password with the serving host's code: %v", r.err)
	}
	select {
	case a := <-p.asked:
		t.Fatalf("asked about a login without the right code: %+v", a)
	default:
	}
	out := try(p.front.Password(), auth.TOTPCode(theirs, time.Now()))
	a := nextApproval(t, p.asked)
	p.front.Decide(a.N, true)
	r := result(t, out)
	if r.err != nil {
		t.Fatalf("the front end's password with its code: %v", r.err)
	}
	r.conn.Close()
	// And the serving host's password takes the serving host's code.
	if r := result(t, try(frontFixed, auth.TOTPCode(theirs, time.Now().Add(time.Minute)))); auth.CodeOf(r.err) != auth.CodeTOTPFailed {
		t.Fatalf("the serving host's password with the front end's code: %v", r.err)
	}
	r = result(t, try(frontFixed, auth.TOTPCode(own, time.Now())))
	if r.err != nil {
		t.Fatalf("the serving host's password with its code: %v", r.err)
	}
	r.conn.Close()
}

// A host that lends nothing has no front channel, and a front end without a
// serving host says so and keeps trying.
func TestFrontEndAlone(t *testing.T) {
	quickFrontRetry(t)
	servingDir := t.TempDir()
	serving, _ := runHostIn(t, hostd.Config{Dir: servingDir, Listen: "127.0.0.1:0", Password: frontFixed, Limiter: generous})
	front, _ := runHostIn(t, hostd.Config{Dir: t.TempDir(), FrontOf: servingDir, NoPairing: true,
		Overrides: &hostd.Overrides{AskAll: true, TempPasswordOnly: true}})
	time.Sleep(200 * time.Millisecond)
	if st := front.Front(); st.Attached || st.ID != "" {
		t.Fatalf("attached to a host that lends nothing: %+v", st)
	}
	if r := result(t, loginAsync(testCtx(t), serving, t.TempDir(), front.Password())); auth.CodeOf(r.err) != auth.CodeAuthFailed {
		t.Fatalf("the front end's password on a host that lends nothing: %v", r.err)
	}
	if !strings.Contains(front.Addr().String(), "none") {
		t.Fatalf("a front end has a socket: %v", front.Addr())
	}
}
