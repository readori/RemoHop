package desktop

import (
	"image"
	"testing"
)

// TestOutputOf: a monitor is found among Desktop Duplication's outputs by
// its place on the virtual desktop, not by its number.
func TestOutputOf(t *testing.T) {
	// Primary first (the screenshot service's order); DXGI lists the
	// left monitor first, and the third monitor is on another adapter.
	ds := []DisplayInfo{
		{X: 0, Y: 0, Width: 2560, Height: 1440},
		{X: -1920, Y: 0, Width: 1920, Height: 1080},
		{X: 2560, Y: 0, Width: 1920, Height: 1080},
	}
	outs := []image.Rectangle{image.Rect(-1920, 0, 0, 1080), image.Rect(0, 0, 2560, 1440)}
	for idx, want := range []int{1, 0, -1} {
		got, why := outputOf(outs, ds, idx)
		if got != want || (got < 0) != (why != "") {
			t.Errorf("monitor %d: output %d (%q), want %d", idx+1, got, why, want)
		}
	}
	// One monitor the outputs disagree about: output 0, as before.
	if got, why := outputOf(nil, ds[:1], 0); got != 0 || why != "" {
		t.Errorf("single monitor: output %d (%q), want 0", got, why)
	}
}
