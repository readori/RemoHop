package desktop

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/peer"
	"github.com/readori/RemoHop/internal/peer/peertest"
)

// opusTone encodes secs of a sine at freq to mono Opus packets of 20 ms,
// as a browser's encoder would send them.
func opusTone(t *testing.T, freq string, secs string) [][]byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	ff, _ := ffmpegPath()
	if !ffmpegHasEncoder(ff, "libopus") {
		t.Skip("ffmpeg has no libopus")
	}
	out, err := exec.Command(ff, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency="+freq+":sample_rate=48000",
		"-t", secs, "-ac", "1", "-c:a", "libopus", "-application", "voip", "-frame_duration", "20", "-b:a", "32000", "-f", "ogg", "-").Output()
	if err != nil {
		t.Fatalf("encode a tone: %v", err)
	}
	or := newOggReader(bytes.NewReader(out))
	var pkts [][]byte
	for {
		p, err := or.next()
		if err != nil {
			break
		}
		if bytes.HasPrefix(p, []byte("OpusHead")) || bytes.HasPrefix(p, []byte("OpusTags")) {
			continue
		}
		pkts = append(pkts, p)
	}
	if len(pkts) == 0 {
		t.Fatal("no Opus packets")
	}
	return pkts
}

// fileTalkOutput makes the host "play" into a file of mono 32-bit float
// samples at 48 kHz instead of a sound device, and returns its path.
func fileTalkOutput(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "played.f32")
	old := setTalkOutput(func(context.Context, string, TalkOptions) (talkOutput, error) {
		return talkOutput{desc: "test file", args: []string{"-ac", "1", "-ar", "48000", "-f", "f32le", "-y", path}, env: os.Environ()}, nil
	})
	t.Cleanup(func() { setTalkOutput(old) })
	return path
}

func readF32(t *testing.T, path string) []float32 {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := make([]float32, len(b)/4)
	for i := range s {
		s[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return s
}

// waitTalkers waits until the host plays no talk any more (serveTalk
// returned).
func waitTalkers(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for talkers.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the host still plays a talk")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// sendPaced sends pkts at their real-time pace, as a microphone does.
func sendPaced(t *testing.T, ts *TalkSession, pkts [][]byte) {
	t.Helper()
	start := time.Now()
	for i, p := range pkts {
		if err := ts.Send(p); err != nil {
			t.Fatalf("send packet %d: %v", i, err)
		}
		time.Sleep(time.Until(start.Add(time.Duration(i+1) * 20 * time.Millisecond)))
	}
}

func TestOpusSamples(t *testing.T) {
	for _, c := range []struct {
		pkt  []byte
		want int
	}{
		{[]byte{11 << 3, 1}, 2880},              // SILK WB 60 ms
		{[]byte{1 << 3, 1}, 960},                // SILK NB 20 ms
		{[]byte{3 << 3, 1}, 2880},               // SILK NB 60 ms
		{[]byte{13 << 3, 1}, 960},               // hybrid 20 ms
		{[]byte{16 << 3, 1}, 120},               // CELT 2.5 ms
		{[]byte{31 << 3, 1}, 960},               // CELT FB 20 ms
		{[]byte{31<<3 | 1, 1, 2}, 1920},         // two frames
		{[]byte{31<<3 | 3, 3, 1}, 2880},         // code 3, three frames
		{[]byte{31<<3 | 3, 7, 1}, 0},            // 140 ms: over 120
		{[]byte{31<<3 | 3}, 0},                  // code 3 without its count
		{[]byte{31<<3 | 3, 0}, 0},               // zero frames
		{nil, 0},                                //
		{[]byte{3<<3 | 3, 2, 0, 0, 0, 0}, 5760}, // 2 x 60 ms = 120 ms
	} {
		if got := opusSamples(c.pkt); got != c.want {
			t.Errorf("opusSamples(% x) = %d, want %d", c.pkt, got, c.want)
		}
	}
}

// The Ogg writer's stream reads back packet for packet, and ffmpeg decodes
// it to the tone that was encoded.
func TestOggWriter(t *testing.T) {
	pkts := opusTone(t, "440", "1")
	var buf bytes.Buffer
	w, err := newOggWriter(&buf, 1, 48000, 7)
	if err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte{0xfc}, 600) // spans three segments
	for _, p := range append(pkts, big) {
		if err := w.write(p, opusSamples(p)); err != nil {
			t.Fatal(err)
		}
	}
	or := newOggReader(bytes.NewReader(buf.Bytes()))
	var got [][]byte
	for {
		p, err := or.next()
		if err != nil {
			break
		}
		got = append(got, p)
	}
	if len(got) != len(pkts)+3 || !bytes.HasPrefix(got[0], []byte("OpusHead")) || !bytes.HasPrefix(got[1], []byte("OpusTags")) {
		t.Fatalf("read back %d packets", len(got))
	}
	if !bytes.Equal(got[len(got)-1], big) || !bytes.Equal(got[2], pkts[0]) {
		t.Fatal("packets changed on the way")
	}
	if err := w.write(make([]byte, 255*255), 960); err == nil {
		t.Fatal("a packet longer than one page was accepted")
	}
	// Checksums: ffmpeg refuses pages whose CRC is wrong.
	pcm := decodePCM(t, buf.Bytes()[:len(buf.Bytes())-(27+3+600)])
	tone, rms := toneLevel(pcm[4800:len(pcm)-4800], 440)
	if tone < 0.1 || tone < 0.9*rms*math.Sqrt2 {
		t.Fatalf("decoded audio is not the tone: %.3f, rms %.3f", tone, rms)
	}
}

func TestTalkOptions(t *testing.T) {
	o := TalkOptions{}
	if err := o.normalize(); err != nil || o.Codec != "opus" || o.SampleRate != 48000 || o.Channels != 1 {
		t.Fatalf("defaults: %+v %v", o, err)
	}
	for _, bad := range []TalkOptions{{Codec: "pcm"}, {SampleRate: 100}, {SampleRate: 400000}, {Channels: 3}, {Channels: -1}} {
		if err := bad.normalize(); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestTalkQueue(t *testing.T) {
	q := newTalkQueue(3)
	for i := range 10 {
		q.push(talkPacket{data: []byte{byte(i)}})
	}
	if n := len(q.ch); n != 3 {
		t.Fatalf("queue holds %d", n)
	}
	if d := q.dropped.Load(); d != 7 {
		t.Fatalf("dropped %d, want 7", d)
	}
	for _, want := range []byte{7, 8, 9} {
		if p := <-q.ch; p.data[0] != want {
			t.Fatalf("got packet %d, want %d (the newest stay)", p.data[0], want)
		}
	}
}

// The pacer keeps the player at most talkMaxLead ahead of real time: a
// burst after a stall is mostly dropped, a steady stream all played, and
// a pause starts a new timeline.
func TestTalkPacer(t *testing.T) {
	p := talkPacer{lead: 200 * time.Millisecond}
	t0 := time.Unix(1000, 0)
	d := 20 * time.Millisecond
	ok := 0
	for range 50 { // 1 s of sound at once
		if p.admit(t0, d) {
			ok++
		}
	}
	if ok != 10 {
		t.Fatalf("a burst of 50 packets: %d admitted, want 10 (200 ms)", ok)
	}
	// Real time catches up: one packet per 20 ms is admitted again.
	now := t0.Add(200 * time.Millisecond)
	for i := range 100 {
		now = now.Add(d)
		if !p.admit(now, d) {
			t.Fatalf("steady packet %d refused", i)
		}
	}
	// After a pause the timeline starts again.
	now = now.Add(5 * time.Second)
	if !p.admit(now, d) || p.start != now {
		t.Fatal("no new timeline after a pause")
	}
}

func TestReadTalkFrame(t *testing.T) {
	var b bytes.Buffer
	msg := make([]byte, 5+6)
	putFrameHead(msg, frameTalk, 6)
	copy(msg[5:], "\x00\x00\x00\x01hi")
	b.Write(msg)
	typ, p, err := readTalkFrame(&b, nil, 100)
	if err != nil || typ != frameTalk || string(p[4:]) != "hi" {
		t.Fatalf("frame %q %q %v", typ, p, err)
	}
	big := make([]byte, 5)
	putFrameHead(big, frameTalk, 1<<20)
	if _, _, err := readTalkFrame(bytes.NewReader(big), nil, 100); err == nil {
		t.Fatal("a frame over the limit was read")
	}
	putFrameHead(msg, frameTalk, 6)
	if _, _, err := readTalkFrame(bytes.NewReader(msg[:8]), nil, 100); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short frame: %v", err)
	}
}

// Each platform's choice of output, checked here whatever this system is.
func TestTalkOutputs(t *testing.T) {
	devices := " D. = Demuxing supported\n .E = Muxing supported\n --\n DE alsa            ALSA audio output\n  E audiotoolbox    AudioToolbox output device\n DE pulse           Pulse audio output\n D  x11grab         X11 screen capture\n"
	if !listsOutputDevice(devices, "pulse") || !listsOutputDevice(devices, "alsa") || !listsOutputDevice(devices, "audiotoolbox") ||
		listsOutputDevice(devices, "x11grab") || listsOutputDevice(devices, "E") {
		t.Fatal("device list parsing")
	}
	env := []string{"A=1"}
	o, err := linuxTalkOutput(true, true, true, env)
	if err != nil || !strings.Contains(strings.Join(o.args, " "), "-f pulse") || !strings.Contains(o.desc, "PulseAudio") {
		t.Fatalf("pulse: %+v %v", o, err)
	}
	o, err = linuxTalkOutput(true, false, true, env)
	if err != nil || strings.Join(o.args, " ") != "-f alsa default" {
		t.Fatalf("no sound server, ALSA: %+v %v", o, err)
	}
	if _, err = linuxTalkOutput(true, false, false, env); err == nil || !strings.Contains(err.Error(), "pipewire-pulse") {
		t.Fatalf("no sound server, no ALSA: %v", err)
	}
	if _, err = linuxTalkOutput(false, false, false, env); err == nil || !strings.Contains(err.Error(), "neither") {
		t.Fatalf("no output devices: %v", err)
	}
	o, err = darwinTalkOutput(true)
	if err != nil || strings.Join(o.args, " ") != "-f audiotoolbox -" {
		t.Fatalf("macOS: %+v %v", o, err)
	}
	if _, err = darwinTalkOutput(false); err == nil || !strings.Contains(err.Error(), "AudioToolbox") {
		t.Fatalf("macOS without AudioToolbox: %v", err)
	}
	o = windowsTalkOutput(TalkOptions{Channels: 2}, "w", func(context.Context, io.Reader) error { return nil })
	if strings.Join(o.args, " ") != "-f s16le -acodec pcm_s16le -ar 48000 -ac 2 pipe:1" || o.sink == nil {
		t.Fatalf("Windows: %+v", o)
	}
	args := talkArgs(talkOutput{args: []string{"OUT"}})
	if strings.Join(args[len(args)-6:], " ") != "-f ogg -i pipe:0 -vn OUT" {
		t.Fatalf("ffmpeg arguments %q", args)
	}

	dir := t.TempDir()
	if pulseReachable([]string{"XDG_RUNTIME_DIR=" + dir}) {
		t.Fatal("a runtime directory without a pulse socket counts as a sound server")
	}
	os.MkdirAll(filepath.Join(dir, "pulse"), 0o700)
	os.WriteFile(filepath.Join(dir, "pulse", "native"), nil, 0o600)
	if !pulseReachable([]string{"XDG_RUNTIME_DIR=" + dir}) || !pulseReachable([]string{"PULSE_SERVER=unix:/x"}) {
		t.Fatal("a pulse socket or PULSE_SERVER is a sound server")
	}
}

// fakeWave is a waveDevice that plays a slot pace after it was
// submitted.
type fakeWave struct {
	mu      sync.Mutex
	pace    time.Duration
	until   []time.Time
	played  bytes.Buffer
	maxBusy int
}

func (f *fakeWave) idle(i int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return time.Now().After(f.until[i])
}

func (f *fakeWave) submit(i int, buf []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	start := time.Now()
	for _, u := range f.until { // play after what is queued
		if u.After(start) {
			start = u
		}
	}
	f.until[i] = start.Add(f.pace)
	busy := 0
	for _, u := range f.until {
		if u.After(time.Now()) {
			busy++
		}
	}
	f.maxBusy = max(f.maxBusy, busy)
	f.played.Write(buf)
	return nil
}

// playPCM plays everything in order, never queues more than its slots
// (the device's pace holds the reader back), keeps whole sample frames,
// waits for the device at the end, and stops when told.
func TestPlayPCM(t *testing.T) {
	const slots, size = 3, 400
	in := make([]byte, 10*size+7) // 7: a partial frame at the end
	for i := range in {
		in[i] = byte(i)
	}
	f := &fakeWave{pace: 10 * time.Millisecond, until: make([]time.Time, slots)}
	start := time.Now()
	if err := playPCM(context.Background(), bytes.NewReader(in), f, slots, size, 4, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	want := in[:len(in)-3] // 10*400+4: the last whole frame
	if !bytes.Equal(f.played.Bytes(), want) {
		t.Fatalf("played %d bytes, want %d in order", f.played.Len(), len(want))
	}
	if f.maxBusy > slots {
		t.Fatalf("%d slots queued at once", f.maxBusy)
	}
	if took < 100*time.Millisecond {
		t.Fatalf("returned after %v, before the device played 11 slots of 10 ms", took)
	}

	ctx, cancel := context.WithCancel(context.Background())
	f = &fakeWave{pace: time.Hour, until: make([]time.Time, slots)}
	errc := make(chan error, 1)
	go func() { errc <- playPCM(ctx, bytes.NewReader(in), f, slots, size, 4, time.Millisecond) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stopped with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("playPCM did not stop")
	}
	if f.played.Len() != slots*size {
		t.Fatalf("a stuck device took %d bytes, want %d", f.played.Len(), slots*size)
	}
}

// A talk from start to end: the host plays what the client sends, which
// decodes to the tone it was, and stops when the client closes.
func TestTalkSession(t *testing.T) {
	pkts := opusTone(t, "500", "2")
	path := fileTalkOutput(t)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ts, err := OpenTalk(ctx, client, TalkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if h := ts.Hello(); h.Output != "test file" {
		t.Fatalf("hello %+v", h)
	}
	sendPaced(t, ts, pkts)
	ts.Close()
	if err := ts.Send(pkts[0]); err == nil {
		t.Fatal("sent after Close")
	}
	waitTalkers(t)
	pcm := readF32(t, path)
	if got, want := len(pcm), len(pkts)*960; got < want*9/10 || got > want*11/10 {
		t.Fatalf("played %d samples, want about %d", got, want)
	}
	tone, rms := toneLevel(pcm[4800:len(pcm)-4800], 500)
	if tone < 0.1 || tone < 0.9*rms*math.Sqrt2 {
		t.Fatalf("played audio is not the 500 Hz tone: tone amplitude %.3f, rms %.3f", tone, rms)
	}
	if d := ts.Dropped(); d != 0 {
		t.Fatalf("%d packets dropped on a fast link", d)
	}
}

// A client that sends a long burst at once (a stalled link catching up)
// does not make the host play late: only about talkMaxLead of it plays.
func TestTalkBurstNotPlayedLate(t *testing.T) {
	pkts := opusTone(t, "500", "3")
	path := fileTalkOutput(t)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ts, err := OpenTalk(ctx, client, TalkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pkts {
		ts.Send(p)
	}
	time.Sleep(500 * time.Millisecond)
	ts.Close()
	waitTalkers(t)
	played := len(readF32(t, path))
	if max := int((talkMaxLead + 500*time.Millisecond).Seconds() * 48000); played > max || played == 0 {
		t.Fatalf("a 3 s burst played %d samples, want some and at most %d", played, max)
	}
}

func TestTalkRefusals(t *testing.T) {
	opusTone(t, "500", "0.1") // skips without ffmpeg
	fileTalkOutput(t)
	client, _ := peertest.Pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	code := func(err error) string {
		if e, ok := errors.AsType[*TalkError](err); ok {
			return e.Code
		}
		return ""
	}

	t.Setenv(hostTalkEnv, "off")
	if _, err := OpenTalk(ctx, client, TalkOptions{}); code(err) != TalkOff || !strings.Contains(err.Error(), hostTalkEnv) {
		t.Fatalf("talk off: %v", err)
	}
	if why := unsupportedControls("")[ControlTalk]; !strings.Contains(why, "switched talking off") {
		t.Fatalf("hello with talk off: %q", why)
	}
	t.Setenv(hostTalkEnv, "")
	if why, ok := unsupportedControls("")[ControlTalk]; ok {
		t.Fatalf("talk unsupported: %q", why)
	}
	if why := unsupportedControls("view only")[ControlTalk]; !strings.Contains(why, "input is off") {
		t.Fatalf("hello without input: %q", why)
	}

	t.Setenv(hostViewOnlyEnv, "1")
	if _, err := OpenTalk(ctx, client, TalkOptions{}); code(err) != TalkNoControl {
		t.Fatalf("host view only: %v", err)
	}
	t.Setenv(hostViewOnlyEnv, "")

	talkers.Add(maxTalkers)
	_, err := OpenTalk(ctx, client, TalkOptions{})
	talkers.Add(-maxTalkers)
	if code(err) != TalkBusy {
		t.Fatalf("too many talks: %v", err)
	}

	setTalkOutput(func(context.Context, string, TalkOptions) (talkOutput, error) {
		return talkOutput{}, errors.New("no speakers here")
	})
	if _, err := OpenTalk(ctx, client, TalkOptions{}); code(err) != TalkFailed || !strings.Contains(err.Error(), "no speakers here") {
		t.Fatalf("no output: %v", err)
	}

	// The player fails once it starts: the talk ends and says why.
	setTalkOutput(func(context.Context, string, TalkOptions) (talkOutput, error) {
		return talkOutput{desc: "broken", args: []string{"-f", "nosuchmuxer", "-"}, env: os.Environ()}, nil
	})
	ts, err := OpenTalk(ctx, client, TalkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pkts := opusTone(t, "500", "1")
	go func() {
		for _, p := range pkts {
			if ts.Send(p) != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	select {
	case <-ts.Done():
		if code(ts.Err()) != TalkFailed || !strings.Contains(ts.Err().Error(), "playing on the host stopped") {
			t.Fatalf("broken player: %v", ts.Err())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the talk went on with a broken player")
	}
	waitTalkers(t)

	if _, err := OpenTalk(ctx, client, TalkOptions{Channels: 5}); err == nil {
		t.Fatal("bad options sent")
	}
	// An older host does not know the service.
	old, _ := peertest.PairWith(t, peer.NewRegistry())
	if _, err := OpenTalk(ctx, old, TalkOptions{}); code(err) != TalkUnsupported {
		t.Fatalf("older host: %v", err)
	}
}
