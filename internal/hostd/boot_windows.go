package hostd

import (
	"time"

	"golang.org/x/sys/windows"
)

var procGetTickCount64 = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetTickCount64")

// systemBoot is when the computer booted: now less the time since boot
// (bootGrain absorbs the jitter of working it out).
func systemBoot() (time.Time, bool) {
	if procGetTickCount64.Find() != nil {
		return time.Time{}, false
	}
	ms, _, _ := procGetTickCount64.Call()
	if ms == 0 {
		return time.Time{}, false
	}
	return time.Now().Add(-time.Duration(ms) * time.Millisecond), true
}
