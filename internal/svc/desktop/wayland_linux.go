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
// capture hub hands them to the sessions as on macOS. Input goes through
// the same Mutter session (mutterInjector, wayland_input_linux.go).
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
	// GStreamer pads each NV12 row to a multiple of 4 bytes, and fdsink
	// writes its buffers as they are: the hub, which reads w*h*3/2 bytes a
	// frame, would drift through a 1366-wide picture. So the frames are a
	// multiple of 4 wide (the picture loses up to 3 columns to scaling).
	w, h := spec.width&^3, spec.height&^1
	if w <= 0 || h <= 0 {
		return captureSpec{}, errors.New("the compositor reports a monitor without a size")
	}
	prod := mutterProducer(rec, w, h)
	// The user stopping the sharing from GNOME (its indicator) is final for
	// the sessions that were watching: their encoders restart and attach
	// again, which must not start a new screen cast behind the user's
	// back. A new connection discovers the capture afresh and may share.
	since := mutterStops(prod.key)
	spec.input = hubInput(w, h, fps, false)
	spec.filter = yuvSource(hubColor)
	spec.attach = func(fps int, cursor bool, _ *keyForcer) (*os.File, func(), func() (int64, error), error) {
		if mutterStops(prod.key) != since {
			return nil, nil, nil, errStoppedOnHost
		}
		r, release, err := attachProducer("wayland", prod, w, h, fps, cursor, hubOut{})
		return r, release, nil, err
	}
	spec.wayland = prod.key
	spec.warning = "the host runs Wayland with REMOHOP_WAYLAND=mutter: typed characters the host's keyboard layout lacks are pasted through the clipboard"
	return spec, nil
}

// errStoppedOnHost ends the sessions that watched when the user stopped
// the sharing on the host.
var errStoppedOnHost = errors.New("the screen sharing was stopped on the host (GNOME's Stop sharing); connect again to share the screen")

// mutterStopped counts, per capture, the times the desktop ended a screen
// cast (the user's Stop sharing, a logout).
var mutterStopped = struct {
	sync.Mutex
	n map[string]int
}{n: map[string]int{}}

// mutterEnded notes how the session of capture key ended, and says
// whether the desktop ended it (err is nil after Close).
func mutterEnded(key string, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, wayland.ErrEnded) {
		mutterStopped.Lock()
		mutterStopped.n[key]++
		mutterStopped.Unlock()
	}
	return true
}

func mutterStops(key string) int {
	mutterStopped.Lock()
	defer mutterStopped.Unlock()
	return mutterStopped.n[key]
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
		setLiveMutter(key, s)
		cmd := exec.Command(gst, gstArgs(s.Stream().Node, fps, w, h)...)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			clearLiveMutter(key, s)
			s.Close()
			c.Close()
			return nil, err
		}
		src := &mutterSource{cmd: cmd, stdout: stdout, stderr: &tailBuffer{max: 8 << 10}, s: s, key: key, c: c}
		cmd.Stderr = src.stderr
		if err := startGroup(cmd); err != nil {
			clearLiveMutter(key, s)
			s.Close()
			c.Close()
			return nil, fmt.Errorf("start gst-launch-1.0: %w", err)
		}
		// The desktop ending the sharing (GNOME's indicator, a logout)
		// ends the run, with that as the reason. After Close (the hub
		// stopping the run) there is nothing to do: stop has killed the
		// pipeline, and wait may have reaped it already.
		go func() {
			<-s.Done()
			if mutterEnded(key, s.Err()) {
				killGroup(cmd)
			}
		}()
		return src, nil
	}}
}

// gstArgs is the pipeline that turns PipeWire node into the hub's frames:
// NV12 at w×h in hubColor (BT.709, limited range). The stream's format
// asks Mutter for at most fps frames a second; otherwise it sends a frame
// for each change, up to the monitor's refresh rate. (videorate cannot
// cap it: PipeWire's buffers carry no duration, which it asserts.) Mutter sends a frame only when the screen changed and the hub repeats the last one while it
// is quiet (hubProducer.sparse); keepalive-time resends it from PipeWire
// as well, a few periods after the last one, so that a still screen never
// looks like a stalled capture.
func gstArgs(node uint32, fps, w, h int) []string {
	keep := max(4000/max(fps, 1), 100)
	return []string{"-q",
		"pipewiresrc", fmt.Sprintf("path=%d", node), fmt.Sprintf("keepalive-time=%d", keep), "always-copy=true", "!",
		fmt.Sprintf("video/x-raw,max-framerate=%d/1", max(fps, 1)), "!",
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
	key    string // the producer's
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
		clearLiveMutter(m.key, m.s)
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
