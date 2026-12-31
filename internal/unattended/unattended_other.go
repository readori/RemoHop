//go:build !windows

package unattended

import (
	"context"
	"errors"
	"io"
)

var errWindowsOnly = errors.New("unattended access is only available for the Windows service")

// ErrNotActive is returned when the process is not a service with
// unattended access.
var ErrNotActive = errWindowsOnly

// Active reports whether this process is the Windows service with unattended
// access enabled; never on this system.
func Active() bool { return false }

// Enable is only available on Windows.
func Enable(io.Writer) (func(), error) { return nil, errWindowsOnly }

// RunHelper is only available on Windows.
func RunHelper(context.Context, io.Reader, io.Writer) error { return errWindowsOnly }

// DisplayRequired is only available on Windows.
func DisplayRequired(context.Context) error { return errWindowsOnly }

// SASAvailable reports that Ctrl+Alt+Del cannot be raised here.
func SASAvailable() (bool, string) { return false, errWindowsOnly.Error() }

// SASPolicyAllows reports that no policy lets anything raise Ctrl+Alt+Del
// here.
func SASPolicyAllows() bool { return false }

// AllowSAS is only available on Windows.
func AllowSAS() (SASChange, bool, error) { return SASChange{}, false, errWindowsOnly }

// RestoreSAS is only available on Windows.
func RestoreSAS(SASChange) error { return errWindowsOnly }

// ConsoleProcess is a program started in the console session; never here.
type ConsoleProcess struct {
	Stdin          io.WriteCloser
	Stdout, Stderr io.ReadCloser
}

// StartInConsole is only available on Windows.
func StartInConsole(string, []string, string, string) (*ConsoleProcess, error) {
	return nil, errWindowsOnly
}

// RunAsUser is only available on Windows.
func RunAsUser(context.Context, string, []string, []byte, io.Writer, io.Writer) error {
	return errWindowsOnly
}

// ConsoleSession: there is no console session to start programs in here.
func ConsoleSession() (uint32, bool) { return 0, false }

// RunInConsole is only available on Windows.
func RunInConsole(context.Context, string, []string) ([]byte, error) { return nil, errWindowsOnly }
