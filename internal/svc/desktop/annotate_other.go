//go:build !linux

package desktop

import "runtime"

// platformAnnot: only X11 hosts show a drawing so far.
func platformAnnot() (annotOpen, string) {
	switch runtime.GOOS {
	case "windows":
		return nil, "not supported on Windows hosts yet"
	case "darwin":
		return nil, "not supported on macOS hosts yet"
	}
	return nil, "not supported on this host's operating system"
}
