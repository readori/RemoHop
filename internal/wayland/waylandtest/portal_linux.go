package waylandtest

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// The portal's names, as in internal/wayland.
const (
	portalName = "org.freedesktop.portal.Desktop"
	portalPath = "/org/freedesktop/portal/desktop"
	portalSC   = "org.freedesktop.portal.ScreenCast"
	portalRD   = "org.freedesktop.portal.RemoteDesktop"
	portalClip = "org.freedesktop.portal.Clipboard"
)

// FakePortal is a desktop portal (org.freedesktop.portal.Desktop) on a
// desktop's private bus. It answers the screen cast and remote desktop
// handshake as xdg-desktop-portal does, as if someone at the desktop
// confirmed the dialog (or cancelled it, with Respond), and records the
// calls it gets. Set its fields before Serve.
type FakePortal struct {
	// RemoteDesktop offers the RemoteDesktop interface with a keyboard
	// and a pointer. Without it the portal has ScreenCast only, as the
	// wlroots and Hyprland portals do.
	RemoteDesktop bool
	// Clipboard offers the Clipboard interface to remote desktop
	// sessions.
	Clipboard bool
	// WindowsOnly makes ScreenCast offer windows and no monitor.
	WindowsOnly bool
	// Node, X, Y, Width and Height are the stream Start returns.
	Node                uint32
	X, Y, Width, Height int32
	// Respond is the response code of Start: 0 when the user allowed the
	// sharing, 1 when they cancelled the dialog.
	Respond uint32
	// PipeWire, when set, opens the connection OpenPipeWireRemote hands
	// over (a connection to a real PipeWire). Otherwise it hands over one
	// end of a socket pair.
	PipeWire func() (*os.File, error)

	conn    *dbus.Conn
	mu      sync.Mutex
	calls   []string
	tokens  []string // restore tokens the client sent
	issued  int
	session dbus.ObjectPath // the newest
	pasted  []string
	writes  map[uint32]*os.File
	serial  uint32
	keep    []*os.File // our ends of what was handed over
}

// Serve exports the portal on d's bus until the test ends.
func (f *FakePortal) Serve(t testing.TB, d *Desktop) {
	t.Helper()
	c, err := dbus.Connect(d.Address())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c.Close()
		f.mu.Lock()
		for _, k := range f.keep {
			k.Close()
		}
		f.mu.Unlock()
	})
	f.conn = c
	f.writes = map[uint32]*os.File{}
	sc := map[string]any{
		"CreateSession": f.createSession("ScreenCast"),
		"SelectSources": func(sender dbus.Sender, session dbus.ObjectPath, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
			f.log("SelectSources types=%v multiple=%v cursor_mode=%v persist_mode=%v", opts["types"].Value(), opts["multiple"].Value(),
				opts["cursor_mode"].Value(), opts["persist_mode"].Value())
			f.noteToken(opts)
			return f.respond(sender, opts, 0, map[string]dbus.Variant{}), nil
		},
		"Start": f.start("ScreenCast"),
		"OpenPipeWireRemote": func(session dbus.ObjectPath, opts map[string]dbus.Variant) (dbus.UnixFD, *dbus.Error) {
			f.log("OpenPipeWireRemote")
			var file *os.File
			if f.PipeWire != nil {
				var err error
				if file, err = f.PipeWire(); err != nil {
					return 0, dbus.MakeFailedError(err)
				}
			} else {
				fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
				if err != nil {
					return 0, dbus.MakeFailedError(err)
				}
				file = os.NewFile(uintptr(fds[0]), "remote")
				f.hold(os.NewFile(uintptr(fds[1]), "peer"))
			}
			f.hold(file)
			return dbus.UnixFD(file.Fd()), nil
		},
	}
	export := func(methods map[string]any, iface string) {
		if err := c.ExportMethodTable(methods, portalPath, iface); err != nil {
			t.Fatal(err)
		}
	}
	export(sc, portalSC)
	if f.RemoteDesktop {
		export(map[string]any{
			"CreateSession": f.createSession("RemoteDesktop"),
			"SelectDevices": func(sender dbus.Sender, session dbus.ObjectPath, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
				f.log("SelectDevices types=%v persist_mode=%v", opts["types"].Value(), opts["persist_mode"].Value())
				f.noteToken(opts)
				return f.respond(sender, opts, 0, map[string]dbus.Variant{}), nil
			},
			"Start": f.start("RemoteDesktop"),
			"NotifyPointerMotionAbsolute": func(_ dbus.ObjectPath, _ map[string]dbus.Variant, stream uint32, x, y float64) *dbus.Error {
				return f.input("PointerMotionAbsolute %d %v %v", stream, x, y)
			},
			"NotifyPointerMotion": func(_ dbus.ObjectPath, _ map[string]dbus.Variant, dx, dy float64) *dbus.Error {
				return f.input("PointerMotion %v %v", dx, dy)
			},
			"NotifyPointerButton": func(_ dbus.ObjectPath, _ map[string]dbus.Variant, button int32, state uint32) *dbus.Error {
				return f.input("PointerButton %#x %d", button, state)
			},
			"NotifyPointerAxisDiscrete": func(_ dbus.ObjectPath, _ map[string]dbus.Variant, axis uint32, steps int32) *dbus.Error {
				return f.input("PointerAxisDiscrete %d %d", axis, steps)
			},
			"NotifyKeyboardKeycode": func(_ dbus.ObjectPath, _ map[string]dbus.Variant, code int32, state uint32) *dbus.Error {
				return f.input("KeyboardKeycode %d %d", code, state)
			},
			"NotifyKeyboardKeysym": func(_ dbus.ObjectPath, _ map[string]dbus.Variant, sym int32, state uint32) *dbus.Error {
				return f.input("KeyboardKeysym %#x %d", sym, state)
			},
		}, portalRD)
	}
	if f.Clipboard {
		export(f.clipboard(), portalClip)
	}
	export(map[string]any{"Get": f.property}, "org.freedesktop.DBus.Properties")
	if r, err := c.RequestName(portalName, dbus.NameFlagDoNotQueue); err != nil || r != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("own %s: %v %v", portalName, r, err)
	}
}

// property answers Properties.Get for the portal's interfaces.
func (f *FakePortal) property(iface, name string) (dbus.Variant, *dbus.Error) {
	sources := uint32(1 | 2) // monitors and windows
	if f.WindowsOnly {
		sources = 2
	}
	props := map[string]map[string]uint32{
		portalSC: {"AvailableSourceTypes": sources, "AvailableCursorModes": 1 | 2 | 4, "version": 5},
	}
	if f.RemoteDesktop {
		props[portalRD] = map[string]uint32{"AvailableDeviceTypes": 1 | 2 | 4, "version": 2}
	}
	if f.Clipboard {
		props[portalClip] = map[string]uint32{"version": 1}
	}
	if v, ok := props[iface][name]; ok {
		return dbus.MakeVariant(v), nil
	}
	return dbus.Variant{}, dbus.NewError("org.freedesktop.DBus.Error.UnknownProperty", []any{iface + "." + name})
}

// handle is the path of a request or session of sender with the token in
// opts[key].
func handle(sender dbus.Sender, kind string, opts map[string]dbus.Variant, key string) dbus.ObjectPath {
	token, _ := opts[key].Value().(string)
	s := strings.ReplaceAll(strings.TrimPrefix(string(sender), ":"), ".", "_")
	return dbus.ObjectPath(portalPath + "/" + kind + "/" + s + "/" + token)
}

// respond answers a request: its Response signal comes right away, from
// another goroutine, so it may reach the client before the call's reply,
// as it can from a real portal.
func (f *FakePortal) respond(sender dbus.Sender, opts map[string]dbus.Variant, code uint32, results map[string]dbus.Variant) dbus.ObjectPath {
	req := handle(sender, "request", opts, "handle_token")
	go f.conn.Emit(req, "org.freedesktop.portal.Request.Response", code, results)
	return req
}

func (f *FakePortal) createSession(iface string) func(dbus.Sender, map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	return func(sender dbus.Sender, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
		f.log("%s.CreateSession", iface)
		session := handle(sender, "session", opts, "session_handle_token")
		f.mu.Lock()
		f.session = session
		f.mu.Unlock()
		f.conn.ExportMethodTable(map[string]any{"Close": func() *dbus.Error {
			f.log("Session.Close")
			return nil
		}}, session, "org.freedesktop.portal.Session")
		return f.respond(sender, opts, 0, map[string]dbus.Variant{"session_handle": dbus.MakeVariant(string(session))}), nil
	}
}

func (f *FakePortal) start(iface string) func(dbus.Sender, dbus.ObjectPath, string, map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	return func(sender dbus.Sender, session dbus.ObjectPath, parent string, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
		f.log("%s.Start", iface)
		if f.Respond != 0 {
			return f.respond(sender, opts, f.Respond, map[string]dbus.Variant{}), nil
		}
		type pair struct{ A, B int32 }
		streams := []struct {
			Node  uint32
			Props map[string]dbus.Variant
		}{{f.Node, map[string]dbus.Variant{
			"position":    dbus.MakeVariant(pair{f.X, f.Y}),
			"size":        dbus.MakeVariant(pair{f.Width, f.Height}),
			"source_type": dbus.MakeVariant(uint32(1)),
		}}}
		f.mu.Lock()
		f.issued++
		token := fmt.Sprintf("fake-restore-token-%d", f.issued)
		f.mu.Unlock()
		res := map[string]dbus.Variant{"streams": dbus.MakeVariant(streams), "restore_token": dbus.MakeVariant(token)}
		if iface == "RemoteDesktop" {
			res["devices"] = dbus.MakeVariant(uint32(1 | 2))
			res["clipboard_enabled"] = dbus.MakeVariant(f.Clipboard)
		}
		return f.respond(sender, opts, 0, res), nil
	}
}

// clipboard is the Clipboard interface. When the client offers text, a
// program pastes it at once: the portal asks for it (SelectionTransfer)
// and records what the client wrote (Pasted).
func (f *FakePortal) clipboard() map[string]any {
	return map[string]any{
		"RequestClipboard": func(session dbus.ObjectPath, _ map[string]dbus.Variant) *dbus.Error {
			f.log("RequestClipboard")
			return nil
		},
		"SetSelection": func(session dbus.ObjectPath, opts map[string]dbus.Variant) *dbus.Error {
			types, _ := opts["mime_types"].Value().([]string)
			if len(types) == 0 {
				return dbus.MakeFailedError(fmt.Errorf("no mime_types"))
			}
			f.mu.Lock()
			f.serial++
			serial := f.serial
			f.mu.Unlock()
			go func() {
				f.conn.Emit(portalPath, portalClip+".SelectionOwnerChanged", session,
					map[string]dbus.Variant{"mime_types": dbus.MakeVariant(types), "session_is_owner": dbus.MakeVariant(true)})
				f.conn.Emit(portalPath, portalClip+".SelectionTransfer", session, types[0], serial)
			}()
			return nil
		},
		"SelectionWrite": func(session dbus.ObjectPath, serial uint32) (dbus.UnixFD, *dbus.Error) {
			r, w, err := os.Pipe()
			if err != nil {
				return 0, dbus.MakeFailedError(err)
			}
			f.mu.Lock()
			f.writes[serial] = r
			f.mu.Unlock()
			f.hold(w)
			return dbus.UnixFD(w.Fd()), nil
		},
		"SelectionWriteDone": func(session dbus.ObjectPath, serial uint32, ok bool) *dbus.Error {
			f.mu.Lock()
			r := f.writes[serial]
			delete(f.writes, serial)
			f.mu.Unlock()
			if r == nil || !ok {
				return nil
			}
			// The client wrote and closed its end; ours is kept, so read
			// what is there without waiting for the end.
			r.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			buf := make([]byte, 64<<10)
			n, _ := r.Read(buf)
			r.Close()
			f.mu.Lock()
			f.pasted = append(f.pasted, string(buf[:n]))
			f.mu.Unlock()
			return nil
		},
		"SelectionRead": func(session dbus.ObjectPath, mime string) (dbus.UnixFD, *dbus.Error) {
			return 0, dbus.MakeFailedError(fmt.Errorf("the clipboard is empty"))
		},
	}
}

func (f *FakePortal) hold(file *os.File) {
	f.mu.Lock()
	f.keep = append(f.keep, file)
	f.mu.Unlock()
}

func (f *FakePortal) noteToken(opts map[string]dbus.Variant) {
	if tok, ok := opts["restore_token"].Value().(string); ok {
		f.mu.Lock()
		f.tokens = append(f.tokens, tok)
		f.mu.Unlock()
	}
}

func (f *FakePortal) log(format string, a ...any) {
	f.mu.Lock()
	f.calls = append(f.calls, fmt.Sprintf(format, a...))
	f.mu.Unlock()
}

func (f *FakePortal) input(format string, a ...any) *dbus.Error {
	f.log(format, a...)
	return nil
}

// Calls returns the calls the portal got since the last Calls, one line
// each ("RemoteDesktop.CreateSession", "PointerButton 0x110 1", ...).
func (f *FakePortal) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

// Tokens are the restore tokens the client sent, in order.
func (f *FakePortal) Tokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.tokens...)
}

// Issued is the restore token of the newest Start, "" before one.
func (f *FakePortal) Issued() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.issued == 0 {
		return ""
	}
	return fmt.Sprintf("fake-restore-token-%d", f.issued)
}

// Pasted is the text programs read from the client's clipboard offers.
func (f *FakePortal) Pasted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.pasted...)
}

// EndSession closes the newest session as the desktop does when the user
// stops the sharing.
func (f *FakePortal) EndSession() error {
	f.mu.Lock()
	s := f.session
	f.mu.Unlock()
	return f.conn.Emit(s, "org.freedesktop.portal.Session.Closed", map[string]dbus.Variant{})
}
