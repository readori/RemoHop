package desktop

import (
	"context"
	"os"

	"github.com/readori/RemoHop/internal/dpiaware"
	"github.com/readori/RemoHop/internal/unattended"
)

// warmFPS is the frame rate of the capture that warmCapture describes; no
// test run depends on it.
const warmFPS = 60

// warmCapture makes the capture's test runs at the host's start: Desktop
// Duplication of the first monitor and, where that works, the GPU chain
// of every encoder a session may get behind it (preferGPUChain, as a
// session's start does). Each is a run of ffmpeg of one to three seconds
// that the first session waited for.
//
// Not in the unattended service, whose capture is its helper in the
// console session, and not where REMOHOP_WIN_CAPTURE chooses the capture.
// A failure of Desktop Duplication here is not kept (warmDDAGrab), and
// while the secure desktop is shown nothing is tested, as in a session.
func warmCapture(ctx context.Context, ffmpeg string, reqs []encRequest, encs []*encoder) {
	if ffmpeg == "" || unattended.Active() || os.Getenv("REMOHOP_WIN_CAPTURE") != "" {
		return
	}
	dpiaware.Enable()
	out, _ := ddaOutput(windowsMonitors(), 0)
	if out < 0 || secureDesktop() != "" || !warmDDAGrab(ffmpeg, out) {
		return
	}
	spec, err := discoverCaptureMonitor(0, warmFPS)
	if err != nil || spec.gpu == nil {
		return
	}
	for i, e := range encs {
		if ctx.Err() != nil {
			return
		}
		preferGPUChain(ctx, ffmpeg, spec, e, reqs[i])
	}
}
