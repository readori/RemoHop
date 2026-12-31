package desktop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/update"
)

// The app that an upgrade replaced stays while the background host still
// runs from it, as macOS would no longer let that host record the screen,
// and goes once the host was restarted or has ended.
func TestReplacedAppStaysWhileItsHostRuns(t *testing.T) {
	a := &App{dir: t.TempDir()}
	a.upd.current = "v1.0.26"
	a.settings.UpdatedAt = time.Now().Add(-time.Hour)
	plan := update.Plan{Bundle: true, Target: filepath.Join(t.TempDir(), "RemoHop.app")}
	left := func(plan update.Plan, st *hostd.Status) bool {
		t.Helper()
		if err := os.MkdirAll(plan.Target+".old", 0o755); err != nil {
			t.Fatal(err)
		}
		status := filepath.Join(a.dir, "host.json")
		os.Remove(status)
		if st != nil {
			b, err := json.Marshal(st)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(status, b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		a.cleanupOldProgram(plan)
		return update.OldLeft(plan)
	}
	before, after := time.Now().Add(-2*time.Hour), time.Now()
	if !left(plan, &hostd.Status{PID: os.Getppid(), Version: "v1.0.25", Started: before}) {
		t.Error("the old app was removed while its host runs")
	}
	if left(plan, &hostd.Status{PID: os.Getppid(), Version: "v1.0.26", Started: after}) {
		t.Error("the old app stayed after its host was restarted")
	}
	if left(plan, nil) {
		t.Error("the old app stayed without a host")
	}
	plan.Bundle = false
	if left(plan, &hostd.Status{PID: os.Getppid(), Version: "v1.0.25", Started: before}) {
		t.Error("a replaced single file stayed; only app bundles need to")
	}
}
