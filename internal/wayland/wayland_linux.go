package wayland

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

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

// busSession is what the sessions of both backends share: the signals
// they watch on their bus connection, and how they ended.
type busSession struct {
	c       *dbus.Conn
	sig     chan *dbus.Signal
	matches [][]dbus.MatchOption
	done    chan struct{}
	endOnce sync.Once
	mu      sync.Mutex // guards err, and fields of the session that embeds it
	err     error
}

// start makes the session receive the signals of its connection.
func (b *busSession) start(c *dbus.Conn) {
	b.c, b.sig, b.done = c, make(chan *dbus.Signal, 32), make(chan struct{})
	c.Signal(b.sig)
}

// match adds a match rule for signals the session needs.
func (b *busSession) match(ctx context.Context, m ...dbus.MatchOption) error {
	if err := b.c.AddMatchSignalContext(ctx, m...); err != nil {
		return err
	}
	b.matches = append(b.matches, m)
	return nil
}

func (b *busSession) end(err error) {
	b.endOnce.Do(func() {
		b.mu.Lock()
		b.err = err
		b.mu.Unlock()
		b.unwatch()
		close(b.done)
	})
}

// unwatch removes the session's signal channel and match rules from the
// connection.
func (b *busSession) unwatch() {
	b.c.RemoveSignal(b.sig)
	for _, m := range b.matches {
		b.c.RemoveMatchSignal(m...)
	}
}

// Done is closed when the session ends; Err then says why (nil after
// Close).
func (b *busSession) Done() <-chan struct{} { return b.done }

// Err is why the session ended, or nil while it runs or after Close.
func (b *busSession) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}

// alive fails once the session has ended.
func (b *busSession) alive() error {
	select {
	case <-b.done:
		if err := b.Err(); err != nil {
			return err
		}
		return errors.New("the remote desktop session is closed")
	default:
		return nil
	}
}
