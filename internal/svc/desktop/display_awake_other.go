//go:build !darwin

package desktop

// keepDisplayOn: only macOS hosts keep the displays on (display_awake_darwin.go).
func keepDisplayOn() func() { return func() {} }
