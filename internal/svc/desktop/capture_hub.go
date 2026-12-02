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
// The hub runs the capture once, as an ffmpeg that writes raw NV12 frames
// of a fixed size, and copies each frame to a pipe per session; the
// session's own ffmpeg reads its pipe as its input and scales and encodes
// as it would from the device. A session that is slow simply misses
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

type hubFrame struct {
	data []byte
	// at is when the frame came from the capture, in Unix milliseconds.
	at   int64
	refs atomic.Int32
	pool *sync.Pool
}

func (f *hubFrame) release() {
	if f.refs.Add(-1) == 0 {
		f.pool.Put(f)
	}
}

// hubRun is one capture process.
type hubRun struct {
	cmd    *exec.Cmd
	stderr *tailBuffer
	fps    int
	cursor bool // the picture shows the mouse pointer
	frames int
	err    error
	ended  bool
}

type captureHub struct {
	key    string // in hubs.m
	ffmpeg string
	// input builds the capture arguments (ending with -i) for a rate,
	// with or without the mouse pointer.
	input func(fps int, cursor bool) []string
	env   []string
	w, h  int
	size  int // bytes per frame

	mu   sync.Mutex
	subs map[*hubSub]struct{}
	run  *hubRun
	idle *time.Timer
	pool sync.Pool
}

type hubSub struct {
	hub    *captureHub
	w      *os.File
	latest chan *hubFrame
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
	w, h = w&^1, h&^1
	if w <= 0 || h <= 0 {
		return nil, nil, errors.New("the size of the screen is unknown")
	}
	key = fmt.Sprintf("%s|%s|%dx%d", key, ffmpeg, w, h)
	hubs.mu.Lock()
	hub := hubs.m[key]
	if hub == nil {
		hub = &captureHub{key: key, ffmpeg: ffmpeg, input: input, env: env, w: w, h: h, size: w * h * 3 / 2, subs: map[*hubSub]struct{}{}}
		hub.pool.New = func() any { return &hubFrame{data: make([]byte, hub.size), pool: &hub.pool} }
		hubs.m[key] = hub
	}
	hubs.mu.Unlock()

	// Twice: a capture that was already on its way out when this session
	// joined (its display went away, say) is started afresh once.
	for attempt := 1; ; attempt++ {
		pr, release, retry, err := hub.join(fps, cursor, out)
		if err == nil {
			return pr, release, nil
		}
		if !retry || attempt == 2 {
			return nil, nil, err
		}
	}
}

// join subscribes to the capture, starting it if needed, and waits for a
// frame captured after joining. retry reports that the capture had been
// delivering and ended just now.
func (hub *captureHub) join(fps int, cursor bool, out hubOut) (pr *os.File, release func(), retry bool, err error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, nil, false, err
	}
	sub := &hubSub{hub: hub, w: pw, fps: fps, cursor: cursor, out: out, latest: make(chan *hubFrame, 1), done: make(chan struct{})}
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
			killGroup(hub.run.cmd)
			hub.run = nil
		}
	}
	if hub.run == nil {
		if err := hub.start(rate, want); err != nil {
			hub.mu.Unlock()
			pr.Close()
			pw.Close()
			return nil, nil, false, err
		}
	}
	run := hub.run
	before := run.frames
	hub.subs[sub] = struct{}{}
	hub.mu.Unlock()
	go sub.write()

	wait := hubFirstWait.get()
	deadline := time.Now().Add(wait)
	for {
		hub.mu.Lock()
		frames, ended, rerr, tail := run.frames, run.ended, run.err, run.stderr.errorText()
		hub.mu.Unlock()
		if frames > before && !ended {
			return pr, sub.close, false, nil
		}
		if ended || time.Now().After(deadline) {
			sub.close()
			pr.Close()
			switch {
			case rerr != nil:
				return nil, nil, false, fmt.Errorf("screen capture failed: %w", rerr)
			case ended:
				return nil, nil, true, errors.New("screen capture ended")
			case tail != "":
				return nil, nil, false, fmt.Errorf("screen capture delivered no picture within %v (%s): %s", wait, hubBusyHint, tail)
			}
			return nil, nil, false, fmt.Errorf("screen capture delivered no picture within %v (%s)", wait, hubBusyHint)
		}
		time.Sleep(5 * time.Millisecond)
	}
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

// start launches the capture; h.mu is held.
func (h *captureHub) start(fps int, cursor bool) error {
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-fflags", "nobuffer", "-probesize", "32", "-analyzeduration", "0"}
	args = append(args, h.input(fps, cursor)...)
	// The size is forced so that the stream is exactly the frames readers
	// expect, whatever the device delivers.
	args = append(args, "-an", "-vf", fmt.Sprintf("scale=%d:%d:flags=fast_bilinear%s,format=nv12", h.w, h.h, hubColor.scaleOpts()),
		"-fps_mode", "passthrough", "-metadata", hubMarker, "-f", "rawvideo", "pipe:1")
	hubReapOnce.Do(reapHubOrphans)
	cmd := nowindow.Set(exec.Command(h.ffmpeg, args...))
	cmd.Env = h.env
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	run := &hubRun{cmd: cmd, stderr: &tailBuffer{max: 8 << 10}, fps: fps, cursor: cursor}
	cmd.Stderr = run.stderr
	if err := startGroup(cmd); err != nil {
		return fmt.Errorf("start ffmpeg: %w", err)
	}
	h.run = run
	slog.Debug("desktop: shared capture started", "size", fmt.Sprintf("%dx%d", h.w, h.h), "fps", fps, "cursor", cursor)
	go h.read(run, stdout)
	return nil
}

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
func (h *captureHub) read(run *hubRun, stdout io.Reader) {
	var err error
	for {
		f := h.pool.Get().(*hubFrame)
		f.refs.Store(1)
		if _, err = io.ReadFull(stdout, f.data); err != nil {
			f.release()
			break
		}
		now := time.Now()
		f.at = now.UnixMilli()
		h.mu.Lock()
		run.frames++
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
				old.release()
			default:
			}
			s.latest <- f
		}
		h.mu.Unlock()
		f.release()
	}
	killGroup(run.cmd)
	run.cmd.Wait()
	h.mu.Lock()
	run.ended = true
	if run.frames == 0 {
		if msg := run.stderr.errorText(); msg != "" {
			run.err = errors.New("ffmpeg: " + msg)
		} else {
			run.err = errors.New("ffmpeg exited without a picture")
		}
	}
	var drop []*hubSub
	if h.run == run {
		// The capture ended on its own: end the readers' streams, so
		// that each session notices and starts again.
		h.run = nil
		for s := range h.subs {
			drop = append(drop, s)
		}
	}
	h.mu.Unlock()
	for _, s := range drop {
		s.close()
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
		case f := <-s.latest:
			var err error
			if s.out.mkv {
				odd := false
				if s.out.kf != nil {
					odd = s.out.kf.frameParity(time.Now())
				}
				s.last = mkvStamp(f.at, s.last, odd)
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
			killGroup(h.run.cmd)
			fps := h.run.fps
			h.run = nil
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
					killGroup(h.run.cmd)
					h.run = nil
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
		s.w.Close()
		select {
		case f := <-s.latest:
			f.release()
		default:
		}
	})
}
