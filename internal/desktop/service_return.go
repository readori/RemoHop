package desktop

import (
	"time"

	"github.com/readori/RemoHop/internal/hostd"
)

// The user's background service (macOS, Linux) and the app's own host run on
// the same settings folder, and only one of them can: the one that comes
// second finds the other's status file. The app is made for coming second,
// it adds its password to the service's ID (startFront). The service is not:
// it ends ("host: already running"), the system starts it again some seconds
// later, and so on for as long as the app serves the computer. Unattended
// access is gone then, and the computer is only reachable while the app runs
// and somebody sits there to allow a connection.
//
// So the app does not take the computer while its service is on its way
// (waitForService), and gives it back when it has it anyway (giveBack). Seen
// on a Mac: the app had updated itself, restarted the service for the new
// version, and served the computer before the new service was up.

var (
	// serviceComes is how long the app waits for its service to serve the
	// computer: launchd starts a job that has just ended after 10 s.
	serviceComes = 15 * time.Second
	// giveBackAgain is how long the app keeps the computer after its
	// service did not come up.
	giveBackAgain = 30 * time.Minute
)

// serviceWanted reports whether the user's background service is there to
// serve this computer from the app's settings folder: it runs, or the system
// keeps starting it. Not on Windows, whose service has an identity of its
// own (serviceRuns).
func (a *App) serviceWanted() bool {
	if ownServiceIdentity {
		return false
	}
	si, _ := askService(a.ctx)
	if !si.Installed || !si.Running && !si.Starting {
		return false
	}
	_, other := a.otherService(si)
	return !other
}

// waitForService gives the user's background service the time to come up
// before the app serves the computer itself. It reports whether the start of
// the app's host numbered gen (startGen) is still wanted.
func (a *App) waitForService(gen int) bool {
	wanted := func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.startGen == gen && a.ctx.Err() == nil
	}
	if hs, _ := hostd.ReadStatus(a.dir); hs != nil || !a.serviceWanted() {
		return wanted()
	}
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for end := time.Now().Add(serviceComes); time.Now().Before(end); {
		select {
		case <-a.ctx.Done():
			return false
		case <-t.C:
		}
		if !wanted() {
			return false
		}
		if hs, _ := hostd.ReadStatus(a.dir); hs != nil {
			return true
		}
	}
	a.log.Warn("the background service does not come up; the app serves this computer instead")
	return wanted()
}

// giveBack hands this computer from the app's own host to the user's
// background service, when that is there to serve it and found the app in
// its place. Only while nobody is connected or asks to be, and with the
// temporary password somebody may have been told already.
func (a *App) giveBack() {
	now := a.cfg.Now()
	a.mu.Lock()
	h, gen := a.host, a.startGen
	serves := a.settings.Incoming && h != nil && !a.front
	a.mu.Unlock()
	if !serves || now.Before(a.giveBackAt) || !a.serviceWanted() {
		return
	}
	if x := a.activityNow(); x.Incoming > 0 || x.Requests > 0 || x.Busy == "unattended" {
		return // the next minute
	}
	a.mu.Lock()
	same := a.startGen == gen
	a.mu.Unlock()
	if !same {
		return
	}
	a.giveBackAt = now.Add(giveBackAgain)
	a.log.Info("the background service cannot start while the app serves this computer; giving it back")
	password, _ := h.TempPassword()
	a.stopHost()
	// The system may be waiting before it tries again.
	if err := runService(a.ctx, "restart"); err != nil {
		a.log.Warn("the background service could not be started", "err", err)
	}
	a.mu.Lock()
	on := a.settings.Incoming
	a.mu.Unlock()
	if !on {
		return
	}
	a.startHost()
	a.mu.Lock()
	h = a.host
	a.mu.Unlock()
	if h != nil && password != "" {
		if err := h.SetTempPassword(password); err != nil {
			a.log.Warn("the temporary password could not be kept", "err", err)
		}
	}
}
