package desktop

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/signal"
	ua "github.com/readori/RemoHop/internal/unattended"
)

// fakeWindowsService stands in for the Windows unattended-access service,
// which has an identity of its own: its state directory under a ProgramData
// of the test's, where publish writes what it publishes, and set says
// whether it is installed and running. Make it before the app, so that the
// app has stopped when it goes.
func fakeWindowsService(t *testing.T) (publish func(p *ua.Public), set func(installed, running bool)) {
	t.Helper()
	pd := t.TempDir()
	t.Setenv("ProgramData", pd)
	dir := filepath.Join(pd, "RemoHop")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var st svcInfo
	oldOwn, oldAsk := ownServiceIdentity, askService
	ownServiceIdentity = true
	askService = func(context.Context) (svcInfo, string) {
		mu.Lock()
		defer mu.Unlock()
		return st, ""
	}
	forget := func() {
		unattended.mu.Lock()
		unattended.st, unattended.at, unattended.winID = UnattendedState{}, time.Time{}, ""
		unattended.mu.Unlock()
	}
	forget()
	t.Cleanup(func() {
		ownServiceIdentity, askService = oldOwn, oldAsk
		forget()
	})
	publish = func(p *ua.Public) {
		t.Helper()
		path := filepath.Join(dir, ua.PublicFile)
		if p == nil {
			os.Remove(path)
		} else if b, err := json.Marshal(p); err != nil {
			t.Fatal(err)
		} else if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
		unattended.mu.Lock()
		unattended.at = time.Time{} // read again
		unattended.mu.Unlock()
	}
	set = func(installed, running bool) {
		mu.Lock()
		st = svcInfo{Installed: installed, Running: running}
		mu.Unlock()
		unattended.mu.Lock()
		unattended.at = time.Time{}
		unattended.mu.Unlock()
	}
	return publish, set
}

// With the Windows service running, the app shows the service's ID as this
// computer's, as it publishes it, with its online state, and runs no host of
// its own beside it (two IDs, the app's gone when it quits); when the
// service stops the app's host comes back, and goes again when it starts.
func TestWindowsServiceServes(t *testing.T) {
	publish, set := fakeWindowsService(t)
	set(true, true)
	publish(&ua.Public{ID: "123456789", Online: true})
	a, _ := startApp(t, "")
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	in := a.State().Incoming
	if in.Phase != PhaseElsewhere || in.OtherID != "123 456 789" || in.OtherOffline {
		t.Fatalf("with the service running: %+v", in)
	}
	if ownHost(a) {
		t.Fatal("the app runs a host of its own beside the service")
	}
	// This service has no front channel (one from before there was one):
	// the app shows no password that would not work.
	if in.Front || in.Password != "" {
		t.Fatalf("a password is shown that the service does not accept: %+v", in)
	}
	if u := a.UnattendedState(); u.ID != "123 456 789" || !u.Online || u.ServerChanged {
		t.Errorf("unattended access: %+v", u)
	}
	if id := a.Settings().ServiceID; id != "123456789" {
		t.Errorf("the service's ID was not remembered: %q", id)
	}

	// Not connected to its server: said so.
	publish(&ua.Public{ID: "123456789", Signal: "nas.local"})
	if in := a.State().Incoming; !in.OtherOffline {
		t.Errorf("an offline service shows as online: %+v", in)
	}

	set(true, false)
	a.recheckService()
	waitFor(t, "the app's own host", func() bool { return ownHost(a) })
	if in := a.State().Incoming; in.Phase == PhaseElsewhere {
		t.Errorf("still served by a service that stopped: %+v", in)
	}

	set(true, true)
	a.recheckService()
	if in := a.State().Incoming; in.Phase != PhaseElsewhere {
		t.Errorf("the service started again, but: %+v", in)
	}
	if ownHost(a) {
		t.Error("the app's host still runs beside the service")
	}
}

// ownHost reports whether the app runs a host with an ID of its own (not
// the front end of the host that serves the computer, which has none).
func ownHost(a *App) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.host != nil && !a.front
}

// A service from before it published its ID: the ID an administrator step
// last found.
func TestWindowsServiceCachedID(t *testing.T) {
	_, set := fakeWindowsService(t)
	set(true, true)
	a, _ := startApp(t, "")
	a.update(func(s *Settings) { s.ServiceID = "987654321" })
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	if in := a.State().Incoming; in.Phase != PhaseElsewhere || in.OtherID != "987 654 321" {
		t.Fatalf("%+v", in)
	}
	if u := a.UnattendedState(); u.ID != "987 654 321" || u.ServerChanged {
		t.Errorf("unattended access: %+v", u)
	}
}

// Another rendezvous server chosen in the app while the Windows service
// runs: the service keeps the one it was given, and Unattended access says
// so (and offers the update) until it uses the new one.
func TestWindowsServiceServerChanged(t *testing.T) {
	publish, set := fakeWindowsService(t)
	set(true, true)
	publish(&ua.Public{ID: "123456789", Online: true, Signal: "nas.local"})
	a, _ := startApp(t, "")
	if err := a.SetServer(serverCustom, "nas.local"); err != nil {
		t.Fatal(err)
	}
	if u := a.UnattendedState(); u.ServerChanged {
		t.Fatalf("the same server, but: %+v", u)
	}
	if err := a.SetServer(serverCustom, "nas2.local:21116"); err != nil {
		t.Fatal(err)
	}
	if u := a.UnattendedState(); !u.ServerChanged || u.OldServer != "nas.local" {
		t.Errorf("after the server changed: %+v", u)
	}
	publish(&ua.Public{ID: "234567891", Online: true, Signal: "nas2.local:21116"}) // updated
	if u := a.UnattendedState(); u.ServerChanged || u.ID != signal.FormatID("234567891") {
		t.Errorf("after the update: %+v", u)
	}
	if err := a.SetServer(serverNone, ""); err != nil {
		t.Fatal(err)
	}
	if u := a.UnattendedState(); !u.ServerChanged || u.OldServer != "nas2.local:21116" {
		t.Errorf("after choosing no server: %+v", u)
	}

	// Not while it is stopped: what it published may be from before.
	set(true, false)
	if u := a.UnattendedState(); u.ServerChanged {
		t.Errorf("a stopped service: %+v", u)
	}
}

// The Windows service is given the key pinned for the chosen server, and a
// key pinned since (or unpinned) is a change to offer the update for, as
// another server is.
func TestWindowsServicePin(t *testing.T) {
	publish, set := fakeWindowsService(t)
	set(true, true)
	a, _ := startApp(t, "")
	if err := a.SetServer(serverCustom, "nas.local"); err != nil {
		t.Fatal(err)
	}
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pin := auth.EncodeKey(pub)
	if got := strings.Join(serviceSignalArgs(), " "); got != "--signal nas.local" {
		t.Errorf("without a pin: %q", got)
	}
	if err := config.Set(signal.SettingPin, pin); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(serviceSignalArgs(), " "); got != "--signal nas.local --signal-pin "+pin {
		t.Errorf("with a pin: %q", got)
	}

	publish(&ua.Public{ID: "123456789", Online: true, Signal: "nas.local"}) // from before the pin
	if u := a.UnattendedState(); !u.ServerChanged || !u.PinChanged || u.OldServer != "nas.local" {
		t.Errorf("a key pinned since: %+v", u)
	}
	publish(&ua.Public{ID: "123456789", Online: true, Signal: "nas.local", Pin: pin})
	if u := a.UnattendedState(); u.ServerChanged || u.PinChanged {
		t.Errorf("the same server and key: %+v", u)
	}
	if err := config.Set(signal.SettingPin, ""); err != nil {
		t.Fatal(err)
	}
	publish(&ua.Public{ID: "123456789", Online: true, Signal: "nas.local", Pin: pin})
	if u := a.UnattendedState(); !u.ServerChanged || !u.PinChanged {
		t.Errorf("the key unpinned since: %+v", u)
	}

	// No server: no pin either, whatever is set.
	if err := config.Set(signal.SettingPin, pin); err != nil {
		t.Fatal(err)
	}
	if err := a.SetServer(serverNone, ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(serviceSignalArgs(), " "); got != "--no-signal" {
		t.Errorf("without a server: %q", got)
	}
}
