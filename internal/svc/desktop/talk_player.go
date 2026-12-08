package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/nowindow"
)

// The host's player for talk.go: ffmpeg reads the viewer's Opus packets as
// an Ogg stream on its standard input, decodes them and plays them on the
// default output. Linux and macOS have ffmpeg output devices for that
// (PulseAudio or ALSA, AudioToolbox); on Windows, where ffmpeg has none,
// ffmpeg writes PCM to its standard output and this process plays it with
// waveOut (talk_waveout_windows.go).

// talkOutput is one way to play sound on the host.
type talkOutput struct {
	desc string
	// args are ffmpeg's output arguments.
	args []string
	env  []string
	// sink, when set, plays what ffmpeg writes to its standard output
	// (args then end with pipe:1) until it ends; an error stops playing
	// and is the reason.
	sink func(ctx context.Context, r io.Reader) error
}

type talkOutputFn = func(ctx context.Context, ffmpeg string, o TalkOptions) (talkOutput, error)

// talkOutputHook finds the host's output. Tests substitute one that writes
// to a file with setTalkOutput.
var (
	talkOutputMu   sync.RWMutex
	talkOutputHook talkOutputFn = platformTalkOutput
)

func talkOutputFunc(ctx context.Context, ffmpeg string, o TalkOptions) (talkOutput, error) {
	talkOutputMu.RLock()
	f := talkOutputHook
	talkOutputMu.RUnlock()
	return f(ctx, ffmpeg, o)
}

// setTalkOutput replaces the output finder and returns the previous one.
func setTalkOutput(f talkOutputFn) talkOutputFn {
	talkOutputMu.Lock()
	defer talkOutputMu.Unlock()
	old := talkOutputHook
	talkOutputHook = f
	return old
}

// talkArgs is the ffmpeg command line: an Ogg Opus stream from standard
// input, read with as little buffering as ffmpeg allows, to out.
func talkArgs(out talkOutput) []string {
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error",
		"-fflags", "nobuffer", "-flags", "low_delay", "-probesize", "32", "-analyzeduration", "0",
		"-f", "ogg", "-i", "pipe:0", "-vn"}
	return append(args, out.args...)
}

// talkPlayer is a running player.
type talkPlayer struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	ogg    *oggWriter
	stderr *tailBuffer
	out    talkOutput
	// done is closed when ffmpeg (and the sink) ended.
	done chan struct{}

	mu       sync.Mutex
	err      error
	sinkErr  error
	stopSink context.CancelFunc
	once     sync.Once
}

func startTalkPlayer(ctx context.Context, o TalkOptions) (*talkPlayer, error) {
	ffmpeg, err := ffmpegPath()
	if err != nil {
		return nil, fmt.Errorf("talking to this host needs ffmpeg on it, to play the sound: %w", err)
	}
	out, err := talkOutputFunc(ctx, ffmpeg, o)
	if err != nil {
		return nil, err
	}
	cmd := nowindow.Set(exec.Command(ffmpeg, talkArgs(out)...))
	cmd.Env = out.env
	p := &talkPlayer{cmd: cmd, stderr: &tailBuffer{max: 8 << 10}, out: out, done: make(chan struct{})}
	cmd.Stderr = p.stderr
	if p.stdin, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	var stdout io.ReadCloser
	if out.sink != nil {
		if stdout, err = cmd.StdoutPipe(); err != nil {
			return nil, err
		}
	}
	if err := startGroup(cmd); err != nil {
		return nil, fmt.Errorf("start ffmpeg: %w", err)
	}
	sinkDone := make(chan struct{})
	if out.sink != nil {
		sctx, cancel := context.WithCancel(context.Background())
		p.stopSink = cancel
		go func() {
			defer close(sinkDone)
			err := out.sink(sctx, stdout)
			if err != nil && sctx.Err() == nil {
				p.mu.Lock()
				p.sinkErr = err
				p.mu.Unlock()
				// ffmpeg cannot go on without its reader.
				killGroup(cmd)
			}
		}()
	} else {
		close(sinkDone)
	}
	go func() {
		err := cmd.Wait()
		<-sinkDone
		if p.stopSink != nil {
			p.stopSink()
		}
		p.mu.Lock()
		if msg := p.stderr.errorText(); msg != "" {
			p.err = errors.New(msg)
		} else if err != nil {
			p.err = fmt.Errorf("ffmpeg: %w", err)
		} else {
			p.err = errors.New("ffmpeg ended")
		}
		p.mu.Unlock()
		close(p.done)
	}()
	p.ogg, err = newOggWriter(p.stdin, o.Channels, o.SampleRate, rand.Uint32())
	if err != nil {
		p.stop()
		return nil, fmt.Errorf("cannot start playing on the host: %s", p.failure())
	}
	return p, nil
}

// write hands one Opus packet of samples (at 48 kHz) to ffmpeg.
func (p *talkPlayer) write(pkt []byte, samples int) error {
	return p.ogg.write(pkt, samples)
}

// failure is why the player ended.
func (p *talkPlayer) failure() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sinkErr != nil {
		return p.sinkErr
	}
	if p.err != nil {
		return p.err
	}
	return errors.New("the player ended")
}

// talkDrain bounds how long the player may take to play what it has
// after the viewer stopped.
const talkDrain = 2 * time.Second

// finish ends the input, lets the player play what it has (at most
// talkDrain) and stops it.
func (p *talkPlayer) finish() {
	p.stdin.Close()
	select {
	case <-p.done:
	case <-time.After(talkDrain):
	}
	p.stop()
}

// stop ends the player at once.
func (p *talkPlayer) stop() {
	p.once.Do(func() {
		p.stdin.Close()
		killGroup(p.cmd)
		if p.stopSink != nil {
			p.stopSink()
		}
	})
	<-p.done
}

// Output choices, per platform. They take what was found on the host, so
// that tests on any system can check each platform's choice.

// listsOutputDevice parses `ffmpeg -devices` like listsInputDevice, for a
// device that can be written to (E in the first column).
func listsOutputDevice(out, name string) bool {
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) < 2 || !strings.Contains(f[0], "E") || strings.ContainsAny(f[0], "-:=") {
			continue
		}
		for _, n := range strings.Split(f[1], ",") {
			if n == name {
				return true
			}
		}
	}
	return false
}

func ffmpegHasOutputDevice(ffmpeg, name string) bool {
	return listsOutputDevice(ffmpegOutput(ffmpeg, "-hide_banner", "-devices"), name)
}

// pulseReachable reports whether env points at a sound server that speaks
// the PulseAudio protocol (PulseAudio itself, or PipeWire's pipewire-pulse):
// PULSE_SERVER names one, or $XDG_RUNTIME_DIR/pulse/native exists.
func pulseReachable(env []string) bool {
	get := func(k string) string {
		for i := len(env) - 1; i >= 0; i-- {
			if v, ok := strings.CutPrefix(env[i], k+"="); ok {
				return v
			}
		}
		return ""
	}
	if get("PULSE_SERVER") != "" {
		return true
	}
	if dir := get("XDG_RUNTIME_DIR"); dir != "" {
		if _, err := os.Stat(filepath.Join(dir, "pulse", "native")); err == nil {
			return true
		}
	}
	return false
}

// talkStreamName is what the sound server shows for the stream (pavucontrol,
// GNOME's sound settings).
const talkStreamName = "RemoHop: a viewer talking"

// linuxTalkOutput plays through the sound server where there is one
// (PulseAudio, or PipeWire with pipewire-pulse: its default output, which
// the person at the computer controls as usual), else through ALSA's
// default device.
func linuxTalkOutput(hasPulse, pulseUp, hasALSA bool, env []string) (talkOutput, error) {
	switch {
	case hasPulse && pulseUp:
		return talkOutput{desc: "default PulseAudio/PipeWire output",
			// 100 ms of buffer in the sound server: enough not to break
			// up, little enough to keep the delay short.
			args: []string{"-f", "pulse", "-name", "RemoHop", "-buffer_duration", "100", talkStreamName},
			env:  env}, nil
	case hasALSA:
		return talkOutput{desc: "default ALSA output", args: []string{"-f", "alsa", "default"}, env: env}, nil
	case hasPulse:
		return talkOutput{}, errors.New("no sound server (PulseAudio, or PipeWire with pipewire-pulse) is reachable from the host, and its ffmpeg has no ALSA output. " + talkHelpLinux)
	}
	return talkOutput{}, errors.New("the host's ffmpeg has neither PulseAudio nor ALSA output. " + talkHelpLinux)
}

const talkHelpLinux = "Talking to a Linux host plays through PulseAudio or PipeWire (pipewire-pulse) in the desktop session that remohop runs in " +
	"(PULSE_SERVER or XDG_RUNTIME_DIR must reach it), or through ALSA's default device, with an ffmpeg built with libpulse or ALSA"

// darwinTalkOutput plays on the Mac's default output with ffmpeg's
// AudioToolbox device (ffmpeg 4.3 and later).
func darwinTalkOutput(hasAudioToolbox bool) (talkOutput, error) {
	if !hasAudioToolbox {
		return talkOutput{}, errors.New("the host's ffmpeg has no AudioToolbox output (ffmpeg 4.3 or later from Homebrew has it), which talking to a Mac plays through")
	}
	return talkOutput{desc: "default macOS output (AudioToolbox)", args: []string{"-f", "audiotoolbox", "-"}, env: os.Environ()}, nil
}

// windowsTalkOutput has ffmpeg write 16-bit PCM at 48 kHz, in the
// talk's channels, to its standard output, for sink to play.
func windowsTalkOutput(o TalkOptions, desc string, sink func(context.Context, io.Reader) error) talkOutput {
	return talkOutput{desc: desc,
		args: []string{"-f", "s16le", "-acodec", "pcm_s16le", "-ar", strconv.Itoa(audioSampleRate), "-ac", strconv.Itoa(o.Channels), "pipe:1"},
		env:  os.Environ(), sink: sink}
}
