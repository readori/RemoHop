package desktop

import (
	"context"
	"testing"
	"time"
)

// TestWinKeyForceSockets: on Windows the probe tries each kind of socket
// (kfMakers: the temporary directory, %ProgramData%, an abstract name) and
// counts one only when a command reaches ffmpeg's zmq filter through it;
// the kind it settles on works for a forcer made by newKeyForcerFor.
func TestWinKeyForceSockets(t *testing.T) {
	ffmpeg := winDesktopE2E(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	names := []string{"temporary directory", "ProgramData", "abstract name"}
	for i, m := range kfMakers() {
		err := kfProbe(ctx, ffmpeg, m)
		t.Logf("RESULT key frames on demand through the %s: %v", names[min(i, len(names)-1)], err)
	}
	kind, err := kfProbeAny(ctx, ffmpeg)
	if err != nil {
		// An ffmpeg without the zmq filter, or whose libzmq binds no Unix
		// socket at all on Windows (the CI runner's build).
		t.Skipf("this ffmpeg takes no zmq command through any socket here: %v", err)
	}
	kfProbeMu.Lock()
	kfKind[ffmpeg] = kind
	kfProbeMu.Unlock()
	k, err := newKeyForcerFor(ffmpeg)
	if err != nil {
		t.Fatal(err)
	}
	k.close()
	if err := kfProbe(ctx, ffmpeg, func() (*keyForcer, error) { return newKeyForcerFor(ffmpeg) }); err != nil {
		t.Fatalf("the kind the probe chose (%d) failed: %v", kind, err)
	}
	t.Logf("RESULT key frames on demand through kind %d (%s)", kind, names[min(kind, len(names)-1)])
}
