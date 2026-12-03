package hostd

import (
	"context"
	"os"
	"strings"
)

// macRestarter restarts macOS from the host process: as root (the
// LaunchDaemon) with shutdown(8); as a user through System Events, as the
// Apple menu's Restart does, so that applications are asked to quit.
type macRestarter struct{ root bool }

func systemRestarter() Restarter { return macRestarter{root: os.Geteuid() == 0} }

const automationHint = "macOS did not let RemoHop ask System Events to restart: allow it under System Settings > Privacy & Security > Automation"

// Unattended: the LaunchDaemon `remohop service install --system` makes
// (root, started by launchd with its com.remohop.* label) starts at boot;
// the app, a LaunchAgent and sudo in a terminal only once someone logs in.
func (r macRestarter) Unattended() bool {
	return r.root && strings.HasPrefix(os.Getenv("XPC_SERVICE_NAME"), "com.remohop.")
}

func (r macRestarter) Check(context.Context) (RestartPlan, error) {
	prog := "/usr/bin/osascript"
	if r.root {
		prog = "/sbin/shutdown"
	}
	if st, err := os.Stat(prog); err != nil || st.Mode()&0o111 == 0 {
		return RestartPlan{}, &RestartError{Code: RestartUnsupported, Message: prog + " is missing"}
	}
	return RestartPlan{}, nil
}

// Restart: osascript runs on ctx, so that a host stopping while macOS asks
// the user for permission does not wait for the prompt; shutdown(8) runs
// on its own.
func (r macRestarter) Restart(ctx context.Context, _ RestartPlan) error {
	if r.root {
		_, err := runRestartCmd(context.Background(), "/sbin/shutdown", "-r", "now")
		return err
	}
	// The first time, macOS may ask the user at the computer to allow
	// this; an application that refuses to quit cancels the restart
	// later, which nothing here sees (the controller finds the same boot
	// when it logs in again).
	out, err := runRestartCmd(ctx, "/usr/bin/osascript", "-e", `tell application "System Events" to restart`)
	if err != nil && (strings.Contains(out, "-1743") || strings.Contains(out, "Not authorized")) {
		return &RestartError{Code: RestartNotPermitted, Hint: HintAutomation, Message: automationHint}
	}
	return err
}
