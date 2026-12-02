package desktop

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A capture that takes a while to start (the first one after a Mac host
// starts can take more than 10 s) is waited for up to hubFirstWait, and
// the error names the wait when it is too slow.
func TestCaptureHubSlowFirstFrame(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the shared capture is used on macOS hosts; its pipes are tested on Unix")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	if hubFirstFrame < 30*time.Second || hubFirstFrame >= 75*time.Second {
		t.Fatalf("hubFirstFrame = %v, want at least 30 s and less than the viewer's 75 s", hubFirstFrame)
	}
	// slow is an ffmpeg that sets up for 2 s before it starts.
	slow := filepath.Join(t.TempDir(), "ffmpeg")
	script := fmt.Sprintf("#!/bin/sh\nsleep 2\nexec %q \"$@\"\n", ffmpeg)
	if err := os.WriteFile(slow, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	const w, h = 64, 48
	input := func(fps int, _ bool) []string {
		return []string{"-re", "-f", "lavfi", "-i", fmt.Sprintf("testsrc=s=%dx%d:r=%d", w, h, fps)}
	}
	defer hubFirstWait.set(hubFirstWait.get())

	hubFirstWait.set(500 * time.Millisecond)
	key := fmt.Sprintf("test:%s:short:%d", t.Name(), time.Now().UnixNano())
	if r, release, err := attachCapture(key, slow, input, nil, w, h, 10, false); err == nil {
		r.Close()
		release()
		t.Fatal("a capture slower than the wait was accepted")
	} else if !strings.Contains(err.Error(), "within 500ms") {
		t.Fatalf("error %q does not name the wait", err)
	}

	hubFirstWait.set(10 * time.Second)
	key = fmt.Sprintf("test:%s:long:%d", t.Name(), time.Now().UnixNano())
	start := time.Now()
	r, release, err := attachCapture(key, slow, input, nil, w, h, 10, false)
	if err != nil {
		t.Fatalf("a capture that starts in 2 s failed: %v", err)
	}
	defer release()
	defer r.Close()
	if took := time.Since(start); took < 2*time.Second {
		t.Fatalf("attached after %v, before the capture could start", took)
	}
	buf := make([]byte, w*h*3/2)
	if _, err := r.Read(buf); err != nil {
		t.Fatalf("read the first frame: %v", err)
	}
}
