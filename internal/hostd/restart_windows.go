package hostd

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

// The Windows restart is made by the host process itself: the
// unattended-access service (LocalSystem) or a host under a user (the
// desktop app, `remohop host`). It calls the API; no console program is
// started, so no window can flash on the host. The decisions are
// lockAware's (restart_plan.go); these are its system calls.
func systemRestarter() Restarter {
	isSvc, err := svc.IsWindowsService()
	return lockAware{privileged: holdsShutdownPrivilege, locked: sessionLocked, shutdown: shutdownWindows,
		unattended: err == nil && isSvc}
}

// shutdownReason is "planned, application maintenance".
const shutdownReason = windows.SHTDN_REASON_FLAG_PLANNED | windows.SHTDN_REASON_MAJOR_APPLICATION | windows.SHTDN_REASON_MINOR_MAINTENANCE

const errMachineLockedNo = windows.Errno(1271) // ERROR_MACHINE_LOCKED

var errNoShutdownPrivilege = &RestartError{Code: RestartNotPermitted, Hint: HintPrivilege,
	Message: "the account the host runs as may not shut down this computer (it does not hold the shutdown privilege)"}

var (
	advapi32                  = windows.NewLazySystemDLL("advapi32.dll")
	procAdjustTokenPrivileges = advapi32.NewProc("AdjustTokenPrivileges")
	wtsapi32                  = windows.NewLazySystemDLL("wtsapi32.dll")
	procWTSQuerySessionInfo   = wtsapi32.NewProc("WTSQuerySessionInformationW")
	procWTSFreeMemory         = wtsapi32.NewProc("WTSFreeMemory")
)

// holdsShutdownPrivilege is nil when the process token holds
// SeShutdownPrivilege at all (enabled or not): an interactive user on a
// workstation and LocalSystem do; some server and restricted accounts do
// not.
func holdsShutdownPrivilege() error {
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

// sessionLocked is the lock state of the console session for the service
// (it runs in session 0, which has no desktop), of its own session for a
// host under a user.
func sessionLocked() (locked, known bool) {
	session := uint32(0xFFFFFFFF) // WTS_CURRENT_SESSION
	var own uint32
	if windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &own) == nil && own == 0 {
		session = windows.WTSGetActiveConsoleSessionId()
		if session == 0xFFFFFFFF {
			return false, false // no console session (being switched)
		}
	}
	var buf *byte
	var n uint32
	r, _, _ := procWTSQuerySessionInfo.Call(0 /* WTS_CURRENT_SERVER_HANDLE */, uintptr(session),
		25 /* WTSSessionInfoEx */, uintptr(unsafe.Pointer(&buf)), uintptr(unsafe.Pointer(&n)))
	if r == 0 || buf == nil {
		return false, false
	}
	defer procWTSFreeMemory.Call(uintptr(unsafe.Pointer(buf)))
	return wtsLocked(unsafe.Slice(buf, n))
}

// shutdownWindows enables SE_SHUTDOWN_NAME on the process token and asks
// Windows to restart: no timeout, applications closed without saving only
// when force, reason planned maintenance.
func shutdownWindows(force bool) error {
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
	// AdjustTokenPrivileges succeeds without enabling anything when the
	// token lacks the privilege: only the last error says so.
	r, _, lastErr := procAdjustTokenPrivileges.Call(uintptr(tok), 0, uintptr(unsafe.Pointer(&tp)), 0, 0, 0)
	if r == 0 {
		return fmt.Errorf("enabling the shutdown privilege: %w", lastErr)
	}
	if errors.Is(lastErr, windows.ERROR_NOT_ALL_ASSIGNED) {
		return errNoShutdownPrivilege
	}
	err = windows.InitiateSystemShutdownEx(nil, nil, 0, force, true, shutdownReason)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errMachineLockedNo):
		return errMachineLocked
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
