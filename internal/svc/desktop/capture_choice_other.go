//go:build !windows

package desktop

// captureChoice says the client may choose the capture (Hello.CaptureMode);
// only the Windows unattended-access service has a choice.
func captureChoice() bool { return false }

// discoverCompatCapture is discoverCapture: there is no other capture here.
func discoverCompatCapture(display, fps int) (captureSpec, error) {
	return discoverCapture(display, fps)
}
