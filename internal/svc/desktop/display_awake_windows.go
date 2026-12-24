package desktop

import (
	"context"
	"time"

	"github.com/readori/RemoHop/internal/unattended"
)

// Windows turns the display off after a time without input (five minutes
// on many laptops), and Desktop Duplication cannot duplicate a display
// that is off: ffmpeg's ddagrab fails at once with "Desktop duplication
// access denied". A viewer who connected to such a PC got the GDI capture
// instead, a dozen frames a second through the unattended service's
// helper, for as long as the failed test was remembered and no restart
// chose again (three and a half minutes in the session this was seen in),
// and a viewer who only watched lost the display again five minutes later.
//
// So a remote desktop session tells Windows that the display is in use, as
// a video player does (SetThreadExecutionState with ES_DISPLAY_REQUIRED
// and ES_SYSTEM_REQUIRED): when it starts, which brings the display back,
// and every displayAwakeEvery while it runs. The request is made in the
// console session for the unattended service (unattended.DisplayRequired).
// No input is made up for it, and a PC that is asleep does not wake.
// macOS hosts do the same (display_awake_darwin.go).
const (
	displayAwakeEvery = 30 * time.Second
	// ddaWakeFor is how long after a session asked for the display a
	// failed test of Desktop Duplication is run again, ddaWakeWait after
	// the failure, ddaWakeTries times at most.
	ddaWakeFor   = 10 * time.Second
	ddaWakeWait  = 1200 * time.Millisecond
	ddaWakeTries = 2
)

var displayAwake = &displayKeeper{every: displayAwakeEvery, require: func() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return unattended.DisplayRequired(ctx)
}}

// keepDisplayOn keeps the display from being turned off while a remote
// desktop session runs, and brings it back if it was; the returned
// function lets go.
func keepDisplayOn() func() { return displayAwake.hold() }
