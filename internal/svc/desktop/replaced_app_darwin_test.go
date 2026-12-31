package desktop

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/inject"
)

// TestMacReplacedApp: probe. Runs inside an app bundle as a launch agent,
// replaces that bundle by REMOHOP_REPLACE_WITH as the updater does, and
// captures before and after.
func TestMacReplacedApp(t *testing.T) {
	next := os.Getenv("REMOHOP_REPLACE_WITH")
	if next == "" {
		t.Skip("probe")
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
		granted, known := screenCaptureAccess()
		t.Logf("RESULT %s: screen recording granted %v (known %v)", when, granted, known)
		for _, p := range []hubProducer{ffmpegProducer(ff, avf, nil, w, h), sckProducer(ds[0].ID, w, h)} {
			t0 := time.Now()
			sub, release, err := attachFrames("replaced:"+p.name, p, w, h, 30, false)
			if err != nil {
				t.Logf("RESULT %s: %s: NO PICTURE after %v: %.160s", when, p.name, time.Since(t0).Round(time.Millisecond), err)
				continue
			}
			select {
			case it := <-sub.latest:
				var sum, n int
				for i := 0; i < w*h; i += 97 {
					sum += int(it.f.data[i])
					n++
				}
				t.Logf("RESULT %s: %s: first frame after %v, mean luma %d", when, p.name, time.Since(t0).Round(time.Millisecond), sum/n)
				it.f.release()
			case <-time.After(3 * time.Second):
				t.Logf("RESULT %s: %s: joined, but no frame", when, p.name)
			}
			release()
			time.Sleep(hubLinger + time.Second)
		}
	}
	try("own app in place")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	app := filepath.Dir(filepath.Dir(filepath.Dir(exe)))
	if filepath.Ext(app) != ".app" {
		t.Fatalf("not in an app bundle: %s", filepath.Base(app))
	}
	old := app + ".old"
	if err := os.Rename(app, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, app); err != nil {
		t.Fatal(err)
	}
	try("replaced, old one still there")
	os.RemoveAll(old)
	try("replaced, old one deleted")
	time.Sleep(20 * time.Second)
	try("replaced, 30 s later")
}
