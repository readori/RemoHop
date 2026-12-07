package wlclient

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"sync"
	"syscall"
)

// The wire format (the Wayland book, "Wire protocol basics"): each message
// is the object's id (32 bits), then the message size in bytes (the upper
// 16 bits, header included) and the opcode (the lower 16), then the
// arguments, each a multiple of 4 bytes, in the host's byte order. File
// descriptors travel beside the bytes as SCM_RIGHTS, in argument order.

// DisplayID is the id of wl_display, the one object every connection has.
const DisplayID = 1

// maxMessage is the largest message libwayland takes.
const maxMessage = 4096

// maxFDs is the most descriptors libwayland sends with one message.
const maxFDs = 28

var ne = binary.NativeEndian

// Fixed is a wl_fixed_t argument: a signed 24.8 fixed point number.
type Fixed float64

// FD is a file descriptor argument. Send passes it on and does not close
// it.
type FD int

// Handler takes the events of one object. Handlers run on the connection's
// reading goroutine, one at a time; a handler may send requests. A handler
// must take (Event.FD) the descriptors of the events that carry one, or
// later events get the wrong ones.
type Handler func(e *Event)

// Global is an interface the compositor advertises in its registry.
type Global struct {
	Name      uint32
	Interface string
	Version   uint32
}

// ProtocolError is a fatal error the compositor reported (wl_display.error)
// before it closed the connection.
type ProtocolError struct {
	Object, Code uint32
	Message      string
}

func (e *ProtocolError) Error() string {
	return fmt.Sprintf("the compositor refused a request: %s (object %d, error %d)", e.Message, e.Object, e.Code)
}

// ErrClosed is the error of a connection after Close.
var ErrClosed = errors.New("the Wayland connection is closed")

// Conn is a connection to a Wayland compositor.
type Conn struct {
	uc  *net.UnixConn
	wmu sync.Mutex // one message written at a time

	mu       sync.Mutex
	handlers map[uint32]Handler
	next     uint32
	free     []uint32
	globals  []Global
	registry uint32
	closed   bool

	fds  []int // received and not yet taken; the reading goroutine's
	done chan struct{}
	err  error
}

// Dial connects to the compositor's socket at path, and reads its
// registry.
func Dial(ctx context.Context, path string) (*Conn, error) {
	var d net.Dialer
	nc, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("connect to the Wayland compositor: %w", err)
	}
	c, err := newConn(ctx, nc.(*net.UnixConn))
	if err != nil {
		return nil, err
	}
	return c, nil
}

// newConn starts a connection on uc and reads the registry.
func newConn(ctx context.Context, uc *net.UnixConn) (*Conn, error) {
	c := &Conn{uc: uc, handlers: map[uint32]Handler{}, next: DisplayID + 1, done: make(chan struct{})}
	go c.read()
	c.registry = c.NewID(c.registryEvent)
	if err := c.Send(DisplayID, 1, c.registry); err != nil { // wl_display.get_registry
		c.Close()
		return nil, err
	}
	if err := c.Roundtrip(ctx); err != nil {
		c.Close()
		return nil, fmt.Errorf("read the Wayland registry: %w", err)
	}
	return c, nil
}

func (c *Conn) registryEvent(e *Event) {
	switch e.Opcode {
	case 0: // global
		g := Global{Name: e.Uint(), Interface: e.Str(), Version: e.Uint()}
		if e.Err() == nil {
			c.mu.Lock()
			c.globals = append(c.globals, g)
			c.mu.Unlock()
		}
	case 1: // global_remove
		name := e.Uint()
		c.mu.Lock()
		for i, g := range c.globals {
			if g.Name == name {
				c.globals = append(c.globals[:i:i], c.globals[i+1:]...)
				break
			}
		}
		c.mu.Unlock()
	}
}

// Globals are the interfaces the compositor advertises.
func (c *Conn) Globals() []Global {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Global(nil), c.globals...)
}

// Find returns the globals of an interface, in the order advertised.
func (c *Conn) Find(iface string) []Global {
	var out []Global
	for _, g := range c.Globals() {
		if g.Interface == iface {
			out = append(out, g)
		}
	}
	return out
}

// Bind binds global g at version (at most what g offers) and returns the
// new object's id; h takes its events.
func (c *Conn) Bind(g Global, version uint32, h Handler) (uint32, error) {
	if version > g.Version {
		return 0, fmt.Errorf("the compositor offers %s version %d, not %d", g.Interface, g.Version, version)
	}
	id := c.NewID(h)
	if err := c.Send(c.registry, 0, g.Name, g.Interface, version, id); err != nil { // wl_registry.bind
		return 0, err
	}
	return id, nil
}

// NewID allocates the id of an object a request creates (a new_id
// argument); h, which may be nil, takes its events.
func (c *Conn) NewID(h Handler) uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var id uint32
	if n := len(c.free); n > 0 {
		id, c.free = c.free[n-1], c.free[:n-1]
	} else {
		id = c.next
		c.next++
	}
	if h != nil {
		c.handlers[id] = h
	}
	return id
}

// Forget stops passing the events of object id on, after a request that
// destroyed it. The id is used again once the compositor confirms
// (wl_display.delete_id).
func (c *Conn) Forget(id uint32) {
	c.mu.Lock()
	delete(c.handlers, id)
	c.mu.Unlock()
}

// Send sends request opcode of object obj. Arguments are uint32 (uint,
// object, new_id; 0 for a null object), int32, Fixed, string, []byte (an
// array) and FD.
func (c *Conn) Send(obj uint32, opcode uint16, args ...any) error {
	msg, fds, err := marshal(obj, opcode, args)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	select {
	case <-c.done:
		return c.Err()
	default:
	}
	n := 0
	if len(fds) > 0 {
		n, _, err = c.uc.WriteMsgUnix(msg, syscall.UnixRights(fds...), nil)
	}
	if err == nil && n < len(msg) {
		_, err = c.uc.Write(msg[n:])
	}
	if err != nil {
		if cerr := c.Err(); cerr != nil {
			return cerr
		}
		return fmt.Errorf("write to the Wayland compositor: %w", err)
	}
	return nil
}

// marshal encodes a request.
func marshal(obj uint32, opcode uint16, args []any) ([]byte, []int, error) {
	msg := make([]byte, 8, 64)
	var fds []int
	for _, a := range args {
		switch v := a.(type) {
		case uint32:
			msg = ne.AppendUint32(msg, v)
		case int32:
			msg = ne.AppendUint32(msg, uint32(v))
		case Fixed:
			f := math.Round(float64(v) * 256)
			if math.IsNaN(f) || f > math.MaxInt32 || f < math.MinInt32 {
				return nil, nil, fmt.Errorf("wlclient: %v does not fit a fixed point argument", float64(v))
			}
			msg = ne.AppendUint32(msg, uint32(int32(f)))
		case string:
			msg = ne.AppendUint32(msg, uint32(len(v)+1))
			msg = pad(append(append(msg, v...), 0))
		case []byte:
			msg = ne.AppendUint32(msg, uint32(len(v)))
			msg = pad(append(msg, v...))
		case FD:
			fds = append(fds, int(v))
		default:
			return nil, nil, fmt.Errorf("wlclient: an argument of type %T", a)
		}
	}
	if len(msg) > maxMessage || len(fds) > maxFDs {
		return nil, nil, fmt.Errorf("wlclient: a request of %d bytes and %d descriptors is too large", len(msg), len(fds))
	}
	ne.PutUint32(msg, obj)
	ne.PutUint32(msg[4:], uint32(len(msg))<<16|uint32(opcode))
	return msg, fds, nil
}

func pad(b []byte) []byte {
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

// Roundtrip waits until the compositor has handled every request sent
// before it (wl_display.sync), and the events they caused were passed to
// their handlers.
func (c *Conn) Roundtrip(ctx context.Context) error {
	done := make(chan struct{})
	var once sync.Once
	id := c.NewID(func(e *Event) {
		if e.Opcode == 0 { // wl_callback.done
			once.Do(func() { close(done) })
		}
	})
	if err := c.Send(DisplayID, 0, id); err != nil { // wl_display.sync
		return err
	}
	select {
	case <-done:
		return nil
	case <-c.done:
		return c.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Done is closed when the connection ends; Err says why.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err is why the connection ended (ErrClosed after Close), or nil while it
// is open.
func (c *Conn) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// Close closes the connection; the compositor destroys the objects it
// made.
func (c *Conn) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.uc.Close()
	<-c.done
	return nil
}

// read reads and dispatches the compositor's events until the connection
// ends.
func (c *Conn) read() {
	var pending []byte
	buf := make([]byte, maxMessage)
	oob := make([]byte, syscall.CmsgSpace(maxFDs*4))
	for {
		n, oobn, _, _, err := c.uc.ReadMsgUnix(buf, oob)
		if oobn > 0 {
			c.takeRights(oob[:oobn])
		}
		if n > 0 {
			pending = append(pending, buf[:n]...)
		}
		for len(pending) >= 8 {
			size := int(ne.Uint32(pending[4:]) >> 16)
			if size < 8 || size%4 != 0 {
				c.end(errors.New("the Wayland compositor sent a malformed message"))
				return
			}
			if len(pending) < size {
				break
			}
			if perr := c.dispatch(ne.Uint32(pending), uint16(ne.Uint32(pending[4:])), pending[8:size]); perr != nil {
				c.end(perr)
				return
			}
			pending = pending[size:]
		}
		pending = append(buf[:0:0], pending...)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = errors.New("the Wayland compositor closed the connection")
			}
			c.end(err)
			return
		}
	}
}

// takeRights queues the descriptors of a control message.
func (c *Conn) takeRights(oob []byte) {
	msgs, err := syscall.ParseSocketControlMessage(oob)
	if err != nil {
		return
	}
	for _, m := range msgs {
		fds, err := syscall.ParseUnixRights(&m)
		if err == nil {
			c.fds = append(c.fds, fds...)
		}
	}
}

// dispatch passes an event on; a fatal protocol error is returned.
func (c *Conn) dispatch(obj uint32, opcode uint16, data []byte) error {
	e := &Event{Object: obj, Opcode: opcode, data: data, c: c}
	if obj == DisplayID {
		switch opcode {
		case 0: // error
			pe := &ProtocolError{Object: e.Uint(), Code: e.Uint(), Message: e.Str()}
			return pe
		case 1: // delete_id
			id := e.Uint()
			c.mu.Lock()
			delete(c.handlers, id)
			c.free = append(c.free, id)
			c.mu.Unlock()
		}
		return nil
	}
	c.mu.Lock()
	h := c.handlers[obj]
	c.mu.Unlock()
	if h != nil {
		h(e)
	}
	return nil
}

// end ends the connection with err, once; it runs on the reading
// goroutine.
func (c *Conn) end(err error) {
	c.mu.Lock()
	if c.closed {
		err = ErrClosed
	}
	c.mu.Unlock()
	c.err = err
	close(c.done)
	c.uc.Close()
	for _, fd := range c.fds {
		syscall.Close(fd)
	}
	c.fds = nil
}

// Event is an event the compositor sent. Its arguments are read in order,
// as the protocol defines them; Err says whether the message was too short
// for what was read.
type Event struct {
	Object uint32
	Opcode uint16
	data   []byte
	short  bool
	c      *Conn
}

// Uint reads a uint, object or new_id argument.
func (e *Event) Uint() uint32 {
	if len(e.data) < 4 {
		e.short = true
		e.data = nil
		return 0
	}
	v := ne.Uint32(e.data)
	e.data = e.data[4:]
	return v
}

// Int reads an int argument.
func (e *Event) Int() int32 { return int32(e.Uint()) }

// Fixed reads a fixed point argument.
func (e *Event) Fixed() float64 { return float64(e.Int()) / 256 }

// Str reads a string argument ("" for a null string).
func (e *Event) Str() string {
	b := e.Array()
	if len(b) > 0 {
		b = b[:len(b)-1] // the terminating NUL
	}
	return string(b)
}

// Array reads an array argument.
func (e *Event) Array() []byte {
	n := int(e.Uint())
	padded := (n + 3) &^ 3
	if n < 0 || padded > len(e.data) {
		e.short = true
		e.data = nil
		return nil
	}
	b := append([]byte(nil), e.data[:n]...)
	e.data = e.data[padded:]
	return b
}

// FD takes a file descriptor argument: the caller owns it (it is close on
// exec). It is nil when the compositor sent none.
func (e *Event) FD() *os.File {
	if len(e.c.fds) == 0 {
		e.short = true
		return nil
	}
	fd := e.c.fds[0]
	e.c.fds = e.c.fds[1:]
	return os.NewFile(uintptr(fd), "wayland")
}

// Err says whether the event was shorter than the arguments read.
func (e *Event) Err() error {
	if e.short {
		return fmt.Errorf("a short Wayland event (object %d, opcode %d)", e.Object, e.Opcode)
	}
	return nil
}
