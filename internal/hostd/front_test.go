package hostd_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/perm"
	"github.com/readori/RemoHop/internal/wire"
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

// servingDir is a directory for a serving host: a short one, because the
// front channel is a Unix socket in it, whose path has a small limit that
// the temporary directory of a test with a long name passes on macOS.
func servingDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "rh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// quickFrontRetry makes front ends attach again at once. Call it before a
// host is started: the hosts of a test stop before the old wait is put back.
func quickFrontRetry(t *testing.T) {
	t.Cleanup(hostd.SetFrontRetry(20 * time.Millisecond))
}

func startFrontPair(t *testing.T) *frontPair {
	t.Helper()
	quickFrontRetry(t)
	p := &frontPair{servingDir: servingDir(t), frontDir: t.TempDir(), asked: make(chan hostd.Approval, 16)}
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
	p := &frontPair{servingDir: servingDir(t), frontDir: t.TempDir(), asked: make(chan hostd.Approval, 16)}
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
	dir := servingDir(t)
	serving, _ := runHostIn(t, hostd.Config{Dir: dir, Listen: "127.0.0.1:0", Password: frontFixed, Limiter: generous})
	front, _ := runHostIn(t, hostd.Config{Dir: t.TempDir(), FrontOf: dir, NoPairing: true,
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

// svcBulk is a service for the relay tests. It reads what the client sends
// to the end and answers with the hash of it and as many bytes again; with
// "reset" in its request it waits for the client to reset the stream and
// says so on resets; with "call" it opens a stream back to the client.
const svcBulk = "hostdtest-bulk"

var bulkResets = make(chan error, 8)

func init() {
	peer.Handle(svcBulk, func(ctx context.Context, c *peer.Conn, s peer.Stream, req json.RawMessage) error {
		switch string(req) {
		case `"reset"`:
			_, err := io.Copy(io.Discard, s)
			bulkResets <- err
			return nil
		case `"wait"`:
			// Neither reads nor writes: it only waits to hear that the
			// client gave the stream up.
			select {
			case <-s.Context().Done():
				bulkResets <- errors.New("gone")
			case <-time.After(8 * time.Second):
				bulkResets <- nil
			}
			return nil
		case `"call"`:
			back, err := c.Open(ctx, svcBulkBack, nil)
			if err != nil {
				return wire.WriteJSON(s, err.Error())
			}
			defer back.Close()
			var word string
			if err := wire.ReadJSON(back, &word); err != nil {
				return wire.WriteJSON(s, err.Error())
			}
			return wire.WriteJSON(s, "the client said "+word)
		}
		sum := sha256.New()
		n, err := io.Copy(sum, s)
		if err != nil {
			return err
		}
		if _, err := s.Write(sum.Sum(nil)); err != nil {
			return err
		}
		_, err = io.CopyN(s, bulkBytes(2), n)
		return err
	})
	perm.Register(svcBulk, perm.Always)
}

const svcBulkBack = "hostdtest-bulk-back"

// bulkBytes is an endless stream of bytes that depends on seed.
func bulkBytes(seed uint64) io.Reader {
	var key [32]byte
	binary.LittleEndian.PutUint64(key[:], seed)
	return rand.NewChaCha8(key)
}

// What a relayed session carries arrives whole, in both directions, with
// the ends of streams as the peers made them: a clean end, a reset, and a
// stream the host opens towards the client.
func TestFrontEndCarriesStreams(t *testing.T) {
	p := startFrontPair(t)
	ctx := testCtx(t)
	out := p.login(ctx, t.TempDir(), p.front.Password())
	a := nextApproval(t, p.asked)
	p.front.Decide(a.N, true)
	r := result(t, out)
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.conn.Close()

	// Several megabytes each way, on three streams at once: more than
	// every window on the way.
	const size = 6 << 20
	errs := make(chan error, 3)
	for i := range 3 {
		go func() {
			errs <- func() error {
				s, err := r.conn.Open(ctx, svcBulk, nil)
				if err != nil {
					return err
				}
				defer s.Close()
				sum := sha256.New()
				if _, err := io.CopyN(io.MultiWriter(s, sum), bulkBytes(uint64(10+i)), size); err != nil {
					return fmt.Errorf("sending: %w", err)
				}
				if err := s.CloseWrite(); err != nil {
					return err
				}
				got := make([]byte, sha256.Size)
				if _, err := io.ReadFull(s, got); err != nil {
					return fmt.Errorf("reading the hash: %w", err)
				}
				if !bytes.Equal(got, sum.Sum(nil)) {
					return errors.New("the host received other bytes than were sent")
				}
				back, want := sha256.New(), sha256.New()
				n, err := io.Copy(back, s)
				if err != nil || n != size {
					return fmt.Errorf("reading back: %d bytes, %v", n, err)
				}
				io.CopyN(want, bulkBytes(2), size)
				if !bytes.Equal(back.Sum(nil), want.Sum(nil)) {
					return errors.New("the client received other bytes than were sent")
				}
				return nil
			}()
		}()
	}
	for range 3 {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(60 * time.Second):
			t.Fatal("the transfer hangs")
		}
	}

	// A reset by the client reaches the handler as one, not as a clean end.
	s, err := r.conn.Open(ctx, svcBulk, "reset")
	if err != nil {
		t.Fatal(err)
	}
	s.Write([]byte("some bytes"))
	s.Reset()
	select {
	case err := <-bulkResets:
		if err == nil {
			t.Fatal("the client's reset reached the host as a clean end of the stream")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the client's reset did not reach the host")
	}

	// So does a stream the client gives up while the handler neither
	// reads nor writes: the handler learns it at once.
	s, err = r.conn.Open(ctx, svcBulk, "wait")
	if err != nil {
		t.Fatal(err)
	}
	s.Reset()
	select {
	case err := <-bulkResets:
		if err == nil {
			t.Fatal("a handler that waits was not told that the client gave the stream up")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the handler did not return")
	}

	// A stream the host opens reaches the client.
	r.conn.HandleLocal(svcBulkBack, func(_ context.Context, _ *peer.Conn, s peer.Stream, _ json.RawMessage) error {
		return wire.WriteJSON(s, "hello")
	})
	s, err = r.conn.Open(ctx, svcBulk, "call")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var said string
	if err := wire.ReadJSON(s, &said); err != nil || said != "the client said hello" {
		t.Fatalf("a stream from the host to the client: %q %v", said, err)
	}
}

// The front end lends the password its owner set as well as a temporary
// one: what the app shows is what works.
func TestFrontEndOwnPassword(t *testing.T) {
	quickFrontRetry(t)
	const own = "the-owners-own-password"
	p := &frontPair{servingDir: servingDir(t), frontDir: t.TempDir(), asked: make(chan hostd.Approval, 16)}
	p.serving, _ = runHostIn(t, hostd.Config{Dir: p.servingDir, Listen: "127.0.0.1:0", Password: frontFixed, Front: true, Limiter: generous})
	p.front, _ = runHostIn(t, hostd.Config{Dir: p.frontDir, FrontOf: p.servingDir, Password: own,
		OnApproval: func(a hostd.Approval) { p.asked <- a },
		Overrides:  &hostd.Overrides{AskAll: true, TempPasswordOnly: true}})
	waitUntil(t, "the front end is attached", 10*time.Second, func() bool { return p.front.Front().Attached })
	ctx := testCtx(t)
	for range 2 { // a password that lasts: a second login with it works too
		out := p.login(ctx, t.TempDir(), own)
		a := nextApproval(t, p.asked)
		p.front.Decide(a.N, true)
		r := result(t, out)
		if r.err != nil {
			t.Fatalf("login with the front end's own password: %v", r.err)
		}
		r.conn.Close()
	}
	if n := len(p.serving.Sessions()); n != 0 {
		t.Fatalf("the serving host served %d sessions itself", n)
	}
}

// A front end that offers the serving host's own password learns nothing
// from it: a login with that password goes to the front end and its
// question, like a login with any password of the front end's, and not to
// the serving host. (If the serving host kept such a login, whoever may
// attach a front end could offer guesses of the host's password and see
// which login is not handed over, with no failed login to count.) Once the
// front end is gone the password is the serving host's alone again.
func TestFrontEndSamePassword(t *testing.T) {
	quickFrontRetry(t)
	p := &frontPair{servingDir: servingDir(t), frontDir: t.TempDir(), asked: make(chan hostd.Approval, 16)}
	p.serving, _ = runHostIn(t, hostd.Config{Dir: p.servingDir, Listen: "127.0.0.1:0", Password: frontFixed, Front: true, Limiter: generous})
	front, stopFront := runHostIn(t, hostd.Config{Dir: p.frontDir, FrontOf: p.servingDir, Password: frontFixed,
		OnApproval: func(a hostd.Approval) { p.asked <- a },
		Overrides:  &hostd.Overrides{AskAll: true, TempPasswordOnly: true}})
	p.front = front
	waitUntil(t, "the front end is attached", 10*time.Second, func() bool { return front.Front().Attached })
	ctx := testCtx(t)

	out := p.login(ctx, t.TempDir(), frontFixed)
	a := nextApproval(t, p.asked)
	front.Decide(a.N, true)
	r := result(t, out)
	if r.err != nil {
		t.Fatalf("login with the password both have: %v", r.err)
	}
	defer r.conn.Close()
	waitUntil(t, "the front end's session", 5*time.Second, func() bool { return len(front.Sessions()) == 1 })
	if n := len(p.serving.Sessions()); n != 0 {
		t.Fatalf("the serving host kept the login to itself (%d sessions): the front end can tell its password from another", n)
	}

	stopFront()
	waitUntil(t, "the front end's session ends with it", 10*time.Second, func() bool { return r.conn.Context().Err() != nil })
	r2 := result(t, p.login(ctx, t.TempDir(), frontFixed))
	if r2.err != nil {
		t.Fatalf("the serving host's password after the front end left: %v", r2.err)
	}
	defer r2.conn.Close()
	waitUntil(t, "the serving host's own session", 5*time.Second, func() bool { return len(p.serving.Sessions()) == 1 })
	select {
	case a := <-p.asked:
		t.Fatalf("a front end that is gone was asked about %+v", a)
	default:
	}
}

// A session the front end serves leaves nothing behind to come back with: no
// pairing and no restart pairing, on the front end or on the serving host.
// (The app's host pairs nobody; a front end does not either, whatever its
// configuration says, because on macOS and Linux it shares the settings
// folder of the serving host, which would take the pairing.)
func TestFrontEndPairsNobody(t *testing.T) {
	quickFrontRetry(t)
	p := &frontPair{servingDir: servingDir(t), frontDir: t.TempDir(), asked: make(chan hostd.Approval, 16)}
	p.serving, _ = runHostIn(t, hostd.Config{Dir: p.servingDir, Listen: "127.0.0.1:0", Password: frontFixed, Front: true, Limiter: generous})
	// A front end whose configuration forgot to say that it pairs nobody.
	p.front, _ = runHostIn(t, hostd.Config{Dir: p.frontDir, FrontOf: p.servingDir,
		OnApproval: func(a hostd.Approval) { p.asked <- a },
		Overrides:  &hostd.Overrides{AskAll: true, TempPasswordOnly: true}})
	waitUntil(t, "the front end is attached", 10*time.Second, func() bool { return p.front.Front().Attached })
	ctx := testCtx(t)
	out := p.login(ctx, t.TempDir(), p.front.Password())
	a := nextApproval(t, p.asked)
	// Let in without a limit: a limit alone would refuse a pairing.
	p.front.Decide(a.N, true)
	r := result(t, out)
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.conn.Close()
	if pairing, err := hostd.Pair(ctx, r.conn, hostd.PairRequest{Name: "guest"}); err == nil {
		t.Fatalf("the front end's guest was paired: token %s", pairing.TokenID)
	}
	if pairing, err := hostd.PairForRestart(ctx, r.conn); err == nil {
		t.Fatalf("the front end's guest got a restart pairing: token %s", pairing.TokenID)
	}
	for _, h := range []*hostd.Host{p.serving, p.front} {
		toks, err := h.Tokens().List()
		if err != nil {
			t.Fatal(err)
		}
		if len(toks) != 0 {
			t.Fatalf("a host stores %d pairings after the guest's session", len(toks))
		}
	}
}

// The two-step check switched on at the front end counts from that moment:
// until the serving host has heard of it and asks clients for the code, the
// front end lets nobody in on the password alone.
func TestFrontEndTwoStepCheckSwitchedOn(t *testing.T) {
	p := startFrontPair(t)
	ctx := testCtx(t)
	secret := bytes.Repeat([]byte{0x11, 0x22, 0x33, 0x44}, 5)
	if err := auth.OpenTOTPStore(p.frontDir).Enable(secret); err != nil {
		t.Fatal(err)
	}
	// At once, before the serving host can have heard.
	r := result(t, p.login(ctx, t.TempDir(), p.front.Password()))
	if r.err == nil {
		r.conn.Close()
		t.Fatal("in on the password alone after the two-step check was switched on")
	}
	select {
	case a := <-p.asked:
		t.Fatalf("the person was asked about a login without a code: %+v", a)
	default:
	}
	// With the code, once the serving host asks for it.
	waitUntil(t, "a login with the code", 20*time.Second, func() bool {
		out := make(chan dialResult, 1)
		go func() {
			c, err := dial.Dial(ctx, p.serving.Addr().String(), dial.Options{Dir: t.TempDir(), Password: p.front.Password(),
				TOTPCode: auth.TOTPCode(secret, time.Now()), Locals: noLocals})
			out <- dialResult{c, err}
		}()
		select {
		case a := <-p.asked:
			p.front.Decide(a.N, true)
		case r := <-out:
			if r.err == nil {
				t.Fatal("in without the person's answer")
			}
			return false // the serving host asked for no code yet
		case <-time.After(15 * time.Second):
			t.Fatal("the login hangs")
		}
		r := result(t, out)
		if r.err != nil {
			t.Fatalf("login with the code: %v", r.err)
		}
		r.conn.Close()
		return true
	})
}

// A password the front end replaces while a client that proved it is still
// logging in (it is typing its two-step code) is not that client's way in
// any more. The serving host does not hand the client over as one that
// proved the new password, which the front end would have to believe.
func TestFrontEndPasswordReplacedMidLogin(t *testing.T) {
	dir := servingDir(t)
	serving, _ := runHostIn(t, hostd.Config{Dir: dir, Listen: "127.0.0.1:0", Password: frontFixed, Front: true, Limiter: generous})
	var f *hostd.FakeFront
	waitUntil(t, "the front channel", 10*time.Second, func() bool {
		var err error
		f, err = hostd.AttachFakeFront(dir)
		return err == nil
	})
	defer f.Close()
	lent := func() hostd.FrontLent {
		t.Helper()
		select {
		case l := <-f.Lent:
			return l
		case <-time.After(10 * time.Second):
			t.Fatal("the serving host did not answer the offer")
		}
		return hostd.FrontLent{}
	}
	f.CheckCodes(func(string) bool { return true })
	const first, second = "the-first-password", "the-second-password"
	if err := f.Offer(first, 1, true); err != nil {
		t.Fatal(err)
	}
	if l := lent(); !l.OK {
		t.Fatalf("the offer was not accepted: %+v", l)
	}
	ctx := testCtx(t)
	handed := make(chan uint64, 4)
	go func() {
		for {
			gen, err := f.Next(ctx, true)
			if err != nil {
				return
			}
			handed <- gen
		}
	}()
	try := func(password string, atCode func()) dialResult {
		t.Helper()
		out := make(chan dialResult, 1)
		go func() {
			c, err := dial.Dial(ctx, serving.Addr().String(), dial.Options{Dir: t.TempDir(), Password: password, Locals: noLocals,
				TOTP: func(context.Context, dial.TOTPRequest) (string, error) {
					atCode()
					return "123456", nil
				}})
			out <- dialResult{c, err}
		}()
		return result(t, out)
	}
	// The client proved the first password and is asked for its code.
	// Now the front end replaces the password.
	r := try(first, func() {
		if err := f.Offer(second, 2, true); err != nil {
			t.Error(err)
		}
		if l := lent(); !l.OK {
			t.Errorf("the second offer was not accepted: %+v", l)
		}
	})
	if r.err == nil {
		r.conn.Close()
		t.Fatal("in with a password that was replaced before the login ended")
	}
	if auth.CodeOf(r.err) != auth.CodeAuthFailed {
		t.Errorf("refused with %v, want a wrong password", r.err)
	}
	select {
	case gen := <-handed:
		t.Fatalf("handed over as a client that proved offer %d", gen)
	default:
	}
	// The new password is handed over under its own number.
	r = try(second, func() {})
	if r.err != nil {
		t.Fatalf("login with the new password: %v", r.err)
	}
	r.conn.Close()
	select {
	case gen := <-handed:
		if gen != 2 {
			t.Fatalf("handed over as a client that proved offer %d, want 2", gen)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("not handed over")
	}
}

// The front end takes a client only as one that proved the password it
// offers now: under the number of an offer it replaced, or of none, the
// client is refused before anyone is asked.
func TestFrontEndChecksWhatWasProven(t *testing.T) {
	quickFrontRetry(t)
	dir := servingDir(t)
	sv, err := hostd.ListenFakeServing(dir, "123456789")
	if err != nil {
		t.Fatal(err)
	}
	defer sv.Close()
	asked := make(chan hostd.Approval, 4)
	front, _ := runHostIn(t, hostd.Config{Dir: t.TempDir(), FrontOf: dir,
		OnApproval: func(a hostd.Approval) { asked <- a },
		Overrides:  &hostd.Overrides{AskAll: true, TempPasswordOnly: true}})
	offer := func() hostd.FrontOffer {
		t.Helper()
		select {
		case o := <-sv.Offers:
			return o
		case <-time.After(10 * time.Second):
			t.Fatal("the front end offered nothing")
		}
		return hostd.FrontOffer{}
	}
	o := offer()
	if o.Gen == 0 || o.Password != front.Password() {
		t.Fatalf("offer %+v, the front end's password is %q", o, front.Password())
	}
	waitUntil(t, "the front end knows the ID", 10*time.Second, func() bool {
		st := front.Front()
		return st.Attached && st.ID == "123456789"
	})
	id, err := auth.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ctx := testCtx(t)
	refused := func(gen uint64) {
		t.Helper()
		ok, code, err := sv.HandOver(ctx, id.Public(), gen, false)
		if err != nil || ok || code != string(auth.CodeAuthFailed) {
			t.Fatalf("a client under offer %d (the offer in force is another): in %v, code %q, %v", gen, ok, code, err)
		}
		select {
		case a := <-asked:
			t.Fatalf("the person was asked about it: %+v", a)
		default:
		}
	}
	refused(0)
	refused(o.Gen + 1)
	refused(o.Gen - 1)

	type verdict struct {
		ok   bool
		code string
		err  error
	}
	sctx, end := context.WithCancel(ctx)
	defer end()
	out := make(chan verdict, 1)
	go func() {
		ok, code, err := sv.HandOver(sctx, id.Public(), o.Gen, false)
		out <- verdict{ok, code, err}
	}()
	a := nextApproval(t, asked)
	if a.Identity != auth.Fingerprint(id.Public()) {
		t.Errorf("asked about %s", a.Identity)
	}
	front.Decide(a.N, true)
	select {
	case v := <-out:
		if v.err != nil || !v.ok {
			t.Fatalf("a client under the offer in force: %+v", v)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no verdict")
	}
	waitUntil(t, "the session", 10*time.Second, func() bool { return len(front.Sessions()) == 1 })
	end() // the client goes
	waitUntil(t, "the session ends with its client", 10*time.Second, func() bool { return len(front.Sessions()) == 0 })

	// Another password: the old number names nothing any more.
	if err := front.RotatePassword(); err != nil {
		t.Fatal(err)
	}
	o2 := offer()
	if o2.Gen == o.Gen || o2.Password == o.Password || o2.Password != front.Password() {
		t.Fatalf("after a new password: offer %+v, was %+v", o2, o)
	}
	refused(o.Gen)
}
