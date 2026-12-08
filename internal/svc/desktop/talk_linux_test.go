package desktop

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer/peertest"
	"github.com/readori/RemoHop/internal/wayland/waylandtest"
)

// startPipeWirePulse runs a private PipeWire with WirePlumber and its
// PulseAudio server (pipewire-pulse), whose default output is a sink that
// plays into nothing (WirePlumber's "auto_null" when there is no sound
// card), and points this process at it. It skips the test when one of
// them is not installed or cannot run here.
func startPipeWirePulse(t *testing.T) {
	t.Helper()
	for _, bin := range []string{"pipewire-pulse", "ffmpeg"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
	d := waylandtest.StartPipeWire(t)
	cmd := exec.Command("pipewire-pulse")
	cmd.Env = d.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start pipewire-pulse: %v", err)
	}
	t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() })
	sock := filepath.Join(d.Runtime, "pulse", "native")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Skip("pipewire-pulse does not come up here")
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Setenv("XDG_RUNTIME_DIR", d.Runtime)
	t.Setenv("PULSE_SERVER", "unix:"+sock)
	ff, _ := ffmpegPath()
	if !ffmpegHasOutputDevice(ff, "pulse") || !ffmpegHasInputDevice(ff, "pulse") || !ffmpegHasEncoder(ff, "libopus") {
		t.Skip("ffmpeg lacks PulseAudio input and output, or libopus")
	}
	// The default output appears once WirePlumber has set it up.
	for {
		out, err := exec.Command(ff, "-hide_banner", "-loglevel", "error", "-f", "pulse", "-i", "@DEFAULT_MONITOR@", "-t", "0.1", "-f", "null", "-").CombinedOutput()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Skipf("no default output in PipeWire: %v %s", err, out)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// The real path on Linux: what the viewer says plays on the default output
// of the sound server (here PipeWire through pipewire-pulse), where a
// recording of that output's monitor finds the tone.
func TestTalkPipeWire(t *testing.T) {
	pkts := opusTone(t, "700", "3")
	startPipeWirePulse(t)
	ff, _ := ffmpegPath()
	rec := filepath.Join(t.TempDir(), "rec.f32")
	recorder := exec.Command(ff, "-hide_banner", "-loglevel", "error", "-f", "pulse", "-i", "@DEFAULT_MONITOR@",
		"-t", "4", "-ac", "1", "-ar", "48000", "-f", "f32le", "-y", rec)
	recorder.Env = pulseEnv()
	if err := recorder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { recorder.Process.Kill(); recorder.Wait() })
	time.Sleep(300 * time.Millisecond)

	recStart := time.Now()
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ts, err := OpenTalk(ctx, client, TalkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if h := ts.Hello(); !strings.Contains(h.Output, "PulseAudio/PipeWire") {
		t.Fatalf("hello %+v", h)
	}
	sent := time.Since(recStart)
	sendPaced(t, ts, pkts)
	ts.Close()
	waitTalkers(t)
	if err := recorder.Wait(); err != nil {
		t.Fatalf("recording the monitor: %v", err)
	}
	pcm := readF32(t, rec)
	if len(pcm) < 48000*3 {
		t.Fatalf("recorded only %d samples", len(pcm))
	}
	// The loudest second holds the tone.
	best, bestRMS := 0.0, 0.0
	for i := 0; i+48000 <= len(pcm); i += 12000 {
		if tone, rms := toneLevel(pcm[i:i+48000], 700); tone > best {
			best, bestRMS = tone, rms
		}
	}
	// Roughly how long the sound took from the first packet to the output
	// (the recorder's own start-up blurs it): for the log only.
	for i := 0; i+480 <= len(pcm); i += 480 {
		if _, rms := toneLevel(pcm[i:i+480], 700); rms > 0.02 {
			t.Logf("tone amplitude %.3f; the tone starts %v into the recording, the first packet was sent at %v",
				best, time.Duration(i)*time.Second/48000, sent.Round(time.Millisecond))
			break
		}
	}
	if best < 0.1 || math.Abs(best/math.Sqrt2-bestRMS) > 0.2*bestRMS {
		t.Fatalf("the default output did not play the 700 Hz tone: tone amplitude %.3f, rms %.3f", best, bestRMS)
	}
}
