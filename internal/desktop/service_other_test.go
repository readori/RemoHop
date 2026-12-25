package desktop

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/localui"
	"github.com/readori/RemoHop/internal/signal"
)

// userService stands in for the background service of macOS and Linux: what
// `remohop service status` says about it, and the commands the app gives it.
type userService struct {
	mu  sync.Mutex
	st  svcInfo
	ran []string
	// onRun, when set, is what a command does.
	onRun func(cmd string)
}

func fakeUserService(t *testing.T) *userService {
	t.Helper()
	f := &userService{}
	oldOwn, oldAsk, oldRun, oldWait := ownServiceIdentity, askService, runService, serviceComes
	ownServiceIdentity, serviceComes = false, 300*time.Millisecond
	askService = func(context.Context) (svcInfo, string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.st, ""
	}
	runService = func(_ context.Context, args ...string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.ran = append(f.ran, strings.Join(args, " "))
		if f.onRun != nil {
			f.onRun(f.ran[len(f.ran)-1])
		}
		return nil
	}
	forgetUnattended()
	t.Cleanup(func() {
		ownServiceIdentity, askService, runService, serviceComes = oldOwn, oldAsk, oldRun, oldWait
		forgetUnattended()
	})
	return f
}

// forgetUnattended drops what the app last read about the service.
func forgetUnattended() {
	unattended.mu.Lock()
	unattended.st, unattended.at, unattended.err = UnattendedState{}, time.Time{}, ""
	unattended.mu.Unlock()
}

// is sets what the service says about itself from now on.
func (f *userService) is(st svcInfo) {
	f.mu.Lock()
	f.st = st
	f.mu.Unlock()
	forgetUnattended()
}

// commands returns the commands given since the last call.
func (f *userService) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.ran
	f.ran = nil
	return r
}

// defaultFolderApp is an App on the user's own settings folder, in a home
// directory made for the test.
func defaultFolderApp(t *testing.T) *App {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	t.Setenv("AppData", filepath.Join(home, "AppData"))
	t.Setenv("REMOHOP_CONFIG_DIR", "")
	if runtime.GOOS == "darwin" {
		if err := os.MkdirAll(filepath.Join(home, "Library", "Application Support"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	a, err := NewApp(Config{NoUpdateCheck: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Stop)
	return a
}

func wantCode(t *testing.T, what string, err error, code string) {
	t.Helper()
	if e, ok := errors.AsType[*localui.Error](err); !ok || e.Code != code {
		t.Errorf("%s: %v, want the code %s", what, err, code)
	}
}

const strongPassword = "CorrectHorse9Battery"

// An app that was started on a settings folder of its own leaves the user's
// background service alone. It used to take it for its own: choosing a
// rendezvous server on its first-start page restarted the service, under
// whoever was connected through it, and its switch would have removed it.
func TestOtherServiceIsLeftAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("macOS and Linux: the Windows service always has a folder of its own")
	}
	f := fakeUserService(t)
	a, _ := startApp(t, "")
	def, err := config.DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	const mine = "the app's own password"
	third := t.TempDir()
	for _, c := range []struct {
		name string
		svc  svcInfo
		dir  string
	}{
		{"the user's service", svcInfo{Installed: true, Running: true}, def},
		{"a service on a third folder", svcInfo{Installed: true, Running: true, ConfigDir: third}, third},
		{"the computer's service, stopped", svcInfo{Installed: true, ConfigDir: "/var/lib/remohop"}, "/var/lib/remohop"},
	} {
		f.is(c.svc)
		if err := config.Set(hostd.SettingPassword, mine); err != nil {
			t.Fatal(err)
		}
		if u := a.UnattendedState(); u.Installed || u.Running || u.Available || u.Other != c.dir {
			t.Errorf("%s: %+v, want only Other %s", c.name, u, c.dir)
		}
		if r := a.DiagnosticsReport(UIInfo{}); !strings.Contains(r, "Background service:") {
			t.Errorf("%s: the diagnostic report does not mention it", c.name)
		}
		// The first-start page, then Settings.
		if err := a.FinishSetup(serverCustom, "nas.local", ""); err != nil {
			t.Fatal(err)
		}
		if err := a.SetServer(serverNone, ""); err != nil {
			t.Fatal(err)
		}
		wantCode(t, c.name+": turning unattended access off", a.DisableUnattended(context.Background()), "service_other")
		wantCode(t, c.name+": turning it on", a.installUserService(context.Background(), strongPassword), "service_other")
		wantCode(t, c.name+": updating it", a.UpdateService(context.Background()), "bad_request")
		if got := f.commands(); len(got) != 0 {
			t.Errorf("%s: the app ran `service %s`", c.name, strings.Join(got, "`, `service "))
		}
		if pw, _ := config.Get(hostd.SettingPassword); pw != mine {
			t.Errorf("%s: the app's own password is %q now", c.name, pw)
		}
	}
}

// The service on the folder the app uses is the app's: another server
// restarts it, and the switch removes it. Which folder that is does not
// depend on how it is written.
func TestOwnServiceFollowsTheApp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("macOS and Linux: the Windows service always has a folder of its own")
	}
	f := fakeUserService(t)
	check := func(name string, a *App, svc svcInfo) {
		t.Helper()
		f.is(svc)
		if u := a.UnattendedState(); !u.Installed || !u.Running || u.Other != "" {
			t.Errorf("%s: %+v, want it to be the app's", name, u)
		}
		if err := a.SetServer(serverCustom, "nas.local"); err != nil {
			t.Fatal(err)
		}
		if err := a.DisableUnattended(context.Background()); err != nil {
			t.Errorf("%s: turning unattended access off: %v", name, err)
		}
		if got := f.commands(); !slices.Equal(got, []string{"restart", "uninstall"}) {
			t.Errorf("%s: commands %q, want a restart for the server, then uninstall", name, got)
		}
	}
	a, _ := startApp(t, "")
	check("a service on the app's folder", a, svcInfo{Installed: true, Running: true, ConfigDir: a.dir})
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(a.dir, link); err != nil {
		t.Fatal(err)
	}
	check("the same folder through a link", a, svcInfo{Installed: true, Running: true, ConfigDir: link})
	check("the user's own folder", defaultFolderApp(t), svcInfo{Installed: true, Running: true})
}

// Turning unattended access on installs the service for the folder the app
// uses: the service would serve the user's own otherwise, with another ID
// and password than the app shows.
func TestServiceIsForTheAppsFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("macOS and Linux: the Windows service always has a folder of its own")
	}
	f := fakeUserService(t)
	a, _ := startApp(t, "")
	if err := a.installUserService(context.Background(), strongPassword); err != nil {
		t.Fatal(err)
	}
	if got, want := f.commands(), []string{"install --user --config-dir " + a.dir}; !slices.Equal(got, want) {
		t.Errorf("on a folder of its own: %q, want %q", got, want)
	}
	if pw, _ := config.Get(hostd.SettingPassword); pw != strongPassword {
		t.Errorf("the password in that folder is %q", pw)
	}

	// A relative folder: the service does not start where the app did.
	t.Chdir(t.TempDir())
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REMOHOP_CONFIG_DIR", "second")
	b, err := NewApp(Config{NoUpdateCheck: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Stop)
	if err := b.installUserService(context.Background(), strongPassword); err != nil {
		t.Fatal(err)
	}
	if got, want := f.commands(), []string{"install --user --config-dir " + filepath.Join(wd, "second")}; !slices.Equal(got, want) {
		t.Errorf("on a relative folder: %q, want %q", got, want)
	}

	if err := defaultFolderApp(t).installUserService(context.Background(), strongPassword); err != nil {
		t.Fatal(err)
	}
	if got := f.commands(); !slices.Equal(got, []string{"install --user"}) {
		t.Errorf("on the user's own folder: %q", got)
	}
}

// Saving the rendezvous server that is in use already starts nothing again,
// neither the app's host nor the service: a restart ends every session. The
// host that serves the folder says which server and key it uses, so a choice
// made elsewhere since it started (`remohop config set signal`) still
// restarts it.
func TestSameServerRestartsNothing(t *testing.T) {
	f := fakeUserService(t)
	a, _ := startApp(t, "")
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pin := auth.EncodeKey(pub)

	// The app's own host.
	if err := a.SetServer(serverCustom, "127.0.0.1:9"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetIncoming(true); err != nil {
		t.Fatal(err)
	}
	host := func() *hostd.Host { a.mu.Lock(); defer a.mu.Unlock(); return a.host }
	was := host()
	if was == nil {
		t.Fatal("no host")
	}
	step := func(name string, restarts bool, mode, addr string) {
		t.Helper()
		if err := a.SetServer(mode, addr); err != nil {
			t.Fatal(err)
		}
		now := host()
		if now == nil {
			t.Fatalf("%s: no host", name)
		}
		if (now != was) != restarts {
			t.Errorf("%s: the host started again: %v, want %v", name, now != was, restarts)
		}
		was = now
	}
	step("the same server", false, serverCustom, "127.0.0.1:9")
	step("another server", true, serverCustom, "127.0.0.1:10")
	if err := config.Set(signal.SettingPin, pin); err != nil {
		t.Fatal(err)
	}
	step("the same server, its key pinned meanwhile", true, serverCustom, "127.0.0.1:10")
	step("the same server and key", false, serverCustom, "127.0.0.1:10")
	if err := config.Set(signal.SettingAddr, "127.0.0.1:11"); err != nil {
		t.Fatal(err)
	}
	step("a server set elsewhere since the host started", true, serverCustom, "127.0.0.1:11")
	step("no server", true, serverNone, "")
	step("no server again", false, serverNone, "")
	if err := a.SetIncoming(false); err != nil {
		t.Fatal(err)
	}
	if got := f.commands(); len(got) != 0 {
		t.Errorf("without a service, the app ran %q", got)
	}

	// The service on the app's folder, which writes its status there.
	f.is(svcInfo{Installed: true, Running: true, ConfigDir: a.dir})
	serves := func(st hostd.Status) {
		t.Helper()
		st.PID = os.Getpid()
		b, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(a.dir, "host.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name string
		uses hostd.Status
		want []string
	}{
		{"a service on the chosen server", hostd.Status{Signal: "nas.local", SignalPin: pin}, nil},
		{"a service on another server", hostd.Status{Signal: "old.local", SignalPin: pin}, []string{"restart"}},
		{"a service without the key", hostd.Status{Signal: "nas.local"}, []string{"restart"}},
	} {
		serves(c.uses)
		if err := a.SetServer(serverCustom, "nas.local"); err != nil {
			t.Fatal(err)
		}
		if got := f.commands(); !slices.Equal(got, c.want) {
			t.Errorf("%s: commands %q, want %q", c.name, got, c.want)
		}
	}
}
