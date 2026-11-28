package desktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/readori/RemoHop/internal/peer/peertest"
)

// The WASAPI loopback end-to-end tests run only with REMOHOP_DESKTOP_E2E=1,
// on a Windows machine with an enabled output device (speakers or
// headphones; nothing needs to be plugged into a jack for most onboard
// sound cards). They play a tone through the default output and check
// that loopback capture records it:
//
//	$env:REMOHOP_DESKTOP_E2E=1; go test ./internal/svc/desktop -run WinAudio -v
//
// TestWinAudioSession also needs ffmpeg with libopus (REMOHOP_FFMPEG or
// PATH). The tone is audible: turn the volume down first.
//
// With REMOHOP_DESKTOP_E2E_LISTEN=1 as well, TestWinAudioListen plays
// nothing and reports the captured level each second for 10 s. Run it as
// LocalSystem in session 0, as the service runs, while something plays
// in the signed-in user's session, to check that loopback from the
// service records the user's sound:
//
//	psexec -s -w %CD% cmd /c "set REMOHOP_DESKTOP_E2E=1&& set REMOHOP_DESKTOP_E2E_LISTEN=1&& go test ./internal/svc/desktop -run WinAudioListen -v"

func winAudioE2E(t *testing.T) {
	t.Helper()
	if os.Getenv("REMOHOP_DESKTOP_E2E") != "1" {
		t.Skip("set REMOHOP_DESKTOP_E2E=1 to play a tone and record it with WASAPI loopback")
	}
	withCOM(func() error {
		d, err := openWASAPILoopback()
		if err != nil {
			t.Logf("default output: cannot open: %v", err)
			return nil
		}
		t.Logf("default output: %s, loopback format %s", d.name(), d.format())
		d.close()
		return nil
	})
}

// playTone plays a sine through the default output (winmm waveOut) for d.
func playTone(t *testing.T, freq float64, d time.Duration) (wait func()) {
	t.Helper()
	winmm := windows.NewLazySystemDLL("winmm.dll")
	open, prepare, write := winmm.NewProc("waveOutOpen"), winmm.NewProc("waveOutPrepareHeader"), winmm.NewProc("waveOutWrite")
	unprepare, closeOut := winmm.NewProc("waveOutUnprepareHeader"), winmm.NewProc("waveOutClose")
	type waveFormatEx struct {
		tag                   uint16
		channels              uint16
		rate, avgBytes        uint32
		blockAlign, bits, ext uint16
	}
	type waveHdr struct {
		data             *byte
		length, recorded uint32
		user             uintptr
		flags, loops     uint32
		next, reserved   uintptr
	}
	const rate = 48000
	wfx := waveFormatEx{tag: waveFormatPCM, channels: 2, rate: rate, avgBytes: rate * 4, blockAlign: 4, bits: 16}
	n := int(d.Seconds() * rate)
	pcm := make([]byte, 0, n*4)
	for i := 0; i < n; i++ {
		v := uint16(int16(0.3 * 32767 * math.Sin(2*math.Pi*freq*float64(i)/rate)))
		pcm = binary.LittleEndian.AppendUint16(pcm, v)
		pcm = binary.LittleEndian.AppendUint16(pcm, v)
	}
	var h uintptr
	if r, _, _ := open.Call(uintptr(unsafe.Pointer(&h)), 0xFFFFFFFF, uintptr(unsafe.Pointer(&wfx)), 0, 0, 0); r != 0 {
		t.Fatalf("waveOutOpen: MMRESULT %d (is there an enabled output device?)", r)
	}
	hdr := &waveHdr{data: &pcm[0], length: uint32(len(pcm))}
	size := unsafe.Sizeof(*hdr)
	if r, _, _ := prepare.Call(h, uintptr(unsafe.Pointer(hdr)), size); r != 0 {
		t.Fatalf("waveOutPrepareHeader: MMRESULT %d", r)
	}
	if r, _, _ := write.Call(h, uintptr(unsafe.Pointer(hdr)), size); r != 0 {
		t.Fatalf("waveOutWrite: MMRESULT %d", r)
	}
	return func() {
		for deadline := time.Now().Add(d + 5*time.Second); hdr.flags&1 == 0 && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
		}
		unprepare.Call(h, uintptr(unsafe.Pointer(hdr)), size)
		closeOut.Call(h)
		runtime.KeepAlive(pcm)
		runtime.KeepAlive(hdr)
	}
}

// recordLoopback runs the WASAPI feed for d and returns the left channel.
func recordLoopback(t *testing.T, d time.Duration) []float32 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	var buf bytes.Buffer
	if err := wasapiFeed(ctx, &buf); err != nil {
		t.Fatalf("WASAPI loopback: %v", err)
	}
	b := buf.Bytes()
	s := make([]float32, len(b)/8)
	for i := range s {
		s[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[8*i:]))
	}
	return s
}

// TestWinAudioLoopback records a tone, with Windows converting to 48 kHz
// stereo float and with the mix format converted here.
func TestWinAudioLoopback(t *testing.T) {
	winAudioE2E(t)
	defer func(v bool) { wasapiAutoConvert = v }(wasapiAutoConvert)
	for _, auto := range []bool{true, false} {
		wasapiAutoConvert = auto
		wait := playTone(t, 1000, 3*time.Second)
		time.Sleep(300 * time.Millisecond)
		pcm := recordLoopback(t, 2*time.Second)
		wait()
		// The feed writes at the clock's pace.
		if n := len(pcm); n < 48000*17/10 || n > 48000*21/10 {
			t.Errorf("autoconvert %v: 2 s of capture gave %d frames", auto, n)
		}
		if len(pcm) < 48000 {
			continue
		}
		tone, rms := toneLevel(pcm[len(pcm)/4:len(pcm)*3/4], 1000)
		t.Logf("autoconvert %v: %d frames, 1 kHz amplitude %.4f, rms %.4f", auto, len(pcm), tone, rms)
		if tone < 0.005 || tone < 0.7*rms*math.Sqrt2 {
			t.Errorf("autoconvert %v: the tone is not in the capture (amplitude %.4f, rms %.4f); is the output muted, or is another sound playing?", auto, tone, rms)
		}
	}
	// Nothing playing: the feed still delivers, as silence.
	pcm := recordLoopback(t, time.Second)
	_, rms := toneLevel(pcm, 1000)
	t.Logf("without the tone: %d frames, rms %.4f (other sounds on this machine count)", len(pcm), rms)
	if len(pcm) < 48000*7/10 {
		t.Errorf("1 s with nothing playing gave %d frames", len(pcm))
	}
}

// TestWinAudioSession runs the host's audio service as a viewer uses it,
// with the sources the host picks by itself, while a tone plays.
func TestWinAudioSession(t *testing.T) {
	winAudioE2E(t)
	ff, err := ffmpegPath()
	if err != nil {
		t.Skip(err)
	}
	if !ffmpegHasEncoder(ff, "libopus") {
		t.Skip("ffmpeg has no libopus")
	}
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	wait := playTone(t, 1000, 4*time.Second)
	defer wait()
	a, err := OpenAudio(ctx, client, AudioOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	h := a.Hello()
	t.Logf("source: %s", h.Source)
	if !strings.HasPrefix(h.Source, "WASAPI loopback") {
		t.Errorf("the host picked %q, not WASAPI loopback", h.Source)
	}
	var packets [][]byte
	for len(packets) < 100 {
		p, err := a.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		packets = append(packets, p.Data)
	}
	pcm := decodePCM(t, oggOpus(packets, 20))
	tone, rms := toneLevel(pcm[len(pcm)/4:len(pcm)*3/4], 1000)
	t.Logf("decoded %d samples, 1 kHz amplitude %.4f, rms %.4f", len(pcm), tone, rms)
	if tone < 0.005 || tone < 0.7*rms*math.Sqrt2 {
		t.Errorf("the tone is not in what the viewer receives (amplitude %.4f, rms %.4f)", tone, rms)
	}
}

// TestWinAudioListen reports what loopback records, without playing
// anything (see the comment at the top).
func TestWinAudioListen(t *testing.T) {
	winAudioE2E(t)
	if os.Getenv("REMOHOP_DESKTOP_E2E_LISTEN") != "1" {
		t.Skip("set REMOHOP_DESKTOP_E2E_LISTEN=1 to report the captured level for 10 s")
	}
	var sid uint32
	windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &sid)
	t.Logf("process session %d, console session %d", sid, windows.WTSGetActiveConsoleSessionId())
	for i := 0; i < 10; i++ {
		pcm := recordLoopback(t, time.Second)
		var peak float64
		for _, v := range pcm {
			peak = max(peak, math.Abs(float64(v)))
		}
		_, rms := toneLevel(pcm, 1000)
		t.Logf("second %d: %d frames, rms %.4f, peak %.4f", i+1, len(pcm), rms, peak)
	}
}
