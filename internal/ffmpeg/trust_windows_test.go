package ffmpeg

import (
	"os"
	"path/filepath"
	"testing"
)

// TestTrustedForSystem: a program in a directory the user made (a test's
// temporary directory) is not run as LocalSystem, nor is one that is not
// there.
func TestTrustedForSystem(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ffmpeg.exe")
	if err := os.WriteFile(p, []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	if TrustedForSystem(p) {
		t.Errorf("TrustedForSystem(%s) = true for a user's directory", p)
	}
	if TrustedForSystem(filepath.Join(t.TempDir(), "missing.exe")) {
		t.Error("TrustedForSystem = true for a missing program")
	}
}
