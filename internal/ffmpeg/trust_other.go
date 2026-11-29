//go:build !windows

package ffmpeg

// trustedCopy: only the Windows service, which runs as LocalSystem with a
// directory of its own, needs to check its copy (trust_windows.go). A
// macOS or Linux service started by RemoHop's desktop app runs as the
// user, with the user's directory.
func trustedCopy(string) bool { return true }

// TrustedForSystem: only the Windows service runs ffmpeg as LocalSystem in
// a user's session (trust_windows.go).
func TrustedForSystem(string) bool { return true }
