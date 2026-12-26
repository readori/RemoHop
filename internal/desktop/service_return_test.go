package desktop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
)

// serviceServes writes the status file of a service that serves the computer
// from dir (another live process: the test's parent stands in), or removes
// it.
func serviceServes(t *testing.T, dir string, on bool) {
	t.Helper()
	p := filepath.Join(dir, "host.json")
	if !on {
		if err := os.Remove(p); err != nil {
			t.Error(err)
		}
		return
	}
	b, err := json.Marshal(hostd.Status{PID: os.Getppid(), ID: "555666777", Online: true})
	if err != nil {
		t.Error(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Error(err)
	}
}

func appPhase(a *App) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.phase
}

// appServes reports whether the app serves the computer itself.
func appServes(a *App) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.host != nil && !a.front
}

// A service that is being restarted is waited for. The app used to serve the
// computer at once, and the service, which found it taken, ended and was
// started again every ten seconds for as long as the app ran.
func TestServiceIsWaitedFor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("macOS and Linux")
	}
	f := fakeUserService(t)
	a, _ := startApp(t, "")
	mine := svcInfo{Installed: true, Running: true, ConfigDir: a.dir}
	f.is(mine)
	serviceServes(t, a.dir, true)
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	if appPhase(a) != PhaseElsewhere {
		t.Fatalf("phase %q beside a service that runs", appPhase(a))
	}

	// Restarted: gone, and back a moment later.
	serviceComes = 10 * time.Second
	starting := mine
	starting.Running, starting.Starting = false, true
	f.is(starting)
	serviceServes(t, a.dir, false)
	done := make(chan struct{})
	go func() { defer close(done); a.recheckService() }()
	time.Sleep(400 * time.Millisecond)
	if appServes(a) {
		t.Fatal("the app serves the computer while its service is being started")
	}
	serviceServes(t, a.dir, true)
	<-done
	if appPhase(a) != PhaseElsewhere {
		t.Fatalf("phase %q after the service came back", appPhase(a))
	}

	// Switched off while it waits: it stays off.
	serviceServes(t, a.dir, false)
	done = make(chan struct{})
	go func() { defer close(done); a.recheckService() }()
	waitFor(t, "waiting", func() bool { return appPhase(a) == PhaseStarting })
	if err := a.SetIncoming(false); err != nil {
		t.Fatal(err)
	}
	<-done
	if appServes(a) || appPhase(a) != PhaseOff {
		t.Fatalf("phase %q after incoming connections were switched off", appPhase(a))
	}

	// One that does not come up does not leave the computer unserved.
	serviceComes = 200 * time.Millisecond
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	if !appServes(a) {
		t.Fatalf("phase %q, and nobody serves the computer", appPhase(a))
	}
	if got := f.commands(); len(got) != 0 {
		t.Errorf("the service was given %q", got)
	}
}

// A service that is stopped, or somebody else's, is not waited for.
func TestStoppedServiceIsNotWaitedFor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("macOS and Linux")
	}
	f := fakeUserService(t)
	a, _ := startApp(t, "")
	serviceComes = time.Minute
	for _, si := range []svcInfo{
		{},
		{Installed: true, ConfigDir: a.dir},
		{Installed: true, Running: true, ConfigDir: t.TempDir()},
	} {
		f.is(si)
		start := time.Now()
		if err := a.SetIncoming(true); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); !appServes(a) || d > 20*time.Second {
			t.Errorf("%+v: the app serves %v after %v", si, appServes(a), d)
		}
		a.recheckService()
		if got := f.commands(); len(got) != 0 || !appServes(a) {
			t.Errorf("%+v: the service was given %q, the app serves %v", si, got, appServes(a))
		}
		if err := a.SetIncoming(false); err != nil {
			t.Fatal(err)
		}
	}
}

// The app gives the computer back to its service, which cannot start while
// the app has it: not under a connection, with the same temporary password,
// and not again and again when the service does not come up.
func TestComputerIsGivenBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("macOS and Linux")
	}
	f := fakeUserService(t)
	var ahead atomic.Int64
	a, _ := startApp(t, "", func(c *Config) {
		c.Now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	})
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	f.is(svcInfo{Installed: true, Starting: true, ConfigDir: a.dir})
	h, err := a.running()
	if err != nil {
		t.Fatal(err)
	}
	password, _ := h.TempPassword()

	for _, x := range []activity{{Incoming: 1}, {Requests: 1}, {Busy: "unattended"}} {
		a.testActivity = func() activity { return x }
		a.recheckService()
		if got := f.commands(); len(got) != 0 || !appServes(a) {
			t.Fatalf("%+v: the service was given %q, the app serves %v", x, got, appServes(a))
		}
	}
	a.testActivity = nil

	// The service does not come up.
	restart := []string{"restart"}
	for i, want := range [][]string{restart, nil} {
		a.recheckService()
		if got := f.commands(); !slices.Equal(got, want) || !appServes(a) {
			t.Fatalf("look %d: the service was given %q, want %q; the app serves %v", i, got, want, appServes(a))
		}
	}
	ahead.Store(int64(giveBackAgain + time.Minute))

	// Now it does.
	f.mu.Lock()
	f.onRun = func(string) {
		if _, err := os.Stat(filepath.Join(a.dir, "host.json")); err == nil {
			t.Error("the service is started while the app still serves the computer")
		}
		serviceServes(t, a.dir, true)
	}
	f.mu.Unlock()
	a.recheckService()
	if got := f.commands(); !slices.Equal(got, restart) || appPhase(a) != PhaseElsewhere {
		t.Fatalf("the service was given %q, phase %q", got, appPhase(a))
	}
	if h, err = a.running(); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.TempPassword(); got != password {
		t.Error("the temporary password changed")
	}
	ahead.Store(int64(3 * giveBackAgain))
	a.recheckService()
	if got := f.commands(); len(got) != 0 {
		t.Errorf("the service that serves was given %q", got)
	}
}
