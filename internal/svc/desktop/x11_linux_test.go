//go:build linux

package desktop

import (
	"slices"
	"testing"
)

func TestX11CaptureThreadQueue(t *testing.T) {
	off := x11CaptureInputArgs(false, 30, "1", 100, 100, 0, 0, ":0")
	if slices.Contains(off, "-thread_queue_size") {
		t.Fatalf("unexpected -thread_queue_size: %v", off)
	}
	on := x11CaptureInputArgs(true, 30, "0", 100, 100, 0, 0, ":0")
	q, i := slices.Index(on, "-thread_queue_size"), slices.Index(on, "-i")
	if q < 0 || i < 0 || q > i {
		t.Fatalf("-thread_queue_size must come before -i: %v", on)
	}
}
