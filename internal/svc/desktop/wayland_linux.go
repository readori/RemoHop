package desktop

import (
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/wayland"
)

// A Wayland desktop gives the screen to a program only through the
// compositor (docs/design/wayland-host.md). REMOHOP_WAYLAND chooses how:
//
//   - mutter: GNOME's own screen cast API, without a dialog.
//   - portal: the desktop portal (KDE Plasma, sway, Hyprland, GNOME),
//     which asks the user in a dialog which monitor to share
//     (wayland_portal_linux.go).
//   - auto: Mutter where it is on the session bus, else the portal where
//     it can record a monitor, else X11.
//
// Either way a GStreamer pipeline reads the PipeWire stream and writes NV12
// frames, and the capture hub hands them to the sessions as on macOS. Input
// goes through the same session (waylandInjector, wayland_input_linux.go).
//
// Anything else in REMOHOP_WAYLAND (or nothing) keeps the X11 capture, which
// on Wayland sees only XWayland windows.

// waylandBackend is REMOHOP_WAYLAND: "mutter", "portal", "auto", or "" for
// X11.
func waylandBackend() string {
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("REMOHOP_WAYLAND"))); v {
	case "mutter", "portal", "auto":
		return v
	}
	return ""
}

// waylandChoice is the backend discovery uses: REMOHOP_WAYLAND with auto
// worked out on this desktop. It is "mutter", "portal", or "" for X11.
func waylandChoice() string {
	b := waylandBackend()
	if b != "auto" {
		return b
	}
	if !onWayland() {
		return ""
	}
	c, err := wayland.SessionBus()
	if err != nil {
		return ""
	}
	defer c.Close()
	if wayland.HasMutter(c) {
		return "mutter"
	}
	if _, ok := wayland.HasPortal(c); ok {
		return "portal"
	}
	return ""
}

// onWayland reports whether the user's desktop runs Wayland: as the
// environment says, or by a compositor's socket in the runtime directory,
// for a host started from ssh or a user unit without that environment.
func onWayland() bool {
	if os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("XDG_SESSION_TYPE") == "wayland" {
		return true
	}
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	socks, _ := filepath.Glob(filepath.Join(dir, "wayland-*"))
	for _, s := range socks {
		if !strings.HasSuffix(s, ".lock") {
			return true
		}
	}
	return false
}

// waylandSetting names the setting that chose the backend, for warnings.
func waylandSetting() string {
	return "REMOHOP_WAYLAND=" + waylandBackend()
}

// waylandTimeout bounds each call to the compositor.
const waylandTimeout = 20 * time.Second

// discoverMutter is discoverCapture through Mutter: the monitors come from
// its display configuration, and the picture from a screen cast that the
// capture hub starts when the first session needs it. Display 0 records the
// primary monitor where there is one, the whole layout where there are more
// (RecordArea). Sizes on a scaled monitor are risk 2 of the design: the hub
// forces frames to the size found here.
func discoverMutter(display, fps int) (captureSpec, error) {
	c, err := wayland.SessionBus()
	if err != nil {
		return captureSpec{}, fmt.Errorf("%s: %w", waylandSetting(), err)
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
	var spec captureSpec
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
	w, h, err := waylandFrame(spec.width, spec.height)
	if err != nil {
		return captureSpec{}, err
	}
	spec = waylandSpec(spec, mutterProducer(rec, w, h), w, h, fps)
	spec.warning = "the host runs Wayland with " + waylandSetting() + " (GNOME's screen cast): typed characters the host's keyboard layout lacks are pasted through the clipboard"
	return spec, nil
}

// waylandFrame is the size of the hub's frames for a monitor of
// width×height. GStreamer pads each NV12 row to a multiple of 4 bytes, and
// fdsink writes its buffers as they are: the hub, which reads w*h*3/2 bytes
// a frame, would drift through a 1366-wide picture. So the frames are a
// multiple of 4 wide (the picture loses up to 3 columns to scaling).
func waylandFrame(width, height int) (w, h int, err error) {
	w, h = width&^3, height&^1
	if w <= 0 || h <= 0 {
		return 0, 0, errors.New("the compositor reports a monitor without a size")
	}
	return w, h, nil
}

// waylandSpec completes spec for a capture of w×h frames through prod.
func waylandSpec(spec captureSpec, prod hubProducer, w, h, fps int) captureSpec {
	// The user stopping the sharing on the host (GNOME's indicator, the
	// portal's) is final for the sessions that were watching: their
	// encoders restart and attach again, which must not start a new
	// screen cast behind the user's back. A new connection discovers the
	// capture afresh and may share.
	since := waylandStops(prod.key)
	spec.backend = waylandCaptureName
	spec.input = hubInput(w, h, fps, false)
	spec.filter = yuvSource(hubColor)
	spec.attach = func(fps int, cursor bool, _ *keyForcer) (*os.File, func(), func() (int64, error), error) {
		if waylandStops(prod.key) != since {
			return nil, nil, nil, errStoppedOnHost
		}
		r, release, err := attachProducer("wayland", prod, w, h, fps, cursor, hubOut{})
		return r, release, nil, err
	}
	spec.wayland = prod.key
	return spec
}

// errStoppedOnHost ends the sessions that watched when the user stopped
// the sharing on the host.
var errStoppedOnHost = errors.New("the screen sharing was stopped on the host; connect again to share the screen")

// waylandStopped counts, per capture, the times the desktop ended a screen
// cast (the user's Stop sharing, a logout).
var waylandStopped = struct {
	sync.Mutex
	n map[string]int
}{n: map[string]int{}}

// waylandEnded notes how the session of capture key ended, and says
// whether the desktop ended it (err is nil after Close).
func waylandEnded(key string, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, wayland.ErrEnded) {
		waylandStopped.Lock()
		waylandStopped.n[key]++
		waylandStopped.Unlock()
	}
	return true
}

func waylandStops(key string) int {
	waylandStopped.Lock()
	defer waylandStopped.Unlock()
	return waylandStopped.n[key]
}

// gstNotFound is the error of a Wayland capture without GStreamer.
func gstNotFound() error {
	return errors.New("the Wayland capture needs GStreamer with its PipeWire plugin: " + gstPackages())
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
			return nil, gstNotFound()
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
		setLiveWayland(key, s)
		return startPipeline(gst, key, s, s.Stream().Node, nil, fps, w, h, func() {
			clearLiveWayland(key, s)
			s.Close()
			c.Close()
		})
	}}
}

// endingSession is what a run needs of a Wayland session: to know when
// the desktop ended it, and why.
type endingSession interface {
	Done() <-chan struct{}
	Err() error
}

// startPipeline starts the GStreamer pipeline that reads PipeWire node of
// session s as w×h NV12, through remote (the portal's PipeWire connection,
// which it closes) when that is not nil. end releases what the run holds;
// it is called once, when the run ends or the start fails.
func startPipeline(gst, key string, s endingSession, node uint32, remote *os.File, fps, w, h int, end func()) (hubSource, error) {
	cmd := exec.Command(gst, gstArgs(node, remote != nil, fps, w, h)...)
	if remote != nil {
		// The child's descriptor 3 (pipeWireFD).
		cmd.ExtraFiles = []*os.File{remote}
		defer remote.Close()
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		end()
		return nil, err
	}
	src := &waylandSource{cmd: cmd, stdout: stdout, stderr: &tailBuffer{max: 8 << 10}, s: s, end: end, done: make(chan struct{})}
	cmd.Stderr = src.stderr
	if err := startGroup(cmd); err != nil {
		end()
		return nil, fmt.Errorf("start gst-launch-1.0: %w", err)
	}
	// The desktop ending the sharing (GNOME's indicator, the portal's, a
	// logout) ends the run, with that as the reason. After the run ended
	// (the hub stopping it) there is nothing to do: stop has killed the
	// pipeline, and wait may have reaped it already.
	go func() {
		select {
		case <-s.Done():
			if waylandEnded(key, s.Err()) {
				killGroup(cmd)
			}
		case <-src.done:
		}
	}()
	return src, nil
}

// pipeWireFD is where the pipeline finds the portal's PipeWire connection:
// the first of cmd.ExtraFiles.
const pipeWireFD = 3

// gstArgs is the pipeline that turns PipeWire node into the hub's frames:
// NV12 at w×h in hubColor (BT.709, limited range). With remote it reads
// the node through the portal's PipeWire connection on pipeWireFD; a
// portal's stream is not visible on the user's default PipeWire
// connection. The stream's format asks the compositor for at most fps
// frames a second; otherwise it sends a frame for each change, up to the
// monitor's refresh rate. (videorate cannot cap it: PipeWire's buffers
// carry no duration, which it asserts.) The compositor sends a frame only
// when the screen changed and the hub repeats the last one while it is
// quiet (hubProducer.sparse); keepalive-time resends it from PipeWire as
// well, a few periods after the last one, so that a still screen never
// looks like a stalled capture.
func gstArgs(node uint32, remote bool, fps, w, h int) []string {
	keep := max(4000/max(fps, 1), 100)
	args := []string{"-q", "pipewiresrc"}
	if remote {
		args = append(args, fmt.Sprintf("fd=%d", pipeWireFD))
	}
	return append(args, fmt.Sprintf("path=%d", node), fmt.Sprintf("keepalive-time=%d", keep), "always-copy=true", "!",
		fmt.Sprintf("video/x-raw,max-framerate=%d/1", max(fps, 1)), "!",
		"videoconvert", "!", "videoscale", "!",
		fmt.Sprintf("video/x-raw,format=NV12,width=%d,height=%d,colorimetry=bt709", w, h), "!",
		"fdsink", "fd=1", "sync=false")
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

// waylandSource is a running pipeline and the session it reads.
type waylandSource struct {
	cmd    *exec.Cmd
	stdout io.Reader
	stderr *tailBuffer
	s      endingSession
	end    func()
	done   chan struct{} // closed when the run ended
	once   sync.Once
}

func (m *waylandSource) Read(p []byte) (int, error) { return m.stdout.Read(p) }

func (m *waylandSource) stop() {
	killGroup(m.cmd)
	m.close()
}

func (m *waylandSource) wait() {
	m.cmd.Wait()
	m.close()
}

// close releases what the run holds, once.
func (m *waylandSource) close() {
	m.once.Do(func() {
		close(m.done)
		m.end()
	})
}

// errorText says why the run ended: the desktop ended the sharing, or what
// GStreamer said.
func (m *waylandSource) errorText() string {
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
