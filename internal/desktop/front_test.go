package desktop

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/dial"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/signal"
)

// With unattended access on (a host that serves the computer from the
// user's settings folder, as the service does on macOS and Linux) and
// "allow others to connect" on, the app shows the computer's one ID and a
// temporary password, as it does alone. A connection made with that password
// is asked about in the app and is the app's session; the service's own
// password connects unasked, as before.
//
// (A short name: the front channel is a Unix socket in the test's settings
// folder, whose path has a small limit on macOS.)
func TestAppIsFrontEnd(t *testing.T) {
	sig := testSignal(t)
	a, _ := startApp(t, sig)
	dir := os.Getenv("REMOHOP_CONFIG_DIR")
	addr, opts, err := signal.Resolve(sig)
	if err != nil {
		t.Fatal(err)
	}
	const servicePassword = "the-unattended-password"
	svc, release, err := hostd.StartExclusive(hostd.Config{Dir: dir, Listen: "127.0.0.1:0", Signal: addr, SignalOptions: opts,
		Password: servicePassword, Control: true, Front: true, NoLANDiscovery: true, NoPortMap: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()
	stopService := func() {
		stop()
		<-done
		release()
	}
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			stopService()
		}
	})
	select {
	case <-svc.Registered():
	case <-time.After(15 * time.Second):
		t.Fatal("the service did not register")
	}

	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the ID and a password", func() bool { return a.State().Incoming.Front })
	in := a.State().Incoming
	if in.Phase != PhaseElsewhere || in.OtherID != signal.FormatID(svc.ID()) || in.ID != "" || in.PasswordMode != "temporary" {
		t.Fatalf("the app's state: %+v", in)
	}
	if len(auth.NormalizePassword(in.Password)) != 8 || auth.NormalizePassword(in.Password) == auth.NormalizePassword(servicePassword) {
		t.Fatalf("the password shown: %q", in.Password)
	}
	if ownHost(a) {
		t.Fatal("the app runs a host with an ID of its own beside the service")
	}

	helper := t.TempDir()
	id, err := auth.LoadIdentity(helper)
	if err != nil {
		t.Fatal(err)
	}
	login := func(password string) chan error {
		out := make(chan error, 1)
		go func() {
			c, err := dial.Dial(ctx, svc.Addr().String(), dial.Options{Dir: helper, Password: password})
			if err == nil {
				t.Cleanup(func() { c.Close() })
			}
			out <- err
		}()
		return out
	}
	wait := func(what string, out chan error) error {
		t.Helper()
		select {
		case err := <-out:
			return err
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: the login hangs", what)
		}
		return nil
	}

	// The temporary password: the app asks, and the session is the app's.
	out := login(in.Password)
	waitFor(t, "the app asks", func() bool { return len(a.State().Incoming.Requests) == 1 })
	req := a.State().Incoming.Requests[0]
	if req.Identity != auth.Fingerprint(id.Public()) || req.Auth != string(auth.KindPassword) {
		t.Errorf("the app asks about %+v", req)
	}
	if err := a.Decide(req.N, true, false, false, false); err != nil {
		t.Fatal(err)
	}
	if err := wait("temporary password", out); err != nil {
		t.Fatalf("login with the password the app shows: %v", err)
	}
	waitFor(t, "the app's session", func() bool { return len(a.State().Incoming.Sessions) == 1 })
	if s := a.State().Incoming.Sessions[0]; s.Identity != auth.Fingerprint(id.Public()) || s.Control || s.Files {
		t.Errorf("the session: %+v", s)
	}
	if n := len(svc.Sessions()); n != 0 {
		t.Fatalf("the service has %d sessions of its own for the app's guest", n)
	}

	// The service's password: nobody is asked, and it is the service's.
	if err := wait("service password", login(servicePassword)); err != nil {
		t.Fatalf("login with the service's password: %v", err)
	}
	waitFor(t, "the service's session", func() bool { return len(svc.Sessions()) == 1 })
	if n := len(a.State().Incoming.Requests); n != 0 {
		t.Fatalf("the app asked about the service's own client (%d requests)", n)
	}
	if n := len(a.State().Incoming.Sessions); n != 1 {
		t.Fatalf("the app lists %d sessions of its own", n)
	}

	// "New" replaces the password: the old one is refused, the new one asks.
	old := in.Password
	if err := a.Regenerate(); err != nil {
		t.Fatal(err)
	}
	now := a.State().Incoming.Password
	if now == old || now == "" {
		t.Fatalf("the password after New: %q (was %q)", now, old)
	}
	waitFor(t, "the old password is refused", func() bool {
		err := wait("old password", login(old))
		if err == nil {
			t.Fatal("the replaced password still connects")
		}
		// Asked about means the service still had the old password.
		for _, r := range a.State().Incoming.Requests {
			a.Decide(r.N, false, false, false, false)
		}
		return auth.CodeOf(err) == auth.CodeAuthFailed
	})

	// Off: the app's guest is gone, and its password with it.
	if err := a.SetIncoming(false); err != nil {
		t.Fatal(err)
	}
	if in := a.State().Incoming; in.Phase != PhaseOff || in.Password != "" || len(in.Sessions) != 0 {
		t.Fatalf("after switching off: %+v", in)
	}
	waitFor(t, "the app's password is refused", func() bool {
		return auth.CodeOf(wait("password of an app that is off", login(now))) == auth.CodeAuthFailed
	})
	if err := wait("service password", login(servicePassword)); err != nil {
		t.Fatalf("the service's password after the app switched off: %v", err)
	}

	// On again while the service runs: attached again. And when the
	// service is gone for good the page says so instead of showing a
	// password that would not work.
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the ID and a password again", func() bool { return a.State().Incoming.Front })
	stopped = true
	stopService()
	waitFor(t, "no password without the service", func() bool {
		in := a.State().Incoming
		return !in.Front && in.Password == ""
	})

	// Nobody serves the computer now: the app does again, with an ID of
	// its own.
	a.recheckService()
	waitFor(t, "the app's own host", func() bool {
		in := a.State().Incoming
		return ownHost(a) && in.Phase == PhaseReady && in.ID != "" && in.Password != ""
	})
}
