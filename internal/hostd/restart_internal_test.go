package hostd

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"
)

func wtsInfo(level uint32, flags int32) []byte {
	b := make([]byte, 64)
	binary.LittleEndian.PutUint32(b[0:], level)
	binary.LittleEndian.PutUint32(b[16:], uint32(flags))
	return b
}

func TestWTSLocked(t *testing.T) {
	for _, tc := range []struct {
		b             []byte
		locked, known bool
	}{
		{wtsInfo(1, 0), true, true},
		{wtsInfo(1, 1), false, true},
		{wtsInfo(1, -1), false, false},
		{wtsInfo(2, 0), false, false},
		{wtsInfo(1, 0)[:19], false, false},
		{nil, false, false},
	} {
		if l, k := wtsLocked(tc.b); l != tc.locked || k != tc.known {
			t.Errorf("%x: locked %v known %v, want %v %v", tc.b, l, k, tc.locked, tc.known)
		}
	}
	// The flags are at byte 16, not 12 (the session state): a buffer
	// whose state field reads like "locked" is not.
	b := wtsInfo(1, 1)
	binary.LittleEndian.PutUint32(b[12:], 0)
	if l, _ := wtsLocked(b); l {
		t.Error("read the lock state from the wrong offset")
	}
}

// The Windows restart's decisions, with a fake lock query and shutdown.
func TestLockAware(t *testing.T) {
	var locked, known bool
	var forced []bool
	var shutdownErr error
	l := lockAware{
		privileged: func() error { return nil },
		locked:     func() (bool, bool) { return locked, known },
		shutdown: func(force bool) error {
			forced = append(forced, force)
			if !force && locked {
				return errMachineLocked
			}
			return shutdownErr
		},
	}
	ctx := context.Background()

	// Someone may be at the computer: the gentle restart.
	known = true
	if plan, err := l.Check(ctx); err != nil || plan.Force {
		t.Fatalf("unlocked: %+v, %v", plan, err)
	}
	// Locked: forced, as confirmed.
	locked = true
	plan, err := l.Check(ctx)
	if err != nil || !plan.Force {
		t.Fatalf("locked: %+v, %v", plan, err)
	}
	if err := l.Restart(ctx, plan); err != nil || forced[len(forced)-1] != true {
		t.Fatalf("locked restart: %v, forced %v", err, forced)
	}
	// Unlocked since the confirmation: not forced after all.
	locked = false
	if err := l.Restart(ctx, RestartPlan{Force: true}); err != nil || forced[len(forced)-1] != false {
		t.Fatalf("unlocked since: %v, forced %v", err, forced)
	}
	// Locked since a gentle confirmation: not forced; Windows refuses
	// (ERROR_MACHINE_LOCKED) and the outcome says why.
	locked = true
	err = l.Restart(ctx, RestartPlan{})
	var re *RestartError
	if !errors.As(err, &re) || re.Code != RestartFailed || forced[len(forced)-1] != false {
		t.Fatalf("locked since: %v, forced %v", err, forced)
	}
	// Unknown lock state: gentle.
	known = false
	if plan, _ := l.Check(ctx); plan.Force {
		t.Fatal("forced on an unknown lock state")
	}
	// Without the privilege: not_permitted with the hint.
	l.privileged = func() error {
		return &RestartError{Code: RestartNotPermitted, Hint: HintPrivilege, Message: "no privilege"}
	}
	if _, err := l.Check(ctx); codeOf(err) != RestartNotPermitted {
		t.Fatalf("no privilege: %v", err)
	}
}
