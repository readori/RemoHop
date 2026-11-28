package desktop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/wire"
)

// hangingFFmpeg puts an ffmpeg in front of the real one that starts and
// then delivers nothing, as a capture that waits for a picture that never
// comes does, when its arguments contain match (with spaces around it) or,
// for match "", while the returned file exists. Restarted encoders are
// given up after a shorter time than in production.
func hangingFFmpeg(t *testing.T, match string) (flag string) {
	t.Helper()
	real, err := ffmpegPath()
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	flag = filepath.Join(dir, "hang")
	cond := "[ -e '" + flag + "' ]"
	if match != "" {
		cond = "case \" $* \" in *' " + match + " '*) true;; *) false;; esac"
	}
	wrapper := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\nif " + cond + "; then exec sleep 600; fi\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REMOHOP_FFMPEG", wrapper)
	old := restartStall.set(2 * time.Second)
	t.Cleanup(func() { restartStall.set(old) })
	return flag
}

// A restart whose encoder hangs (here: any at 10 fps) leaves the picture
// coming from the running encoder until it is given up; the session then
// tries it with the old encoder stopped first, and when that hangs too
// goes back to the settings that worked, saying so. The session used to
// end ("ffmpeg delivered no video within 15s").
func TestStalledRestartFallsBackXvfb(t *testing.T) {
	const w, h = 320, 240
	x := startXvfb(t, w, h)
	animate(t, x, w, h)
	hangingFFmpeg(t, "-framerate 10")
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sess, err := Open(ctx, client, Options{FPS: 15})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	for f, _ := nextFrame(t, ctx, sess); f == nil || f.Seq < 10; f, _ = nextFrame(t, ctx, sess) {
	}
	if err := sess.Configure(Config{FPS: 10}); err != nil {
		t.Fatal(err)
	}
	// While the replacement hangs, the running encoder streams on.
	frames, start := 0, time.Now()
	for time.Since(start) < 1500*time.Millisecond {
		if f, _ := nextFrame(t, ctx, sess); f != nil {
			frames++
		}
	}
	if frames < 10 {
		t.Fatalf("%d frames while the replacement started: the picture stood still", frames)
	}
	// Then back to 15 fps, with a warning, and frames again.
	var hello *Hello
	for hello == nil || !strings.Contains(hello.Warning, "the last settings that worked") {
		ev, err := sess.Next(ctx)
		if err != nil {
			t.Fatalf("session ended: %v", err)
		}
		if ev.Hello != nil {
			hello = ev.Hello
		}
	}
	if hello.FPS != 15 {
		t.Fatalf("hello after the fallback: %d fps, warning %q", hello.FPS, hello.Warning)
	}
	t.Logf("warning: %s (after %v)", hello.Warning, time.Since(start).Round(time.Millisecond))
	frames, start = 0, time.Now()
	for time.Since(start) < 2*time.Second {
		if f, _ := nextFrame(t, ctx, sess); f != nil {
			frames++
		}
	}
	if frames < 15 {
		t.Fatalf("%d frames in 2 s after the fallback", frames)
	}
}

// When every encoder hangs, the session ends only once everything was
// tried, with a message that names it all.
func TestStallEndsSessionXvfb(t *testing.T) {
	const w, h = 320, 240
	x := startXvfb(t, w, h)
	animate(t, x, w, h)
	flag := hangingFFmpeg(t, "")
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	sess, err := Open(ctx, client, Options{FPS: 15})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	for f, _ := nextFrame(t, ctx, sess); f == nil || f.Seq < 10; f, _ = nextFrame(t, ctx, sess) {
	}
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	sess.Configure(Config{Bitrate: 900_000})
	for {
		if _, err := sess.Next(ctx); err != nil {
			msg := err.Error()
			t.Logf("ended after %v: %s", time.Since(start).Round(time.Millisecond), msg)
			for _, want := range []string{"screen capture/encoding failed: ffmpeg delivered no video within 2s", "stopped first", "the last settings that worked"} {
				if !strings.Contains(msg, want) {
					t.Errorf("the message does not say %q", want)
				}
			}
			return
		}
	}
}

// A viewer like the iOS app's v1.0.3 core (and the console page it
// serves) asks for no pointer, names no codec and knows neither "codecs"
// nor relative input: only "decode". It gets one stream, the first hello's,
// with no encoder restart for anything the new host would negotiate.
func TestOldClientStableStreamXvfb(t *testing.T) {
	const w, h = 320, 240
	x := startXvfb(t, w, h)
	animate(t, x, w, h)
	if _, err := ffmpegPath(); err != nil {
		t.Skip("ffmpeg not installed")
	}
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// What v1.0.3's gateway sends: Options as it knew them.
	s, err := client.Open(ctx, ServiceName, map[string]any{"decode": []string{"h264"}, "view_only": true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var hellos []Hello
	var last *HostStats
	frames, keys := 0, 0
	end := time.Now().Add(6 * time.Second)
	s.SetReadDeadline(end.Add(5 * time.Second))
	for time.Now().Before(end) {
		typ, payload, err := wire.ReadFrame(s, nil)
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		switch typ {
		case frameError:
			t.Fatalf("host: %s", payload)
		case frameHello:
			var hl Hello
			if err := json.Unmarshal(payload, &hl); err != nil {
				t.Fatal(err)
			}
			hellos = append(hellos, hl)
		case frameStats:
			var st HostStats
			if err := json.Unmarshal(payload, &st); err == nil {
				last = &st
			}
		case frameVideo:
			hdr, err := parseFrameHeader(payload)
			if err != nil {
				t.Fatal(err)
			}
			frames++
			if hdr.key {
				keys++
			}
			// The page acknowledges every decoded frame.
			if err := wire.WriteJSON(s, map[string]any{"type": "ack", "seq": hdr.seq}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(hellos) != 1 {
		t.Fatalf("%d hellos: %+v", len(hellos), hellos)
	}
	hl := hellos[0]
	if !strings.HasPrefix(hl.Codec, "avc1.") || hl.Cursor || hl.Width != w || hl.Height != h {
		t.Fatalf("hello: codec %s, pointer left out %v, %dx%d", hl.Codec, hl.Cursor, hl.Width, hl.Height)
	}
	if last == nil || last.Restarts != 0 {
		t.Fatalf("host stats %+v: the encoder was restarted", last)
	}
	if frames < 60 || keys < 1 {
		t.Fatalf("%d frames, %d key frames in 6 s", frames, keys)
	}
	t.Logf("%d frames, %d key frames, host %+v", frames, keys, *last)
}
