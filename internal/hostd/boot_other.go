//go:build !linux && !darwin && !windows

package hostd

import "time"

// systemBoot is not known here: the boot ID names the host's run instead.
func systemBoot() (time.Time, bool) { return time.Time{}, false }
