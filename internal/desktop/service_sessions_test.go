package desktop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/signal"
	ua "github.com/readori/RemoHop/internal/unattended"
)

// sessionHooks records what the shell is told about who is connected.
type sessionHooks struct {
	mu        sync.Mutex
	names     [][]string
	connected []string
}

func (h *sessionHooks) set(a *App) {
	a.SetHooks(Hooks{
		Sessions:  func(n []string) { h.mu.Lock(); h.names = append(h.names, slices.Clone(n)); h.mu.Unlock() },
		Connected: func(n string) { h.mu.Lock(); h.connected = append(h.connected, n); h.mu.Unlock() },
	})
}

func (h *sessionHooks) last() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.names) == 0 {
		return nil
	}
	return h.names[len(h.names)-1]
}

func (h *sessionHooks) told() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.connected)
}

// With unattended access on (Windows), the service serves the computer and
// asks nobody: it used to connect a device without a word to the person at
// the computer, as the banner and the tray followed only the app's own
// host, which is off then. The app now says who connected through the
// service (once each), keeps the "being controlled" banner up while they
// are, and takes it down when they leave.
func TestServiceSessionsAreTold(t *testing.T) {
	publish, set := fakeWindowsService(t)
	set(true, true)
	publish(&ua.Public{ID: "123456789", Online: true})
	a, _ := startApp(t, "")
	var h sessionHooks
	h.set(a)
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	if in := a.State().Incoming; in.Phase != PhaseElsewhere || len(in.ServiceSessions) != 0 {
		t.Fatalf("before anyone connects: %+v", in)
	}

	since := time.Now().Add(-5 * time.Second).Unix()
	publish(&ua.Public{ID: "123456789", Online: true, Sessions: []ua.PublicSession{{Name: "Ann's laptop", Identity: "ab12:cd34", Since: since}}})
	waitFor(t, "the device that connected through the service is told", func() bool { return len(h.told()) == 1 })
	if got := h.told(); got[0] != "Ann's laptop" {
		t.Errorf("told %q", got)
	}
	waitFor(t, "the banner's names", func() bool { return slices.Equal(h.last(), []string{"Ann's laptop"}) })
	in := a.State().Incoming
	if len(in.ServiceSessions) != 1 || in.ServiceSessions[0].Label != "Ann's laptop" || in.ServiceSessions[0].Seconds < 5 || in.ServiceSessions[0].ID == "" {
		t.Errorf("state: %+v", in.ServiceSessions)
	}
	if len(in.Sessions) != 0 {
		t.Errorf("listed as a session of the app's own host: %+v", in.Sessions)
	}

	// A second device, and some the service did not name: told once each.
	publish(&ua.Public{ID: "123456789", Online: true, More: 2, Sessions: []ua.PublicSession{
		{Name: "Ann's laptop", Identity: "ab12:cd34", Since: since}, {Name: "Bob", Identity: "ef56", Since: since + 3}}})
	waitFor(t, "the second device", func() bool { return len(h.told()) == 2 })
	waitFor(t, "four names", func() bool { return len(h.last()) == 4 })
	time.Sleep(1500 * time.Millisecond)
	if got := h.told(); len(got) != 2 || got[1] != "Bob" {
		t.Errorf("told %q, want each device once", got)
	}

	// Everyone left: the banner goes. The same device again is told again.
	publish(&ua.Public{ID: "123456789", Online: true})
	waitFor(t, "nobody connected", func() bool { return len(h.last()) == 0 && len(a.State().Incoming.ServiceSessions) == 0 })
	publish(&ua.Public{ID: "123456789", Online: true, Sessions: []ua.PublicSession{{Name: "Ann's laptop", Identity: "ab12:cd34", Since: time.Now().Unix()}}})
	waitFor(t, "the device that came back", func() bool { return len(h.told()) == 3 })
}

// A program that controls this computer with single commands connects for
// each of them, for a fraction of a second: the banner and the tray say
// nothing of those. One that stays is told once it has been there for
// briefSession.
func TestBriefSessionsAreNotTold(t *testing.T) {
	a, _ := startApp(t, "")
	var h sessionHooks
	h.set(a)
	write := func(clients ...hostd.SessionStatus) {
		t.Helper()
		b, err := json.Marshal(hostd.Status{PID: os.Getppid(), ID: "555666777", Online: true, Clients: clients})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(a.dir, "host.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	client := func(since time.Time) hostd.SessionStatus {
		return hostd.SessionStatus{Device: "Helper", Identity: "ab12:cd34", Since: since}
	}
	write()
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "served elsewhere", func() bool { return a.State().Incoming.Phase == PhaseElsewhere })

	// Five commands, one after the other: listed, never told.
	for range 5 {
		write(client(time.Now()))
		waitFor(t, "the list of connections", func() bool {
			l := a.State().Incoming.ServiceSessions
			return len(l) == 1 && l[0].Brief
		})
		write()
		waitFor(t, "the end of it", func() bool { return len(a.State().Incoming.ServiceSessions) == 0 })
	}
	if got := h.told(); len(got) != 0 || len(h.last()) != 0 {
		t.Fatalf("told of connections that were gone at once: %q, the banner %q", got, h.last())
	}

	since := time.Now()
	write(client(since))
	waitFor(t, "the one that stays", func() bool { return len(h.told()) == 1 && slices.Equal(h.last(), []string{"Helper"}) })
	if d := time.Since(since); d < briefSession {
		t.Errorf("told after %v, want %v at least", d, briefSession)
	}
	if l := a.State().Incoming.ServiceSessions; len(l) != 1 || l[0].Brief {
		t.Errorf("the state then: %+v", l)
	}
	write()
	waitFor(t, "nobody connected", func() bool { return len(h.last()) == 0 })
}

func TestBrief(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		age  time.Duration
		want bool
	}{{0, true}, {briefSession - 1, true}, {briefSession, false}, {time.Hour, false}, {-time.Hour, false}} {
		if got := brief(now, now.Add(-c.age)); got != c.want {
			t.Errorf("brief after %v = %v", c.age, got)
		}
	}
	if brief(now, time.Time{}) {
		t.Error("a connection without a time counts as brief")
	}
}

// macOS and Linux: the service (or `remohop host` in a terminal) is the
// user's own and uses the app's settings folder; the app reads who is
// connected from its status file.
func TestElsewhereSessionsAreTold(t *testing.T) {
	a, _ := startApp(t, "")
	var h sessionHooks
	h.set(a)
	write := func(clients ...hostd.SessionStatus) {
		t.Helper()
		// Another live process's host: the test's parent stands in.
		b, err := json.Marshal(hostd.Status{PID: os.Getppid(), ID: "555666777", Online: true, Clients: clients})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(a.dir, "host.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "served elsewhere", func() bool { return a.State().Incoming.Phase == PhaseElsewhere })

	write(hostd.SessionStatus{Peer: "key ab12:cd34", Device: "Bob's Mac", Identity: "ab12:cd34", Since: time.Now().Add(-3 * time.Second)},
		hostd.SessionStatus{Peer: "key ef56:0000", Identity: "ef56:0000", Since: time.Now()})
	waitFor(t, "both devices told", func() bool { return len(h.told()) == 2 })
	if got := h.told(); !slices.Contains(got, "Bob's Mac") || !slices.Contains(got, "ef56:0000") {
		t.Errorf("told %q", got)
	}
	waitFor(t, "the banner's names", func() bool { return len(h.last()) == 2 })
	write()
	waitFor(t, "nobody connected", func() bool { return len(h.last()) == 0 })
}

// The host that serves this computer had not registered yet when the app
// found it (the app and the service start together at login, or the
// network was not up): its status file has no ID. A host from before the
// app could add its password to it says nothing more to the app, so the
// app reads the ID from the file once it is there, and the pages follow.
func TestElsewhereIDComesLater(t *testing.T) {
	a, _ := startApp(t, "")
	write := func(id string) {
		t.Helper()
		// Another live process's host: the test's parent stands in.
		b, err := json.Marshal(hostd.Status{PID: os.Getppid(), ID: id, Online: id != ""})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(a.dir, "host.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("")
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "served elsewhere", func() bool { return a.State().Incoming.Phase == PhaseElsewhere })
	if in := a.State().Incoming; in.OtherID != "" {
		t.Fatalf("OtherID = %q of a host that has not registered", in.OtherID)
	}
	// What the app has to tell from before settles; then the ID arrives.
	time.Sleep(1200 * time.Millisecond)
	ch, cancel := a.Subscribe()
	defer cancel()
	for len(ch) > 0 {
		<-ch
	}
	write("555666777")
	waitFor(t, "the other host's ID", func() bool { return a.State().Incoming.OtherID == "555 666 777" })
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("the pages were not told that the other host has an ID now")
	}
}

// Whoever is the first to see that the other host has an ID now tells the
// pages: one may have been drawn a moment before, from the last look. Only
// watchSessions told them, and only when it had itself seen the host
// without an ID; a page kept showing "ID ?" when it had not.
func TestElsewhereIDIsToldByWhoSeesIt(t *testing.T) {
	var ahead atomic.Int64
	a, _ := startApp(t, "", func(c *Config) {
		c.Now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	})
	serve := func(id string) {
		t.Helper()
		b, err := json.Marshal(hostd.Status{PID: os.Getppid(), ID: id, Online: id != ""})
		if err != nil {
			t.Fatal(err)
		}
		if err := config.WriteFileAtomic(filepath.Join(a.dir, "host.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	serve("")
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "served elsewhere", func() bool { return a.State().Incoming.Phase == PhaseElsewhere })
	for i, id := range []string{"555666777", "", "555666777"} {
		time.Sleep(300 * time.Millisecond) // what is told of the last step
		ch, cancel := a.Subscribe()
		serve(id)
		ahead.Add(int64(2 * time.Second))
		in := a.State().Incoming
		if want := signal.FormatID(id); id != "" && in.OtherID != want || id == "" && in.OtherID != "" {
			t.Fatalf("step %d: OtherID %q, want %q", i, in.OtherID, want)
		}
		if len(ch) == 0 {
			t.Fatalf("step %d: the pages were not told", i)
		}
		cancel()
	}
}
