package desktop

import (
	"io"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/inject"
)

// Real captures of the main display with ScreenCaptureKit. Opt-in like the
// sound (REMOHOP_TEST_SCK=1, needs Screen Recording).

func mainDisplay(t *testing.T) inject.DisplayGeometry {
	t.Helper()
	ds, err := inject.MacDisplays()
	if err != nil || len(ds) == 0 || ds[0].ID == 0 {
		t.Skipf("displays %v, %v", ds, err)
	}
	return ds[0]
}

// TestSCKPictureFrames: the producer delivers whole NV12 frames of a real
// picture (not one flat colour), and stops cleanly, again and again.
func TestSCKPictureFrames(t *testing.T) {
	needSCK(t)
	d := mainDisplay(t)
	w, h := 640, 360
	for round := 0; round < 5; round++ {
		src, err := sckProducer(d.ID, w, h).start(10, round%2 == 0)
		if err != nil {
			t.Fatalf("start %d: %v", round, err)
		}
		frame := make([]byte, w*h*3/2)
		got := make(chan error, 1)
		go func() { _, err := io.ReadFull(src, frame); got <- err }()
		select {
		case err := <-got:
			if err != nil {
				t.Fatalf("read %d: %v (%s)", round, err, src.errorText())
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: no frame in 5 s", round)
		}
		lo, hi := byte(255), byte(0)
		for _, v := range frame[:w*h] {
			lo, hi = min(lo, v), max(hi, v)
		}
		if round == 0 {
			t.Logf("luma %d..%d", lo, hi)
		}
		if hi-lo < 20 || lo < 16-1 || hi > 235+1 {
			t.Fatalf("round %d: luma %d..%d, not a limited-range picture", round, lo, hi)
		}
		src.stop()
		ended := make(chan struct{})
		go func() { src.wait(); close(ended) }()
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: the stream did not stop", round)
		}
	}
	sckMu.Lock()
	n := len(sckStreams)
	sckMu.Unlock()
	if n != 0 {
		t.Fatalf("%d streams still registered", n)
	}
}

// TestSCKPictureThroughTheHub: on a still screen SCK sends almost nothing,
// and the hub repeats the last frame at the reader's rate.
func TestSCKPictureThroughTheHub(t *testing.T) {
	needSCK(t)
	d := mainDisplay(t)
	w, h, fps := 640, 360, 15
	r, release, err := attachProducer("sck-test", sckProducer(d.ID, w, h), w, h, fps, false, hubOut{})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	frame := make([]byte, w*h*3/2)
	start := time.Now()
	n := 0
	for time.Since(start) < 3*time.Second {
		r.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.ReadFull(r, frame); err != nil {
			t.Fatalf("after %d frames: %v", n, err)
		}
		n++
	}
	rate := float64(n) / time.Since(start).Seconds()
	t.Logf("%d frames in %v (%.1f fps)", n, time.Since(start).Round(time.Millisecond), rate)
	if rate < float64(fps)*0.7 {
		t.Fatalf("%.1f fps from the hub, want about %d", rate, fps)
	}
}
