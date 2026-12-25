package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/cli"
	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/ffmpeg"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/redact"
	"github.com/readori/RemoHop/internal/signal"
	ua "github.com/readori/RemoHop/internal/unattended"
	"github.com/readori/RemoHop/internal/update"
)

// Unattended access: this computer reachable without anyone at it, from
// boot or sign-in, with a strong password the user chooses (and pairings
// made with it). It is `remohop service install`: on Windows the RemoHop
// service (LocalSystem, --unattended: the sign-in screen and UAC prompts
// too), which needs an administrator, so the app starts itself elevated
// for that one step; on macOS and Linux a per-user service (LaunchAgent,
// systemd --user) that needs no elevation and serves the user's desktop.
//
// The service has the host's role from then on: on macOS and Linux it is
// the same identity and ID as the app's (the same config directory), and
// the app shows it as "served by the background service"; on Windows the
// service has its own identity in %ProgramData%\RemoHop, and while it runs
// the app shows its ID in the same way and keeps its own host off, so that
// the computer has one ID (startHost). The service publishes its ID there in
// a file every user may read (unattended.PublicFile).

// UnattendedState is shown under "This computer".
type UnattendedState struct {
	Available bool   `json:"available"`
	Installed bool   `json:"installed"`
	Running   bool   `json:"running"`
	Admin     bool   `json:"needs_admin"`
	ID        string `json:"id,omitempty"`
	Busy      bool   `json:"busy,omitempty"`
	Error     string `json:"error,omitempty"`
	// StatusError is why the service's status could not be read (shown in
	// the diagnostic report only).
	StatusError string `json:"status_error,omitempty"`
	// Outdated is the older version the Windows service still runs after
	// the app was upgraded: its copy of the program in Program Files is
	// replaced only by an administrator (UpdateService).
	Outdated string `json:"outdated,omitempty"`
	// CtrlAltDel: the Windows policy lets the service send Ctrl+Alt+Del
	// (AllowCtrlAltDel asks an administrator to allow it).
	CtrlAltDel bool `json:"ctrl_alt_del,omitempty"`
	// Online: the Windows service is connected to its rendezvous server
	// (as it publishes; false when it does not say).
	Online bool `json:"online,omitempty"`
	// ServerChanged: the Windows service uses another rendezvous server
	// than the one chosen in the app since (OldServer, "" for none), or
	// checks another key for it (PinChanged). It is given both when it is
	// turned on or updated, so UpdateService moves it to the new ones.
	ServerChanged bool   `json:"server_changed,omitempty"`
	OldServer     string `json:"old_server,omitempty"`
	// PinChanged: the server is the same, but the key pinned for it in
	// the app (signal-pin) is not the one the service checks.
	PinChanged bool `json:"pin_changed,omitempty"`
	// Other: the background service installed here (macOS, Linux) is not
	// this app's: it serves the settings folder Other, not the one this
	// app uses. The app leaves it alone, so unattended access is not
	// Available, and for this app it is not Installed (otherService).
	Other string `json:"other,omitempty"`
}

// The unattended-access service as the app sees it; tests stand in for it.
var (
	// ownServiceIdentity: the service has an identity and ID of its own,
	// in serviceConfigDir (Windows), not the app's.
	ownServiceIdentity = runtime.GOOS == "windows"
	// askService is serviceInfo.
	askService = serviceInfo
	// runService is serviceCommand.
	runService = serviceCommand
)

type unattendedCache struct {
	mu    sync.Mutex
	st    UnattendedState
	at    time.Time
	busy  bool
	err   string
	winID string
	// The version of the program the service runs, and the file it was
	// read from (path, size, time), so that it is asked only when that
	// changes.
	svcKey string
	svcVer string
	// svcTried is the service's version when it was last updated
	// (UpdateService, once the update finished): a version that still does not parse after that is
	// not offered again, so that an update that leaves it so cannot be
	// asked for in a loop.
	svcTried string
	// svcStale: an administrator step found the service running but not
	// answering this app (elevatedResult.Code service_outdated).
	svcStale       bool
	svcTriedLogged bool
}

var unattended unattendedCache

// serviceStatus runs `remohop service status --json` in-process.
func serviceStatus(ctx context.Context) (installed, running bool) {
	installed, running, _ = serviceStatusErr(ctx)
	return installed, running
}

// serviceStatusErr is serviceStatus with the reason the status could not
// be read, if it could not.
func serviceStatusErr(ctx context.Context) (installed, running bool, why string) {
	st, why := serviceInfo(ctx)
	return st.Installed, st.Running, why
}

// svcInfo is what `remohop service status --json` says about the service.
type svcInfo struct {
	Installed bool `json:"installed"`
	Running   bool `json:"running"`
	// Starting: it does not run at this moment, and the system starts it
	// (again) by itself.
	Starting bool `json:"starting"`
	// Exe is the program the service runs.
	Exe string `json:"exe"`
	// ConfigDir is the settings folder the service was installed with
	// (--config-dir, or the system service's own); "" for a user's service
	// on the user's own folder.
	ConfigDir string `json:"config_dir"`
}

// otherService reports whether the background service si (macOS, Linux) is
// somebody else's rather than this app's: it serves another settings folder
// (dir) than the one this app uses. The service is found by its name, and
// there is one of that name: the user's own, which `remohop service install`
// or the desktop app on the user's settings set up, a service on a folder of
// its own (--config-dir), or the one of the whole computer. An app that was
// started on another settings folder (REMOHOP_CONFIG_DIR: a second identity,
// a test) has nothing to do with it: it did not set it up, its password and
// its rendezvous server are not that service's, and restarting or removing
// it would cut the sessions of whoever relies on it. Seen: such an app chose
// its rendezvous server on its first-start page and restarted the user's
// service under a session. Never on Windows, where the one service always
// has a folder of its own and the app is made for that.
func (a *App) otherService(si svcInfo) (dir string, other bool) {
	if ownServiceIdentity || !si.Installed {
		return "", false
	}
	dir = si.ConfigDir
	if dir == "" {
		// A user's service without a folder of its own uses the user's
		// settings, whatever folder the program that installed it was on.
		def, err := config.DefaultDir()
		if err != nil {
			return "", false
		}
		dir = def
	}
	if sameFolder(dir, a.dir) {
		return "", false
	}
	return dir, true
}

// sameFolder reports whether a and b name the same directory.
func sameFolder(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(fa, fb)
}

// errOtherService is why the app does not touch a service on dir.
func errOtherService(dir string) error {
	return Errorf("service_other", "the RemoHop background service on this computer uses other settings ("+dir+"); this app leaves it alone")
}

// serviceInfo reads the service's status, or says why it could not.
func serviceInfo(ctx context.Context) (svcInfo, string) {
	c := cli.Lookup("service")
	if c == nil {
		return svcInfo{}, "this program cannot manage services"
	}
	var out, errb bytes.Buffer
	c.Run(ctx, &cli.Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb}, []string{"status", "--json"})
	var st svcInfo
	if json.Unmarshal(out.Bytes(), &st) != nil {
		why := cli.Sanitize(strings.TrimSpace(errb.String()))
		if why == "" {
			why = "no answer"
		}
		return svcInfo{}, why
	}
	return st, ""
}

// UnattendedState reports unattended access (the service is asked at most
// every few seconds).
func (a *App) UnattendedState() UnattendedState {
	u := &unattended
	u.mu.Lock()
	defer u.mu.Unlock()
	if time.Since(u.at) > 5*time.Second && !u.busy {
		a.readUnattended()
	}
	st := u.st
	st.Busy, st.Error = u.busy, u.err
	return st
}

// readUnattended asks the service how it is. unattended.mu is held.
func (a *App) readUnattended() {
	u := &unattended
	si, why := askService(a.ctx)
	installed := si.Installed
	u.st = UnattendedState{Available: unattendedAvailable(), Installed: installed, Running: si.Running, Admin: runtime.GOOS == "windows", StatusError: why}
	if dir, other := a.otherService(si); other {
		// Not this app's: nothing of it is shown as the app's, and the
		// switch that would put a service of the app's in its place is off.
		u.st.Available, u.st.Installed, u.st.Running, u.st.Other = false, false, false, dir
		installed = false
	}
	if installed {
		if ownServiceIdentity {
			if u.winID == "" {
				a.mu.Lock()
				u.winID = signal.FormatID(a.settings.ServiceID)
				a.mu.Unlock()
			}
			if p, ok := servicePublic(); ok && si.Running {
				// What the service says now, rather than what an
				// administrator step last found.
				if id := signal.FormatID(p.ID); id != "" && id != u.winID {
					u.winID = id
					a.update(func(s *Settings) { s.ServiceID = p.ID })
				}
				u.st.Online = p.Online
				switch addr, pin := a.chosenServer(); {
				case p.Signal != addr:
					u.st.ServerChanged, u.st.OldServer = true, p.Signal
				case p.Pin != pin:
					u.st.ServerChanged, u.st.PinChanged, u.st.OldServer = true, true, p.Signal
				}
			}
			u.st.ID = u.winID
			a.mu.Lock()
			current := a.upd.current
			a.mu.Unlock()
			v := u.serviceVersion(a.ctx, si.Exe)
			u.st.Outdated = u.outdatedVersion(a, current, v)
			u.st.CtrlAltDel = ua.SASPolicyAllows()
		} else if hs, _ := hostd.ReadStatus(a.dir); hs != nil {
			u.st.ID = signal.FormatID(hs.ID)
		}
	}
	u.at = time.Now()
}

// outdatedVersion is UnattendedState.Outdated for a service whose program
// says it is svc while this app is current: "" when it is up to date, "?"
// when it is too old to answer this app (svcStale) and says no older
// version. unattended.mu is held.
func (u *unattendedCache) outdatedVersion(a *App, current, svc string) string {
	_, parses := update.ParseVersion(svc)
	switch {
	case u.svcStale && !serviceBehind(current, svc):
		return "?"
	case !serviceBehind(current, svc):
		return ""
	case !parses && svc == u.svcTried:
		// Updated already, and still not a release version: not offered
		// again, so that such an update cannot be asked for in a loop.
		if !u.svcTriedLogged {
			u.svcTriedLogged = true
			if a != nil {
				a.log.Warn("the unattended-access service still says a version that is not a release after it was updated; not offering to update it again", "version", svc)
			}
		}
		return ""
	}
	return svc
}

// servicePublic is what the Windows service publishes about itself
// (unattended.PublicFile); ok is false when it publishes nothing: it does
// not run, or it is from before it did.
func servicePublic() (ua.Public, bool) { return ua.ReadPublic(serviceDir()) }

// serviceRuns reports whether the Windows unattended-access service, which
// has an identity and ID of its own, is installed and running: then it
// serves this computer, and the app's own host stays off (startHost).
func (a *App) serviceRuns() bool {
	if !ownServiceIdentity {
		return false
	}
	si, _ := askService(a.ctx)
	return si.Installed && si.Running
}

// recheckService hands this computer from the app's host to the Windows
// service when the service started by other means than the app, and back
// when it stopped: the app restarts its host when it turns the service on
// or off itself. Not while an administrator step is under way (an update
// stops the service for a moment). It also takes the computer back from a
// host on this user's own settings folder that is gone (recheckElsewhere).
func (a *App) recheckService() {
	if ownServiceIdentity {
		unattended.mu.Lock()
		busy := unattended.busy
		unattended.mu.Unlock()
		a.mu.Lock()
		on, serves := a.settings.Incoming, a.svcServes
		a.mu.Unlock()
		if on && !busy && a.serviceRuns() != serves {
			a.log.Info("the unattended-access service started or stopped; looking again at who serves this computer", "was_service", serves)
			a.restartHost()
			return
		}
	}
	// On every system: a host on this user's own settings folder.
	a.recheckElsewhere()
	a.giveBack()
}

// recheckElsewhere gives this computer back to the app's own host when the
// other host that served it from this user's settings folder is gone (the
// service on macOS and Linux stopped by other means than the app, on any
// system a `remohop host` in a terminal that ended): the page would go on
// saying that the other host serves the computer, which nobody does. A
// service that is only being restarted keeps its place: startHost waits.
func (a *App) recheckElsewhere() {
	a.mu.Lock()
	elsewhere := a.settings.Incoming && a.phase == PhaseElsewhere && !a.svcServes
	h, front := a.host, a.front
	a.mu.Unlock()
	if !elsewhere || (front && h != nil && h.Front().Attached) {
		return
	}
	if hs, _ := hostd.ReadStatus(a.dir); hs != nil {
		return // it runs
	}
	a.log.Info("the host that served this computer is gone; looking again at who serves it")
	a.restartHost()
}

// serviceServerChanged runs when the user chose another rendezvous server
// while unattended access is on. The user's own service (macOS, Linux)
// reads the setting when it starts, and is restarted, which needs nobody's
// permission (as the app's own host is), unless it uses that server already
// or is on other settings than this app's (otherService): a restart ends
// the sessions that go through it. The Windows service was given its
// server on its command line by an administrator step: it is not changed
// without one, and Unattended access says that it still uses the old server
// and offers to update it (UnattendedState.ServerChanged).
func (a *App) serviceServerChanged() {
	if ownServiceIdentity {
		unattended.mu.Lock()
		unattended.at = time.Time{}
		unattended.mu.Unlock()
		a.wake()
		return
	}
	if a.onChosenServer() {
		return // the service, or the app's own host in its place
	}
	si, _ := askService(a.ctx)
	if !si.Installed || !si.Running {
		return
	}
	if _, other := a.otherService(si); other {
		// It reads its own settings, which did not change.
		a.log.Info("the background service on this computer uses other settings than this app; it is left alone")
		return
	}
	a.log.Info("restarting the background service for the new rendezvous server")
	if err := runService(a.ctx, "restart"); err != nil {
		a.log.Warn("the background service could not be restarted; it uses the old rendezvous server until it restarts", "err", err)
	}
}

func unattendedAvailable() bool {
	switch runtime.GOOS {
	case "windows", "darwin", "linux":
		return cli.Lookup("service") != nil
	}
	return false
}

// CheckStrongPassword is the rule for an unattended password: it guards a
// computer nobody watches, so more than the host's minimum.
func CheckStrongPassword(pw string) error {
	p := auth.NormalizePassword(pw)
	if err := auth.CheckPassword(p); err != nil {
		return Errorf("weak_password", err.Error())
	}
	var lower, upper, digit, other bool
	for _, r := range p {
		switch {
		case unicode.IsLower(r):
			lower = true
		case unicode.IsUpper(r):
			upper = true
		case unicode.IsDigit(r):
			digit = true
		default:
			other = true
		}
	}
	classes := 0
	for _, b := range []bool{lower, upper, digit, other} {
		if b {
			classes++
		}
	}
	if len([]rune(p)) < 12 || (classes < 3 && len([]rune(p)) < 20) {
		return Errorf("weak_password", "use at least 12 characters with three of: lower case, upper case, digits, symbols (or 20 characters)")
	}
	return nil
}

func (a *App) setBusy(busy bool, err error) {
	u := &unattended
	u.mu.Lock()
	u.busy, u.at = busy, time.Time{}
	if err != nil {
		u.err = err.Error()
	} else {
		u.err = ""
	}
	u.mu.Unlock()
	a.wake()
}

// AllowCtrlAltDel asks an administrator (Windows) to let the unattended
// service send Ctrl+Alt+Del, for a service set up before the app did it
// when turning unattended access on: the administrator step "sas".
func (a *App) AllowCtrlAltDel(ctx context.Context) error {
	if runtime.GOOS != "windows" {
		return Errorf("unsupported", "Ctrl+Alt+Del needs no policy here")
	}
	if !a.UnattendedState().Installed {
		return Errorf("bad_request", "unattended access is not on")
	}
	a.setBusy(true, nil)
	r, err := a.elevatedResult(ctx, "sas", "")
	if err == nil && r.SASError != "" {
		err = Errorf("sas_failed", r.SASError)
	}
	if err != nil {
		a.log.Warn("Ctrl+Alt+Del was not allowed for the unattended service", "err", err)
	} else {
		a.log.Info("Ctrl+Alt+Del allowed for the unattended service")
	}
	a.setBusy(false, err)
	return err
}

// EnableUnattended installs the service with password.
func (a *App) EnableUnattended(ctx context.Context, password string) error {
	if !unattendedAvailable() {
		return Errorf("unsupported", "unattended access is not available here")
	}
	if err := CheckStrongPassword(password); err != nil {
		return err
	}
	a.setBusy(true, nil)
	var err, problem error
	if runtime.GOOS == "windows" {
		// The step may go on installing ffmpeg for the service after the
		// service is up: then this returns, and the switch shows "Working"
		// until it ends.
		var r elevatedResult
		r, err = a.elevatedStep(ctx, "enable", password, func(r elevatedResult, err error) {
			a.setBusy(false, a.serviceFFmpegResult(r, err))
		})
		if err == nil && r.ID != "" {
			a.setServiceID(r.ID)
		}
		if err == nil {
			a.restartHost() // the service serves this computer now
		}
		if err == nil && r.More {
			a.log.Info("unattended access turned on; installing ffmpeg for the service")
			unattended.mu.Lock()
			a.readUnattended() // show it on, while busy
			unattended.mu.Unlock()
			a.wake()
			return nil
		}
		if err == nil {
			problem = a.serviceFFmpegResult(r, nil)
		}
	} else {
		err = a.installUserService(ctx, password)
	}
	if err != nil {
		a.log.Warn("unattended access could not be turned on", "err", err)
		problem = err
	} else {
		a.log.Info("unattended access turned on")
	}
	a.setBusy(false, problem)
	return err
}

// serviceFFmpegResult records what the administrator step found or
// installed for the Windows service's screen sharing, and returns the
// problem to show under unattended access, if there is one: the service
// has no ffmpeg. err is the step's own failure.
func (a *App) serviceFFmpegResult(r elevatedResult, err error) error {
	if r.FFmpegNote != "" {
		a.log.Warn("ffmpeg for the service", "note", r.FFmpegNote)
	}
	if err != nil {
		a.log.Warn("ffmpeg could not be installed for the service", "err", err)
		return Errorf("service_ffmpeg", "ffmpeg was not installed for unattended access, so it cannot share the screen: "+err.Error())
	}
	if r.FFmpeg == nil {
		return nil // the step did not look (no service)
	}
	path := ""
	if r.FFmpeg.Found != nil {
		path = r.FFmpeg.Found.Path
	}
	a.update(func(s *Settings) { s.ServiceFFmpeg = path })
	switch {
	case path != "" && r.FFmpegError != "":
		a.log.Warn("ffmpeg for the service could not be replaced with this version's build; it keeps the one it has", "path", path, "err", r.FFmpegError)
		return nil
	case path != "":
		a.log.Info("ffmpeg for the service", "path", path)
		return nil
	case r.FFmpegError != "":
		a.log.Warn("ffmpeg could not be installed for the service", "err", r.FFmpegError)
		return Errorf("service_ffmpeg", "unattended access cannot share the screen: installing ffmpeg for it failed: "+r.FFmpegError)
	case r.FFmpeg.Why != "":
		a.log.Info("the service has no ffmpeg", "why", r.FFmpeg.Why)
		return Errorf("service_ffmpeg", "unattended access cannot share the screen: it has no ffmpeg, and "+r.FFmpeg.Why)
	}
	return nil
}

// serviceFFmpegToo: the user installs ffmpeg with the app's button while
// unattended access is on (Windows). The service cannot use the user's
// copy (see internal/ffmpeg, target.go), so an administrator step (one UAC
// prompt) installs one for it too, unless an earlier step found that it
// has one.
func (a *App) serviceFFmpegToo() {
	if runtime.GOOS != "windows" {
		return
	}
	st := a.UnattendedState()
	a.mu.Lock()
	known := a.settings.ServiceFFmpeg
	a.mu.Unlock()
	if !needServiceFFmpeg(st, known) {
		return
	}
	a.log.Info("asking an administrator to install ffmpeg for the service too")
	a.setBusy(true, nil)
	go func() {
		r, err := a.elevatedResult(a.ctx, "ffmpeg", "")
		a.setBusy(false, a.serviceFFmpegResult(r, err))
	}()
}

// needServiceFFmpeg reports whether to ask an administrator to install
// ffmpeg for the unattended-access service: it is installed, no step is
// under way, and no step has found an ffmpeg for it (known).
func needServiceFFmpeg(st UnattendedState, known string) bool {
	return st.Installed && !st.Busy && known == ""
}

// DisableUnattended removes the service (and on macOS and Linux the fixed
// password, so the app's own temporary password is the only one again).
func (a *App) DisableUnattended(ctx context.Context) error {
	a.setBusy(true, nil)
	var err error
	if runtime.GOOS == "windows" {
		_, err = a.elevated(ctx, "disable", "")
		if err == nil {
			a.update(func(s *Settings) { s.ServiceFFmpeg = "" })
			a.restartHost() // the app's own host serves this computer again
		}
	} else {
		si, _ := askService(ctx)
		if dir, other := a.otherService(si); other {
			err = errOtherService(dir)
		} else {
			err = runService(ctx, "uninstall")
		}
		if err == nil {
			err = config.Set(hostd.SettingPassword, "")
		}
		if err == nil {
			a.restartHost()
		}
	}
	a.setBusy(false, err)
	return err
}

// serviceCommand runs `remohop service` with args in-process.
func serviceCommand(ctx context.Context, args ...string) error {
	c := cli.Lookup("service")
	if c == nil {
		return errors.New("this program cannot install services")
	}
	var out, errb bytes.Buffer
	if code := c.Run(ctx, &cli.Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb}, args); code != 0 {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		return errors.New(cli.Sanitize(msg))
	}
	return nil
}

// installUserService: macOS and Linux. The service takes over this
// computer's identity, so the app's own host stops first.
//
// The service is for the settings folder this app uses. That is the user's
// own unless the app was started on another (REMOHOP_CONFIG_DIR), and then
// the service is told (--config-dir): it would serve the user's own
// otherwise, with another identity and password than the ones shown here. A
// service that is there already and serves other settings is not replaced.
func (a *App) installUserService(ctx context.Context, password string) error {
	si, _ := askService(ctx)
	if dir, other := a.otherService(si); other {
		return errOtherService(dir)
	}
	if err := config.Set(hostd.SettingPassword, auth.NormalizePassword(password)); err != nil {
		return err
	}
	a.stopHost()
	args := []string{"install", "--user"}
	if def, err := config.DefaultDir(); err != nil || !sameFolder(def, a.dir) {
		dir, err := filepath.Abs(a.dir) // the service starts somewhere else
		if err != nil {
			dir = a.dir
		}
		args = append(args, "--config-dir", dir)
	}
	if err := runService(ctx, args...); err != nil {
		config.Set(hostd.SettingPassword, "")
		a.restartHost()
		return err
	}
	a.mu.Lock()
	on := a.settings.Incoming
	a.mu.Unlock()
	if on {
		a.startHost() // shows the service as serving this computer
	}
	return nil
}

// elevatedResult is what the elevated helper reports.
type elevatedResult struct {
	ID       string                 `json:"id,omitempty"`
	Sessions []hostd.ControlSession `json:"sessions,omitempty"`
	Closed   int                    `json:"closed,omitempty"`
	// Password is the service's password, for status --reveal only.
	Password string `json:"password,omitempty"`
	Error    string `json:"error,omitempty"`
	// Code is the app's code for Error, when it has one (service_outdated).
	Code string `json:"code,omitempty"`
	// More: the step did what was asked and goes on installing ffmpeg for
	// the service; the result it writes when it ends replaces this one.
	More bool `json:"more,omitempty"`
	// FFmpeg is the service's ffmpeg after the step (enable, ffmpeg), when
	// it looked; FFmpegError says why installing it failed (the step
	// itself did not), FFmpegNote what was moved aside first.
	FFmpeg      *ffmpeg.Plan `json:"ffmpeg,omitempty"`
	FFmpegError string       `json:"ffmpeg_error,omitempty"`
	FFmpegNote  string       `json:"ffmpeg_note,omitempty"`
	// Log is the end of the service's log, redacted (logs).
	Log string `json:"log,omitempty"`
	// SAS: the step let services send Ctrl+Alt+Del (enable, update, sas)
	// and it was not allowed before; SASError says why it could not.
	SAS      bool   `json:"sas,omitempty"`
	SASError string `json:"sas_error,omitempty"`
}

// elevated runs `<this program> desktop-unattended <op>` as administrator
// (Windows asks the user) and waits for it. extra are more arguments.
func (a *App) elevated(ctx context.Context, op, password string, extra ...string) (string, error) {
	r, err := a.elevatedResult(ctx, op, password, extra...)
	return r.ID, err
}

func (a *App) elevatedResult(ctx context.Context, op, password string, extra ...string) (elevatedResult, error) {
	return a.elevatedStep(ctx, op, password, nil, extra...)
}

// elevatedStep runs the administrator step op and returns its result. A
// step may write a result with More before it ends: it has done what was
// asked and goes on with something slow (installing ffmpeg for the
// service). If later is set, elevatedStep then returns that result at once,
// and later gets the final one when the step ends.
func (a *App) elevatedStep(ctx context.Context, op, password string, later func(elevatedResult, error), extra ...string) (elevatedResult, error) {
	run, err := config.SubDir("run")
	if err != nil {
		return elevatedResult{}, err
	}
	tmp, err := os.MkdirTemp(run, "unattended-")
	if err != nil {
		return elevatedResult{}, err
	}
	result := filepath.Join(tmp, "result.json")
	args := append([]string{"desktop-unattended", op, "--result", result}, extra...)
	if password != "" {
		pwFile := filepath.Join(tmp, "password")
		if err := os.WriteFile(pwFile, []byte(auth.NormalizePassword(password)), 0o600); err != nil {
			os.RemoveAll(tmp)
			return elevatedResult{}, err
		}
		args = append(args, "--password-file", pwFile)
	}
	exe, err := os.Executable()
	if err != nil {
		os.RemoveAll(tmp)
		return elevatedResult{}, err
	}
	a.log.Info("administrator step", "op", op, "exe", exe)
	finish := func(err error) (elevatedResult, error) {
		defer os.RemoveAll(tmp)
		if err != nil {
			a.log.Warn("administrator step did not start", "op", op, "err", err)
			return elevatedResult{}, err
		}
		return a.readElevated(op, result)
	}
	if later == nil {
		return finish(runElevated(ctx, exe, args))
	}
	// The step outlives this request when it goes on: wait for it with
	// the app's context.
	done := make(chan error, 1)
	go func() { done <- runElevated(a.ctx, exe, args) }()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			return finish(err)
		case <-ctx.Done():
			go func() { <-done; os.RemoveAll(tmp) }()
			return elevatedResult{}, ctx.Err()
		case <-tick.C:
			// The step writes its result whole (renamed into place), so
			// a result that reads is complete.
			var r elevatedResult
			if b, err := os.ReadFile(result); err == nil && json.Unmarshal(b, &r) == nil && r.More && r.Error == "" {
				go func() { later(finish(<-done)) }()
				return r, nil
			}
		}
	}
}

// codeServiceOutdated: the unattended-access service runs, but no control
// channel this app knows answers (an older version's).
const codeServiceOutdated = "service_outdated"

// notAnswering turns err, from asking the service on dir through its
// control channel, into what the step reports: when no host answered while
// the service is installed and running, that the service is an older
// version this app cannot talk to (r.Code service_outdated), not that no
// host runs here. Seen: a service from a test build of v1.0.10 served on
// host.sock in its directory; v1.0.12 asks a named pipe.
func notAnswering(ctx context.Context, dir string, err error, r *elevatedResult) error {
	if !hostd.NotRunning(err) {
		return err
	}
	installed, running := serviceStatus(ctx)
	_, sockErr := os.Stat(filepath.Join(dir, "host.sock"))
	code, msg := notAnsweringMessage(installed, running, sockErr == nil)
	if code == "" {
		return err
	}
	r.Code = code
	return errors.New(msg)
}

// notAnsweringMessage is the code and message for a service that did not
// answer on its control channel: "" when it is not installed and running
// (then nothing runs to answer, as the error says). oldSocket: the control
// socket of earlier versions is in the service's directory.
func notAnsweringMessage(installed, running, oldSocket bool) (code, msg string) {
	if !installed || !running {
		return "", ""
	}
	msg = "the unattended-access service is running but does not answer this app: it is an older version; update it"
	if oldSocket {
		msg += " (it serves the control socket of earlier versions, host.sock)"
	}
	return codeServiceOutdated, msg
}

// readElevated reads the result the step op wrote.
func (a *App) readElevated(op, result string) (elevatedResult, error) {
	b, err := os.ReadFile(result)
	if err != nil {
		// The helper ran but wrote nothing: it refused its arguments (for
		// example a different administrator account, whose RemoHop folder
		// is not this user's) or could not start at all.
		a.log.Warn("administrator step left no result", "op", op, "err", err)
		return elevatedResult{}, Errorf("elevation", "the administrator step did not finish")
	}
	var r elevatedResult
	if err := json.Unmarshal(b, &r); err != nil {
		return elevatedResult{}, err
	}
	if r.Error != "" {
		a.log.Warn("administrator step failed", "op", op, "code", r.Code, "err", r.Error)
		if r.Code == codeServiceOutdated {
			// Offer the update, as for a version that is known to be
			// older (readUnattended).
			unattended.mu.Lock()
			unattended.svcStale, unattended.at = true, time.Time{}
			unattended.mu.Unlock()
			a.wake()
			return r, Errorf(r.Code, r.Error)
		}
		return r, errors.New(r.Error)
	}
	if op == "status" || op == "disconnect" {
		// The service answered this app: it is not one too old to.
		unattended.mu.Lock()
		if unattended.svcStale {
			unattended.svcStale, unattended.at = false, time.Time{}
		}
		unattended.mu.Unlock()
	}
	return r, nil
}

const unattendedUsage = `Usage: desktop-unattended enable|disable|status|disconnect|password|ffmpeg|update|logs|sas --result FILE
                          [--password-file FILE] [--id N] [--reveal]

The administrator steps of the desktop app's "Unattended access" (Windows),
which the app starts elevated, one at a time, when the user asks: install
the RemoHop service with --unattended and set its password (enable), remove
it (disable), report its ID and sessions (status; with --reveal also its
password, which the user asked to see), end a session (disconnect,
--id 0 for all), change its password (password), install ffmpeg for it
(ffmpeg), put this program in place of the service's older copy and
restart it, keeping its password and identity (update), or report the end
of its log, redacted, for a diagnostic report (logs). Enable installs
ffmpeg for the service too when it has none (as ffmpeg does): it writes its
result with "more" first, then the final one. Enable, ffmpeg and update
replace the service's copy of ffmpeg when RemoHop installed it from an
earlier pin, in the same way. Enable, update and sas let services send
Ctrl+Alt+Del (the SoftwareSASGeneration policy) when it is not allowed,
and keep the earlier value in the service's directory; disable puts it
back unless it was changed since. Not meant to be typed.
`

func init() {
	cli.Register(&cli.Command{Name: "desktop-unattended", Hidden: true, Summary: "the desktop app's administrator step", Usage: unattendedUsage,
		Run: runUnattendedHelper})
}

func runUnattendedHelper(ctx context.Context, env *cli.Env, args []string) int {
	if len(args) == 0 {
		env.Errorf("%s", unattendedUsage)
		return cli.ExitUsage
	}
	op := args[0]
	fs := flag.NewFlagSet("desktop-unattended", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	result := fs.String("result", "", "")
	pwFile := fs.String("password-file", "", "")
	id := fs.Int("id", 0, "")
	reveal := fs.Bool("reveal", false, "")
	known := map[string]bool{"enable": true, "disable": true, "status": true, "disconnect": true, "password": true, "ffmpeg": true, "update": true, "logs": true, "sas": true}
	if err := fs.Parse(args[1:]); err != nil || *result == "" || !known[op] {
		env.Errorf("%s", unattendedUsage)
		return cli.ExitUsage
	}
	// It runs as administrator: it writes and reads only files in this user's
	// private run directory, where the app put them.
	if run, err := config.SubDir("run"); err != nil || !inDir(run, *result) || (*pwFile != "" && !inDir(run, *pwFile)) {
		env.Errorf("desktop-unattended: the files must be in the RemoHop run directory")
		return cli.ExitUsage
	}
	// This user's settings, before a step points this process at the
	// service's: whether this user switched ffmpeg downloads off counts.
	userConfigDir, hadConfigDir := os.LookupEnv("REMOHOP_CONFIG_DIR")
	backToUserSettings := func() {
		if hadConfigDir {
			os.Setenv("REMOHOP_CONFIG_DIR", userConfigDir)
		} else {
			os.Unsetenv("REMOHOP_CONFIG_DIR")
		}
	}
	var r elevatedResult
	err := func() error {
		dir, err := serviceConfigDir()
		if err != nil {
			return err
		}
		switch op {
		case "ffmpeg":
			serviceFFmpeg(ctx, &r, func() {})
			return nil
		case "disable":
			if err := runService(ctx, "uninstall"); err != nil {
				return err
			}
			restoreSAS(dir)
			return nil
		case "sas":
			allowSAS(dir, &r)
			if r.SASError != "" {
				return errors.New(r.SASError)
			}
			return nil
		case "logs":
			// Redacted here: the result goes into the user's run
			// directory, and the log is the administrators' only.
			path := filepath.Join(dir, "service.log")
			if _, err := os.Stat(path); err != nil {
				return errors.New("the service has no log")
			}
			lines := tail(path, serviceLogLines)
			for i, l := range lines {
				lines[i] = redact.Text(cli.Sanitize(l))
			}
			r.Log = strings.Join(lines, "\n")
			return nil
		case "status":
			if st, _ := hostd.ReadStatus(dir); st != nil {
				r.ID = st.ID
			}
			if *reveal {
				// The service's settings are readable by administrators
				// only; the result file is in the user's private run
				// directory and removed as soon as the app has read it.
				if err := os.Setenv("REMOHOP_CONFIG_DIR", dir); err != nil {
					return err
				}
				all, err := config.All()
				if err != nil {
					return err
				}
				r.Password = all[hostd.SettingPassword]
				return nil
			}
			ss, err := hostd.ControlSessions(dir)
			r.Sessions = ss
			return notAnswering(ctx, dir, err, &r)
		case "disconnect":
			n, err := hostd.ControlDisconnect(dir, *id)
			r.Closed = n
			return notAnswering(ctx, dir, err, &r)
		case "update":
			// Installing over the service is its upgrade step: it stops
			// the service, copies this program over its copy in Program
			// Files and starts it again. Its settings in ProgramData (the
			// password, identity, pairings) and its ffmpeg stay.
			if installed, _ := serviceStatus(ctx); !installed {
				return errors.New("unattended access is not on")
			}
			logFrom := fileSize(filepath.Join(dir, "service.log"))
			sigArgs := serviceSignalArgs()
			if err := runService(ctx, append([]string{"install", "--unattended"}, sigArgs...)...); err != nil {
				return err
			}
			id, err := waitServiceID(ctx, dir, logFrom, sigArgs[0] == "--no-signal", 30*time.Second)
			r.ID = id
			if err != nil {
				return err
			}
			allowSAS(dir, &r)
			// Its ffmpeg: installed when it has none (a service from
			// before RemoHop installed one for it), replaced when RemoHop
			// installed it from an earlier pin than this program's. The
			// app goes on while it downloads.
			serviceFFmpeg(ctx, &r, func() {
				r.More = true
				writeElevatedResult(*result, r)
				r.More = false
			})
			return nil
		}
		pw, err := os.ReadFile(*pwFile)
		if err != nil {
			return err
		}
		if op == "password" {
			if err := CheckStrongPassword(string(pw)); err != nil {
				return err
			}
			if err := os.Setenv("REMOHOP_CONFIG_DIR", dir); err != nil {
				return err
			}
			return config.Set(hostd.SettingPassword, strings.TrimSpace(string(pw)))
		}
		// The service has its own settings (in ProgramData), which know
		// nothing of the rendezvous server chosen in the app (this user's
		// settings, still the ones this process reads here): it is given
		// on the service's command line, or the service's host stops at
		// once ("no rendezvous server configured") and Windows restarts it
		// over and over.
		logFrom := fileSize(filepath.Join(dir, "service.log")) // an earlier attempt's lines are not this one's
		sigArgs := serviceSignalArgs()
		if err := runService(ctx, append([]string{"install", "--unattended"}, sigArgs...)...); err != nil {
			return err
		}
		// The service's own settings: point this process at them.
		if err := os.Setenv("REMOHOP_CONFIG_DIR", dir); err != nil {
			return err
		}
		if err := config.Set(hostd.SettingPassword, strings.TrimSpace(string(pw))); err != nil {
			return err
		}
		id, err := waitServiceID(ctx, dir, logFrom, sigArgs[0] == "--no-signal", 30*time.Second)
		if err != nil {
			// A service that cannot run must not stay behind, restarting.
			runService(ctx, "uninstall")
			return err
		}
		r.ID = id
		allowSAS(dir, &r)
		// Screen sharing through the service needs ffmpeg it can use.
		// Unattended access is on now: the app may go on while a
		// download runs.
		backToUserSettings()
		serviceFFmpeg(ctx, &r, func() {
			r.More = true
			writeElevatedResult(*result, r)
			r.More = false
		})
		return nil
	}()
	if err != nil {
		r.Error = err.Error()
	}
	if werr := writeElevatedResult(*result, r); werr != nil {
		env.Errorf("desktop-unattended: %v", werr)
		return cli.ExitError
	}
	if err != nil {
		return cli.ExitError
	}
	return cli.ExitOK
}

// writeElevatedResult writes r whole, so that the app, which may read it
// while the step goes on, never sees part of it.
func writeElevatedResult(path string, r elevatedResult) error {
	b, _ := json.Marshal(r)
	return config.WriteFileAtomic(path, b, 0o600)
}

// serviceFFmpeg makes sure the unattended-access service has an ffmpeg it
// can use, which cannot be the user's copy: when it finds none, RemoHop's
// verified copy is installed into its own directory, which only SYSTEM and
// the Administrators can change (ffmpeg.PrepareFor, InstallFor). Not when
// the service has one, there is no build for this system or downloads are
// switched off (this user's switches and the machine's). A copy RemoHop
// installed there from an earlier pin is replaced with this program's
// (Plan.Refresh); the old one stays in use until the new one is in place,
// and if replacing it fails the service keeps it. starting is called
// before a download. The outcome goes into r.
//
// This is the only way the service's copy changes: in an administrator
// step the user asked for (enable, update, ffmpeg). The service's own
// program, which holds the pin, changes only in such a step too (update),
// so its copy is replaced as soon as there is a newer pin, without a prompt
// of its own. The update step installs a first copy too: a service from
// before RemoHop installed ffmpeg for it (v1.0.8 and older) has none, and
// without one unattended access cannot share the screen at all, which the
// person who updates it to use it would only find out from the remote
// side ("ffmpeg not found on the host").
func serviceFFmpeg(ctx context.Context, r *elevatedResult, starting func()) {
	if ffmpeg.Service == nil {
		return
	}
	t, ok, err := ffmpeg.Service(ctx)
	if err != nil {
		r.FFmpeg, r.FFmpegError = &ffmpeg.Plan{}, err.Error()
		return
	}
	if !ok {
		return
	}
	plan, note, err := ffmpeg.PrepareFor(t)
	r.FFmpegNote = note
	if err != nil {
		r.FFmpeg, r.FFmpegError = &ffmpeg.Plan{}, err.Error()
		return
	}
	if plan.Install || plan.Refresh {
		starting()
		if f, err := ffmpeg.InstallFor(ctx, t, ffmpeg.Options{}); err != nil {
			// A copy that was to be replaced is still there, and used.
			plan, r.FFmpegError = ffmpeg.Plan{Found: plan.Found}, err.Error()
		} else {
			plan = ffmpeg.Plan{Found: &f}
		}
	}
	r.FFmpeg = &plan
}

// sasFile, in the service's state directory, keeps what allowSAS changed in
// the Windows policy, so that turning unattended access off puts it back.
const sasFile = "sas-policy.json"

// allowSAS lets services send Ctrl+Alt+Del (the SoftwareSASGeneration
// policy), which the unattended service needs for the viewers' Ctrl+Alt+Del:
// in the administrator steps that turn unattended access on or update it,
// and the one the app's "Allow Ctrl+Alt+Del" asks for, never by itself. It
// remembers the earlier value in the service's directory (the first change
// only). The outcome goes into r; a failure does not fail the step.
func allowSAS(dir string, r *elevatedResult) {
	c, changed, err := ua.AllowSAS()
	if err != nil {
		r.SASError = "Ctrl+Alt+Del could not be allowed: " + err.Error()
		return
	}
	if !changed {
		return
	}
	r.SAS = true
	path := filepath.Join(dir, sasFile)
	if _, err := os.Stat(path); err == nil {
		return // an earlier change is the one to undo
	}
	b, _ := json.Marshal(c)
	if err := config.WriteFileAtomic(path, b, 0o600); err != nil {
		r.SASError = "Ctrl+Alt+Del is allowed, but what to restore could not be kept: " + err.Error()
	}
}

// restoreSAS puts back the policy allowSAS changed, when unattended access
// is turned off, unless an administrator changed it since.
func restoreSAS(dir string) {
	path := filepath.Join(dir, sasFile)
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var c ua.SASChange
	if json.Unmarshal(b, &c) == nil && ua.RestoreSAS(c) == nil {
		os.Remove(path)
	}
}

// serviceSignalArgs are the `service install` arguments for the rendezvous
// server chosen in the app: --signal ADDR, with --signal-pin KEY when its
// key is pinned, or --no-signal when the user chose none (reachable by
// address only). The service's own settings know nothing of the pin, and a
// server given on its command line takes none from them anyway.
func serviceSignalArgs() []string {
	all, _ := config.All()
	addr, pin := serviceServer(all)
	switch {
	case addr == "":
		return []string{"--no-signal"}
	case pin != "":
		return []string{"--signal", addr, "--signal-pin", pin}
	}
	return []string{"--signal", addr}
}

// serviceServer is the rendezvous server the Windows service is given, and
// the key it pins, from the user's settings all (serviceSignalArgs): ""
// for none. A pin goes only with an address, as signal.Resolve has it.
func serviceServer(all map[string]string) (addr, pin string) {
	addr = strings.TrimSpace(all[signal.SettingAddr])
	if addr == "" {
		return "", ""
	}
	return addr, strings.TrimSpace(all[signal.SettingPin])
}

// chosenServer is the rendezvous server and pin the Windows service would
// be given now (serviceServer), to compare with the ones it runs with.
func (a *App) chosenServer() (addr, pin string) {
	all, _ := config.AllIn(a.dir)
	return serviceServer(all)
}

// onChosenServer reports whether a host serves this app's settings folder
// (the app's own; on macOS and Linux also the background service, or a
// `remohop host` in a terminal) and already uses the rendezvous server and
// key that are in the settings, so that it need not start again for them.
func (a *App) onChosenServer() bool {
	hs, _ := hostd.ReadStatus(a.dir)
	if hs == nil {
		return false
	}
	addr, pin := a.chosenServer()
	return hs.Signal == addr && hs.SignalPin == pin
}

// waitServiceID waits for the newly started service to register and
// returns its ID. A service that registers late (a slow network) is not a
// failure: "" and no error, the ID shows later. A service whose host
// stopped is: the error is the host's last complaint from its log.
// Without a rendezvous server (noID) there is no ID to wait for: the host
// being up is enough.
func waitServiceID(ctx context.Context, dir string, logFrom int64, noID bool, wait time.Duration) (string, error) {
	deadline := time.Now().Add(wait)
	for {
		if st, _ := hostd.ReadStatus(dir); st != nil && (st.ID != "" || noID) {
			return st.ID, nil
		}
		if why := hostFailure(dir, logFrom); why != "" {
			if _, running := serviceStatus(ctx); !running {
				return "", Errorf("service_failed", "the service could not start: "+why)
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			if why := hostFailure(dir, logFrom); why != "" {
				return "", Errorf("service_failed", "the service could not start: "+why)
			}
			return "", nil
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// hostFailure is the reason the service's host last stopped, from the
// service log ("remohop: host: …" before "host stopped") after offset
// from, or "".
func hostFailure(dir string, from int64) string {
	b, err := os.ReadFile(filepath.Join(dir, "service.log"))
	if err != nil || int64(len(b)) <= from {
		return ""
	}
	b = b[from:]
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) == 0 || !strings.Contains(lines[len(lines)-1], "host stopped") {
		return ""
	}
	for i := len(lines) - 2; i >= 0 && i >= len(lines)-12; i-- {
		if l := strings.TrimSpace(lines[i]); strings.HasPrefix(l, "remohop: host: ") {
			return cli.Sanitize(strings.TrimPrefix(l, "remohop: host: "))
		}
	}
	return cli.Sanitize(strings.TrimSpace(lines[len(lines)-1]))
}

func fileSize(path string) int64 {
	if fi, err := os.Stat(path); err == nil {
		return fi.Size()
	}
	return 0
}

// serviceConfigDir is the Windows service's config directory (see
// internal/service: %ProgramData%\RemoHop).
func serviceConfigDir() (string, error) {
	return serviceDir(), nil
}

func serviceDir() string {
	base := os.Getenv("ProgramData")
	if base == "" {
		base = `C:\ProgramData`
	}
	return filepath.Join(base, "RemoHop")
}

// ServiceSessions lists the sessions of the unattended-access service. On
// Windows the service's state is the administrators' only, so this asks for
// an administrator (UAC) and also refreshes the service's ID.
func (a *App) ServiceSessions(ctx context.Context) ([]hostd.ControlSession, error) {
	if runtime.GOOS == "windows" {
		r, err := a.elevatedResult(ctx, "status", "")
		if r.ID != "" {
			a.setServiceID(r.ID)
		}
		if r.Sessions == nil {
			r.Sessions = []hostd.ControlSession{}
		}
		return r.Sessions, err
	}
	ss, err := hostd.ControlSessions(a.dir)
	if ss == nil {
		ss = []hostd.ControlSession{}
	}
	return ss, err
}

// UnattendedReveal returns the unattended-access password, which the user
// asked to see. On Windows it is in the service's settings, which only
// administrators can read, so this asks for one (UAC) and also refreshes
// the service's ID; on macOS and Linux it is in the user's own settings.
func (a *App) UnattendedReveal(ctx context.Context) (string, error) {
	if runtime.GOOS == "windows" {
		r, err := a.elevatedResult(ctx, "status", "", "--reveal")
		if r.ID != "" {
			a.setServiceID(r.ID)
		}
		return r.Password, err
	}
	all, err := config.All()
	if err != nil {
		return "", err
	}
	return all[hostd.SettingPassword], nil
}

// ServiceDisconnect ends a session of the service (0: all of them),
// elevated on Windows.
func (a *App) ServiceDisconnect(ctx context.Context, id int) error {
	if runtime.GOOS == "windows" {
		_, err := a.elevatedResult(ctx, "disconnect", "", "--id", strconv.Itoa(id))
		return err
	}
	_, err := hostd.ControlDisconnect(a.dir, id)
	return err
}

// ServicePassword changes the unattended password, elevated on Windows.
func (a *App) ServicePassword(ctx context.Context, password string) error {
	if err := CheckStrongPassword(password); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		_, err := a.elevatedResult(ctx, "password", password)
		return err
	}
	return config.Set(hostd.SettingPassword, auth.NormalizePassword(password))
}

// setServiceID remembers the Windows service's ID (its state is not readable
// without an administrator, so the app keeps what the elevated steps found).
func (a *App) setServiceID(id string) {
	unattended.mu.Lock()
	unattended.winID = signal.FormatID(id)
	unattended.at = time.Time{}
	unattended.mu.Unlock()
	a.update(func(s *Settings) { s.ServiceID = id })
}

// inDir reports whether path is inside dir (both cleaned and absolute).
func inDir(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsAbs(path) && rel != "." && !strings.HasPrefix(rel, "..")
}
