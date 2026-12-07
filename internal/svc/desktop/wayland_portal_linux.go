package desktop

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/wayland"
)

// The desktop portal shows a dialog for each new session, unless a restore
// token from an earlier one lets it skip that, and it cannot list the
// monitors before a session exists. So the host keeps one portal session at
// a time: discovery starts it (the dialog shows then, at the host), the
// capture hub's runs read its stream, and it is closed once no run has used
// it for portalLinger. A run the hub restarts (a faster viewer, say) takes
// the same session, without a dialog.
//
// This version records the one monitor the user picks in the dialog; the
// all-monitors view is not offered. A portal without RemoteDesktop
// (wlroots, Hyprland) takes no input; there input goes through the
// compositor's virtual pointer and keyboard where it offers them
// (wayland_wlr_linux.go), and sessions are view only where it does not.

// portalKey is the producer key, and captureSpec.wayland, of the portal
// capture.
const portalKey = "portal"

const (
	// portalDialogWait is how long discovery waits for someone at the
	// host to answer the portal's dialog.
	portalDialogWait = 2 * time.Minute
	// portalLinger keeps a session no run uses: for the connection that
	// probed or discovered the capture to attach, or for a run to
	// restart.
	portalLinger = time.Minute
)

// portalAllMonitors is why the all-monitors view is not offered.
const portalAllMonitors = "not supported through the desktop portal: the host shows the one monitor picked in the portal's dialog"

var portalHeld struct {
	starting sync.Mutex // one start, so one dialog, at a time

	mu   sync.Mutex
	s    *wayland.PortalSession
	c    interface{ Close() error }
	runs int
	idle *time.Timer
}

func init() {
	adjustControls = func(out map[string]string) {
		if heldPortal() != nil {
			out[ControlAllMonitors] = portalAllMonitors
		}
	}
	quietScreen = checkPortal
	waylandState = currentWayland
}

// discoverPortal is discoverCapture through the desktop portal. It starts
// the portal session the host keeps, which shows the portal's dialog at the
// host unless a stored restore token lets the portal skip it.
func discoverPortal(display, fps int) (captureSpec, error) {
	switch {
	case display == DisplayAll:
		return captureSpec{}, errors.New("the all-monitors view is " + portalAllMonitors)
	case display > 1:
		return captureSpec{}, fmt.Errorf("display %d does not exist: through the desktop portal the host shows the one monitor picked in the portal's dialog", display)
	}
	if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
		// Before the dialog, which would be for nothing.
		return captureSpec{}, gstNotFound()
	}
	s, err := portalSession(portalDialogWait)
	if err != nil {
		return captureSpec{}, err
	}
	st := s.Stream()
	w, h, err := waylandFrame(st.Width, st.Height)
	if err != nil {
		return captureSpec{}, err
	}
	spec := captureSpec{x: st.X, y: st.Y, width: st.Width, height: st.Height,
		displays: []DisplayInfo{{X: st.X, Y: st.Y, Width: st.Width, Height: st.Height}}}
	spec = waylandSpec(spec, portalProducer(w, h), w, h, fps)
	spec.warning = "the host runs Wayland with " + waylandSetting() + " (the desktop portal): it shows the monitor picked in the portal's dialog on the host"
	return spec, nil
}

// portalProducer reads the stream of the portal session the host keeps,
// as w×h NV12. The pointer is drawn in where the portal can (the session's
// cursor mode is chosen when it starts), whatever the hub asks.
func portalProducer(w, h int) hubProducer {
	return hubProducer{name: "the Wayland screen cast", key: portalKey, sparse: true, start: func(fps int, cursor bool) (hubSource, error) {
		gst, err := exec.LookPath("gst-launch-1.0")
		if err != nil {
			return nil, gstNotFound()
		}
		s, err := usePortal()
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), waylandTimeout)
		defer cancel()
		remote, err := s.PipeWire(ctx)
		if err != nil {
			releasePortal(s)
			return nil, err
		}
		setLiveWayland(portalKey, s)
		return startPipeline(gst, portalKey, s, s.Stream().Node, remote, fps, w, h, func() {
			clearLiveWayland(portalKey, s)
			releasePortal(s)
		})
	}}
}

// portalSession returns the session the host keeps, or starts one, waiting
// up to wait for someone at the host to answer the portal's dialog.
func portalSession(wait time.Duration) (*wayland.PortalSession, error) {
	portalHeld.starting.Lock()
	defer portalHeld.starting.Unlock()
	if s := heldPortal(); s != nil {
		return s, nil
	}
	c, err := wayland.SessionBus()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", waylandSetting(), err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	s, err := wayland.StartPortal(ctx, c, loadPortalToken())
	if err != nil {
		c.Close()
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w: someone at the host must allow the screen sharing in the desktop portal's dialog (later sessions skip it where the portal keeps the permission)", err)
		}
		return nil, err
	}
	if err := savePortalToken(s.RestoreToken()); err != nil {
		slog.Warn("desktop: cannot store the desktop portal's restore token; the next session shows its dialog again", "err", err)
	}
	portalHeld.mu.Lock()
	portalHeld.s, portalHeld.c, portalHeld.runs = s, c, 0
	portalHeld.idle = time.AfterFunc(portalLinger, func() { dropPortal(s, true) })
	portalHeld.mu.Unlock()
	go func() {
		<-s.Done()
		// The user stopping the sharing ends the sessions that watched
		// (waylandSpec), whether or not a run was reading.
		waylandEnded(portalKey, s.Err())
		dropPortal(s, false)
	}()
	return s, nil
}

// heldPortal is the session the host keeps, or nil.
func heldPortal() *wayland.PortalSession {
	portalHeld.mu.Lock()
	s := portalHeld.s
	portalHeld.mu.Unlock()
	if s == nil {
		return nil
	}
	select {
	case <-s.Done():
		return nil
	default:
		return s
	}
}

// dropPortal closes s and its connection if the host still keeps it (and,
// with idle, if no run uses it).
func dropPortal(s *wayland.PortalSession, idle bool) {
	portalHeld.mu.Lock()
	if portalHeld.s != s || idle && portalHeld.runs > 0 {
		portalHeld.mu.Unlock()
		return
	}
	c := portalHeld.c
	portalHeld.s, portalHeld.c, portalHeld.runs = nil, nil, 0
	if portalHeld.idle != nil {
		portalHeld.idle.Stop()
		portalHeld.idle = nil
	}
	portalHeld.mu.Unlock()
	s.Close()
	c.Close()
}

// usePortal is portalSession for a run of the capture hub, which holds the
// session until releasePortal.
func usePortal() (*wayland.PortalSession, error) {
	s, err := portalSession(waylandTimeout)
	if err != nil {
		return nil, err
	}
	portalHeld.mu.Lock()
	defer portalHeld.mu.Unlock()
	if portalHeld.s != s {
		return nil, errors.New("the desktop portal's session ended")
	}
	portalHeld.runs++
	if portalHeld.idle != nil {
		portalHeld.idle.Stop()
		portalHeld.idle = nil
	}
	return s, nil
}

// releasePortal ends a run's hold on s. The host closes it once no run
// has used it for portalLinger.
func releasePortal(s *wayland.PortalSession) {
	portalHeld.mu.Lock()
	defer portalHeld.mu.Unlock()
	if portalHeld.s != s {
		return
	}
	portalHeld.runs--
	if portalHeld.runs == 0 && portalHeld.idle == nil {
		portalHeld.idle = time.AfterFunc(portalLinger, func() { dropPortal(s, true) })
	}
}

// portalInputError says why the portal session the host keeps takes no
// input (a portal without RemoteDesktop), or nil.
func portalInputError() error {
	if s := heldPortal(); s != nil {
		return s.InputError()
	}
	return nil
}

// portalTokenFile, in the config directory, holds the desktop portal's
// restore token. It lets this user's programs share the screen without
// the dialog, so the file is the user's alone (mode 0600) and the token is
// never logged.
const portalTokenFile = "wayland-portal-token"

func portalTokenPath() (string, error) {
	dir, err := config.Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, portalTokenFile), nil
}

func loadPortalToken() string {
	p, err := portalTokenPath()
	if err != nil {
		return ""
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// savePortalToken stores tok, the token of the newest session. A token is
// good for one start, so "" removes the one that was spent.
func savePortalToken(tok string) error {
	p, err := portalTokenPath()
	if err != nil {
		return err
	}
	if tok == "" {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return config.WriteFileAtomic(p, []byte(tok), 0o600)
}

// checkPortal is CheckScreen for the portal capture, which it cannot
// discover without the dialog: what the portal offers, from its
// properties.
func checkPortal() (found, warning string, ok bool, err error) {
	if waylandChoice() != "portal" {
		return "", "", false, nil
	}
	c, err := wayland.SessionBus()
	if err != nil {
		return "", "", true, fmt.Errorf("%s: %w", waylandSetting(), err)
	}
	defer c.Close()
	p, has := wayland.HasPortal(c)
	if !has {
		return "", "", true, fmt.Errorf("%s, but the desktop portal (org.freedesktop.portal.Desktop) offers no screen cast of a monitor on this desktop", waylandSetting())
	}
	found = "through the desktop portal (Wayland); the monitor is picked in the portal's dialog on the host"
	if s := heldPortal(); s != nil {
		st := s.Stream()
		found = fmt.Sprintf("%dx%d through the desktop portal (Wayland)", st.Width, st.Height)
	}
	if !p.Input() {
		if err := wlrInputError(); err != nil {
			warning = err.Error() + ": sessions are view only"
		} else {
			found += "; input through the compositor's virtual pointer and keyboard"
		}
	}
	return found, warning, true, nil
}

// currentWayland is Wayland on Linux.
func currentWayland() WaylandState {
	st := WaylandState{Setting: waylandBackend(), Wayland: onWayland(), Backend: waylandChoice()}
	if p, err := portalTokenPath(); err == nil {
		_, err := os.Stat(p)
		st.PortalToken = err == nil
	}
	return st
}
