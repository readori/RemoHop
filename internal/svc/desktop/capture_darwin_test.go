//go:build darwin

package desktop

import (
	"slices"
	"testing"
)

func TestDarwinCaptureThreadQueue(t *testing.T) {
	off := darwinCaptureInputArgs(false, 30, "1", 0)
	if slices.Contains(off, "-thread_queue_size") {
		t.Fatalf("unexpected -thread_queue_size: %v", off)
	}
	on := darwinCaptureInputArgs(true, 30, "1", 0)
	q, i := slices.Index(on, "-thread_queue_size"), slices.Index(on, "-i")
	if q < 0 || i < 0 || q > i {
		t.Fatalf("-thread_queue_size must come before -i: %v", on)
	}
}
