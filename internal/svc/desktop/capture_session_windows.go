package desktop

import (
	"context"
	"errors"
	"fmt"
	"image"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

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

func unattendedCapture(display, fps int) (spec captureSpec, ok bool, err error) {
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
		attach: func(fps int, cursor bool) (*os.File, func(), func() (int64, error), error) {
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
	return spec, true, nil
}
