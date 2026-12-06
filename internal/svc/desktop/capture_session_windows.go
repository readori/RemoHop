package desktop

import (
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/ffmpeg"
	"github.com/readori/RemoHop/internal/unattended"
)

// unattendedCapture is the capture of the Windows service with unattended
// access (remohop service install --unattended). The service runs in session 0,
// where ffmpeg's grabbers see nothing; a helper in the console session
// captures with GDI on whatever desktop has the input (the user's desktop,
// the sign-in and lock screens, UAC prompts) and sends raw frames, which the
// session's ffmpeg reads from a pipe and encodes. ok is false when the
// process is not such a service, and the normal capture applies.
// logCaptureStats logs the helper's capture timings for a stream until done.
func logCaptureStats(st *unattended.Stream, done <-chan struct{}) {
	first := time.NewTimer(5 * time.Second)
	defer first.Stop()
	every := time.NewTicker(30 * time.Second)
	defer every.Stop()
	for {
		select {
		case <-done:
			return
		case <-first.C:
		case <-every.C:
		}
		if c, ok := st.Stats(); ok {
			slog.Info("desktop: console session capture", "fps", fmt.Sprintf("%.1f", c.FPS()),
				"grab_ms", fmt.Sprintf("%.1f", c.GrabMS), "grab_max_ms", fmt.Sprintf("%.1f", c.GrabMaxMS),
				"compare_ms", fmt.Sprintf("%.1f", c.CmpMS), "write_ms", fmt.Sprintf("%.1f", c.WriteMS),
				"ipc_ms", fmt.Sprintf("%.1f", c.IPCMS), "feed_ms", fmt.Sprintf("%.1f", c.FeedMS),
				"changed", c.Frames, "same", c.Same, "failed", c.Fails, "dropped", c.Dropped)
		}
	}
}

// captureChoice says the client may choose the capture (Hello.CaptureMode):
// the unattended service set to capture with Desktop Duplication where it
// can ("auto"), whose helper's capture (GDI) is the compatible one.
func captureChoice() bool {
	return unattended.Active() && unattendedCaptureMode() == "auto"
}

// unattendedCapture is the unattended service's capture; ok false outside
// the service. compat (Options.Capture CaptureCompatible) keeps to the
// helper's capture.
func unattendedCapture(display, fps int, compat bool) (spec captureSpec, ok bool, err error) {
	if !unattended.Active() {
		return captureSpec{}, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ds, err := unattended.Displays(ctx)
	if err != nil {
		return captureSpec{}, true, err
	}
	infos := make([]DisplayInfo, 0, len(ds))
	for _, d := range ds {
		infos = append(infos, DisplayInfo{X: d.X, Y: d.Y, Width: d.Width, Height: d.Height})
	}
	var r image.Rectangle
	if display == DisplayAll {
		for i, d := range ds {
			dr := image.Rect(d.X, d.Y, d.X+d.Width, d.Y+d.Height)
			if i == 0 {
				r = dr
			} else {
				r = r.Union(dr)
			}
		}
	} else {
		idx := max(display-1, 0)
		if idx >= len(ds) {
			return captureSpec{}, true, fmt.Errorf("display %d does not exist (the console session has %d)", display, len(ds))
		}
		d := ds[idx]
		r = image.Rect(d.X, d.Y, d.X+d.Width, d.Y+d.Height)
	}
	if r.Empty() {
		return captureSpec{}, true, fmt.Errorf("no display available in the console session")
	}
	// The newest stream, whose timings the session reports.
	var cur atomic.Pointer[unattended.Stream]
	input := []string{"-f", "rawvideo", "-pixel_format", "bgr0", "-video_size", fmt.Sprintf("%dx%d", r.Dx(), r.Dy()),
		"-framerate", strconv.Itoa(fps), "-use_wallclock_as_timestamps", "1", "-i", "pipe:0"}
	spec = captureSpec{
		input: input,
		// The same stream, with the pointer left out by the helper
		// (attach's cursor): the session reads it through the helper
		// (winCursor), and the viewer draws it, without waiting for the
		// video and without a whole frame per pointer move.
		noCursor: input,
		x:        r.Min.X, y: r.Min.Y, width: r.Dx(), height: r.Dy(),
		displays: infos,
		all:      display == DisplayAll,
		backend:  "console-session helper (GDI)",
		stats: func() (captureStats, bool) {
			st := cur.Load()
			if st == nil {
				return captureStats{}, false
			}
			c, ok := st.Stats()
			if !ok || c.Window <= 0 {
				return captureStats{}, false
			}
			return captureStats{fps: c.FPS(), changedFPS: float64(c.Frames) / c.Window, grabMS: c.GrabMS,
				pipeMS: c.IPCMS + c.FeedMS, dropped: c.Dropped}, true
		},
		attach: func(fps int, cursor bool, _ *keyForcer) (*os.File, func(), func() (int64, error), error) {
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			st, err := unattended.OpenStream(ctx, r, fps, cursor)
			if err != nil {
				return nil, nil, nil, err
			}
			cur.Store(st)
			pr, pw, err := os.Pipe()
			if err != nil {
				st.Close()
				return nil, nil, nil, err
			}
			var mu sync.Mutex
			var capErr error
			started := time.Now()
			done := make(chan struct{})
			// Where a frame's time goes before ffmpeg has it, in the
			// service log: soon after the start, then every half minute
			// (the console-session capture is the usual bottleneck).
			go logCaptureStats(st, done)
			go func() {
				defer close(done)
				// Ends when the helper ends the stream (another session
				// took the console, the layout changed, the capture
				// failed), on release, or when ffmpeg stops reading.
				// The service log shows why, and how many frames went
				// into ffmpeg (none: the capture, not the encoder),
				// since the helper's own messages do not say which
				// stream ended.
				err := st.Copy(pw)
				if err != nil && !errors.Is(err, unattended.ErrStreamClosed) {
					mu.Lock()
					capErr = err
					mu.Unlock()
				}
				slog.Info("desktop: console session capture ended", "frames", st.Frames(),
					"after", time.Since(started).Round(time.Millisecond), "err", err)
				pw.Close()
				st.Close()
			}()
			fed := func() (int64, error) {
				mu.Lock()
				defer mu.Unlock()
				return st.Frames(), capErr
			}
			return pr, st.Close, fed, nil
		},
	}
	if display != DisplayAll && !compat && unattendedCaptureMode() == "auto" {
		dda, why, tell, secure := consoleDDAGrab(fps, spec, max(display-1, 0))
		if why == "" {
			return dda, true, nil
		}
		slog.Info("desktop: capturing the console session through the helper", "why", why)
		if secure {
			// Back to Desktop Duplication once the user's desktop is.
			spec.better = func() bool {
				d, err := unattended.InputDesktop()
				return err == nil && strings.EqualFold(d, "Default")
			}
		}
		if tell {
			spec.warning = "Windows: Desktop Duplication does not work in the console session (" + why + "); capturing through the session helper (GDI), which is slower"
		}
	}
	return spec, true, nil
}

// consoleDDAGrab is the capture of SettingUnattendedCapture "auto": ffmpeg
// started by the service in the console session (launchInConsole),
// duplicating the screen there with Desktop Duplication into the GPU
// encoder, as a host in that session would; gdi, the helper's capture, is
// its fallback. It is used only where it can work: ffmpeg that only SYSTEM
// and the Administrators can change (it runs as LocalSystem in the user's
// session), the user's desktop on the console (Desktop Duplication cannot
// see the secure desktop of the lock screen or a UAC prompt), and a test
// run there that works. idx is the monitor (gdi.displays[idx]), which the
// helper finds among Desktop Duplication's outputs. why says why not; tell
// whether the viewer should hear it (not for the secure desktop, which
// passes), secure that the secure desktop is why.
func consoleDDAGrab(fps int, gdi captureSpec, idx int) (spec captureSpec, why string, tell, secure bool) {
	path, err := ffmpegPath()
	if err != nil {
		return spec, err.Error(), false, false
	}
	if !ffmpeg.TrustedForSystem(path) {
		return spec, path + " can be changed by accounts other than SYSTEM and the Administrators", true, false
	}
	if d, err := unattended.InputDesktop(); err != nil {
		return spec, "the input desktop is not known: " + err.Error(), false, false
	} else if !strings.EqualFold(d, "Default") {
		return spec, "the secure desktop (" + d + ") is shown", false, true
	}
	out, why, tell := consoleOutput(gdi.displays, idx)
	if out < 0 {
		return spec, why, tell, false
	}
	if p := ddagrabProblem(path, out); p != "" {
		return spec, p, true, false
	}
	return captureSpec{
		input:    ddagrabInput(out, fps, 1),
		noCursor: ddagrabInput(out, fps, 0),
		filter:   "hwdownload,format=bgra",
		x:        gdi.x, y: gdi.y, width: gdi.width, height: gdi.height,
		displays:  gdi.displays,
		gpu:       func(e *encoder, w, h int, crop Region) (string, bool) { return ddagrabGPUChain(out, e, w, h, crop) },
		gpuFailed: func(e *encoder) { forgetGPUChain(out, e) },
		backend:   "ddagrab (console session)",
		launch:    launchInConsole,
		// A duplication that starts but delivers nothing in a session
		// (stall.go) gives way to the helper's capture, for the session
		// and, while the failure is remembered, the next ones.
		fallback:      func() (captureSpec, error) { return gdi, nil },
		primaryFailed: func() { forgetDDAGrab(out, "it delivered no picture in a session") },
	}, "", false, false
}

// consoleOutput is the Desktop Duplication output of monitor idx of the
// console session (ds, as the helper lists them), as the helper sees the
// outputs there, or -1 and why not. A helper that cannot say (one that
// predates the question, or no DXGI) leaves a single monitor at output 0,
// as before, and the others to GDI without a word to the viewer (tell).
func consoleOutput(ds []DisplayInfo, idx int) (out int, why string, tell bool) {
	if idx >= len(ds) {
		return -1, fmt.Sprintf("monitor %d is not in the console session", idx+1), false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	outs, err := unattended.DDAOutputs(ctx)
	if err != nil {
		if len(ds) == 1 {
			return 0, "", false
		}
		return -1, "its Desktop Duplication outputs are not known: " + err.Error(), false
	}
	out, why = outputOf(outs, ds, idx)
	return out, why, out < 0
}

// launchInConsole starts the encoder in the console session
// (captureSpec.launch).
func launchInConsole(path string, args []string, stderr io.Writer) (encChild, io.Reader, error) {
	if !ffmpeg.TrustedForSystem(path) {
		return nil, nil, fmt.Errorf("%s can be changed by accounts other than SYSTEM and the Administrators", path)
	}
	p, err := unattended.StartInConsole(path, args, "", "")
	if err != nil {
		return nil, nil, err
	}
	p.Stdin.Close() // -nostdin
	c := &consoleChild{p: p, copied: make(chan struct{})}
	go func() {
		defer close(c.copied)
		io.Copy(stderr, p.Stderr)
		p.Stderr.Close()
	}()
	return c, p.Stdout, nil
}

// consoleChild is an encoder started in the console session (encChild).
type consoleChild struct {
	p      *unattended.ConsoleProcess
	copied chan struct{} // closed once its error output is all read
}

func (c *consoleChild) Kill()    { c.p.Kill() }
func (c *consoleChild) Pid() int { return c.p.Pid() }

// Wait waits for the process to end and its error output to be read, and
// closes its output, as exec.Cmd's Wait does.
func (c *consoleChild) Wait() error {
	code := c.p.Wait()
	<-c.copied
	c.p.Stdout.Close()
	if code != 0 {
		return fmt.Errorf("exit status %d", code)
	}
	return nil
}
