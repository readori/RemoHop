package clip

import (
	"context"
	"errors"
	"io"
	"os/exec"

	"golang.org/x/sys/windows"

	"github.com/readori/RemoHop/internal/unattended"
)

// errServiceClipboard: a Windows service has a clipboard of its own, which
// nobody sees. It used to be written, and the caller told that it worked.
var errServiceClipboard = errors.New("RemoHop runs as a Windows service there, which cannot reach the clipboard of the signed-in user; turn on unattended access in RemoHop on that computer")

// runAtDesktop runs a clipboard tool at the signed-in user's desktop, as
// that user, when this process is a Windows service: services live in
// session 0, whose clipboard is not the one people copy and paste with. ran
// is false when the process is not a service, and can run the tool itself.
func runAtDesktop(ctx context.Context, stdin []byte, stdout, stderr io.Writer, name string, args ...string) (ran bool, err error) {
	if !unattended.Active() {
		var session uint32
		if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil || session != 0 {
			return false, nil
		}
		return true, errServiceClipboard
	}
	exe, err := exec.LookPath(name)
	if err != nil {
		return true, err
	}
	return true, unattended.RunAsUser(ctx, exe, args, stdin, stdout, stderr)
}

// shareStage lets the signed-in user read a staging folder the Windows
// service made: it is in the service's own temporary folder, which only
// LocalSystem reads, and the paste is that user's. The folder stays there,
// not in one of the user's: the service writes to it and clears it, and a
// link planted in a folder of the user's would lead it elsewhere.
func shareStage(dir string) error {
	if !unattended.Active() {
		return nil
	}
	user, err := unattended.ConsoleUser()
	if err != nil {
		return err
	}
	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	old, _, err := sd.DACL()
	if err != nil {
		return err
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.GENERIC_READ | windows.GENERIC_EXECUTE,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
		Trustee: windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: windows.TRUSTEE_IS_USER,
			TrusteeValue: windows.TrusteeValueFromSID(user)},
	}}, old)
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}
