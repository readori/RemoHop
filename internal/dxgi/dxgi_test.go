package dxgi

import (
	"image"
	"runtime"
	"testing"
)

func TestIndex(t *testing.T) {
	// A second monitor left of the primary, listed first by DXGI; an
	// output that is not part of the desktop.
	outs := []image.Rectangle{
		image.Rect(-1920, 0, 0, 1080),
		{},
		image.Rect(0, 0, 2560, 1440),
	}
	for _, c := range []struct {
		r    image.Rectangle
		want int
	}{
		{image.Rect(0, 0, 2560, 1440), 2},
		{image.Rect(-1920, 0, 0, 1080), 0},
		{image.Rect(2560, 0, 4480, 1080), -1}, // on another adapter
		{image.Rectangle{}, -1},
	} {
		if got := Index(outs, c.r); got != c.want {
			t.Errorf("Index(%v) = %d, want %d", c.r, got, c.want)
		}
	}
}

// TestOutputs only checks that listing works where there is DXGI; a CI
// machine may have no output at all.
func TestOutputs(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only")
	}
	outs, err := Outputs()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d outputs on the default adapter", len(outs))
}
