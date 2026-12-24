//go:build !darwin && !windows

package desktop

// keepDisplayOn: macOS and Windows hosts keep the displays on
// (display_awake_darwin.go, display_awake_windows.go).
func keepDisplayOn() func() { return func() {} }
