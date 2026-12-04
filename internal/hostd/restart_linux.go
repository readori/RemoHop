package hostd

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"strings"
)

// linuxRestarter restarts through systemd, from the host process: as root
// (the system service) `systemctl reboot`; as a user `systemctl reboot`
// through logind, which the default polkit rules allow for the active
// local user.
type linuxRestarter struct{ root bool }

func systemRestarter() Restarter { return linuxRestarter{root: os.Geteuid() == 0} }

const polkitHint = "logind does not let this user restart the computer: the polkit rules allow it for the user at the computer's own screen (the active local session), not for a background or SSH session; an administrator can allow it with a polkit rule for org.freedesktop.login1.reboot, or install the host as a system service (sudo remohop service install --system)"

// Unattended: the host is a systemd service that starts with the
// computer, as `remohop service install` makes it: a system service, or
// a user service of a user with lingering on. It is read from the
// process's own unit, not from being root (sudo in a terminal is root)
// nor from INVOCATION_ID (set for desktop autostart units too).
func (r linuxRestarter) Unattended() bool {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return false
	}
	return unattendedUnit(string(b), lingering)
}

// lingering reports whether the host's user has lingering on.
func lingering() bool {
	u, err := user.Current()
	if err != nil || u.Username == "" || strings.ContainsAny(u.Username, "/\x00") {
		return false
	}
	_, err = os.Stat(filepath.Join("/var/lib/systemd/linger", u.Username))
	return err == nil
}

// unattendedUnit decides Unattended from /proc/self/cgroup (cgroup v2:
// "0::/system.slice/remohop.service"): a service unit (not a desktop
// session's app-*.service or a login's session-N.scope) in the system
// manager, or in a user manager whose user lingers.
func unattendedUnit(cgroup string, linger func() bool) bool {
	var path string
	for _, line := range strings.Split(cgroup, "\n") {
		if p, ok := strings.CutPrefix(line, "0::"); ok {
			path = strings.TrimSpace(p)
		}
	}
	path = strings.Trim(path, "/")
	parts := strings.Split(path, "/")
	unit := parts[len(parts)-1]
	if !strings.HasSuffix(unit, ".service") || strings.HasPrefix(unit, "app-") || strings.HasPrefix(unit, "user@") {
		return false
	}
	switch {
	case len(parts) == 2 && parts[0] == "system.slice":
		return true
	case strings.HasPrefix(path, "user.slice/") && strings.Contains(path, "/user@"):
		return linger()
	}
	return false
}

func (r linuxRestarter) Check(ctx context.Context) (RestartPlan, error) {
	if _, ok := systemProgram("systemctl"); !ok {
		return RestartPlan{}, &RestartError{Code: RestartUnsupported, Message: "this system has no systemctl: restarting needs systemd"}
	}
	if r.root {
		return RestartPlan{}, nil
	}
	busctl, ok := systemProgram("busctl")
	if !ok {
		return RestartPlan{}, &RestartError{Code: RestartUnsupported, Message: "this system has no busctl to ask logind whether this user may restart the computer"}
	}
	out, err := runRestartCmd(ctx, busctl, "call", "--system", "org.freedesktop.login1", "/org/freedesktop/login1",
		"org.freedesktop.login1.Manager", "CanReboot")
	if err != nil {
		return RestartPlan{}, &RestartError{Code: RestartNotPermitted, Hint: HintPolkit,
			Message: "could not ask logind whether this user may restart the computer (" + firstLine(err.Error()) + "); " + polkitHint}
	}
	// busctl prints the answer as `s "yes"`.
	if strings.TrimSpace(out) == `s "yes"` {
		return RestartPlan{}, nil
	}
	return RestartPlan{}, &RestartError{Code: RestartNotPermitted, Hint: HintPolkit, Message: polkitHint}
}

// Restart runs systemctl reboot on its own context: stopping the host must
// not interrupt it.
func (r linuxRestarter) Restart(context.Context, RestartPlan) error {
	systemctl, ok := systemProgram("systemctl")
	if !ok {
		return &RestartError{Code: RestartUnsupported, Message: "this system has no systemctl"}
	}
	args := []string{"reboot"}
	if !r.root {
		args = append(args, "--no-ask-password")
	}
	out, err := runRestartCmd(context.Background(), systemctl, args...)
	if err == nil {
		return nil
	}
	if strings.Contains(out, "Access denied") || strings.Contains(out, "authentication required") {
		return &RestartError{Code: RestartNotPermitted, Hint: HintPolkit, Message: polkitHint}
	}
	return err
}
