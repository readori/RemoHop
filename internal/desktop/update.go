package desktop

import (
	"context"
	"crypto/ed25519"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nowindow"
	"github.com/readori/RemoHop/internal/update"
)

// Checking for a newer release: once shortly after start, then once a day
// while the app runs. Only the version file is read; the app tells the
// user and offers "Upgrade now" (or the download page, or the package
// manager's command). With "Install updates automatically" on, a copy
// that can upgrade itself also downloads and verifies a newer release at
// once and puts it in place when nobody uses the app, or when it quits
// (autoupdate.go).
const (
	updateDelay = 30 * time.Second
	updateEvery = 24 * time.Hour
	// NoUpdateCheckEnv switches the check off for managed installations,
	// whatever the setting says.
	NoUpdateCheckEnv = "REMOHOP_NO_UPDATE_CHECK"
)

// UpdateState is the update check as the page shows it.
type UpdateState struct {
	// Auto: the app checks by itself (the setting).
	Auto bool `json:"auto"`
	// Managed: switched off by REMOHOP_NO_UPDATE_CHECK.
	Managed  bool   `json:"managed"`
	Checking bool   `json:"checking"`
	Checked  int64  `json:"checked,omitempty"` // Unix milliseconds of the last answer
	Current  string `json:"current"`
	Latest   string `json:"latest,omitempty"`
	// Available: Latest is newer than this copy.
	Available bool `json:"available"`
	// Skipped: the user chose to skip Latest.
	Skipped bool          `json:"skipped"`
	Error   string        `json:"error,omitempty"`
	Method  update.Method `json:"method"`
	// CanInstall: "Upgrade now" can replace this copy (a download from
	// the website, in a place the user can write, with trusted update
	// keys in this build).
	CanInstall bool `json:"can_install"`
	// Stage is the upgrade under way: verifying, downloading (Percent),
	// installing, restarting; InstallError the last one's failure.
	Stage        string `json:"stage,omitempty"`
	Percent      int    `json:"percent"`
	InstallError string `json:"install_error,omitempty"`

	// AutoInstall: "Install updates automatically" is on (the setting).
	AutoInstall bool `json:"auto_install"`
	// AutoBlock says why this copy cannot install updates by itself,
	// whatever the setting: "managed" (REMOHOP_NO_UPDATE_CHECK),
	// "package" (a package manager installed it: Method says which),
	// "readonly" (the user cannot write where it is), "unsupported"
	// (quick support, an unknown system) or "keys" (no update keys in
	// this build). Empty: it can.
	AutoBlock string `json:"auto_block,omitempty"`
	// Ready is the release downloaded, verified and waiting to be put in
	// place; Waiting says what it waits for (an activity of
	// activity.why), empty when nothing holds it.
	Ready   string `json:"ready,omitempty"`
	Waiting string `json:"waiting,omitempty"`
	// AutoError is why the last automatic download failed (it is tried
	// again at the next check).
	AutoError string `json:"auto_error,omitempty"`
	// Updated: this copy is the release the app just put in place of the
	// old one, and the user has not been told yet.
	Updated string `json:"updated,omitempty"`
}

type updateInfo struct {
	current  string // this copy's version (cli.Version; tests change it)
	checking bool
	checked  time.Time
	latest   string
	err      string
	method   update.Method
	plan     update.Plan
	planOK   bool
	planWhy  string // why not: "readonly" or "unsupported"
	stage    string
	percent  int
	instErr  string

	// The automatic update (autoupdate.go).
	staged    string // the verified new program next to the old one, not in place yet
	stagedTag string
	stagedSum string    // its SHA-256 (a file; a macOS bundle is checked by its signature)
	now       bool      // put it in place and restart as soon as it is staged ("Upgrade now")
	autoErr   string    // the last automatic download's failure
	applying  bool      // the swap is under way
	idleSince time.Time // since when nothing has held a staged update
	waiting   string    // what holds it now
	tabs      int       // computers open in the page's tabs, as the page says
}

func executable() string {
	exe, err := os.Executable()
	if err == nil {
		if r, err := filepath.EvalSymlinks(exe); err == nil {
			exe = r
		}
	}
	return exe
}

func detectMethod() update.Method {
	return update.Detect(update.Env{GOOS: runtime.GOOS, Exe: executable(), Getenv: os.Getenv, Exists: func(p string) bool {
		_, err := os.Stat(p)
		return err == nil
	}})
}

// newUpdateInfo works out how this copy is upgraded.
func newUpdateInfo(current string) updateInfo {
	u := updateInfo{current: current, method: detectMethod()}
	if u.method.Kind == update.KindDownload {
		// Writable creates a file next to the program: once, here, not at
		// every state the page is sent.
		p, err := update.PlanFor(runtime.GOOS, runtime.GOARCH, executable())
		switch {
		case err != nil:
			u.planWhy = "unsupported"
		case !p.Writable():
			u.planWhy = "readonly"
		default:
			u.plan, u.planOK = p, true
		}
	}
	return u
}

func (a *App) updateManaged() bool { return os.Getenv(NoUpdateCheckEnv) != "" }

// updateAuto reports whether the app checks by itself.
func (a *App) updateAuto() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.updateManaged() && (a.settings.UpdateCheck == nil || *a.settings.UpdateCheck)
}

func (a *App) updateState() UpdateState {
	a.mu.Lock()
	u, skip := a.upd, a.settings.SkipVersion
	auto := a.settings.UpdateCheck == nil || *a.settings.UpdateCheck
	autoInstall, updatedTo := a.settings.AutoInstall, a.settings.UpdatedTo
	a.mu.Unlock()
	st := UpdateState{Auto: auto, Managed: a.updateManaged(), Checking: u.checking, Current: u.current,
		Latest: u.latest, Error: u.err, Method: u.method}
	if !u.checked.IsZero() {
		st.Checked = u.checked.UnixMilli()
	}
	st.Available = u.latest != "" && update.Newer(u.latest, u.current)
	st.Skipped = st.Available && skip == u.latest
	st.Stage, st.Percent, st.InstallError = u.stage, u.percent, u.instErr
	st.AutoBlock = a.autoBlock(u)
	st.CanInstall = st.Available && u.planOK && len(a.updateKeys()) > 0
	st.AutoInstall = autoInstall && st.AutoBlock == ""
	if u.staged != "" {
		st.Ready, st.Waiting = u.stagedTag, u.waiting
	}
	st.AutoError = u.autoErr
	if updatedTo != "" && updatedTo == u.current {
		st.Updated = updatedTo
	}
	return st
}

// autoBlock is UpdateState.AutoBlock.
func (a *App) autoBlock(u updateInfo) string {
	switch {
	case a.updateManaged():
		return "managed"
	case u.method.Kind != update.KindDownload:
		return "package"
	case !u.planOK && u.planWhy != "":
		return u.planWhy
	case !u.planOK:
		return "unsupported"
	case len(a.updateKeys()) == 0:
		return "keys"
	}
	return ""
}

// updateKeys are the keys a release must be signed with (a test seam).
func (a *App) updateKeys() []ed25519.PublicKey {
	if a.cfg.UpdateKeys != nil {
		return a.cfg.UpdateKeys
	}
	return update.Keys()
}

// InstallUpdate upgrades this copy to the latest release: downloads its
// archive, checks it against the release's signed SHA256SUMS (and on macOS
// the app's code signature), swaps the program, starts the new one and
// calls done, which quits this one. A release already downloaded by the
// automatic update is put in place at once; one being downloaded is put in
// place when it is ready. It refuses while anyone is connected to this
// computer. Progress and failure are in the state.
func (a *App) InstallUpdate(done func()) error {
	st := a.updateState()
	if !st.CanInstall {
		return Errorf("bad_request", "this copy cannot upgrade itself; download the new version")
	}
	if h, err := a.running(); err == nil && usingHost(h) > 0 {
		return Errorf("busy_sessions", "someone is connected to this computer; disconnect first")
	}
	a.mu.Lock()
	if a.upd.applying || a.upd.stage == "restarting" {
		a.mu.Unlock()
		return Errorf("busy", "an upgrade is already under way")
	}
	if done != nil {
		a.quit = done
	}
	staged := a.upd.staged != "" && a.upd.stagedTag == a.upd.latest
	downloading := a.upd.stage != ""
	a.upd.now, a.upd.instErr = true, ""
	a.mu.Unlock()
	switch {
	case staged:
		a.log.Info("upgrade: putting the downloaded release in place", "to", st.Latest)
		go a.applyStaged(true)
	case downloading:
		a.log.Info("upgrade: it goes in place as soon as the download is verified", "to", st.Latest)
	default:
		a.startDownload(st.Latest, false)
	}
	a.wake()
	return nil
}

// restartInto starts the upgraded program with args. The new one waits
// for this one to let go of the one-app lock (WaitLockEnv) instead of
// showing this one's window.
func restartInto(plan update.Plan, args []string) error {
	exe := plan.Target
	if plan.Bundle {
		exe = filepath.Join(plan.Target, "Contents", "MacOS", filepath.Base(executable()))
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), WaitLockEnv+"=1")
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Process.Release()
	return nil
}

// restartArgs are the arguments the upgraded program starts with: this
// one's, in the tray (--hidden) when this one's window is hidden there,
// with its window when it is shown. With no arguments (a double-clicked
// RemoHop.exe or RemoHop.app) the program runs the app.
func restartArgs(args []string, hidden bool) []string {
	out := make([]string, 0, len(args)+2)
	for _, a := range args {
		if a != "--hidden" && a != "-hidden" && a != "--hidden=true" {
			out = append(out, a)
		}
	}
	if !hidden {
		return out
	}
	if len(out) == 0 {
		return []string{"app", "--hidden"}
	}
	return append(out, "--hidden")
}

// WaitLockEnv tells a starting app to wait for the running one to quit
// (an upgrade restarting it) rather than show that one's window.
const WaitLockEnv = "REMOHOP_UPGRADE_RESTART"

// cleanupUpdate removes what an earlier upgrade left (the old program, a
// staged one that never went in place).
func (a *App) cleanupUpdate() {
	a.mu.Lock()
	plan, ok := a.upd.plan, a.upd.planOK
	a.mu.Unlock()
	if ok {
		update.CleanupStaged(plan)
		a.cleanupOldProgram(plan)
	}
}

// cleanupOldProgram removes the program that an upgrade replaced, unless
// it is an app bundle that the background host still runs from: without it
// that host could not record the screen any more (update.CleanupOld).
// autoLoop calls it again once that host was restarted.
func (a *App) cleanupOldProgram(plan update.Plan) {
	if !update.OldLeft(plan) {
		return
	}
	if plan.Bundle {
		a.mu.Lock()
		at, current := a.settings.UpdatedAt, a.upd.current
		a.mu.Unlock()
		if hs, _ := hostd.ReadStatus(a.dir); hs != nil && hs.PID != os.Getpid() && serviceOutdated(hs, at, current) {
			return
		}
	}
	update.CleanupOld(plan)
}

// updateLoop checks after a short delay and then once a day. It looks
// every hour whether a day has passed, so a computer that slept through
// the day still checks soon after it wakes.
func (a *App) updateLoop() {
	delay, every := a.cfg.UpdateDelay, a.cfg.UpdateEvery
	if delay <= 0 {
		delay = updateDelay
	}
	if every <= 0 {
		every = updateEvery
	}
	poll := min(time.Hour, every)
	t := time.NewTimer(delay)
	defer t.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-t.C:
		}
		a.mu.Lock()
		last := a.upd.checked
		a.mu.Unlock()
		if a.updateAuto() && (last.IsZero() || a.cfg.Now().Sub(last) >= every) {
			a.CheckUpdate(a.ctx)
		}
		t.Reset(poll)
	}
}

// CheckUpdate reads the version file now. The outcome is in the state;
// a newer release is downloaded at once when the app installs updates
// automatically.
func (a *App) CheckUpdate(ctx context.Context) {
	a.mu.Lock()
	if a.upd.checking {
		a.mu.Unlock()
		return
	}
	a.upd.checking = true
	a.mu.Unlock()
	a.wake()

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	client := a.cfg.UpdateClient
	if client == nil {
		client = &http.Client{}
	}
	r, err := update.Fetch(ctx, client, a.cfg.UpdateURL)

	a.mu.Lock()
	a.upd.checking = false
	if err != nil {
		a.upd.err = "check_failed"
		a.mu.Unlock()
		a.log.Info("update check failed", "err", err)
		a.wake()
		return
	}
	was, current := a.upd.latest, a.upd.current
	a.upd.err, a.upd.latest, a.upd.checked = "", r.Version, a.cfg.Now()
	a.mu.Unlock()
	if r.Version != was && update.Newer(r.Version, current) {
		a.log.Info("a newer release is available", "current", current, "latest", r.Version)
	}
	a.wake()
	a.maybeAutoDownload()
}

// SetUpdateAuto switches the daily check on or off.
func (a *App) SetUpdateAuto(on bool) error {
	return a.update(func(s *Settings) {
		if on {
			s.UpdateCheck = nil // the default
		} else {
			off := false
			s.UpdateCheck = &off
		}
	})
}

// SkipUpdate stops showing the notice for version (the next one shows
// again). An empty version shows it again.
func (a *App) SkipUpdate(version string) error {
	if version != "" {
		if v, ok := update.ParseVersion(version); !ok || v.Pre != "" {
			return Errorf("bad_request", "not a release version")
		}
	}
	if err := a.update(func(s *Settings) { s.SkipVersion = version }); err != nil {
		return err
	}
	a.mu.Lock()
	skipStaged := version != "" && a.upd.stagedTag == version
	a.mu.Unlock()
	if skipStaged {
		a.discardStaged("the user skipped " + version)
	}
	return nil
}

// UpdateLink is the page to open for target: "download" (the website's
// download page in lang) or "notes" (the latest release's page).
func (a *App) UpdateLink(target, lang string) (string, error) {
	switch target {
	case "download":
		return update.DownloadURL(normLang(lang)), nil
	case "notes":
		a.mu.Lock()
		latest := a.upd.latest
		a.mu.Unlock()
		if latest == "" {
			return "", Errorf("bad_request", "no release known yet")
		}
		return update.Release{Version: latest}.NotesURL(), nil
	}
	return "", Errorf("bad_request", "unknown page")
}

// openURL opens an https address in the default browser.
func openURL(u string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("/usr/bin/open", u)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	if err := nowindow.Set(cmd).Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// TelegramURL is the project's Telegram channel (the website's support
// page and footer link to it too).
const TelegramURL = "https://t.me/remohop"

// sitePage is one of the pages the app links to (Settings › About, and
// the guide): privacy, terms, licensing, support or the AI agents guide on
// the website, in lang, or the Telegram channel. Only these: the page
// cannot ask the app to open anything else.
func sitePage(page, lang string) (string, error) {
	switch page {
	case "telegram":
		return TelegramURL, nil
	case "privacy", "terms", "licensing", "support", "docs/ai-agents":
	default:
		return "", Errorf("bad_request", "unknown page")
	}
	if normLang(lang) == "zh" {
		return "https://remohop.com/zh/" + page + "/", nil
	}
	return "https://remohop.com/" + page + "/", nil
}
