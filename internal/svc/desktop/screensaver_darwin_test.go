package desktop

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/inject"
)

func saverRunning() string {
	out, _ := exec.Command("osascript", "-e", `tell application "System Events" to get running of screen saver preferences`).CombinedOutput()
	ps, _ := exec.Command("pgrep", "-il", "screensaver").Output()
	return strings.TrimSpace(string(out)) + " [" + strings.Join(strings.Fields(string(ps)), " ") + "]"
}

func startSaver(t *testing.T) {
	t.Helper()
	if out, err := exec.Command("open", "-a", "ScreenSaverEngine").CombinedOutput(); err != nil {
		t.Skipf("cannot start the screen saver: %v %s", err, out)
	}
	time.Sleep(4 * time.Second)
}

// TestMacScreenSaver: probe.
func TestMacScreenSaver(t *testing.T) {
	if os.Getenv("REMOHOP_DESKTOP_E2E") != "1" {
		t.Skip("set REMOHOP_DESKTOP_E2E=1")
	}
	ds, err := inject.MacDisplays()
	if err != nil {
		t.Fatal(err)
	}
	ff, err := ffmpegPath()
	if err != nil {
		t.Fatal(err)
	}
	w, h := ds[0].PixelWidth&^1, ds[0].PixelHeight&^1
	hubFirstWait.set(6 * time.Second)
	defer hubFirstWait.set(hubFirstFrame)
	avf := func(fps int, cursor bool) []string { return darwinCaptureInputArgs(captureQueueOption(), fps, "0", 0) }
	try := func(when string) {
		for _, p := range []hubProducer{ffmpegProducer(ff, avf, nil, w, h), sckProducer(ds[0].ID, w, h)} {
			t0 := time.Now()
			sub, release, err := attachFrames("probe:"+p.name, p, w, h, 30, false)
			if err != nil {
				t.Logf("RESULT %s: %s: NO PICTURE after %v: %.120s", when, p.name, time.Since(t0).Round(time.Millisecond), err)
				continue
			}
			first := time.Since(t0)
			n := 0
			for end := time.After(2 * time.Second); ; {
				select {
				case it := <-sub.latest:
					it.f.release()
					n++
					continue
				case <-end:
				}
				break
			}
			release()
			t.Logf("RESULT %s: %s: first frame %v, %d frames in 2 s", when, p.name, first.Round(time.Millisecond), n)
			time.Sleep(hubLinger + time.Second)
		}
	}
	idle := func() time.Duration { d, _ := inject.MacIdle(); return d.Round(10 * time.Millisecond) }
	t.Logf("RESULT before: saver %s, idle %v, asleep %v", saverRunning(), idle(), ds[0].Asleep)
	try("no saver")
	startSaver(t)
	ds, err = inject.MacDisplays()
	t.Logf("RESULT saver on: %s, idle %v, displays %+v %v", saverRunning(), idle(), ds, err)
	try("saver on")
	t.Logf("RESULT after the captures: saver %s", saverRunning())
	if err := pwLoad(); err == nil {
		startSaver(t)
		var id uint32
		r := pwDeclareUserActivity(pwName, 0, &id)
		time.Sleep(2 * time.Second)
		t.Logf("RESULT activity declared (%d): saver %s", r, saverRunning())
		pwAssertionRelease(id)
	}
	for _, d := range []float64{1, 40} {
		startSaver(t)
		before := saverRunning()
		err := inject.MacNudge(d)
		time.Sleep(2 * time.Second)
		t.Logf("RESULT nudge %v (%v): saver %s -> %s, idle %v", d, err, before, saverRunning(), idle())
	}
	try("after the nudge")
}
