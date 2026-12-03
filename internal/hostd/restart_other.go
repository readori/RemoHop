//go:build !windows && !darwin && !linux

package hostd

import "context"

type noRestarter struct{}

func systemRestarter() Restarter { return noRestarter{} }

func (noRestarter) Unattended() bool { return false }

var errNoRestart = &RestartError{Code: RestartUnsupported, Message: "restarting the computer is not supported on this system"}

func (noRestarter) Check(context.Context) (RestartPlan, error) { return RestartPlan{}, errNoRestart }

func (noRestarter) Restart(context.Context, RestartPlan) error { return errNoRestart }
