package desktop

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/nowindow"
	"github.com/readori/RemoHop/internal/update"
)

// The unattended-access service after the app upgrades itself.
//
// Windows: the service runs its own copy of the program,
// %ProgramFiles%\RemoHop\RemoHop-service.exe (remohop.exe before 1.0.18,
// #340), which only administrators can change
// (`service install` copies it there). Upgrading the app leaves that copy
// as it was: the app reads the copy's version and, when it is older, offers
// one action, "Update the unattended-access service too", which runs the
// administrator step "update" (one UAC prompt). Nothing is done without it.
// The same step installs the service's copy of ffmpeg when it has none (a
// service from before RemoHop installed one), and replaces it when RemoHop
// installed it from an earlier pin than this program's (see serviceFFmpeg).
//
// macOS and Linux: the per-user service (LaunchAgent, systemd --user) runs
// the app's own program file, which the upgrade replaced, but the running
// service is still the old program. The app restarts it, which needs no
// administrator, once nobody is connected through it.

// serviceVersion is the version the program at exe (the service's copy)
// says it is, read with `exe version` when the file changed since the last
// time: as it says it, which may not be a release version ("1.0.10-test+
// 4f68ddd", a test build), or "" when it could not be asked or said
// nothing like a version. unattended.mu is held.
func (u *unattendedCache) serviceVersion(ctx context.Context, exe string) string {
	if exe == "" {
		return ""
	}
	fi, err := os.Stat(exe)
	if err != nil {
		return ""
	}
	key := fmt.Sprintf("%s|%d|%d", exe, fi.Size(), fi.ModTime().UnixNano())
	if key == u.svcKey {
		return u.svcVer
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, exe, "version")
	cmd.Stdout = &out
	if err := nowindow.Set(cmd).Run(); err != nil {
		return ""
	}
	u.svcKey, u.svcVer = key, parseVersionOutput(out.String())
	return u.svcVer
}

// parseVersionOutput reads what `remohop version` prints ("remohop
// v1.2.3"): the version as printed, release or not; "" when it is not
// that.
func parseVersionOutput(s string) string {
	f := strings.Fields(s)
	if len(f) < 2 || f[0] != "remohop" {
		return ""
	}
	// Shown to the user as it is: a version, not a paragraph.
	if v := f[1]; len(v) <= 64 {
		return v
	}
	return f[1][:64]
}

// serviceBehind reports whether the service, whose program says it is
// svc (parseVersionOutput: "" if it could not be asked), is not shown to
// be as new as this app (current), so that updating it is offered. A
// version that parses is compared. One that does not (a test or
// development build) counts as older, unless it is this app's own
// version exactly: a service from an old test build ("1.0.10-test+4f68ddd")
// was taken for up to date, kept running after the app had upgraded to
// v1.0.12, and spoke a control channel the app no longer knew. A service
// that could not be asked, and an app whose own version does not parse
// (nothing to update it to that is known to be newer), are left alone.
func serviceBehind(current, svc string) bool {
	if svc == "" || svc == current {
		return false
	}
	if _, ok := update.ParseVersion(current); !ok {
		return false
	}
	if _, ok := update.ParseVersion(svc); !ok {
		return true
	}
	return update.Newer(current, svc)
}

// UpdateService brings the unattended-access service to this program's
// version. Windows: the administrator step "update" (one UAC prompt);
// macOS and Linux: a restart of the user's service.
func (a *App) UpdateService(ctx context.Context) error {
	st := a.UnattendedState()
	if !st.Installed {
		return Errorf("bad_request", "unattended access is not on")
	}
	a.setBusy(true, nil)
	var err error
	if runtime.GOOS == "windows" {
		a.log.Info("asking an administrator to update the unattended-access service", "from", st.Outdated)
		// The step may go on installing or replacing the service's
		// ffmpeg after the service is up again: then this returns,
		// and unattended access shows "Working" until it ends.
		var r elevatedResult
		r, err = a.elevatedStep(ctx, "update", "", func(r elevatedResult, err error) {
			a.setBusy(false, a.serviceFFmpegResult(r, err))
		})
		if r.ID != "" {
			a.setServiceID(r.ID)
		}
		if err == nil && r.More {
			a.log.Info("the unattended-access service runs this version now; installing its ffmpeg")
			serviceUpdated(st.Outdated)
			return nil
		}
	} else {
		err = runService(ctx, "restart")
	}
	if err != nil {
		a.log.Warn("the unattended-access service was not updated", "err", err)
	} else {
		a.log.Info("the unattended-access service runs this version now")
		serviceUpdated(st.Outdated)
	}
	a.setBusy(false, err)
	return err
}

// serviceUpdated records that the service, which said it was from, was
// updated: it is no longer taken to be one that does not answer, and if it
// still says from (a version that is not a release), that is not offered
// again. Only a finished update counts: one the administrator declined or
// that failed is offered again.
func serviceUpdated(from string) {
	unattended.mu.Lock()
	unattended.svcTried = from
	unattended.svcStale, unattended.at = false, time.Time{}
	unattended.mu.Unlock()
}

// restartOldService restarts the user's background service (macOS,
// Linux) when it still runs the program this app replaced: it runs this
// program's file, and it started before the upgrade (Settings.UpdatedAt)
// or says another version (older hosts say none). The version is what
// catches an upgrade made by v1.0.9, which did not record when it
// upgraded: its background service ran on, as v1.0.9, after the app had
// become v1.0.10. Only when nobody uses it (a connection with nothing
// going on comes back by itself) or waits for an answer; once per run.
func (a *App) restartOldService() {
	if runtime.GOOS == "windows" || a.svcRestarted {
		return
	}
	a.mu.Lock()
	at, current := a.settings.UpdatedAt, a.upd.current
	a.mu.Unlock()
	hs, _ := hostd.ReadStatus(a.dir)
	if hs == nil || !serviceOutdated(hs, at, current) {
		return
	}
	if hs.Busy() > 0 || hs.Pending > 0 {
		return // the next minute
	}
	si, _ := askService(a.ctx)
	if !si.Installed || !si.Running || !sameProgram(si.Exe, executable()) {
		a.svcRestarted = true
		return
	}
	if _, other := a.otherService(si); other {
		// The old host on this app's settings is not that service.
		a.svcRestarted = true
		return
	}
	a.svcRestarted = true
	a.log.Info("update: restarting the background service, which still runs the old version")
	if err := runService(a.ctx, "restart"); err != nil {
		a.log.Warn("update: the background service could not be restarted", "err", err)
	}
	unattended.mu.Lock()
	unattended.at = time.Time{}
	unattended.mu.Unlock()
	a.wake()
}

// serviceOutdated reports whether the host whose status is hs runs an
// older program than this one (current), given when this app last
// upgraded itself (at, zero if it does not know).
func serviceOutdated(hs *hostd.Status, at time.Time, current string) bool {
	if !at.IsZero() && !hs.Started.IsZero() && hs.Started.Before(at) {
		return true
	}
	if _, ok := update.ParseVersion(current); !ok {
		return false // a development build: nothing to compare with
	}
	return hs.Version != current
}

// sameProgram reports whether a and b are the same file.
func sameProgram(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(fa, fb)
}
