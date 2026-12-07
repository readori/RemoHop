package desktop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/randr"
	"github.com/jezek/xgb/xproto"

	"github.com/readori/RemoHop/internal/inject"
	"github.com/readori/RemoHop/internal/x11disp"
)

// findDisplay resolves the X display to capture with the shared discovery:
// an explicit $DISPLAY/$XAUTHORITY first, else the first live local server
// and a cookie that unlocks it (a host daemon started from systemd or ssh
// often has neither although a desktop session is running).
func findDisplay() (*x11disp.Display, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	d, err := x11disp.Find(ctx)
	if err == nil {
		return d, nil
	}
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		return nil, errors.New("this host runs a Wayland session without X11; desktop capture needs an X11 session (choose \"GNOME on Xorg\"/\"Plasma (X11)\" at login)")
	}
	return nil, noDisplayError(err)
}

// noDisplayError says in one sentence that there is no desktop to show,
// which is what a headless server is, with what was tried after
// "Details: " (the web console shows that part on request). It used to be
// every probe, one per stale socket in /tmp/.X11-unix, as the message.
func noDisplayError(err error) error {
	details := err.Error()
	if xe, ok := errors.AsType[*x11disp.Error](err); ok {
		notes := xe.Notes
		if len(notes) > 4 {
			notes = append(notes[:4:4], fmt.Sprintf("and %d more", len(xe.Notes)-4))
		}
		details = strings.Join(notes, "; ")
	}
	return fmt.Errorf("this computer has no graphical desktop session to show (no running X11 display); Terminal and Files still work. Details: %w",
		detailErr{details, err})
}

// detailErr carries the shortened details while unwrapping to the cause.
type detailErr struct {
	text string
	err  error
}

func (e detailErr) Error() string { return e.text }
func (e detailErr) Unwrap() error { return e.err }

func discoverCapture(display, fps int) (captureSpec, error) {
	switch waylandChoice() {
	case "mutter":
		return discoverMutter(display, fps)
	case "portal":
		return discoverPortal(display, fps)
	}
	d, err := findDisplay()
	if err != nil {
		return captureSpec{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := d.Open(ctx)
	if err != nil {
		return captureSpec{}, fmt.Errorf("connect to %w", err)
	}
	defer c.Close()
	scr := xproto.Setup(c).DefaultScreen(c)
	spec := captureSpec{x11: d, env: d.Merge(nil), width: int(scr.WidthInPixels), height: int(scr.HeightInPixels)}
	mons, monErr := x11Monitors(c, scr.Root)
	for _, m := range mons {
		spec.displays = append(spec.displays, DisplayInfo{X: int(m.X), Y: int(m.Y), Width: int(m.Width), Height: int(m.Height)})
	}
	// Display 0 and DisplayAll both capture the whole root window, which
	// spans every monitor; the pointer maps onto the same area.
	spec.all = display <= 0
	if display > 0 {
		if monErr != nil {
			return captureSpec{}, monErr
		}
		if display > len(mons) {
			return captureSpec{}, fmt.Errorf("display %d does not exist (the host has %d monitor(s))", display, len(mons))
		}
		m := mons[display-1]
		spec.x, spec.y, spec.width, spec.height = int(m.X), int(m.Y), int(m.Width), int(m.Height)
	}
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		spec.warning = "the host runs Wayland; only X11 (XWayland) windows are captured and input may be ignored (REMOHOP_WAYLAND=auto captures the desktop through GNOME's screen cast or the desktop portal)"
	}
	queueOpt := captureQueueOption()
	spec.input = x11CaptureInputArgs(queueOpt, fps, "1", spec.width, spec.height, spec.x, spec.y, d.Name)
	spec.noCursor = x11CaptureInputArgs(queueOpt, fps, "0", spec.width, spec.height, spec.x, spec.y, d.Name)
	return spec, nil
}

// x11CaptureInputArgs builds the x11grab input arguments; mouse is "1" to
// draw the pointer, "0" not to.
func x11CaptureInputArgs(queueOpt bool, fps int, mouse string, width, height, x, y int, name string) []string {
	args := []string{"-f", "x11grab"}
	if queueOpt {
		// A short demuxer queue bounds how stale a captured frame can
		// get when the encoder momentarily falls behind. It is
		// conditional because ffmpeg 9.1+ rejects it as an input option.
		args = append(args, "-thread_queue_size", "2")
	}
	return append(args,
		"-framerate", strconv.Itoa(fps),
		"-draw_mouse", mouse,
		"-video_size", fmt.Sprintf("%dx%d", width, height),
		"-grab_x", strconv.Itoa(x), "-grab_y", strconv.Itoa(y),
		"-i", name,
	)
}

// x11Monitors lists monitors left to right, top to bottom, using RandR 1.5.
func x11Monitors(c *xgb.Conn, root xproto.Window) ([]randr.MonitorInfo, error) {
	if err := x11disp.EnableRandR(c); err != nil {
		return nil, fmt.Errorf("X server has no RandR extension, cannot select a monitor: %w", err)
	}
	rep, err := randr.GetMonitors(c, root, true).Reply()
	if err != nil {
		return nil, fmt.Errorf("list monitors: %w", err)
	}
	mons := rep.Monitors
	sort.SliceStable(mons, func(i, j int) bool {
		if mons[i].X != mons[j].X {
			return mons[i].X < mons[j].X
		}
		return mons[i].Y < mons[j].Y
	})
	return mons, nil
}

func newInjector(spec captureSpec) (injector, error) {
	if spec.backend == waylandCaptureName {
		if spec.wayland == portalKey {
			if err := portalInputError(); err != nil {
				return nil, err
			}
		}
		return newWaylandInjector(spec), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	inj, err := inject.Open(ctx, spec.x11)
	if err != nil {
		return nil, err
	}
	return &hostInjector{inj: inj, spec: spec}, nil
}
