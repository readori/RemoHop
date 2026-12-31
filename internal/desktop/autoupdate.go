package desktop

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/url"
	"os"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/update"
)

// Installing updates automatically ("Install updates automatically" in
// Settings › Updates, off unless the user turns it on):
//
//  1. When a check finds a newer release that is not skipped, and this copy
//     can upgrade itself (a download from the website, in a folder the user
//     can write, with update keys in the build: UpdateState.AutoBlock is
//     empty), the release is downloaded at once in the background and
//     checked like "Upgrade now" does (the signed SHA256SUMS, and on macOS
//     the app's code signature). The new program waits next to the old one
//     (Target+".new"), not in place yet.
//  2. It goes in place, and the app restarts into it, only when nothing is
//     going on: nobody connected to this computer, no request waiting for
//     an answer, no computer open in a tab or window here (which also
//     covers file transfers, which run inside those sessions), no ffmpeg
//     install or administrator step under way, and that for a minute. The
//     app looks every minute and whenever its state changes.
//  3. If that moment never comes, it goes in place when the app quits, so
//     the next start is the new version. Renaming a running program is
//     allowed on Windows too (update.Install).
//  4. The new version says "Updated to vX.Y.Z" once (Settings.UpdatedTo).
//
// A failed download or check is shown in Settings › Updates and tried again
// at the next check; nothing is retried in between. Each step is logged.

// Defaults for how long nothing must go on before a staged update goes in
// place, and how often the app looks.
const (
	updateIdle     = time.Minute
	updateIdlePoll = time.Minute
)

// activity is what holds a staged update back.
type activity struct {
	Incoming   int    // sessions connected to this computer
	Requests   int    // connection and access requests waiting for an answer
	Outgoing   int    // sessions to other computers (tabs and their windows)
	Connecting int    // connections to other computers being made
	Tabs       int    // computers open in the page's tabs, connected or not
	Busy       string // another job: "ffmpeg" (installing it), "unattended" (an administrator step)
}

// why names the first thing that holds an update back: "incoming",
// "request", "outgoing", or the job; "" when nothing does.
func (x activity) why() string {
	switch {
	case x.Incoming > 0:
		return "incoming"
	case x.Requests > 0:
		return "request"
	case x.Outgoing > 0 || x.Connecting > 0 || x.Tabs > 0:
		return "outgoing"
	case x.Busy != "":
		return x.Busy
	}
	return ""
}

// autoIn is what decides whether a release is downloaded by itself.
type autoIn struct {
	On      bool   // the setting
	Block   string // UpdateState.AutoBlock
	Latest  string // the newest release known
	Current string // this copy
	Skip    string // the release the user skipped
	Staged  string // the release downloaded and waiting
	Busy    bool   // a download or the swap is under way
}

// wantDownload reports whether to download in.Latest now.
func wantDownload(in autoIn) bool {
	return in.On && in.Block == "" && !in.Busy && update.Newer(in.Latest, in.Current) &&
		in.Latest != in.Skip && in.Staged != in.Latest
}

// maybeAutoDownload starts downloading the newest release when the app
// installs updates by itself and it is not downloaded yet.
func (a *App) maybeAutoDownload() {
	block := a.updateState().AutoBlock
	a.mu.Lock()
	in := autoIn{On: a.settings.AutoInstall, Block: block, Latest: a.upd.latest, Current: a.upd.current,
		Skip: a.settings.SkipVersion, Staged: a.upd.stagedTag, Busy: a.upd.stage != "" || a.upd.applying}
	a.mu.Unlock()
	if wantDownload(in) {
		a.startDownload(in.Latest, true)
	}
}

// startDownload downloads and verifies tag in the background and stages
// it. auto: the automatic update asked (its failure shows in Settings, not
// in the bar). A download that "Upgrade now" waits for (upd.now) goes in
// place as soon as it is staged.
func (a *App) startDownload(tag string, auto bool) {
	a.mu.Lock()
	if a.upd.stage != "" || a.upd.applying || !a.upd.planOK {
		a.mu.Unlock()
		return
	}
	plan, old := a.upd.plan, a.upd.staged
	a.upd.staged, a.upd.stagedTag, a.upd.stagedSum, a.upd.waiting = "", "", "", ""
	a.upd.stage, a.upd.percent = "verifying", -1
	if auto {
		a.upd.autoErr = ""
	} else {
		a.upd.instErr = ""
	}
	a.mu.Unlock()
	if old != "" {
		os.RemoveAll(old)
	}
	a.wake()
	a.log.Info("update: downloading", "to", tag, "automatic", auto)
	go func() {
		staged, sum, err := a.download(plan, tag)
		a.mu.Lock()
		a.upd.stage, a.upd.percent = "", 0
		now := a.upd.now
		want := now || (a.settings.AutoInstall && a.settings.SkipVersion != tag && !a.updateManaged())
		switch {
		case err != nil:
			a.upd.now = false
			if now {
				a.upd.instErr = downloadError(err)
			} else {
				a.upd.autoErr = downloadError(err)
			}
		case want:
			a.upd.staged, a.upd.stagedTag, a.upd.stagedSum = staged, tag, sum
			a.upd.idleSince, a.upd.waiting = time.Time{}, ""
		}
		a.mu.Unlock()
		switch {
		case err != nil:
			a.log.Warn("update: the download failed; it is tried again at the next check", "to", tag, "err", err)
		case !want:
			os.RemoveAll(staged)
			a.log.Info("update: downloaded, but no longer wanted; removed", "to", tag)
		default:
			a.log.Info("update: downloaded and verified; waiting to put it in place", "to", tag)
		}
		a.wake()
		if err == nil && want && now {
			a.applyStaged(true)
		}
	}()
}

// download fetches and checks tag's release for plan (update.Download,
// and on macOS the app's signature) and returns the staged program and,
// for a single file, its SHA-256.
func (a *App) download(plan update.Plan, tag string) (staged, sum string, err error) {
	f := update.Fetcher{Client: a.cfg.UpdateClient, Base: a.cfg.UpdateBase}
	staged, err = update.Download(a.ctx, f, a.updateKeys(), tag, plan, func(stage string, pct int) {
		a.mu.Lock()
		a.upd.stage, a.upd.percent = stage, pct
		a.mu.Unlock()
		a.wake()
	})
	if err != nil {
		return "", "", err
	}
	if plan.Bundle {
		if err := update.VerifyBundle(staged); err != nil {
			os.RemoveAll(staged)
			return "", "", err
		}
		return staged, "", nil
	}
	sum, err = fileSum(staged)
	if err != nil {
		os.RemoveAll(staged)
		return "", "", err
	}
	return staged, sum, nil
}

func fileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// errStagedChanged: the staged program is not the one that was verified.
var errStagedChanged = errors.New("the downloaded program changed after it was verified")

// putInPlace checks the staged program once more (it waited on disk) and
// swaps it in.
func putInPlace(plan update.Plan, staged, sum string) error {
	if plan.Bundle {
		if err := update.VerifyBundle(staged); err != nil {
			return err
		}
	} else if got, err := fileSum(staged); err != nil {
		return err
	} else if sum == "" || got != sum {
		return errStagedChanged
	}
	return update.Install(plan, staged)
}

// applyStaged puts the staged release in place and, with restart, starts
// it and quits this one. Without restart (the app is quitting) the next
// start is the new version. Once per run.
func (a *App) applyStaged(restart bool) error {
	a.mu.Lock()
	if a.upd.applying || a.upd.staged == "" {
		a.mu.Unlock()
		return nil
	}
	a.upd.applying = true
	plan, staged, tag, sum := a.upd.plan, a.upd.staged, a.upd.stagedTag, a.upd.stagedSum
	a.upd.stage, a.upd.percent = "installing", -1
	a.mu.Unlock()
	a.wake()
	a.log.Info("update: putting the new version in place", "to", tag, "restart", restart)
	err := putInPlace(plan, staged, sum)
	a.mu.Lock()
	now := a.upd.now
	a.upd.staged, a.upd.stagedTag, a.upd.stagedSum, a.upd.waiting, a.upd.now = "", "", "", "", false
	if err != nil {
		a.upd.stage, a.upd.applying = "", false
		if now {
			a.upd.instErr = err.Error()
		} else {
			a.upd.autoErr = err.Error()
		}
		a.mu.Unlock()
		os.RemoveAll(staged)
		a.log.Warn("update: could not put the new version in place; the old one stays", "to", tag, "err", err)
		a.wake()
		return err
	}
	if restart {
		a.upd.stage = "restarting"
	} else {
		a.upd.stage = ""
	}
	quit := a.quit
	a.mu.Unlock()
	a.update(func(s *Settings) { s.UpdatedTo, s.UpdatedAt = tag, a.cfg.Now().UTC() })
	if !restart {
		a.log.Info("update: the new version is in place; it runs at the next start", "to", tag)
		return nil
	}
	if err := a.restart(plan); err != nil {
		a.mu.Lock()
		a.upd.stage, a.upd.instErr = "", "installed; it runs when RemoHop starts again ("+err.Error()+")"
		a.mu.Unlock()
		a.log.Warn("update: the new version is in place but did not start", "to", tag, "err", err)
		a.wake()
		return err
	}
	a.log.Info("update: upgraded; starting the new version", "to", tag)
	if quit != nil {
		quit()
	}
	return nil
}

// restart starts the program now in place (cfg.UpdateRestart in tests).
func (a *App) restart(plan update.Plan) error {
	if a.cfg.UpdateRestart != nil {
		return a.cfg.UpdateRestart(plan)
	}
	hidden := false
	if a.hidden != nil {
		hidden = a.hidden()
	}
	return restartInto(plan, restartArgs(os.Args[1:], hidden))
}

// activityNow is what goes on in the app now.
func (a *App) activityNow() activity {
	if a.testActivity != nil {
		return a.testActivity()
	}
	var x activity
	a.mu.Lock()
	h, gw := a.host, a.gw
	x.Tabs = a.upd.tabs
	a.mu.Unlock()
	if h != nil {
		x.Incoming, x.Requests = usingHost(h), len(h.Pending())
	}
	if gw != nil {
		x.Outgoing, x.Connecting = len(gw.Sessions()), gw.PendingAttempts()
	}
	if a.ffmpeg.State().Stage != "" {
		x.Busy = "ffmpeg"
	}
	unattended.mu.Lock()
	if unattended.busy {
		x.Busy = "unattended"
	}
	unattended.mu.Unlock()
	return x
}

// usingHost is how many devices use this computer through h now. One that
// is only connected (Session.Quiet) connects again by itself.
func usingHost(h *hostd.Host) int {
	n := 0
	for _, s := range h.Sessions() {
		if !s.Quiet() {
			n++
		}
	}
	return n
}

// tryApply puts a staged update in place when nothing has held it back
// for a while (cfg.UpdateIdle).
func (a *App) tryApply() {
	a.mu.Lock()
	ok := a.upd.staged != "" && !a.upd.applying && !a.upd.now && a.settings.AutoInstall
	a.mu.Unlock()
	if !ok {
		return
	}
	why := a.activityNow().why()
	now := a.cfg.Now()
	grace := a.cfg.UpdateIdle
	if grace == 0 {
		grace = updateIdle
	} else if grace < 0 {
		grace = 0
	}
	a.mu.Lock()
	changed := why != a.upd.waiting
	a.upd.waiting = why
	if why != "" {
		a.upd.idleSince = time.Time{}
	} else if a.upd.idleSince.IsZero() {
		a.upd.idleSince = now
	}
	ready := why == "" && now.Sub(a.upd.idleSince) >= grace
	tag := a.upd.stagedTag
	a.mu.Unlock()
	if changed {
		if why != "" {
			a.log.Info("update: waiting until RemoHop is not in use", "to", tag, "busy", why)
		} else {
			a.log.Info("update: RemoHop is not in use", "to", tag)
		}
		a.wake()
	}
	if ready {
		a.applyStaged(true)
	}
}

// autoLoop looks for the moment to put a staged update in place: every
// minute and whenever the state changes. It also restarts a background
// service that still runs the old program (macOS, Linux).
func (a *App) autoLoop() {
	ch, cancel := a.Subscribe()
	defer cancel()
	poll := a.cfg.UpdateIdlePoll
	if poll <= 0 {
		poll = updateIdlePoll
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		tick := false
		select {
		case <-a.ctx.Done():
			return
		case <-ch:
		case <-t.C:
			tick = true
		}
		a.tryApply()
		if tick {
			a.restartOldService()
			a.recheckService()
			a.mu.Lock()
			plan, ok := a.upd.plan, a.upd.planOK && !a.upd.applying
			a.mu.Unlock()
			if ok {
				a.cleanupOldProgram(plan)
			}
		}
	}
}

// applyOnQuit puts a staged update in place as the app quits: the next
// start is the new version.
func (a *App) applyOnQuit() {
	a.mu.Lock()
	ok := a.upd.staged != "" && !a.upd.applying && (a.settings.AutoInstall || a.upd.now)
	a.mu.Unlock()
	if ok {
		a.log.Info("update: quitting; putting the downloaded version in place first")
		a.applyStaged(false)
	}
}

// discardStaged removes a staged update nobody wants any more (the setting
// switched off, the release skipped). Not one "Upgrade now" waits for.
func (a *App) discardStaged(why string) {
	a.mu.Lock()
	if a.upd.applying || a.upd.now || a.upd.staged == "" {
		a.mu.Unlock()
		return
	}
	staged, tag := a.upd.staged, a.upd.stagedTag
	a.upd.staged, a.upd.stagedTag, a.upd.stagedSum, a.upd.waiting = "", "", "", ""
	a.mu.Unlock()
	os.RemoveAll(staged)
	a.log.Info("update: removed the downloaded version", "to", tag, "why", why)
	a.wake()
}

// SetAutoInstall switches "Install updates automatically" on or off. On
// downloads a newer release already known at once; off removes one
// downloaded and waiting.
func (a *App) SetAutoInstall(on bool) error {
	if on {
		if b := a.updateState().AutoBlock; b != "" {
			return Errorf("auto_blocked", "this copy cannot install updates by itself ("+b+")")
		}
	}
	if err := a.update(func(s *Settings) { s.AutoInstall = on }); err != nil {
		return err
	}
	a.log.Info("install updates automatically", "on", on)
	if on {
		go a.maybeAutoDownload()
	} else {
		a.mu.Lock()
		a.upd.autoErr = ""
		a.mu.Unlock()
		a.discardStaged("automatic updates switched off")
	}
	return nil
}

// downloadError is a download's failure as the page shows it: a release
// server that cannot be reached says so, without the request's details
// (which the log keeps).
func downloadError(err error) string {
	if _, ok := errors.AsType[*url.Error](err); ok {
		return "the download server cannot be reached"
	}
	return err.Error()
}

// UpdateSeen: the page told the user "Updated to ...".
func (a *App) UpdateSeen() error {
	return a.update(func(s *Settings) { s.UpdatedTo = "" })
}

// SetOpenTabs records how many computers are open in the page's tabs.
func (a *App) SetOpenTabs(n int) {
	n = min(max(n, 0), 1000)
	a.mu.Lock()
	a.upd.tabs = n
	a.mu.Unlock()
	a.wake()
}
