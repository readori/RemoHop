package wayland

import (
	"context"
	"errors"
	"fmt"
	"image"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	mutterRD = "org.gnome.Mutter.RemoteDesktop"
	mutterSC = "org.gnome.Mutter.ScreenCast"
	mutterDC = "org.gnome.Mutter.DisplayConfig"
)

// HasMutter reports whether GNOME's compositor offers its screen cast and
// remote desktop API on the bus.
func HasMutter(c *dbus.Conn) bool {
	return hasName(c, mutterSC) && hasName(c, mutterRD)
}

// The shapes of DisplayConfig.GetCurrentState's reply.
type (
	dcSpec struct{ Connector, Vendor, Product, Serial string }
	dcMode struct {
		ID                 string
		Width, Height      int32
		Refresh, Preferred float64
		Scales             []float64
		Props              map[string]dbus.Variant
	}
	dcMonitor struct {
		Spec  dcSpec
		Modes []dcMode
		Props map[string]dbus.Variant
	}
	dcLogical struct {
		X, Y      int32
		Scale     float64
		Transform uint32
		Primary   bool
		Monitors  []dcSpec
		Props     map[string]dbus.Variant
	}
)

// MutterMonitors lists the desktop's monitors left to right, then top to
// bottom. A mirrored logical monitor (several connectors showing the same
// picture) is listed once, by its first connector.
func MutterMonitors(ctx context.Context, c *dbus.Conn) ([]Monitor, error) {
	var (
		serial  uint32
		mons    []dcMonitor
		logical []dcLogical
		props   map[string]dbus.Variant
	)
	err := c.Object(mutterDC, "/org/gnome/Mutter/DisplayConfig").CallWithContext(ctx, mutterDC+".GetCurrentState", 0).
		Store(&serial, &mons, &logical, &props)
	if err != nil {
		return nil, fmt.Errorf("list the monitors: %w", err)
	}
	return monitorsFrom(mons, logical), nil
}

func monitorsFrom(mons []dcMonitor, logical []dcLogical) []Monitor {
	current := map[string]dcMode{}
	for _, m := range mons {
		for _, md := range m.Modes {
			if v, ok := md.Props["is-current"]; ok {
				if b, _ := v.Value().(bool); b {
					current[m.Spec.Connector] = md
				}
			}
		}
	}
	var out []Monitor
	for _, l := range logical {
		if len(l.Monitors) == 0 {
			continue
		}
		conn := l.Monitors[0].Connector
		m := Monitor{Connector: conn, X: int(l.X), Y: int(l.Y), Scale: l.Scale, Primary: l.Primary}
		if md, ok := current[conn]; ok {
			m.Width, m.Height = int(md.Width), int(md.Height)
		}
		// Transforms 1, 3, 5 and 7 turn the monitor by 90 or 270 degrees.
		if l.Transform%2 == 1 {
			m.Width, m.Height = m.Height, m.Width
		}
		out = append(out, m)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].X != out[j].X {
			return out[i].X < out[j].X
		}
		return out[i].Y < out[j].Y
	})
	return out
}

// Capture says what a Mutter session records.
type Capture struct {
	// Connector is the monitor to record; "" records the primary one.
	// It is ignored when Area is set.
	Connector string
	// Area, when not empty, records that part of the desktop instead,
	// in the layout's coordinates: several monitors in one picture.
	Area image.Rectangle
	// Cursor draws the pointer into the picture.
	Cursor bool
}

// MutterSession is a running Mutter remote desktop session with one
// recorded stream. Input sent through it reaches the whole desktop.
type MutterSession struct {
	c       *dbus.Conn
	rd      dbus.BusObject
	stream  dbus.ObjectPath
	info    Stream
	sig     chan *dbus.Signal
	done    chan struct{}
	endOnce sync.Once
	mu      sync.Mutex
	err     error
	matches [][]dbus.MatchOption
	clip    clipboard
}

// ErrEnded is the error of a session the desktop ended: the user stopped
// the screen sharing from GNOME's indicator, or logged out.
var ErrEnded = errors.New("the screen sharing was stopped on the host")

// StartMutter starts a remote desktop session that records what cap
// asks for, and waits until its PipeWire stream is there. GNOME shows its
// screen sharing indicator while the session runs.
//
// Give each session a connection of its own and close it after the
// session: Mutter refuses to stop a session that never started, so what a
// failed start left behind in the compositor ends only with the connection.
func StartMutter(ctx context.Context, c *dbus.Conn, cap Capture) (s *MutterSession, err error) {
	s = &MutterSession{c: c, sig: make(chan *dbus.Signal, 16), done: make(chan struct{})}
	c.Signal(s.sig)
	defer func() {
		if err != nil {
			s.unwatch()
		}
	}()
	for _, m := range [][]dbus.MatchOption{
		{dbus.WithMatchInterface(mutterSC + ".Stream")},
		{dbus.WithMatchInterface(mutterRD + ".Session")},
		{dbus.WithMatchInterface("org.freedesktop.DBus"), dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, mutterRD)},
	} {
		if err := c.AddMatchSignalContext(ctx, m...); err != nil {
			return nil, fmt.Errorf("watch the compositor: %w", err)
		}
		s.matches = append(s.matches, m)
	}

	var rdPath dbus.ObjectPath
	if err := c.Object(mutterRD, "/org/gnome/Mutter/RemoteDesktop").CallWithContext(ctx, mutterRD+".CreateSession", 0).Store(&rdPath); err != nil {
		return nil, fmt.Errorf("start a remote desktop session: %w", err)
	}
	s.rd = c.Object(mutterRD, rdPath)
	started := false
	defer func() {
		if err != nil {
			if started {
				s.rd.Call(mutterRD+".Session.Stop", 0)
			}
		}
	}()
	id, err := s.rd.GetProperty(mutterRD + ".Session.SessionId")
	if err != nil {
		return nil, fmt.Errorf("start a remote desktop session: %w", err)
	}
	var scPath dbus.ObjectPath
	if err := c.Object(mutterSC, "/org/gnome/Mutter/ScreenCast").CallWithContext(ctx, mutterSC+".CreateSession", 0,
		map[string]dbus.Variant{"remote-desktop-session-id": id}).Store(&scPath); err != nil {
		return nil, fmt.Errorf("start a screen cast: %w", err)
	}
	mode := uint32(0) // hidden
	if cap.Cursor {
		mode = 1 // drawn into the picture
	}
	props := map[string]dbus.Variant{"cursor-mode": dbus.MakeVariant(mode)}
	sc := c.Object(mutterSC, scPath)
	if !cap.Area.Empty() {
		a := cap.Area
		err = sc.CallWithContext(ctx, mutterSC+".Session.RecordArea", 0, int32(a.Min.X), int32(a.Min.Y), int32(a.Dx()), int32(a.Dy()), props).Store(&s.stream)
	} else {
		err = sc.CallWithContext(ctx, mutterSC+".Session.RecordMonitor", 0, cap.Connector, props).Store(&s.stream)
	}
	if err != nil {
		return nil, fmt.Errorf("record the screen: %w", err)
	}
	if err := s.rd.CallWithContext(ctx, mutterRD+".Session.Start", 0).Err; err != nil {
		return nil, fmt.Errorf("start the remote desktop session: %w", err)
	}
	started = true

	for s.info.Node == 0 {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("the compositor did not offer the screen's stream: %w", ctx.Err())
		case sg, ok := <-s.sig:
			if !ok {
				return nil, errors.New("the session bus connection closed")
			}
			if end := s.ending(sg); end != nil {
				return nil, end
			}
			if sg.Path == s.stream && sg.Name == mutterSC+".Stream.PipeWireStreamAdded" && len(sg.Body) == 1 {
				s.info.Node, _ = sg.Body[0].(uint32)
			}
		}
	}
	p, err := c.Object(mutterSC, s.stream).GetProperty(mutterSC + ".Stream.Parameters")
	if err != nil {
		return nil, fmt.Errorf("read the stream's size: %w", err)
	}
	params, _ := p.Value().(map[string]dbus.Variant)
	s.info.X, s.info.Y = pair(params["position"])
	s.info.Width, s.info.Height = pair(params["size"])
	if !cap.Area.Empty() {
		// Mutter publishes no position for an area stream (only some
		// versions do), and may leave out the size.
		if _, has := params["position"]; !has {
			s.info.X, s.info.Y = cap.Area.Min.X, cap.Area.Min.Y
		}
		if s.info.Width == 0 {
			s.info.Width, s.info.Height = cap.Area.Dx(), cap.Area.Dy()
		}
	}
	go s.watch()
	return s, nil
}

// pair reads an (ii) parameter.
func pair(v dbus.Variant) (int, int) {
	p, _ := v.Value().([]any)
	if len(p) != 2 {
		return 0, 0
	}
	a, ok1 := p[0].(int32)
	b, ok2 := p[1].(int32)
	if !ok1 || !ok2 {
		return 0, 0
	}
	return int(a), int(b)
}

// ending says whether a signal ends this session, and why.
func (s *MutterSession) ending(sg *dbus.Signal) error {
	switch {
	case sg.Path == s.rd.Path() && sg.Name == mutterRD+".Session.Closed":
		return ErrEnded
	case sg.Name == "org.freedesktop.DBus.NameOwnerChanged" && len(sg.Body) == 3:
		if name, _ := sg.Body[0].(string); name == mutterRD {
			if owner, _ := sg.Body[2].(string); owner == "" {
				return errors.New("the desktop's compositor went away")
			}
		}
	}
	return nil
}

func (s *MutterSession) watch() {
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

func (s *MutterSession) end(err error) {
	s.endOnce.Do(func() {
		s.mu.Lock()
		s.err = err
		s.mu.Unlock()
		s.unwatch()
		close(s.done)
	})
}

// unwatch removes the session's signal channel and match rules from the
// connection.
func (s *MutterSession) unwatch() {
	s.c.RemoveSignal(s.sig)
	for _, m := range s.matches {
		s.c.RemoveMatchSignal(m...)
	}
}

// Stream is the recorded stream.
func (s *MutterSession) Stream() Stream { return s.info }

// Done is closed when the session ends; Err then says why (nil after
// Close).
func (s *MutterSession) Done() <-chan struct{} { return s.done }

// Err is why the session ended, or nil while it runs or after Close.
func (s *MutterSession) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Close stops the session. It is safe to call more than once and after
// the desktop ended the session.
func (s *MutterSession) Close() error {
	select {
	case <-s.done:
		return nil
	default:
	}
	// End first: Stop makes Mutter send Closed, which must not read as the
	// desktop ending the session.
	s.end(nil)
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	return s.rd.CallWithContext(ctx, mutterRD+".Session.Stop", 0).Err
}

// callTimeout bounds each call to the compositor after the start, so that
// a compositor that hangs cannot block input or Close for ever.
const callTimeout = 5 * time.Second

func (s *MutterSession) notify(method string, args ...any) error {
	if err := s.alive(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	if err := s.rd.CallWithContext(ctx, mutterRD+".Session."+method, 0, args...).Err; err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	return nil
}

// Pointer moves the pointer to x, y in the recorded stream's pixels
// (0, 0 is its top left corner).
func (s *MutterSession) Pointer(x, y float64) error {
	if math.IsNaN(x) || math.IsNaN(y) {
		return errors.New("pointer position is not a number")
	}
	return s.notify("NotifyPointerMotionAbsolute", string(s.stream), x, y)
}

// PointerBy moves the pointer by dx, dy pixels (a pointer the viewer has
// locked).
func (s *MutterSession) PointerBy(dx, dy float64) error {
	if math.IsNaN(dx) || math.IsNaN(dy) {
		return errors.New("pointer movement is not a number")
	}
	return s.notify("NotifyPointerMotionRelative", dx, dy)
}

// Button presses or releases an evdev pointer button (BtnLeft, ...).
func (s *MutterSession) Button(code int32, down bool) error {
	return s.notify("NotifyPointerButton", code, down)
}

// Wheel turns the wheel by steps notches on axis (AxisVert, AxisHoriz);
// positive steps scroll down or right.
func (s *MutterSession) Wheel(axis uint32, steps int32) error {
	if steps == 0 {
		return nil // Mutter refuses 0 ("Invalid axis steps value")
	}
	return s.notify("NotifyPointerAxisDiscrete", axis, steps)
}

// Key presses or releases a key by its evdev code; the desktop's keyboard
// layout decides what it types.
func (s *MutterSession) Key(code uint32, down bool) error {
	return s.notify("NotifyKeyboardKeycode", code, down)
}

// Keysym presses or releases the key that types sym in the desktop's
// layout. Mutter ignores a keysym the layout cannot type, without an error.
func (s *MutterSession) Keysym(sym uint32, down bool) error {
	return s.notify("NotifyKeyboardKeysym", sym, down)
}
