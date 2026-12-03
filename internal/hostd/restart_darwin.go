package hostd

import (
	"os"
	"os/exec"
	"strings"
)

// macRestarter restarts macOS from the host process: as root (the
// LaunchDaemon) with shutdown(8); as a user through System Events, as the
// Apple menu's Restart does, so that applications are asked to quit.
type macRestarter struct{ root bool }

func systemRestarter() Restarter { return macRestarter{root: os.Geteuid() == 0} }

const automationHint = "macOS did not let RemoHop ask System Events to restart: allow it under System Settings > Privacy & Security > Automation"

// Unattended: the LaunchDaemon (root) starts at boot; the app and a
// LaunchAgent only once the user logs in.
func (r macRestarter) Unattended() bool { return r.root }

func (r macRestarter) Check() error {
	prog := "/usr/bin/osascript"
	if r.root {
		prog = "/sbin/shutdown"
	}
	if _, err := exec.LookPath(prog); err != nil {
		return &RestartError{Code: RestartUnsupported, Message: prog + " is missing"}
	}
	return nil
}

func (r macRestarter) Restart() error {
	if r.root {
		_, err := runRestartCmd("/sbin/shutdown", "-r", "now")
		return err
	}
	// The first time, macOS may ask the user at the computer to allow
	// this; an application that refuses to quit cancels the restart
	// later, which nothing here sees.
	out, err := runRestartCmd("/usr/bin/osascript", "-e", `tell application "System Events" to restart`)
	if err != nil && (strings.Contains(out, "-1743") || strings.Contains(out, "Not authorized")) {
		return &RestartError{Code: RestartNotPermitted, Message: automationHint}
	}
	return err
}
