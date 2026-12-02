package desktop

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer/peertest"
)

// Real captures of the Mac's sound with ScreenCaptureKit. Opt-in
// (REMOHOP_TEST_SCK=1): they need the Screen Recording permission, and
// they play a quiet tone with afplay.

func needSCK(t *testing.T) {
	t.Helper()
	if os.Getenv("REMOHOP_TEST_SCK") != "1" {
		t.Skip("set REMOHOP_TEST_SCK=1 to capture this Mac's sound (needs Screen Recording)")
	}
	if err := sckAudioAvailable(); err != nil {
		t.Skip(err)
	}
}

// pcmSink collects what the feed writes.
type pcmSink struct {
	mu  sync.Mutex
	buf []byte
}

func (s *pcmSink) Write(b []byte) (int, error) {
	s.mu.Lock()
	s.buf = append(s.buf, b...)
	s.mu.Unlock()
	return len(b), nil
}

func (s *pcmSink) frames() []float32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]float32, len(s.buf)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(s.buf[i*4:]))
	}
	return out
}

func rmsOf(s []float32) float64 {
	if len(s) == 0 {
		return 0
	}
	var sq float64
	for _, v := range s {
		sq += float64(v) * float64(v)
	}
	return math.Sqrt(sq / float64(len(s)))
}

// writeTone writes a 16-bit mono WAV of a sine.
func writeTone(t *testing.T, freq float64, d time.Duration) string {
	t.Helper()
	const rate = 48000
	n := int(d.Seconds() * rate)
	b := make([]byte, 44, 44+n*2)
	copy(b, "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(36+n*2))
	copy(b[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)
	binary.LittleEndian.PutUint16(b[20:], 1)
	binary.LittleEndian.PutUint16(b[22:], 1)
	binary.LittleEndian.PutUint32(b[24:], rate)
	binary.LittleEndian.PutUint32(b[28:], rate*2)
	binary.LittleEndian.PutUint16(b[32:], 2)
	binary.LittleEndian.PutUint16(b[34:], 16)
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], uint32(n*2))
	for i := 0; i < n; i++ {
		v := int16(0.5 * 32767 * math.Sin(2*math.Pi*freq*float64(i)/rate))
		b = binary.LittleEndian.AppendUint16(b, uint16(v))
	}
	p := filepath.Join(t.TempDir(), "tone.wav")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestSCKAudioCapturesTheSystemSound: silence first (the stream is
// continuous while nothing plays), then a tone that starts during the
// silence is heard.
func TestSCKAudioCapturesTheSystemSound(t *testing.T) {
	needSCK(t)
	tone := writeTone(t, 440, 2*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	var sink pcmSink
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- sckAudioFeed(ctx, &sink) }()
	time.Sleep(1500 * time.Millisecond)
	quiet := len(sink.frames())
	// Quiet: the owner's Mac, at night.
	play := exec.Command("afplay", "-v", "0.05", tone)
	if err := play.Run(); err != nil {
		cancel()
		t.Fatalf("afplay: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("feed: %v", err)
	}
	el := time.Since(start)
	all := sink.frames()
	frames := len(all) / 2
	// Continuous: about 48000 frames a second, silence included.
	if want := int(el.Seconds() * 48000); frames < want*8/10 || frames > want*11/10 {
		t.Fatalf("%d frames in %v, want about %d", frames, el, want)
	}
	before := rmsOf(all[:quiet])
	during := rmsOf(all[quiet:])
	t.Logf("%d frames in %v; RMS before the tone %.5f, with it %.5f", frames, el.Round(time.Millisecond), before, during)
	if during < 0.003 || during < 5*before {
		t.Fatalf("the tone is not in the capture: RMS %.5f (before %.5f)", during, before)
	}
}

// TestSCKAudioStartStop: the stream starts and stops repeatedly with the
// one output class and the reused blocks.
func TestSCKAudioStartStop(t *testing.T) {
	needSCK(t)
	for i := 0; i < 20; i++ {
		d, err := openSCKAudio()
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		time.Sleep(50 * time.Millisecond)
		if _, err := d.read(nil); err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		d.close()
	}
	sckMu.Lock()
	n := len(sckStreams)
	sckMu.Unlock()
	if n != 0 {
		t.Fatalf("%d streams still registered", n)
	}
}

// TestSCKAudioIsTheMacSource: with no override, ScreenCaptureKit is the
// first sound source.
func TestSCKAudioIsTheMacSource(t *testing.T) {
	needSCK(t)
	t.Setenv(audioSourceEnv, "")
	ff, err := ffmpegPath()
	if err != nil {
		t.Skip(err)
	}
	srcs, why := platformAudioSources(context.Background(), ff)
	if len(srcs) == 0 || srcs[0].desc != "ScreenCaptureKit system sound" || srcs[0].feed == nil {
		t.Fatalf("sources %v (%s)", srcs, why)
	}
	t.Setenv(audioSourceEnv, "ScreenCaptureKit")
	if srcs, _ := platformAudioSources(context.Background(), ff); len(srcs) != 1 || srcs[0].feed == nil {
		t.Fatalf("with the override: %v", srcs)
	}
}

// TestSCKAudioEndToEnd: a viewer opens the host's sound over a peer
// connection; ffmpeg encodes the ScreenCaptureKit sound as Opus, and
// packets keep coming through silence and a tone that starts during it.
func TestSCKAudioEndToEnd(t *testing.T) {
	needSCK(t)
	t.Setenv(audioSourceEnv, "")
	t.Setenv(hostAudioEnv, "")
	if _, err := ffmpegPath(); err != nil {
		t.Skip(err)
	}
	tone := writeTone(t, 660, time.Second)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a, err := OpenAudio(ctx, client, AudioOptions{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer a.Close()
	if h := a.Hello(); h.Source != "ScreenCaptureKit system sound" || h.Channels != 2 {
		t.Fatalf("hello %+v", h)
	}
	collect := func(d time.Duration) [][]byte {
		var pkts [][]byte
		end := time.Now().Add(d)
		for time.Now().Before(end) {
			c, cancel := context.WithDeadline(ctx, end)
			p, err := a.Next(c)
			cancel()
			if err != nil {
				break
			}
			pkts = append(pkts, append([]byte(nil), p.Data...))
		}
		return pkts
	}
	quiet := collect(time.Second)
	go exec.Command("afplay", "-v", "0.05", tone).Run()
	loud := collect(1500 * time.Millisecond)
	// 20 ms packets: about 50 a second, silence included.
	if len(quiet) < 35 || len(loud) < 50 {
		t.Fatalf("too few packets: %d in a second of silence, %d in 1.5 s with the tone", len(quiet), len(loud))
	}
	quietRMS := rmsOf(decodePCM(t, oggOpus(quiet, 20)))
	loudRMS := rmsOf(decodePCM(t, oggOpus(loud, 20)))
	t.Logf("silence: %d packets, RMS %.5f; with the tone: %d packets, RMS %.5f", len(quiet), quietRMS, len(loud), loudRMS)
	if loudRMS < 0.003 || loudRMS < 5*quietRMS {
		t.Fatalf("the tone did not come through: RMS %.5f against %.5f in silence", loudRMS, quietRMS)
	}
}
