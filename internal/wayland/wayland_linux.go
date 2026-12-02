package wayland

import (
	"fmt"
	"os"

	"github.com/godbus/dbus/v5"
)

// Monitor is one of the desktop's monitors as the compositor lays them out.
type Monitor struct {
	// Connector names the monitor ("eDP-1", "HDMI-1"); a recording of one
	// monitor asks for it by this name.
	Connector string
	// X and Y are the monitor's position in the desktop's layout.
	X, Y int
	// Width and Height are the monitor's current mode in pixels, turned
	// as the monitor is (a portrait monitor is taller than wide).
	Width, Height int
	// Scale is the monitor's scale factor (1, 1.25, 2, ...).
	Scale   float64
	Primary bool
}

// Stream is one recorded area: the PipeWire node that carries its picture,
// and where it lies on the desktop.
type Stream struct {
	Node                uint32
	X, Y, Width, Height int
}

// Evdev pointer buttons, as Button takes them (linux/input-event-codes.h).
const (
	BtnLeft   int32  = 0x110
	BtnRight  int32  = 0x111
	BtnMiddle int32  = 0x112
	BtnSide   int32  = 0x113 // back
	BtnExtra  int32  = 0x114 // forward
	AxisVert  uint32 = 0
	AxisHoriz uint32 = 1
)

// SessionBus connects to the logged-in user's session bus:
// $DBUS_SESSION_BUS_ADDRESS, else the user bus socket in
// /run/user/<uid>/bus. A host started from ssh or a system unit often has
// no variable although the desktop's bus is there. The connection is the
// caller's own; Close ends it.
func SessionBus() (*dbus.Conn, error) {
	if a := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); a != "" {
		return connect(a)
	}
	p := fmt.Sprintf("/run/user/%d/bus", os.Getuid())
	if _, err := os.Stat(p); err != nil {
		return nil, fmt.Errorf("no session bus: DBUS_SESSION_BUS_ADDRESS is not set and %s does not exist", p)
	}
	return connect("unix:path=" + p)
}

func connect(addr string) (*dbus.Conn, error) {
	c, err := dbus.Connect(addr)
	if err != nil {
		return nil, fmt.Errorf("connect to the session bus: %w", err)
	}
	return c, nil
}

// hasName reports whether a service owns name on the bus.
func hasName(c *dbus.Conn, name string) bool {
	var has bool
	err := c.BusObject().Call("org.freedesktop.DBus.NameHasOwner", 0, name).Store(&has)
	return err == nil && has
}
