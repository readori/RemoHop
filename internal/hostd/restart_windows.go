package hostd

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

// winRestarter restarts Windows from the host process itself: the
// unattended-access service (LocalSystem) or a host under a user (the
// desktop app, `remohop host`). It calls the API; no console program is
// started, so no window can flash on the host.
type winRestarter struct{}

func systemRestarter() Restarter { return winRestarter{} }

// shutdownReason is "planned, application maintenance".
const shutdownReason = windows.SHTDN_REASON_FLAG_PLANNED | windows.SHTDN_REASON_MAJOR_APPLICATION | windows.SHTDN_REASON_MINOR_MAINTENANCE

var errNoShutdownPrivilege = &RestartError{Code: RestartNotPermitted,
	Message: "the account the host runs as may not shut down this computer (it does not hold the shutdown privilege)"}

// Unattended: a Windows service starts with the computer, before anyone
// logs in.
func (winRestarter) Unattended() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}

// Check reports not_permitted when the process token does not hold
// SeShutdownPrivilege at all (enabled or not): an interactive user on a
// workstation and LocalSystem do; some server and restricted accounts do
// not.
func (winRestarter) Check() error {
	luid, err := shutdownLUID()
	if err != nil {
		return &RestartError{Code: RestartFailed, Message: err.Error()}
	}
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		return &RestartError{Code: RestartFailed, Message: fmt.Sprintf("reading the host's token: %v", err)}
	}
	defer tok.Close()
	var n uint32
	windows.GetTokenInformation(tok, windows.TokenPrivileges, nil, 0, &n)
	if n == 0 {
		return &RestartError{Code: RestartFailed, Message: "reading the host's privileges failed"}
	}
	buf := make([]byte, n)
	if err := windows.GetTokenInformation(tok, windows.TokenPrivileges, &buf[0], n, &n); err != nil {
		return &RestartError{Code: RestartFailed, Message: fmt.Sprintf("reading the host's privileges: %v", err)}
	}
	tp := (*windows.Tokenprivileges)(unsafe.Pointer(&buf[0]))
	for _, p := range tp.AllPrivileges() {
		if p.Luid == luid {
			return nil
		}
	}
	return errNoShutdownPrivilege
}

// Restart enables SE_SHUTDOWN_NAME on the process token and asks Windows
// to restart: no timeout, applications are not forced closed (one with
// unsaved work can hold the restart up), reason planned maintenance.
func (winRestarter) Restart() error {
	luid, err := shutdownLUID()
	if err != nil {
		return err
	}
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &tok); err != nil {
		return fmt.Errorf("opening the host's token: %w", err)
	}
	defer tok.Close()
	tp := windows.Tokenprivileges{PrivilegeCount: 1}
	tp.Privileges[0] = windows.LUIDAndAttributes{Luid: luid, Attributes: windows.SE_PRIVILEGE_ENABLED}
	if err := windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil); err != nil {
		return fmt.Errorf("enabling the shutdown privilege: %w", err)
	}
	err = windows.InitiateSystemShutdownEx(nil, nil, 0, false, true, shutdownReason)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD), errors.Is(err, windows.ERROR_ACCESS_DENIED):
		return errNoShutdownPrivilege
	case errors.Is(err, windows.ERROR_SHUTDOWN_IN_PROGRESS):
		return nil // someone else got there first
	}
	return fmt.Errorf("InitiateSystemShutdownEx: %w", err)
}

func shutdownLUID() (windows.LUID, error) {
	var luid windows.LUID
	name, _ := windows.UTF16PtrFromString("SeShutdownPrivilege")
	if err := windows.LookupPrivilegeValue(nil, name, &luid); err != nil {
		return luid, fmt.Errorf("looking up the shutdown privilege: %w", err)
	}
	return luid, nil
}
