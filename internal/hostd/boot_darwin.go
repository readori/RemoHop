package hostd

import (
	"time"

	"golang.org/x/sys/unix"
)

// systemBoot is when the computer booted: the kern.boottime sysctl.
func systemBoot() (time.Time, bool) {
	tv, err := unix.SysctlTimeval("kern.boottime")
	if err != nil || tv.Sec <= 0 {
		return time.Time{}, false
	}
	return time.Unix(tv.Sec, 0), true
}
