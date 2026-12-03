package hostd

import (
	"context"
	"encoding/binary"
	"errors"
)

// lockAware is how a Windows host restarts, kept apart from the system
// calls so that it is tested everywhere. A gentle restart (applications
// asked to close, one with unsaved work may hold it up) is right while
// someone may be at the computer; Windows refuses it outright when the
// session is locked (ERROR_MACHINE_LOCKED), the usual case for unattended
// access. So a locked session is restarted with force, which closes open
// applications without saving, and the controller is told so before
// confirming (RestartPlan.Force).
type lockAware struct {
	// privileged is nil or the reason the account may not shut down.
	privileged func() error
	// locked reports the lock state of the session that matters (the
	// console's for the service, the host's own otherwise).
	locked func() (locked, known bool)
	// shutdown restarts the computer, closing applications when force;
	// errMachineLocked when Windows refuses a gentle restart because the
	// session is locked.
	shutdown   func(force bool) error
	unattended bool
}

var errMachineLocked = errors.New("the computer is locked (ERROR_MACHINE_LOCKED)")

func (l lockAware) Unattended() bool { return l.unattended }

func (l lockAware) Check(context.Context) (RestartPlan, error) {
	if err := l.privileged(); err != nil {
		return RestartPlan{}, err
	}
	locked, known := l.locked()
	return RestartPlan{Force: known && locked}, nil
}

// Restart forces only what the controller confirmed, and only while the
// session is still locked: someone who unlocked it meanwhile gets the
// gentle restart. A session locked since the confirmation is not forced
// either: Windows refuses, and the outcome says why.
func (l lockAware) Restart(_ context.Context, plan RestartPlan) error {
	locked, known := l.locked()
	err := l.shutdown(plan.Force && known && locked)
	if errors.Is(err, errMachineLocked) {
		return &RestartError{Code: RestartFailed, Message: "the computer was locked when the restart was due, and Windows does not restart a locked computer without closing its applications; ask again to restart it, closing them without saving"}
	}
	return err
}

// WTSINFOEXW (Level 1) offsets, as measured on Windows 11: the level-1
// union holds LARGE_INTEGERs, so it is 8-byte aligned after the 4-byte
// Level; SessionFlags is at byte 16 (internal/svc/desktop/privacy.go reads
// the same structure).
const (
	wtsLevel        = 0
	wtsSessionFlags = 16
)

// wtsLocked reads the lock state from a WTSINFOEXW buffer: SessionFlags is
// WTS_SESSIONSTATE_LOCK (0), WTS_SESSIONSTATE_UNLOCK (1) or unknown (-1)
// on Windows 8 and later. known is false for a buffer it cannot read.
func wtsLocked(b []byte) (locked, known bool) {
	if len(b) < wtsSessionFlags+4 || binary.LittleEndian.Uint32(b[wtsLevel:]) != 1 {
		return false, false
	}
	switch int32(binary.LittleEndian.Uint32(b[wtsSessionFlags:])) {
	case 0:
		return true, true
	case 1:
		return false, true
	}
	return false, false
}
