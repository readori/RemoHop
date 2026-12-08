//go:build !linux && !windows && !darwin

package desktop

// platformAnnot: X11, Windows and macOS hosts show a drawing; other
// systems do not yet.
func platformAnnot() (annotOpen, string) {
	return nil, "not supported on this host's operating system"
}
