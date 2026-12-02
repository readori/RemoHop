package desktop

import (
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/wayland"
)

// A Wayland desktop gives the screen to a program only through the
// compositor (docs/design/wayland-host.md). With REMOHOP_WAYLAND=mutter the
// host records GNOME's screen through Mutter's screen cast API: a GStreamer
// pipeline reads the PipeWire stream and writes NV12 frames, and the
// capture hub hands them to the sessions as on macOS. Input through Mutter
// comes in the next step; until then such a session is view only.
//
// Anything else in REMOHOP_WAYLAND (or nothing) keeps the X11 capture, which
// on Wayland sees only XWayland windows.

// waylandBackend is REMOHOP_WAYLAND: "mutter", or "" for X11.
func waylandBackend() string {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("REMOHOP_WAYLAND"))); v == "mutter" {
		return v
	}
	return ""
}

// errWaylandInput is why a session on the Mutter capture has no input yet.
var errWaylandInput = errors.New("remote input on a Wayland desktop is not available yet (REMOHOP_WAYLAND=mutter shows the screen only)")

// waylandTimeout bounds each call to the compositor.
const waylandTimeout = 20 * time.Second

// discoverWayland is discoverCapture through Mutter: the monitors come from
// its display configuration, and the picture from a screen cast that the
// capture hub starts when the first session needs it. Display 0 records the
// primary monitor where there is one, the whole layout where there are more
// (RecordArea). Sizes on a scaled monitor are risk 2 of the design: the hub
// forces frames to the size found here.
func discoverWayland(display, fps int) (captureSpec, error) {
	c, err := wayland.SessionBus()
	if err != nil {
		return captureSpec{}, fmt.Errorf("REMOHOP_WAYLAND=mutter: %w", err)
	}
	defer c.Close()
	if !wayland.HasMutter(c) {
		return captureSpec{}, errors.New("REMOHOP_WAYLAND=mutter, but GNOME's screen cast service (org.gnome.Mutter.ScreenCast) is not on the session bus: this desktop is not GNOME on Wayland")
	}
	ctx, cancel := context.WithTimeout(context.Background(), waylandTimeout)
	defer cancel()
	mons, err := wayland.MutterMonitors(ctx, c)
	if err != nil {
		return captureSpec{}, err
	}
	if len(mons) == 0 {
		return captureSpec{}, errors.New("the compositor reports no monitor")
	}
	spec := captureSpec{backend: waylandCaptureName}
	for _, m := range mons {
		spec.displays = append(spec.displays, DisplayInfo{X: m.X, Y: m.Y, Width: m.Width, Height: m.Height})
	}
	var rec wayland.Capture
	switch {
	case display > len(mons):
		return captureSpec{}, fmt.Errorf("display %d does not exist (the host has %d monitor(s))", display, len(mons))
	case display > 0 || len(mons) == 1:
		m := mons[max(display, 1)-1]
		rec.Connector = m.Connector
		spec.x, spec.y, spec.width, spec.height = m.X, m.Y, m.Width, m.Height
	default:
		var area image.Rectangle
		for _, m := range mons {
			area = area.Union(image.Rect(m.X, m.Y, m.X+m.Width, m.Y+m.Height))
		}
		rec.Area = area
		spec.all = true
		spec.x, spec.y, spec.width, spec.height = area.Min.X, area.Min.Y, area.Dx(), area.Dy()
	}
	w, h := spec.width&^1, spec.height&^1
	if w <= 0 || h <= 0 {
		return captureSpec{}, errors.New("the compositor reports a monitor without a size")
	}
	prod := mutterProducer(rec, w, h)
	spec.input = hubInput(w, h, fps, false)
	spec.filter = yuvSource(hubColor)
	spec.attach = func(fps int, cursor bool, _ *keyForcer) (*os.File, func(), func() (int64, error), error) {
		r, release, err := attachProducer("wayland", prod, w, h, fps, cursor, hubOut{})
		return r, release, nil, err
	}
	spec.warning = "the host runs Wayland with REMOHOP_WAYLAND=mutter: the screen is shown, input is not available yet"
	return spec, nil
}

// mutterProducer records rec through a Mutter screen cast, as w×h NV12.
// Every run is its own Mutter session, so GNOME shows its screen sharing
// indicator exactly while a session watches.
func mutterProducer(rec wayland.Capture, w, h int) hubProducer {
	key := "mutter:" + rec.Connector
	if !rec.Area.Empty() {
		key = "mutter:" + rec.Area.String()
	}
	return hubProducer{name: "the Wayland screen cast", key: key, sparse: true, start: func(fps int, cursor bool) (hubSource, error) {
		gst, err := exec.LookPath("gst-launch-1.0")
		if err != nil {
			return nil, errors.New("the Wayland capture needs GStreamer with its PipeWire plugin: " + gstPackages())
		}
		c, err := wayland.SessionBus()
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), waylandTimeout)
		defer cancel()
		rec := rec
		rec.Cursor = cursor
		s, err := wayland.StartMutter(ctx, c, rec)
		if err != nil {
			c.Close()
			return nil, err
		}
		cmd := exec.Command(gst, gstArgs(s.Stream().Node, fps, w, h)...)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			s.Close()
			c.Close()
			return nil, err
		}
		src := &mutterSource{cmd: cmd, stdout: stdout, stderr: &tailBuffer{max: 8 << 10}, s: s, c: c}
		cmd.Stderr = src.stderr
		if err := startGroup(cmd); err != nil {
			s.Close()
			c.Close()
			return nil, fmt.Errorf("start gst-launch-1.0: %w", err)
		}
		// The desktop ending the sharing (GNOME's indicator, a logout)
		// ends the run, with that as the reason.
		go func() {
			<-s.Done()
			killGroup(cmd)
		}()
		return src, nil
	}}
}

// gstArgs is the pipeline that turns PipeWire node into the hub's frames:
// NV12 at w×h in hubColor (BT.709, limited range). Mutter sends a frame
// only when the screen changed and the hub repeats the last one while it
// is quiet (hubProducer.sparse); keepalive-time resends it from PipeWire
// as well, a few periods after the last one, so that a still screen never
// looks like a stalled capture.
func gstArgs(node uint32, fps, w, h int) []string {
	keep := max(4000/max(fps, 1), 100)
	return []string{"-q",
		"pipewiresrc", fmt.Sprintf("path=%d", node), fmt.Sprintf("keepalive-time=%d", keep), "always-copy=true", "!",
		"videoconvert", "!", "videoscale", "!",
		fmt.Sprintf("video/x-raw,format=NV12,width=%d,height=%d,colorimetry=bt709", w, h), "!",
		"fdsink", "fd=1", "sync=false"}
}

// gstPackages names what to install for the distribution in /etc/os-release.
func gstPackages() string {
	b, _ := os.ReadFile("/etc/os-release")
	ids := strings.ToLower(string(b))
	switch {
	case strings.Contains(ids, "fedora") || strings.Contains(ids, "rhel"):
		return "install gstreamer1-plugins-base-tools and pipewire-gstreamer"
	case strings.Contains(ids, "arch"):
		return "install gstreamer and gst-plugin-pipewire"
	case strings.Contains(ids, "suse"):
		return "install gstreamer-utils and gstreamer-plugin-pipewire"
	}
	return "install gstreamer1.0-tools and gstreamer1.0-pipewire"
}

// mutterSource is a running Mutter session and the pipeline that reads it.
type mutterSource struct {
	cmd    *exec.Cmd
	stdout io.Reader
	stderr *tailBuffer
	s      *wayland.MutterSession
	c      interface{ Close() error }
	once   sync.Once
}

func (m *mutterSource) Read(p []byte) (int, error) { return m.stdout.Read(p) }

func (m *mutterSource) stop() {
	killGroup(m.cmd)
	m.close()
}

func (m *mutterSource) wait() {
	m.cmd.Wait()
	m.close()
}

// close ends the Mutter session and the bus connection, once.
func (m *mutterSource) close() {
	m.once.Do(func() {
		m.s.Close()
		m.c.Close()
	})
}

// errorText says why the run ended: the desktop ended the sharing, or what
// GStreamer said.
func (m *mutterSource) errorText() string {
	select {
	case <-m.s.Done():
		if err := m.s.Err(); err != nil {
			return err.Error()
		}
	default:
	}
	t := m.stderr.errorText()
	if strings.Contains(t, "pipewiresrc") && strings.Contains(t, "no element") {
		return "GStreamer has no PipeWire plugin: " + gstPackages()
	}
	return t
}
