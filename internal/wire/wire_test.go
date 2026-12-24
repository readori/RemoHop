package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"runtime"
	"testing"
	"testing/iotest"
)

func TestJSONRoundTrip(t *testing.T) {
	var b bytes.Buffer
	in := map[string]any{"a": "b", "n": float64(3)}
	if err := WriteJSON(&b, in); err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := ReadJSON(&b, &out); err != nil {
		t.Fatal(err)
	}
	if out["a"] != "b" || out["n"] != float64(3) {
		t.Fatalf("got %v", out)
	}
	if err := ReadJSON(&b, &out); err != io.EOF {
		t.Fatalf("want EOF, got %v", err)
	}
}

func TestFrameRoundTrip(t *testing.T) {
	var b bytes.Buffer
	if err := WriteFrame(&b, 7, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&b, 9, nil); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 0, 64)
	typ, p, err := ReadFrame(&b, buf)
	if err != nil || typ != 7 || string(p) != "hello" {
		t.Fatalf("typ=%d p=%q err=%v", typ, p, err)
	}
	typ, p, err = ReadFrame(&b, buf)
	if err != nil || typ != 9 || len(p) != 0 {
		t.Fatalf("typ=%d p=%q err=%v", typ, p, err)
	}
}

func TestLimits(t *testing.T) {
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[:], MaxFrame+1)
	if _, _, err := ReadFrame(bytes.NewReader(hdr[:]), nil); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("frame: want ErrTooLarge, got %v", err)
	}
	binary.BigEndian.PutUint32(hdr[:], MaxJSON+1)
	var v any
	if err := ReadJSON(bytes.NewReader(hdr[:4]), &v); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("json: want ErrTooLarge, got %v", err)
	}
	if err := ReadJSON(bytes.NewReader([]byte{0, 0, 0, 9, '{'}), &v); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated: got %v", err)
	}
}

// A peer that announces a large message and then sends nothing must not make
// us allocate the announced size.
func TestReadJSONDoesNotPreallocate(t *testing.T) {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], MaxJSON)
	msgs := make([]io.Reader, 200)
	for i := range msgs {
		msgs[i] = bytes.NewReader(hdr[:])
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for _, r := range msgs {
		var v any
		ReadJSON(r, &v)
	}
	runtime.ReadMemStats(&after)
	if grown := after.TotalAlloc - before.TotalAlloc; grown > 1<<20 {
		t.Fatalf("200 empty announcements allocated %d bytes", grown)
	}
}

func TestReadJSONLimit(t *testing.T) {
	var b bytes.Buffer
	if err := WriteJSON(&b, map[string]string{"k": "0123456789"}); err != nil {
		t.Fatal(err)
	}
	var v any
	if err := ReadJSONLimit(bytes.NewReader(b.Bytes()), &v, 8); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
	if err := ReadJSONLimit(bytes.NewReader(b.Bytes()), &v, 64); err != nil {
		t.Fatal(err)
	}
}

// TestFrameMemoryFollowsData: a large frame is read whole, and the memory
// for it is taken as the data arrives. The announced length is the peer's
// word: one that announced the largest frame and stopped sending had the
// reader hold 16 MiB (audit, 2026-12).
func TestFrameMemoryFollowsData(t *testing.T) {
	big := make([]byte, 3<<20+123)
	for i := range big {
		big[i] = byte(i * 7)
	}
	var b bytes.Buffer
	if err := WriteFrame(&b, 3, big); err != nil {
		t.Fatal(err)
	}
	wire := b.Bytes()
	for _, buf := range [][]byte{nil, make([]byte, 0, 100), make([]byte, 0, len(big))} {
		typ, p, err := ReadFrame(bytes.NewReader(wire), buf)
		if err != nil || typ != 3 || !bytes.Equal(p, big) {
			t.Fatalf("a %d byte frame into a buffer of %d: typ=%d len=%d err=%v", len(big), cap(buf), typ, len(p), err)
		}
	}
	// One byte at a time, as a slow link delivers it.
	if typ, p, err := ReadFrame(iotest.OneByteReader(bytes.NewReader(wire[:5+200<<10])), nil); err == nil || typ != 0 || p != nil {
		t.Fatalf("a frame cut short: typ=%d len=%d err=%v", typ, len(p), err)
	}

	// The largest frame announced, a little of it sent.
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[:], MaxFrame)
	sent := append(hdr[:], make([]byte, 100<<10)...)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, err := ReadFrame(bytes.NewReader(sent), nil)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("a frame cut short: %v, want an unexpected EOF", err)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 1<<20 {
		t.Errorf("reading 100 KiB of an announced %d MiB frame took %d KiB of memory", MaxFrame>>20, got>>10)
	}

	// A length that is negative as a 32-bit int is too large, not small.
	binary.BigEndian.PutUint32(hdr[:], 0xffffffff)
	if _, _, err := ReadFrame(bytes.NewReader(hdr[:]), make([]byte, 0, 8)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a frame of 4 GiB: %v, want ErrTooLarge", err)
	}
	binary.BigEndian.PutUint32(hdr[:], 77)
	hdr[4] = 5
	if typ, n, err := ReadFrameHeader(bytes.NewReader(hdr[:])); err != nil || typ != 5 || n != 77 {
		t.Errorf("ReadFrameHeader = %d, %d, %v", typ, n, err)
	}
}
