//go:build !darwin

package desktop

// reapHubOrphans does nothing here: on Linux ffmpeg dies with its host
// (setDeathSignal), and the shared capture is used on macOS hosts.
func reapHubOrphans() {}
