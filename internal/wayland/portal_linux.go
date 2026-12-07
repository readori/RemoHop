package wayland

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
)

// The desktop portal (xdg-desktop-portal) records the screen and sends
// input on every desktop with a portal backend: KDE Plasma, GNOME, and
// wlroots compositors such as sway and Hyprland. Unlike Mutter's own API it
// asks the user in a dialog which monitor to share. With persist_mode 2 the
// portal hands out a restore token, and a later session that passes it back
// starts without the dialog until the user revokes it.
//
// Each step that may wait for the user (CreateSession, SelectSources,
// SelectDevices, Start) answers through a Request object that sends a
// Response signal. Its path is known before the call (the handle token
// convention), so the signal is subscribed to first and a quick answer is
// not missed.

const (
	portalName    = "org.freedesktop.portal.Desktop"
	portalPath    = "/org/freedesktop/portal/desktop"
	portalSC      = "org.freedesktop.portal.ScreenCast"
	portalRD      = "org.freedesktop.portal.RemoteDesktop"
	portalClip    = "org.freedesktop.portal.Clipboard"
	portalRequest = "org.freedesktop.portal.Request"
	portalSession = "org.freedesktop.portal.Session"
)

// Bits of the portal's properties and options.
const (
	sourceMonitor  = 1 // ScreenCast source types
	cursorEmbedded = 2 // ScreenCast cursor modes: drawn into the picture
	deviceKeyboard = 1 // RemoteDesktop device types
	devicePointer  = 2
	persistRevoked = 2 // persist_mode: until the user revokes it
)

// Portal is what the desktop portal offers on this desktop.
type Portal struct {
	// SourceTypes and CursorModes are ScreenCast's AvailableSourceTypes
	// and AvailableCursorModes.
	SourceTypes, CursorModes uint32
	ScreenCastVersion        uint32
	// RemoteDesktop says the portal has the RemoteDesktop interface at
	// all. The wlroots and Hyprland portals have ScreenCast only.
	RemoteDesktop bool
	// DeviceTypes is RemoteDesktop's AvailableDeviceTypes.
	DeviceTypes          uint32
	RemoteDesktopVersion uint32
	// Clipboard says the portal has the Clipboard interface, which a
	// remote desktop session can ask for.
	Clipboard bool
}

// Input says whether the portal can take keyboard or pointer input.
func (p Portal) Input() bool {
	return p.RemoteDesktop && p.DeviceTypes&(deviceKeyboard|devicePointer) != 0
}

// probeTimeout bounds reading the portal's properties. The first call may
// start the portal (D-Bus activation), which takes a moment.
const probeTimeout = 10 * time.Second

// HasPortal reads what the desktop portal offers: ScreenCast's
// AvailableSourceTypes and RemoteDesktop's AvailableDeviceTypes, among
// others. ok reports whether the portal can record a monitor.
func HasPortal(c *dbus.Conn) (p Portal, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	obj := c.Object(portalName, portalPath)
	prop := func(iface, name string) (uint32, error) {
		var v dbus.Variant
		if err := obj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, iface, name).Store(&v); err != nil {
			return 0, err
		}
		n, ok := v.Value().(uint32)
		if !ok {
			return 0, fmt.Errorf("%s.%s is %s", iface, name, v.Signature())
		}
		return n, nil
	}
	var err error
	if p.SourceTypes, err = prop(portalSC, "AvailableSourceTypes"); err != nil {
		return p, false
	}
	p.CursorModes, _ = prop(portalSC, "AvailableCursorModes")
	p.ScreenCastVersion, _ = prop(portalSC, "version")
	if p.DeviceTypes, err = prop(portalRD, "AvailableDeviceTypes"); err == nil {
		p.RemoteDesktop = true
		p.RemoteDesktopVersion, _ = prop(portalRD, "version")
	}
	if _, err := prop(portalClip, "version"); err == nil {
		p.Clipboard = true
	}
	return p, p.SourceTypes&sourceMonitor != 0
}

// ErrCancelled is the error of a portal request the user (or the portal)
// cancelled: someone at the host closed or denied the screen sharing
// dialog.
var ErrCancelled = errors.New("the screen sharing dialog on the host was cancelled or denied")

// ErrNoRemoteInput is the error of input on a portal without
// RemoteDesktop: such sessions are view only.
var ErrNoRemoteInput = errors.New("this compositor's portal offers no remote input")

// PortalSession is a running portal session with one recorded monitor:
// the one the user picked in the portal's dialog. Input sent through it
// reaches the whole desktop, when the portal offers remote input.
type PortalSession struct {
	busSession
	desktop dbus.BusObject
	session dbus.ObjectPath
	portal  Portal
	// rd says the session is a remote desktop one (input); devices are
	// the device types the user allowed.
	rd      bool
	devices uint32
	info    Stream
	token   string
	// remote is the PipeWire connection from the start, until PipeWire
	// hands it over.
	remote *os.File
	// clip is nil when the session has no clipboard.
	clip *clipboard
}

var handleSeq atomic.Uint64

// handleToken makes a token for a request or session handle: unique for
// this connection, and valid as an element of an object path.
func handleToken() string {
	return fmt.Sprintf("remohop%d", handleSeq.Add(1))
}

// handlePath is the object path the portal gives a request or session of
// this connection with token (kind "request" or "session").
func handlePath(c *dbus.Conn, kind, token string) dbus.ObjectPath {
	sender := ""
	if names := c.Names(); len(names) > 0 {
		sender = strings.ReplaceAll(strings.TrimPrefix(names[0], ":"), ".", "_")
	}
	return dbus.ObjectPath(portalPath + "/" + kind + "/" + sender + "/" + token)
}

// StartPortal starts a portal session that records one monitor, with
// keyboard and pointer input where the portal offers remote input.
// restoreToken, when not "", is the token an earlier session returned:
// the portal may then start without its dialog. The new session's token is
// RestoreToken; tokens are single use, so it replaces the old one.
//
// The dialog waits for the user, so ctx should allow time for that.
// Give each session a connection of its own and close it after the
// session.
func StartPortal(ctx context.Context, c *dbus.Conn, restoreToken string) (_ *PortalSession, err error) {
	p, ok := HasPortal(c)
	if !ok {
		return nil, errors.New("the desktop portal (org.freedesktop.portal.Desktop) offers no screen cast of a monitor on this desktop")
	}
	s := &PortalSession{desktop: c.Object(portalName, portalPath), portal: p, rd: p.Input()}
	s.start(c)
	defer func() {
		if err != nil {
			s.unwatch()
		}
	}()
	sessionToken := handleToken()
	s.session = handlePath(c, "session", sessionToken)
	for _, m := range [][]dbus.MatchOption{
		{dbus.WithMatchObjectPath(s.session), dbus.WithMatchInterface(portalSession), dbus.WithMatchMember("Closed")},
		{dbus.WithMatchInterface("org.freedesktop.DBus"), dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, portalName)},
		{dbus.WithMatchObjectPath(portalPath), dbus.WithMatchInterface(portalClip)},
	} {
		if err := s.match(ctx, m...); err != nil {
			return nil, fmt.Errorf("watch the desktop portal: %w", err)
		}
	}

	iface := portalSC
	if s.rd {
		iface = portalRD
	}
	res, err := s.request(ctx, "start a portal session", iface+".CreateSession",
		map[string]dbus.Variant{"session_handle_token": dbus.MakeVariant(sessionToken)})
	if err != nil {
		return nil, err
	}
	// The session handle is a string in older portals, an object path in
	// newer ones; both name the path the token gave.
	switch h := res["session_handle"].Value().(type) {
	case string:
		s.session = dbus.ObjectPath(h)
	case dbus.ObjectPath:
		s.session = h
	}
	defer func() {
		if err != nil {
			s.closeSession()
		}
	}()

	// The restore token goes with the devices in a remote desktop
	// session (the portal refuses it in SelectSources there), and with
	// the sources in a screen cast. Portals before ScreenCast version 4
	// and RemoteDesktop version 2 know neither.
	persist := map[string]dbus.Variant{"persist_mode": dbus.MakeVariant(uint32(persistRevoked))}
	if restoreToken != "" {
		persist["restore_token"] = dbus.MakeVariant(restoreToken)
	}
	if s.rd {
		opts := map[string]dbus.Variant{"types": dbus.MakeVariant(p.DeviceTypes & (deviceKeyboard | devicePointer))}
		if p.RemoteDesktopVersion >= 2 {
			for k, v := range persist {
				opts[k] = v
			}
		}
		if _, err := s.request(ctx, "choose the input devices", portalRD+".SelectDevices", opts, s.session); err != nil {
			return nil, err
		}
	}
	opts := map[string]dbus.Variant{"types": dbus.MakeVariant(uint32(sourceMonitor)), "multiple": dbus.MakeVariant(false)}
	if p.CursorModes&cursorEmbedded != 0 {
		opts["cursor_mode"] = dbus.MakeVariant(uint32(cursorEmbedded))
	}
	if !s.rd && p.ScreenCastVersion >= 4 {
		for k, v := range persist {
			opts[k] = v
		}
	}
	if _, err := s.request(ctx, "choose the monitor", portalSC+".SelectSources", opts, s.session); err != nil {
		return nil, err
	}
	if s.rd && p.Clipboard {
		// Asked before Start; the start's results say whether the user
		// allowed it.
		if err := s.desktop.CallWithContext(ctx, portalClip+".RequestClipboard", 0, s.session, map[string]dbus.Variant{}).Err; err != nil {
			p.Clipboard = false
		}
	}

	res, err = s.request(ctx, "start sharing the screen", iface+".Start", map[string]dbus.Variant{}, s.session, "")
	if err != nil {
		return nil, err
	}
	var streams []struct {
		Node  uint32
		Props map[string]dbus.Variant
	}
	if v, ok := res["streams"]; ok {
		if err := v.Store(&streams); err != nil {
			return nil, fmt.Errorf("read the portal's streams: %w", err)
		}
	}
	if len(streams) == 0 {
		return nil, errors.New("the desktop portal started no screen stream")
	}
	st := streams[0]
	s.info.Node = st.Node
	s.info.X, s.info.Y = pair(st.Props["position"])
	s.info.Width, s.info.Height = pair(st.Props["size"])
	s.token, _ = res["restore_token"].Value().(string)
	if s.rd {
		s.devices = p.DeviceTypes & (deviceKeyboard | devicePointer)
		if d, ok := res["devices"].Value().(uint32); ok {
			s.devices = d
		}
		if on, _ := res["clipboard_enabled"].Value().(bool); on && p.Clipboard {
			s.clip = &clipboard{
				call: func(ctx context.Context, method string, args ...any) *dbus.Call {
					return s.desktop.CallWithContext(ctx, portalClip+"."+method, 0, append([]any{s.session}, args...)...)
				},
				ownerKey: "session_is_owner", typesKey: "mime_types",
			}
		}
	}
	if s.remote, err = s.openRemote(ctx); err != nil {
		return nil, err
	}
	go s.watch()
	return s, nil
}

// request makes a portal call that answers through a Request object and
// waits for its Response: the results, or an error that says what
// happened. opts are the call's options, which come after args.
func (s *PortalSession) request(ctx context.Context, what, method string, opts map[string]dbus.Variant, args ...any) (map[string]dbus.Variant, error) {
	token := handleToken()
	want := handlePath(s.c, "request", token)
	m := []dbus.MatchOption{dbus.WithMatchObjectPath(want), dbus.WithMatchInterface(portalRequest), dbus.WithMatchMember("Response")}
	if err := s.c.AddMatchSignalContext(ctx, m...); err != nil {
		return nil, fmt.Errorf("%s: watch the desktop portal: %w", what, err)
	}
	defer s.c.RemoveMatchSignal(m...)
	opts["handle_token"] = dbus.MakeVariant(token)
	var handle dbus.ObjectPath
	if err := s.desktop.CallWithContext(ctx, method, 0, append(args, opts)...).Store(&handle); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if handle != want {
		// A portal older than the handle token convention.
		old := []dbus.MatchOption{dbus.WithMatchObjectPath(handle), dbus.WithMatchInterface(portalRequest), dbus.WithMatchMember("Response")}
		if err := s.c.AddMatchSignalContext(ctx, old...); err == nil {
			defer s.c.RemoveMatchSignal(old...)
		}
	}
	for {
		select {
		case <-ctx.Done():
			// Takes the dialog away, if one is showing.
			cctx, cancel := context.WithTimeout(context.Background(), callTimeout)
			s.c.Object(portalName, handle).CallWithContext(cctx, portalRequest+".Close", 0)
			cancel()
			return nil, fmt.Errorf("%s: no answer from the desktop portal: %w", what, ctx.Err())
		case sg, ok := <-s.sig:
			if !ok {
				return nil, errors.New("the session bus connection closed")
			}
			if end := s.ending(sg); end != nil {
				return nil, end
			}
			if sg.Name != portalRequest+".Response" || (sg.Path != want && sg.Path != handle) || len(sg.Body) != 2 {
				continue
			}
			code, _ := sg.Body[0].(uint32)
			results, _ := sg.Body[1].(map[string]dbus.Variant)
			switch code {
			case 0:
				return results, nil
			case 1:
				return nil, fmt.Errorf("%s: %w", what, ErrCancelled)
			default:
				return nil, fmt.Errorf("%s: the desktop portal ended the request (response %d)", what, code)
			}
		}
	}
}

// openRemote asks the portal for a connection to PipeWire that can read
// the session's stream.
func (s *PortalSession) openRemote(ctx context.Context) (*os.File, error) {
	var fd dbus.UnixFD
	if err := s.desktop.CallWithContext(ctx, portalSC+".OpenPipeWireRemote", 0, s.session, map[string]dbus.Variant{}).Store(&fd); err != nil {
		return nil, fmt.Errorf("open the portal's PipeWire connection: %w", err)
	}
	// Descriptors that come over the bus are inherited by every program
	// this process starts unless marked; the pipeline gets its own copy.
	syscall.CloseOnExec(int(fd))
	return os.NewFile(uintptr(fd), "pipewire"), nil
}

// PipeWire returns a connection to PipeWire through which the session's
// stream can be read; the caller closes it. The first call hands over the
// one opened at the start; later calls open another, since a PipeWire
// connection serves one client and each pipeline needs its own.
func (s *PortalSession) PipeWire(ctx context.Context) (*os.File, error) {
	if err := s.alive(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	f := s.remote
	s.remote = nil
	s.mu.Unlock()
	if f != nil {
		return f, nil
	}
	return s.openRemote(ctx)
}

// ending says whether a signal ends this session, and why.
func (s *PortalSession) ending(sg *dbus.Signal) error {
	switch {
	case sg.Path == s.session && sg.Name == portalSession+".Closed":
		return ErrEnded
	case sg.Name == "org.freedesktop.DBus.NameOwnerChanged" && len(sg.Body) == 3:
		if name, _ := sg.Body[0].(string); name == portalName {
			if owner, _ := sg.Body[2].(string); owner == "" {
				return errors.New("the desktop portal went away")
			}
		}
	}
	return nil
}

func (s *PortalSession) watch() {
	for {
		select {
		case <-s.done:
			return
		case sg, ok := <-s.sig:
			if !ok {
				s.end(errors.New("the session bus connection closed"))
				return
			}
			if s.clipSignal(sg) {
				continue
			}
			if err := s.ending(sg); err != nil {
				s.end(err)
				return
			}
		}
	}
}

// clipSignal serves the clipboard signals of this session; it reports
// whether sg was one.
func (s *PortalSession) clipSignal(sg *dbus.Signal) bool {
	if sg.Path != portalPath || !strings.HasPrefix(sg.Name, portalClip+".") || len(sg.Body) == 0 {
		return false
	}
	if h, _ := sg.Body[0].(dbus.ObjectPath); h != s.session || s.clip == nil {
		return true
	}
	switch sg.Name {
	case portalClip + ".SelectionTransfer":
		if len(sg.Body) == 3 {
			if serial, ok := sg.Body[2].(uint32); ok {
				s.clip.transfer(serial)
			}
		}
	case portalClip + ".SelectionOwnerChanged":
		if len(sg.Body) == 2 {
			opts, _ := sg.Body[1].(map[string]dbus.Variant)
			s.clip.ownerChanged(opts)
		}
	}
	return true
}

// Stream is the recorded monitor.
func (s *PortalSession) Stream() Stream { return s.info }

// RestoreToken is the token a later session can pass to StartPortal to
// skip the dialog, or "" when the portal gave none. Keep it secret: it
// lets this user's programs share the screen without asking.
func (s *PortalSession) RestoreToken() string { return s.token }

// InputError says why the session takes no input, or nil when it does.
func (s *PortalSession) InputError() error {
	switch {
	case !s.rd:
		return ErrNoRemoteInput
	case s.devices&(deviceKeyboard|devicePointer) == 0:
		return errors.New("the screen sharing dialog on the host allowed no remote input")
	}
	return nil
}

// closeSession ends the session in the portal.
func (s *PortalSession) closeSession() error {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	return s.c.Object(portalName, s.session).CallWithContext(ctx, portalSession+".Close", 0).Err
}

// Close stops the session. It is safe to call more than once and after
// the desktop ended the session.
func (s *PortalSession) Close() error {
	s.mu.Lock()
	if s.remote != nil {
		s.remote.Close()
		s.remote = nil
	}
	s.mu.Unlock()
	select {
	case <-s.done:
		return nil
	default:
	}
	s.end(nil)
	return s.closeSession()
}

// notify sends input through the RemoteDesktop interface; device is the
// device type the input needs.
func (s *PortalSession) notify(device uint32, method string, args ...any) error {
	if err := s.alive(); err != nil {
		return err
	}
	if err := s.InputError(); err != nil {
		return err
	}
	if s.devices&device == 0 {
		what := "keyboard"
		if device == devicePointer {
			what = "pointer"
		}
		return fmt.Errorf("the screen sharing dialog on the host did not allow the %s", what)
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	args = append([]any{s.session, map[string]dbus.Variant{}}, args...)
	if err := s.desktop.CallWithContext(ctx, portalRD+"."+method, 0, args...).Err; err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	return nil
}

// Pointer moves the pointer to x, y in the recorded stream's coordinates
// (0, 0 is its top left corner).
func (s *PortalSession) Pointer(x, y float64) error {
	if math.IsNaN(x) || math.IsNaN(y) {
		return errors.New("pointer position is not a number")
	}
	return s.notify(devicePointer, "NotifyPointerMotionAbsolute", s.info.Node, x, y)
}

// PointerBy moves the pointer by dx, dy pixels (a pointer the viewer has
// locked).
func (s *PortalSession) PointerBy(dx, dy float64) error {
	if math.IsNaN(dx) || math.IsNaN(dy) {
		return errors.New("pointer movement is not a number")
	}
	return s.notify(devicePointer, "NotifyPointerMotion", dx, dy)
}

// Button presses or releases an evdev pointer button (BtnLeft, ...).
func (s *PortalSession) Button(code int32, down bool) error {
	return s.notify(devicePointer, "NotifyPointerButton", code, state(down))
}

// Wheel turns the wheel by steps notches on axis (AxisVert, AxisHoriz);
// positive steps scroll down or right.
func (s *PortalSession) Wheel(axis uint32, steps int32) error {
	if steps == 0 {
		return nil
	}
	return s.notify(devicePointer, "NotifyPointerAxisDiscrete", axis, steps)
}

// Key presses or releases a key by its evdev code; the desktop's keyboard
// layout decides what it types.
func (s *PortalSession) Key(code uint32, down bool) error {
	return s.notify(deviceKeyboard, "NotifyKeyboardKeycode", int32(code), state(down))
}

// Keysym presses or releases the key that types sym in the desktop's
// layout.
func (s *PortalSession) Keysym(sym uint32, down bool) error {
	return s.notify(deviceKeyboard, "NotifyKeyboardKeysym", int32(sym), state(down))
}

// state is a key or button state as the portal takes it.
func state(down bool) uint32 {
	if down {
		return 1
	}
	return 0
}

// errNoClipboard is the error of the clipboard on a portal session
// without one.
var errNoClipboard = errors.New("this compositor's portal offers no clipboard to the remote desktop session, so characters the keyboard layout lacks cannot be pasted")

// SetClipboard makes text the desktop's clipboard, as
// MutterSession.SetClipboard does, where the portal offers a clipboard.
func (s *PortalSession) SetClipboard(ctx context.Context, text string) (<-chan struct{}, error) {
	if err := s.alive(); err != nil {
		return nil, err
	}
	if s.clip == nil {
		return nil, errNoClipboard
	}
	return s.clip.set(ctx, text)
}

// Clipboard reads the desktop's clipboard as text, where the portal
// offers a clipboard.
func (s *PortalSession) Clipboard(ctx context.Context) (string, error) {
	if err := s.alive(); err != nil {
		return "", err
	}
	if s.clip == nil {
		return "", errNoClipboard
	}
	return s.clip.read(ctx)
}
