package desktop

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/inject"
)

// TestMacDisplayWake waits for the displays to sleep on their own
// (REMOHOP_TEST_DISPLAY_WAKE=wait: up to 30 min, nobody touching the Mac),
// then checks the capture wakes them.
func TestMacDisplayWake(t *testing.T) {
	if os.Getenv("REMOHOP_TEST_DISPLAY_WAKE") != "wait" {
		t.Skip("REMOHOP_TEST_DISPLAY_WAKE=wait waits for the displays to sleep")
	}
	t0 := time.Now()
	for {
		if _, err := inject.MacDisplays(); errors.Is(err, inject.ErrNoDisplay) {
			break
		}
		if time.Since(t0) > 30*time.Minute {
			t.Skip("the displays did not go to sleep within 30 min")
		}
		time.Sleep(time.Second)
	}
	t.Logf("the displays slept after %v", time.Since(t0).Round(10*time.Millisecond))
	time.Sleep(2 * time.Second)
	t1 := time.Now()
	spec, err := discoverCapture(0, 30)
	if err != nil {
		t.Fatalf("with the displays asleep: %v", err)
	}
	t.Logf("the capture found display 1 (%dx%d) %v after asking", spec.width, spec.height, time.Since(t1).Round(10*time.Millisecond))

}

// A session holds the display-sleep assertion; two sessions share it.
func TestKeepDisplayOn(t *testing.T) {
	release := keepDisplayOn()
	if !assertionHeld(t) {
		t.Error("no display-sleep assertion while a session runs")
	}
	inner := keepDisplayOn() // a second session
	release()
	if !assertionHeld(t) {
		t.Error("the assertion went with the first of two sessions")
	}
	inner()
	inner()
	if assertionHeld(t) {
		t.Error("the assertion outlived the sessions")
	}
}

func assertionHeld(t *testing.T) bool {
	t.Helper()
	out, err := exec.Command("pmset", "-g", "assertions").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(out), "\n") {
		if strings.Contains(l, "PreventUserIdleDisplaySleep") && strings.Contains(l, "RemoHop remote desktop") {
			return true
		}
	}
	return false
}
