package desktop

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer/peertest"
)

// requireX265 skips a test on a host whose ffmpeg cannot encode HEVC into
// FLV with libx265.
func requireX265(t *testing.T) {
	t.Helper()
	ffmpeg, err := ffmpegPath()
	if err != nil {
		t.Skip("no ffmpeg")
	}
	if e, err := selectEncoder(context.Background(), ffmpeg, encRequest{codec: codecHEVC}); err != nil || e.name != "libx265" {
		t.Skipf("no libx265 here (%v)", err)
	}
}

// waitHello waits for the next Hello, skipping frames.
func waitHello(t *testing.T, ctx context.Context, s *Session) *Hello {
	t.Helper()
	for {
		if _, h := nextFrame(t, ctx, s); h != nil {
			return h
		}
	}
}

// keyAfterHello checks that the stream a Hello announced starts with a key
// frame.
func keyAfterHello(t *testing.T, ctx context.Context, s *Session) {
	t.Helper()
	f, h := nextFrame(t, ctx, s)
	if h != nil {
		t.Fatalf("another hello %s before a frame", h.Codec)
	}
	if !f.Key {
		t.Fatal("the new stream does not start with a key frame")
	}
}

// A viewer that cannot decode the stream after all asks for another codec:
// the host leaves that codec out and restarts with the next one the viewer
// decodes; with none left it says so and the stream goes on. A report
// about a stream the session has left is ignored, and a codec the viewer
// forced is not replaced.
func TestDecodeErrorFallbackXvfb(t *testing.T) {
	requireX265(t)
	x := startXvfb(t, 320, 240)
	animate(t, x, 320, 240)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	info, err := Probe(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	if info.Encoders[codecHEVC] != "libx265" || info.Encoders[codecH264] == "" {
		t.Fatalf("probe: %v", info.Encoders)
	}

	var opts Options
	opts.FPS = 15
	opts.SetDecodable([]string{codecH264, codecHEVC}, nil)
	sess, err := Open(ctx, client, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	h := sess.Hello()
	if !h.IsH264() || !h.CodecFallback || h.TenBitAvailable {
		t.Fatalf("first hello %s, fallback %v, 10-bit %v", h.Codec, h.CodecFallback, h.TenBitAvailable)
	}
	nextFrame(t, ctx, sess)
	if err := sess.DecodeFailed(ctx, h.Codec); err != nil {
		t.Fatal(err)
	}
	h2 := waitHello(t, ctx, sess)
	if !h2.IsHEVC() || h2.Encoder != "libx265" || !strings.Contains(h2.Warning, "could not decode H.264") {
		t.Fatalf("after the H.264 failure: %s (%s), warning %q", h2.Codec, h2.Encoder, h2.Warning)
	}
	keyAfterHello(t, ctx, sess)
	// About the H.264 stream, which is gone: nothing changes.
	if err := sess.DecodeFailed(ctx, h.Codec); err != nil {
		t.Fatalf("stale report: %v", err)
	}
	// Nothing left.
	err = sess.DecodeFailed(ctx, h2.Codec)
	if err == nil || !strings.Contains(err.Error(), "no codec but HEVC") {
		t.Fatalf("with nothing left: %v", err)
	}
	for range 5 {
		if f, h := nextFrame(t, ctx, sess); h != nil {
			t.Fatalf("a new hello %s with nothing left to switch to", h.Codec)
		} else if f == nil {
			t.Fatal("no frame")
		}
	}

	forced, err := Open(ctx, client, Options{FPS: 15, Codec: codecH264})
	if err != nil {
		t.Fatal(err)
	}
	defer forced.Close()
	if err := forced.DecodeFailed(ctx, forced.Hello().Codec); err == nil || !strings.Contains(err.Error(), "chosen by the viewer") {
		t.Fatalf("forced codec: %v", err)
	}
}

// 10-bit video goes on and off with the config control, and a viewer that
// cannot decode it gets 8 bits for the rest of the session.
func TestTenBitXvfb(t *testing.T) {
	requireX265(t)
	x := startXvfb(t, 320, 240)
	animate(t, x, 320, 240)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var opts Options
	opts.FPS = 15
	opts.TenBit = true
	opts.SetDecodable([]string{codecHEVC}, []string{codecHEVC})
	sess, err := Open(ctx, client, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	h := sess.Hello()
	if h.BitDepth != 10 || !h.TenBitAvailable || codecBitDepth(h.Codec) != 10 {
		t.Fatalf("first hello %s, %d bits, available %v", h.Codec, h.BitDepth, h.TenBitAvailable)
	}
	off, on := false, true
	if err := sess.Configure(Config{TenBit: &off}); err != nil {
		t.Fatal(err)
	}
	if h := waitHello(t, ctx, sess); h.BitDepth != 0 || !h.TenBitAvailable || h.Codec[:7] != "hvc1.1." {
		t.Fatalf("10-bit off: %s, %d bits, available %v", h.Codec, h.BitDepth, h.TenBitAvailable)
	}
	if err := sess.Configure(Config{TenBit: &on}); err != nil {
		t.Fatal(err)
	}
	h = *waitHello(t, ctx, sess)
	if h.BitDepth != 10 {
		t.Fatalf("10-bit on again: %s, %d bits", h.Codec, h.BitDepth)
	}
	if err := sess.DecodeFailed(ctx, h.Codec); err != nil {
		t.Fatal(err)
	}
	if h := waitHello(t, ctx, sess); h.BitDepth != 0 || h.TenBitAvailable || !h.IsHEVC() {
		t.Fatalf("after the 10-bit failure: %s, %d bits, available %v", h.Codec, h.BitDepth, h.TenBitAvailable)
	}
	keyAfterHello(t, ctx, sess)
	if err := sess.Configure(Config{TenBit: &on}); err != nil {
		t.Fatal(err)
	}
	if h := waitHello(t, ctx, sess); h.BitDepth != 0 {
		t.Fatalf("10-bit came back after it failed: %s", h.Codec)
	}
}
