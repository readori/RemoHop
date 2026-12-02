package desktop

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"
)

// A padded source (stride larger than the row) is packed row by row.
func TestCopyPlanePadding(t *testing.T) {
	const w, h, stride = 6, 4, 16
	src := make([]byte, stride*h)
	for y := 0; y < h; y++ {
		for x := 0; x < stride; x++ {
			if x < w {
				src[y*stride+x] = byte(10*y + x)
			} else {
				src[y*stride+x] = 0xee // padding
			}
		}
	}
	dst := make([]byte, w*h)
	copyPlane(dst, w, h, src, stride, h, w)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if got := dst[y*w+x]; got != byte(10*y+x) {
				t.Fatalf("(%d,%d) = %#x", x, y, got)
			}
		}
	}
}

// A smaller or truncated source leaves the rest alone and never panics.
func TestCopyPlaneShortSource(t *testing.T) {
	dst := bytes.Repeat([]byte{7}, 4*4)
	src := bytes.Repeat([]byte{1}, 8*2) // two rows of stride 8
	copyPlane(dst, 4, 4, src, 8, 4, 4)  // claims four rows
	if !bytes.Equal(dst[:8], bytes.Repeat([]byte{1}, 8)) || !bytes.Equal(dst[8:], bytes.Repeat([]byte{7}, 8)) {
		t.Fatalf("dst %v", dst)
	}
	// Narrow source rows: only what is there.
	dst = bytes.Repeat([]byte{7}, 4*2)
	copyPlane(dst, 4, 2, []byte{1, 2, 1, 2}, 2, 2, 4)
	if !bytes.Equal(dst, []byte{1, 2, 7, 7, 1, 2, 7, 7}) {
		t.Fatalf("dst %v", dst)
	}
}

func frameOf(size int, v byte) []byte { return bytes.Repeat([]byte{v}, size) }

// Frames are read whole and in order; a slow reader gets the newest.
func TestFrameRelayKeepsTheNewest(t *testing.T) {
	r := newFrameRelay(4)
	for v := byte(1); v <= 5; v++ {
		b := r.buffer()
		copy(b, frameOf(4, v))
		r.put(b)
	}
	got := make([]byte, 4)
	for _, want := range []byte{4, 5} {
		if _, err := io.ReadFull(r, got); err != nil || !bytes.Equal(got, frameOf(4, want)) {
			t.Fatalf("frame %v, %v; want all %d", got, err, want)
		}
	}
	// Small reads still deliver a whole frame.
	b := r.buffer()
	copy(b, []byte{1, 2, 3, 4})
	r.put(b)
	one := make([]byte, 3)
	if n, err := r.Read(one); n != 3 || err != nil {
		t.Fatalf("first read %d, %v", n, err)
	}
	rest := make([]byte, 1)
	if k, err := r.Read(rest); k != 1 || err != nil || rest[0] != 4 || !bytes.Equal(one, []byte{1, 2, 3}) {
		t.Fatalf("partial reads: %v %v %v", one, rest, err)
	}
}

// stop: a blocked Read returns; an error is reported.
func TestFrameRelayEnd(t *testing.T) {
	r := newFrameRelay(4)
	done := make(chan error, 1)
	go func() {
		_, err := r.Read(make([]byte, 4))
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	r.end(nil)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Read succeeded after end")
		}
	case <-time.After(time.Second):
		t.Fatal("Read still blocked after end")
	}
	if r.errText() != "" {
		t.Fatalf("errText %q after a plain stop", r.errText())
	}
	r2 := newFrameRelay(4)
	r2.end(errors.New("display gone"))
	r2.end(errors.New("second"))
	if _, err := r2.Read(make([]byte, 4)); err == nil || err.Error() != "display gone" || r2.errText() != "display gone" {
		t.Fatalf("Read %v, errText %q", err, r2.errText())
	}
}
