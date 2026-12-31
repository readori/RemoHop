package desktop

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/nowindow"
)

// A capture hub lets several sessions show one screen where the operating
// system gives the screen to one capture at a time. On macOS a second
// AVFoundation screen capture started while one is running never delivers
// a frame (measured on a hosted Apple Silicon Mac), so two viewers of one
// Mac cannot each run their own capture.
//
// The hub runs the capture once (a hubProducer: today an ffmpeg that
// writes raw NV12 frames of a fixed size) and copies each frame to a pipe
// per session; the session's own ffmpeg reads its pipe as its input and
// scales and encodes as it would from the device. A session that is slow simply misses
// frames: the hub never waits for a reader. The capture runs at the
// highest frame rate a session asked for and sessions that want less get
// every Nth frame. It stops shortly after the last session leaves.
//
// The capture leaves the mouse pointer out while every session draws it
// itself (cursor.go) and draws it in as soon as one session needs it in
// the picture; a session that asked for no pointer then reads a picture
// with one (hubShowsCursor), until the last session that needs it leaves.

const (
	// hubLinger keeps the capture running across an encoder restart.
	hubLinger = 3 * time.Second
	// hubFirstFrame is how long a new capture may take to deliver. On a
	// Mac a new capture delivers within half a second; one that delivers
	// nothing for this long usually will not deliver at all.
	hubFirstFrame = 10 * time.Second
	// hubStuckPart of that wait without a new frame counts as stuck (2 s):
	// the hub then stops the capture and lets the producer's alt take over
	// for the rest of the wait.
	hubStuckPart = 0.2
	// hubAltFor is how long new captures start with alt after it delivered
	// a picture where the producer had not.
	hubAltFor = 10 * time.Minute
	// hubBusyHint names the likely cause when a capture delivers nothing:
	// on a Mac, a second screen capture from another process gets no
	// frames while the first one runs.
	hubBusyHint = "another program capturing the screen at the same time (such as a second RemoHop host) keeps a new capture from delivering"
)

// hubFirstWait is hubFirstFrame; tests shorten it.
var hubFirstWait atomicDuration

func init() { hubFirstWait.set(hubFirstFrame) }

var hubs = struct {
	mu sync.Mutex
	m  map[string]*captureHub
}{m: map[string]*captureHub{}}

// hubAltUntil holds, by hub key, until when captures start with alt.
var hubAltUntil sync.Map // string -> time.Time

type hubFrame struct {
	data []byte
	refs atomic.Int32
	pool *sync.Pool
}

func (f *hubFrame) release() {
	if f.refs.Add(-1) == 0 {
		f.pool.Put(f)
	}
}

// hubItem is a frame handed to a reader: a repeated frame is the same
// data handed again with a later time.
type hubItem struct {
	f *hubFrame
	// at is when the frame was handed over, in Unix milliseconds: when it
	// came from the capture, or when it was repeated.
	at int64
}

// A hubProducer is the hub's capture: something that writes NV12 frames of
// the hub's size at the rate it was started with: ffmpeg with a platform
// input (ffmpegProducer), or a Mutter screen cast on Wayland
// (mutterProducer, docs/design/wayland-host.md). ScreenCaptureKit on macOS
// is planned (docs/design/macos-screencapturekit.md).
type hubProducer struct {
	// name is the capture's name in errors ("ffmpeg").
	name string
	// key tells captures of one screen apart in the hub table.
	key string
	// sparse says the capture delivers a frame only when the screen
	// changed. The hub then hands its readers the last frame again at
	// their rate while it is quiet, as session encoders expect a steady
	// rate, and a reader that joins a quiet capture gets that frame rather
	// than waiting for the screen to change.
	sparse bool
	// start starts capturing at fps frames a second, with the mouse
	// pointer drawn in or not.
	start func(fps int, cursor bool) (hubSource, error)
	// alt, when set, is another way to capture the same picture, for when
	// this one starts but delivers nothing (its own alt is not used).
	alt *hubProducer
}

// hubSource is one running capture: exactly one frame size of bytes per
// frame, read until it ends.
type hubSource interface {
	io.Reader
	// stop ends the capture; Read returns an error soon after. It may be
	// called more than once.
	stop()
	// wait returns once the capture has ended, after Read failed.
	wait()
	// errorText is what the capture said before failing ("" if nothing).
	errorText() string
}

// hubRun is one capture.
type hubRun struct {
	prod   hubProducer
	src    hubSource
	fps    int
	cursor bool // the picture shows the mouse pointer
	frames int  // frames from the capture (not repeats)
	err    error
	ended  bool
	// takeover: this capture replaced one that delivered nothing.
	takeover bool
	// stuck: a reader gave up on this capture, and it was stopped.
	stuck bool
}

type captureHub struct {
	key  string // in hubs.m
	prod hubProducer
	w, h int
	size int // bytes per frame

	mu   sync.Mutex
	subs map[*hubSub]struct{}
	run  *hubRun
	idle *time.Timer
	pool sync.Pool
	// last is the newest frame of a sparse capture (holding a reference),
	// lastCapture when it came from the capture, and lastSent when it was
	// last handed to the readers (from the capture or repeated).
	last        *hubFrame
	lastCapture time.Time
	lastSent    time.Time
}

type hubSub struct {
	hub    *captureHub
	w      *os.File
	latest chan hubItem
	fps    int
	cursor bool      // the reader needs the pointer in the picture
	due    time.Time // when the reader's next frame is due (see take)
	// out is how the reader wants its frames (hubOut); last is the
	// timestamp of the last frame written as Matroska.
	out  hubOut
	last int64
	done chan struct{}
	once sync.Once
}

// hubColor is how the hub converts the screen to NV12; sessions label the
// frames they read with it (hubInput's filter). Limited range: the hub
// converts every frame of a Retina screen at the highest rate any session
// asked for, and full range has no fast path in swscale (see cpuColor).
const hubColor = colorLimited

// hubInput is what a session's ffmpeg is given to read the hub's frames
// (which yuvSource(hubColor) then labels). As raw video, frames are stamped
// with the time ffmpeg reads them, which is within a frame of when they were
// captured. As Matroska (mkv, see mkvpipe.go), the hub stamps them with the
// time they came from the capture, and the stream describes itself.
func hubInput(w, h, fps int, mkv bool) []string {
	if mkv {
		return []string{"-f", "matroska", "-i", "pipe:0"}
	}
	return []string{"-f", "rawvideo", "-pixel_format", "nv12", "-video_size", fmt.Sprintf("%dx%d", w, h),
		"-framerate", strconv.Itoa(fps), "-use_wallclock_as_timestamps", "1", "-i", "pipe:0"}
}

// hubOut is how a reader takes the hub's frames: as raw video, or as
// Matroska (mkv), with key frames on demand through the timestamps when kf
// is an in-band forcer.
type hubOut struct {
	mkv bool
	kf  *keyForcer
	// inproc: the reader is in this process (the VideoToolbox encoder,
	// vt_session_darwin.go): there is no pipe, and it takes its frames
	// from the subscription's latest itself, releasing each.
	inproc bool
}

// attachCapture subscribes a session to the hub for key, starting the
// capture if needed. It returns the pipe the session's ffmpeg reads (the
// caller closes its copy once that process has it) and a function that
// ends the subscription. w and h must be the capture's size in pixels;
// odd sizes lose their last row or column. cursor says the session needs
// the mouse pointer in the picture; one that does not may still get it
// (see hubShowsCursor).
func attachCapture(key, ffmpeg string, input func(fps int, cursor bool) []string, env []string, w, h, fps int, cursor bool) (*os.File, func(), error) {
	return attachCaptureAs(key, ffmpeg, input, env, w, h, fps, cursor, hubOut{})
}

// attachCaptureAs is attachCapture with the frames written as out says.
func attachCaptureAs(key, ffmpeg string, input func(fps int, cursor bool) []string, env []string, w, h, fps int, cursor bool, out hubOut) (*os.File, func(), error) {
	return attachProducer(key, ffmpegProducer(ffmpeg, input, env, w&^1, h&^1), w, h, fps, cursor, out)
}

// attachProducer is attachCaptureAs for any producer.
func attachProducer(key string, prod hubProducer, w, h, fps int, cursor bool, out hubOut) (*os.File, func(), error) {
	hub, err := hubFor(key, prod, w, h)
	if err != nil {
		return nil, nil, err
	}
	pr, _, release, err := hub.joinTwice(fps, cursor, out)
	return pr, release, err
}

// attachFrames subscribes an in-process reader to the hub for key and
// prod: it takes frames from the subscription's latest (each with its own
// reference, which it releases) until it calls release.
func attachFrames(key string, prod hubProducer, w, h, fps int, cursor bool) (*hubSub, func(), error) {
	hub, err := hubFor(key, prod, w, h)
	if err != nil {
		return nil, nil, err
	}
	_, sub, release, err := hub.joinTwice(fps, cursor, hubOut{inproc: true})
	return sub, release, err
}

// hubFor finds or makes the hub for key and prod at w×h.
func hubFor(key string, prod hubProducer, w, h int) (*captureHub, error) {
	w, h = w&^1, h&^1
	if w <= 0 || h <= 0 {
		return nil, errors.New("the size of the screen is unknown")
	}
	key = fmt.Sprintf("%s|%s|%dx%d", key, prod.key, w, h)
	hubs.mu.Lock()
	defer hubs.mu.Unlock()
	hub := hubs.m[key]
	if hub == nil {
		hub = &captureHub{key: key, prod: prod, w: w, h: h, size: w * h * 3 / 2, subs: map[*hubSub]struct{}{}}
		hub.pool.New = func() any { return &hubFrame{data: make([]byte, hub.size), pool: &hub.pool} }
		hubs.m[key] = hub
	}
	return hub, nil
}

// joinTwice is join, again once if the capture had just ended: one that
// was already on its way out when this session joined (its display went
// away, say) is started afresh.
func (hub *captureHub) joinTwice(fps int, cursor bool, out hubOut) (*os.File, *hubSub, func(), error) {
	for attempt := 1; ; attempt++ {
		pr, sub, release, retry, err := hub.join(fps, cursor, out)
		if err == nil {
			return pr, sub, release, nil
		}
		if !retry || attempt == 2 {
			return nil, nil, nil, err
		}
	}
}

// join subscribes to the capture, starting it if needed, and waits for a
// frame captured after joining. retry reports that the capture had been
// delivering and ended just now.
func (hub *captureHub) join(fps int, cursor bool, out hubOut) (pr *os.File, sub *hubSub, release func(), retry bool, err error) {
	var pw *os.File
	if !out.inproc {
		if pr, pw, err = os.Pipe(); err != nil {
			return nil, nil, nil, false, err
		}
	}
	sub = &hubSub{hub: hub, w: pw, fps: fps, cursor: cursor, out: out, latest: make(chan hubItem, 1), done: make(chan struct{})}
	deadline := time.Now().Add(hubFirstWait.get())
	hub.mu.Lock()
	if hub.idle != nil {
		hub.idle.Stop()
		hub.idle = nil
	}
	want, rate := cursor || hub.cursorWanted(), fps
	if hub.run != nil {
		rate = max(rate, hub.run.fps)
		if hub.run.fps < fps || hub.run.cursor != want {
			// A faster viewer joined, or the pointer goes into the
			// picture or out of it: capture again. The others keep their
			// pipes and see a short pause.
			hub.run.src.stop()
			hub.run = nil
			// The new capture must not repeat the old one's picture.
			hub.setLastLocked(nil)
		}
	}
	if hub.run == nil {
		if err := hub.start(rate, want); err != nil {
			hub.mu.Unlock()
			if pr != nil {
				pr.Close()
				pw.Close()
			}
			return nil, nil, nil, false, err
		}
	}
	run := hub.run
	before, since := run.frames, time.Now()
	// A sparse capture that already has a picture hands it to the new
	// reader at the next repeat: the screen need not change first.
	hasPicture := run.prod.sparse && hub.last != nil && run.frames > 0
	hub.subs[sub] = struct{}{}
	hub.mu.Unlock()
	if !out.inproc {
		go sub.write()
	}

	wait := hubFirstWait.get()
	stuckAfter := time.Duration(float64(wait) * hubStuckPart)
	for {
		hub.mu.Lock()
		if hub.run != nil && hub.run != run {
			// The capture was replaced while this reader waited (another
			// one needs the pointer or a higher rate, or found it stuck):
			// wait for the new one.
			run, before, since, hasPicture = hub.run, 0, time.Now(), false
		}
		if hub.run == run && run.frames == before && !hasPicture && !run.takeover && time.Since(since) > stuckAfter {
			if hub.takeOverLocked(run) {
				run, before, since = hub.run, 0, time.Now()
			}
		}
		frames, ended, stuck, rerr, tail := run.frames, run.ended, run.stuck, run.err, run.src.errorText()
		if (frames > before || hasPicture) && !ended && !stuck {
			hub.mu.Unlock()
			return pr, sub, sub.close, false, nil
		}
		late := time.Now().After(deadline)
		if !ended && !stuck && !late {
			hub.mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			continue
		}
		var drop []*hubSub
		if !ended && !stuck && hub.run == run {
			// Stop it now: left running until hubLinger is over, it would
			// be handed to the session's next try, which then waits for
			// the same capture in vain.
			run.stuck = true
			run.src.stop()
			hub.run = nil
			hub.setLastLocked(nil)
			for s := range hub.subs {
				if s != sub {
					drop = append(drop, s)
				}
			}
		}
		hub.mu.Unlock()
		for _, s := range drop {
			s.close() // their sessions notice and start again
		}
		sub.close()
		if pr != nil {
			pr.Close()
		}
		switch {
		case !late && stuck:
			return nil, nil, nil, true, errors.New("screen capture was stopped: it delivered no picture")
		case rerr != nil:
			return nil, nil, nil, false, fmt.Errorf("screen capture failed: %w", rerr)
		case ended:
			return nil, nil, nil, true, errors.New("screen capture ended")
		}
		slog.Warn("desktop: shared capture delivered no picture; stopped it", "capture", run.prod.name, "takeover", run.takeover, "after", wait)
		if tail != "" {
			return nil, nil, nil, false, fmt.Errorf("screen capture delivered no picture within %v (%s): %s", wait, hubBusyHint, tail)
		}
		return nil, nil, nil, false, fmt.Errorf("screen capture delivered no picture within %v (%s)", wait, hubBusyHint)
	}
}

// takeOverLocked replaces run, which delivers nothing, by a capture with the
// producer's other way to take the picture, and reports whether it did;
// the readers keep their pipes. h.mu is held.
func (h *captureHub) takeOverLocked(run *hubRun) bool {
	if h.prod.alt == nil {
		return false
	}
	next, back := *h.prod.alt, h.prod
	if run.prod.key == next.key {
		next, back = back, next
		hubAltUntil.Delete(h.key)
	}
	slog.Warn("desktop: shared capture delivers no picture; trying another way", "capture", run.prod.name, "next", next.name)
	run.src.stop()
	h.run = nil
	h.setLastLocked(nil)
	err := h.startWith(next, run.fps, run.cursor)
	if err != nil {
		slog.Warn("desktop: the other capture did not start", "capture", next.name, "err", err)
		// A fresh start of the first one often delivers, too.
		if err = h.startWith(back, run.fps, run.cursor); err != nil {
			slog.Warn("desktop: shared capture failed to start again", "capture", back.name, "err", err)
			// run ends by itself now, and its readers with it.
			h.run = run
			return false
		}
	}
	h.run.takeover = true
	return true
}

// cursorWanted reports whether a reader needs the pointer in the picture;
// h.mu is held.
func (h *captureHub) cursorWanted() bool {
	for s := range h.subs {
		if s.cursor {
			return true
		}
	}
	return false
}

// hubShowsCursor reports whether a shared capture for key (as given to
// attachCapture) that has readers draws the mouse pointer into its
// picture: a session reading it without the pointer then has one in its
// picture anyway.
func hubShowsCursor(key string) bool {
	hubs.mu.Lock()
	defer hubs.mu.Unlock()
	for k, h := range hubs.m {
		if !strings.HasPrefix(k, key+"|") {
			continue
		}
		h.mu.Lock()
		shown := len(h.subs) > 0 && h.run != nil && h.run.cursor
		h.mu.Unlock()
		if shown {
			return true
		}
	}
	return false
}

// start launches the capture, with the producer's alt while that is the one
// known to deliver; h.mu is held.
func (h *captureHub) start(fps int, cursor bool) error {
	if h.prod.alt != nil {
		if until, ok := hubAltUntil.Load(h.key); ok {
			if time.Now().Before(until.(time.Time)) {
				if err := h.startWith(*h.prod.alt, fps, cursor); err == nil {
					return nil
				}
			}
			hubAltUntil.Delete(h.key)
		}
	}
	return h.startWith(h.prod, fps, cursor)
}

// startWith launches the capture with prod; h.mu is held.
func (h *captureHub) startWith(prod hubProducer, fps int, cursor bool) error {
	src, err := prod.start(fps, cursor)
	if err != nil {
		return err
	}
	run := &hubRun{prod: prod, src: src, fps: fps, cursor: cursor}
	h.run = run
	slog.Debug("desktop: shared capture started", "capture", prod.name, "size", fmt.Sprintf("%dx%d", h.w, h.h), "fps", fps, "cursor", cursor)
	go h.read(run)
	if prod.sparse {
		go h.repeat(run)
	}
	return nil
}

// ffmpegProducer captures with ffmpeg: input builds the capture arguments
// (ending with -i) for a rate, with or without the mouse pointer, and the
// picture is scaled to w×h NV12.
func ffmpegProducer(ffmpeg string, input func(fps int, cursor bool) []string, env []string, w, h int) hubProducer {
	return hubProducer{name: "ffmpeg", key: ffmpeg, start: func(fps int, cursor bool) (hubSource, error) {
		args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-fflags", "nobuffer", "-probesize", "32", "-analyzeduration", "0"}
		args = append(args, input(fps, cursor)...)
		// The size is forced so that the stream is exactly the frames readers
		// expect, whatever the device delivers.
		args = append(args, "-an", "-vf", fmt.Sprintf("scale=%d:%d:flags=fast_bilinear%s,format=nv12", w, h, hubColor.scaleOpts()),
			"-fps_mode", "passthrough", "-metadata", hubMarker, "-f", "rawvideo", "pipe:1")
		hubReapOnce.Do(reapHubOrphans)
		cmd := nowindow.Set(exec.Command(ffmpeg, args...))
		cmd.Env = env
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		src := &ffmpegSource{cmd: cmd, stdout: stdout, stderr: &tailBuffer{max: 8 << 10}}
		cmd.Stderr = src.stderr
		if err := startGroup(cmd); err != nil {
			return nil, fmt.Errorf("start ffmpeg: %w", err)
		}
		return src, nil
	}}
}

// ffmpegSource is a running capture ffmpeg.
type ffmpegSource struct {
	cmd    *exec.Cmd
	stdout io.Reader
	stderr *tailBuffer
}

func (s *ffmpegSource) Read(p []byte) (int, error) { return s.stdout.Read(p) }
func (s *ffmpegSource) stop()                      { killGroup(s.cmd) }
func (s *ffmpegSource) wait()                      { s.cmd.Wait() }
func (s *ffmpegSource) errorText() string          { return s.stderr.errorText() }

// hubMarker is in the arguments of every shared capture's ffmpeg, so that
// one left behind by a host that died can be found (reapHubOrphans).
const hubMarker = "comment=remohop-capture-hub"

var hubReapOnce sync.Once

// hubOrphans lists the processes in ps (lines of "pid ppid command") that
// are shared captures left behind: ffmpeg with hubMarker whose parent is
// gone (adopted by launchd or init, pid 1). A capture that delivers nothing
// never writes to its pipe, so it does not notice that its host died, and
// on a Mac it keeps the screen from every later capture.
func hubOrphans(ps string) []int {
	var out []int
	for _, line := range strings.Split(ps, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[1] != "1" || !strings.Contains(line, hubMarker) {
			continue
		}
		if pid, err := strconv.Atoi(f[0]); err == nil && pid > 1 {
			out = append(out, pid)
		}
	}
	return out
}

// read distributes the capture's frames until it ends.
func (h *captureHub) read(run *hubRun) {
	var err error
	for {
		f := h.pool.Get().(*hubFrame)
		f.refs.Store(1)
		if _, err = io.ReadFull(run.src, f.data); err != nil {
			f.release()
			break
		}
		now := time.Now()
		h.mu.Lock()
		if h.run != run {
			// A frame left in the pipe of a capture that was replaced
			// (pointer on or off, a faster reader): it is not the
			// picture the readers asked for, and a sparse capture would
			// repeat it. Drop it; Read fails soon.
			h.mu.Unlock()
			f.release()
			continue
		}
		run.frames++
		if run.frames == 1 && run.takeover {
			slog.Info("desktop: the other capture delivers", "capture", run.prod.name)
			if run.prod.key != h.prod.key {
				hubAltUntil.Store(h.key, now.Add(hubAltFor))
			}
		}
		h.deliverLocked(run, f, now)
		if run.prod.sparse {
			// Keep it for repeats (repeat).
			f.refs.Add(1)
			h.setLastLocked(f)
			h.lastCapture, h.lastSent = now, now
		}
		h.mu.Unlock()
		f.release()
	}
	run.src.stop()
	run.src.wait()
	h.mu.Lock()
	run.ended = true
	if run.frames == 0 {
		if msg := run.src.errorText(); msg != "" {
			run.err = errors.New(run.prod.name + ": " + msg)
		} else {
			run.err = errors.New(run.prod.name + " exited without a picture")
		}
	}
	var drop []*hubSub
	if h.run == run {
		// The capture ended on its own: end the readers' streams, so
		// that each session notices and starts again.
		h.run = nil
		h.setLastLocked(nil)
		for s := range h.subs {
			drop = append(drop, s)
		}
	}
	h.mu.Unlock()
	for _, s := range drop {
		s.close()
	}
}

// deliverLocked hands f to every reader it is due for at now, each with a
// reference of its own; h.mu is held.
func (h *captureHub) deliverLocked(run *hubRun, f *hubFrame, now time.Time) {
	at := now.UnixMilli()
	for s := range h.subs {
		// A reader that asked for less than the capture's rate gets
		// the frames that are due at its own.
		if s.fps < run.fps && !s.take(now, time.Second/time.Duration(run.fps)) {
			continue
		}
		f.refs.Add(1)
		// Newest frame wins: replace one the reader has not taken.
		select {
		case old := <-s.latest:
			old.f.release()
		default:
		}
		s.latest <- hubItem{f: f, at: at}
	}
}

// setLastLocked replaces the kept frame of a sparse capture (whose
// reference the caller hands over; nil lets it go); h.mu is held.
func (h *captureHub) setLastLocked(f *hubFrame) {
	if h.last != nil {
		h.last.release()
	}
	h.last = f
}

// repeat hands the readers of a sparse capture its last frame again
// while it delivers nothing, at the capture's rate, until the run ends. A
// frame from the capture resets the clock, so a screen that changes is
// never repeated in between.
func (h *captureHub) repeat(run *hubRun) {
	period := time.Second / time.Duration(max(run.fps, 1))
	t := time.NewTicker(period)
	defer t.Stop()
	for range t.C {
		h.mu.Lock()
		if run.ended || h.run != run {
			h.mu.Unlock()
			return
		}
		// Repeat once the capture has been quiet for a period and a half (a
		// frame that is merely late is not doubled), then at the capture's
		// rate, with a quarter period of slack for the ticker's jitter.
		if now := time.Now(); h.last != nil && now.Sub(h.lastCapture) >= period+period/2 && now.Sub(h.lastSent) >= period*3/4 {
			h.lastSent = now
			h.deliverLocked(run, h.last, now)
		}
		h.mu.Unlock()
	}
}

// take reports whether a reader slower than the capture gets the frame
// that arrived at now, the capture delivering one every capPeriod. Each
// frame given moves the next one due a period of the reader's rate later,
// and a frame up to a quarter of a capture period early counts as on time,
// so the reader gets its own rate on average whatever the capture's. It
// used to get a frame when 85% of its period had passed since the last
// one, which with the capture at 60 fps gave every reader asking for 26
// to 50 fps 30 (every second frame), and 17 to 25 fps 20.
func (s *hubSub) take(now time.Time, capPeriod time.Duration) bool {
	period := time.Second / time.Duration(max(s.fps, 1))
	if s.due.IsZero() || now.Sub(s.due) > period {
		s.due = now // first frame, or after a pause: no catching up
	}
	if now.Before(s.due.Add(-capPeriod / 4)) {
		return false
	}
	s.due = s.due.Add(period)
	return true
}

// write copies frames into the session's pipe.
func (s *hubSub) write() {
	if s.out.mkv {
		if _, err := s.w.Write(mkvHeader(s.hub.w, s.hub.h, s.fps)); err != nil {
			s.close()
			return
		}
	}
	for {
		select {
		case <-s.done:
			return
		case it := <-s.latest:
			f := it.f
			var err error
			if s.out.mkv {
				odd := false
				if s.out.kf != nil {
					odd = s.out.kf.frameParity(time.Now())
				}
				s.last = mkvStamp(it.at, s.last, odd)
				_, err = s.w.Write(mkvFrameHead(s.last, len(f.data)))
			}
			if err == nil {
				_, err = s.w.Write(f.data)
			}
			f.release()
			if err != nil {
				s.close()
				return
			}
		}
	}
}

// close ends the subscription; the capture stops if it was the last.
func (s *hubSub) close() {
	s.once.Do(func() {
		h := s.hub
		h.mu.Lock()
		delete(h.subs, s)
		var drop []*hubSub
		if s.cursor && len(h.subs) > 0 && h.run != nil && h.run.cursor && !h.cursorWanted() {
			// The last reader that needed the pointer in the picture
			// left; the others draw it themselves.
			h.run.src.stop()
			fps := h.run.fps
			h.run = nil
			h.setLastLocked(nil)
			if err := h.start(fps, false); err != nil {
				slog.Debug("desktop: shared capture failed to start again", "err", err)
				for o := range h.subs {
					drop = append(drop, o)
				}
			}
		}
		if len(h.subs) == 0 && h.run != nil && h.idle == nil {
			h.idle = time.AfterFunc(hubLinger, func() {
				h.mu.Lock()
				unused := len(h.subs) == 0
				if unused && h.run != nil {
					h.run.src.stop()
					h.run = nil
					h.setLastLocked(nil)
				}
				h.idle = nil
				h.mu.Unlock()
				if unused {
					// One hub per size ever seen would otherwise pile
					// up (every resolution change makes a new one).
					hubs.mu.Lock()
					h.mu.Lock()
					if hubs.m[h.key] == h && len(h.subs) == 0 && h.run == nil {
						delete(hubs.m, h.key)
					}
					h.mu.Unlock()
					hubs.mu.Unlock()
				}
			})
		}
		h.mu.Unlock()
		for _, o := range drop {
			o.close() // their sessions notice and start again
		}
		close(s.done)
		if s.w != nil {
			s.w.Close()
		}
		select {
		case it := <-s.latest:
			it.f.release()
		default:
		}
	})
}
