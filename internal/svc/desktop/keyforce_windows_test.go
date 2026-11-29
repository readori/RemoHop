package desktop

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

// TestWinEncodersKeyForceAbstract: on Windows, key frames on demand also
// work through an abstract socket (newAbstractKeyForcer), the fallback for
// a temporary directory where libzmq cannot bind a Unix socket: the probe
// passes, and a running ffmpeg takes a key frame command from this process
// through it.
func TestWinEncodersKeyForceAbstract(t *testing.T) {
	ffmpeg := winDesktopE2E(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pathErr := kfProbe(ctx, ffmpeg, newKeyForcer)
	if pathErr != nil {
		t.Logf("RESULT key frames on demand through a socket in the temporary directory: %v", pathErr)
	}
	if err := kfProbe(ctx, ffmpeg, newAbstractKeyForcer); err != nil {
		// An ffmpeg without the zmq filter, or whose libzmq binds no Unix
		// socket at all on Windows (the CI runner's build): the fallback
		// cannot be shown here.
		t.Logf("RESULT key frames on demand through an abstract socket: %v", err)
		t.Skipf("this ffmpeg cannot bind a zmq Unix socket here (path: %v; abstract: %v)", pathErr, err)
	}
	k, err := newAbstractKeyForcer()
	if err != nil {
		t.Fatal(err)
	}
	defer k.close()
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-nostdin", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", "color=c=gray:s=64x64:r=10", "-t", "30",
		"-vf", k.filters(), "-enc_time_base", "1:1000", "-force_key_frames", kfExpr, "-f", "null", "-")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	k.start()
	n := k.request()
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, ok := k.applied(n); ok {
			break
		}
		if time.Now().After(end) || k.broken.Load() {
			t.Fatalf("the filter did not take the key frame command through %s (broken %v)", k.addr, k.broken.Load())
		}
	}
	t.Logf("RESULT key frames on demand through an abstract socket (%s) work", k.addr)
}
