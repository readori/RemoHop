package mobile

import (
	"fmt"
	"time"
)

// SetTimeZone makes the device's time zone Go's local time: name is its
// IANA name ("Asia/Shanghai") and offsetSeconds its current offset from
// UTC. Go cannot find it by itself on a phone: on iOS the sandbox hides
// /etc/localtime, and Go on Android reads no system setting, so local
// time was UTC there (a host's Info tab showed "local time ... UTC").
// The app calls it once, before Init: time.Local is a plain variable,
// so it must be set before any goroutine formats a time.
//
// The name is loaded with its rules (daylight saving) where Go has the
// zone database (Android's, or the copy compiled in on iOS); otherwise the
// offset is used as it is now.
func SetTimeZone(name string, offsetSeconds int) {
	time.Local = zoneFor(name, offsetSeconds)
}

func zoneFor(name string, offsetSeconds int) *time.Location {
	if name != "" && name != "Local" && name != "UTC" {
		if loc, err := time.LoadLocation(name); err == nil {
			return loc
		}
	}
	if name == "" {
		sign, off := '+', offsetSeconds
		if off < 0 {
			sign, off = '-', -off
		}
		name = fmt.Sprintf("UTC%c%02d:%02d", sign, off/3600, off%3600/60)
	}
	return time.FixedZone(name, offsetSeconds)
}
