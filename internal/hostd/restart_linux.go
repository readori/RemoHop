package hostd

import (
	"os"
	"os/exec"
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

// Unattended: a system service (root) starts at boot, and so does a user
// service whose user has lingering on.
func (r linuxRestarter) Unattended() bool {
	if r.root {
		return true
	}
	if os.Getenv("INVOCATION_ID") == "" {
		return false // not started by systemd
	}
	u, err := user.Current()
	if err != nil || u.Username == "" || strings.ContainsAny(u.Username, "/\x00") {
		return false
	}
	_, err = os.Stat(filepath.Join("/var/lib/systemd/linger", u.Username))
	return err == nil
}

func (r linuxRestarter) Check() error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return &RestartError{Code: RestartUnsupported, Message: "this system has no systemctl: restarting needs systemd"}
	}
	if r.root {
		return nil
	}
	out, err := runRestartCmd("busctl", "call", "--system", "org.freedesktop.login1", "/org/freedesktop/login1",
		"org.freedesktop.login1.Manager", "CanReboot")
	if err != nil {
		return &RestartError{Code: RestartNotPermitted, Message: "could not ask logind whether this user may restart the computer (" + firstLine(err.Error()) + "); " + polkitHint}
	}
	// busctl prints the answer as `s "yes"`.
	if strings.TrimSpace(out) == `s "yes"` {
		return nil
	}
	return &RestartError{Code: RestartNotPermitted, Message: polkitHint}
}

func (r linuxRestarter) Restart() error {
	args := []string{"reboot"}
	if !r.root {
		args = append(args, "--no-ask-password")
	}
	out, err := runRestartCmd("systemctl", args...)
	if err == nil {
		return nil
	}
	if strings.Contains(out, "Access denied") || strings.Contains(out, "authentication required") {
		return &RestartError{Code: RestartNotPermitted, Message: polkitHint}
	}
	return err
}
