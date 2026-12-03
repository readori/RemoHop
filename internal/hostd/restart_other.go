//go:build !windows && !darwin && !linux

package hostd

type noRestarter struct{}

func systemRestarter() Restarter { return noRestarter{} }

func (noRestarter) Unattended() bool { return false }

func (noRestarter) Check() error {
	return &RestartError{Code: RestartUnsupported, Message: "restarting the computer is not supported on this system"}
}

func (noRestarter) Restart() error { return noRestarter{}.Check() }
