package desktop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMacReplacedApp runs in a signed app bundle, as a launch agent with
// the Screen Recording permission, like a background host. It replaces its
// bundle by the one at REMOHOP_REPLACE_WITH, as the updater does. The
// capture must go on working while the old bundle is only moved; once that
// is deleted, macOS refuses it, and the error must say what to do.
func TestMacReplacedApp(t *testing.T) {
	next := os.Getenv("REMOHOP_REPLACE_WITH")
	if next == "" {
		t.Skip("set REMOHOP_REPLACE_WITH, in an app bundle (RemoHop E2E macOS)")
	}
	capture := func() (string, error) {
		spec, err := discoverCapture(0, 30)
		if err != nil {
			t.Fatal(err)
		}
		t0 := time.Now()
		_, release, err := spec.frames(30, false)
		took := time.Since(t0).Round(time.Millisecond).String()
		if err != nil {
			return took, err
		}
		release()
		time.Sleep(hubLinger + time.Second)
		return took, nil
	}
	works := func(when string) {
		t.Helper()
		took, err := capture()
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		t.Logf("RESULT %s: picture after %s", when, took)
	}
	works("own app in place")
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
	works("replaced, the old app kept")
	os.RemoveAll(old)
	took, err := capture()
	switch {
	case err == nil:
		t.Logf("RESULT replaced, the old app deleted: picture after %s (this macOS allows it)", took)
	case !strings.Contains(err.Error(), "restart RemoHop"):
		t.Errorf("the error does not say to restart RemoHop: %v", err)
	default:
		t.Logf("RESULT replaced, the old app deleted: refused after %s: %.200s", took, err)
	}
}
