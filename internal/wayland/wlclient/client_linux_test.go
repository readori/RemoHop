package wlclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fakeServer is the compositor's end of a socket pair: it reads requests
// and writes events, with descriptors.
type fakeServer struct {
	t       *testing.T
	uc      *net.UnixConn
	pending []byte
	fds     []int
}

type request struct {
	obj    uint32
	opcode uint16
	body   []byte
}

// pair returns a client connection whose compositor is the returned fake.
// The fake answers the registry and round trips itself (serve), so the
// client's start completes.
func pair(t *testing.T, globals ...Global) (*Conn, *fakeServer, chan request) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn := func(fd int) *net.UnixConn {
		f := os.NewFile(uintptr(fd), "socket")
		defer f.Close()
		c, err := net.FileConn(f)
		if err != nil {
			t.Fatal(err)
		}
		return c.(*net.UnixConn)
	}
	s := &fakeServer{t: t, uc: conn(fds[1])}
	reqs := make(chan request, 64)
	go s.serve(globals, reqs)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := newConn(ctx, conn(fds[0]))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(); s.uc.Close() })
	return c, s, reqs
}

// serve answers wl_display.get_registry with globals and wl_display.sync
// with done and delete_id; it passes every other request to reqs.
func (s *fakeServer) serve(globals []Global, reqs chan<- request) {
	defer close(reqs)
	for {
		r, err := s.next()
		if err != nil {
			return
		}
		switch {
		case r.obj == DisplayID && r.opcode == 1:
			reg := ne.Uint32(r.body)
			for _, g := range globals {
				if s.send(reg, 0, nil, g.Name, g.Interface, g.Version) != nil {
					return
				}
			}
		case r.obj == DisplayID && r.opcode == 0:
			cb := ne.Uint32(r.body)
			if s.send(cb, 0, nil, uint32(1)) != nil || s.send(DisplayID, 1, nil, cb) != nil {
				return
			}
		default:
			reqs <- r
		}
	}
}

// next reads one request; descriptors that came with it are queued in fds.
func (s *fakeServer) next() (request, error) {
	buf := make([]byte, 4096)
	oob := make([]byte, 256)
	for {
		if len(s.pending) >= 8 {
			size := int(ne.Uint32(s.pending[4:]) >> 16)
			if len(s.pending) >= size {
				r := request{obj: ne.Uint32(s.pending), opcode: uint16(ne.Uint32(s.pending[4:])), body: append([]byte(nil), s.pending[8:size]...)}
				s.pending = s.pending[size:]
				return r, nil
			}
		}
		n, oobn, _, _, err := s.uc.ReadMsgUnix(buf, oob)
		if oobn > 0 {
			msgs, _ := syscall.ParseSocketControlMessage(oob[:oobn])
			for _, m := range msgs {
				fds, _ := syscall.ParseUnixRights(&m)
				s.fds = append(s.fds, fds...)
			}
		}
		if n > 0 {
			s.pending = append(s.pending, buf[:n]...)
		}
		if err != nil {
			return request{}, err
		}
	}
}

// send writes an event; its arguments are encoded as requests are.
func (s *fakeServer) send(obj uint32, opcode uint16, fds []int, args ...any) error {
	msg, _, err := marshal(obj, opcode, args)
	if err != nil {
		return err
	}
	if len(fds) > 0 {
		_, _, err = s.uc.WriteMsgUnix(msg, syscall.UnixRights(fds...), nil)
	} else {
		_, err = s.uc.Write(msg)
	}
	return err
}

// event sends an event from the test.
func (s *fakeServer) event(obj uint32, opcode uint16, fds []int, args ...any) {
	s.t.Helper()
	if err := s.send(obj, opcode, fds, args...); err != nil {
		s.t.Fatal(err)
	}
}

func recv(t *testing.T, reqs <-chan request) request {
	t.Helper()
	select {
	case r, ok := <-reqs:
		if !ok {
			t.Fatal("the connection ended")
		}
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("no request")
	}
	return request{}
}

func memfd(t *testing.T, content string) *os.File {
	t.Helper()
	fd, err := unix.MemfdCreate("wlclient-test", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(fd), "memfd")
	t.Cleanup(func() { f.Close() })
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
	return f
}

// TestMarshal checks the bytes of a request with each kind of argument.
func TestMarshal(t *testing.T) {
	msg, fds, err := marshal(5, 3, []any{uint32(7), int32(-2), Fixed(1.5), "abc", []byte{1, 2, 3, 4, 5}, FD(9)})
	if err != nil {
		t.Fatal(err)
	}
	var want []byte
	for _, v := range []uint32{5, 40<<16 | 3, 7, 0xfffffffe, 384, 4} {
		want = ne.AppendUint32(want, v)
	}
	want = append(want, 'a', 'b', 'c', 0)
	want = ne.AppendUint32(want, 5)
	want = append(want, 1, 2, 3, 4, 5, 0, 0, 0)
	if !bytes.Equal(msg, want) {
		t.Errorf("message\n got % x\nwant % x", msg, want)
	}
	if len(fds) != 1 || fds[0] != 9 {
		t.Errorf("descriptors %v", fds)
	}
	if _, _, err := marshal(1, 0, []any{3}); err == nil {
		t.Error("an int argument was taken")
	}
	if _, _, err := marshal(1, 0, []any{Fixed(1 << 24)}); err == nil {
		t.Error("a fixed argument out of range was taken")
	}
	if _, _, err := marshal(1, 0, []any{string(make([]byte, maxMessage))}); err == nil {
		t.Error("a request larger than libwayland takes was made")
	}
}

// TestRegistryBind reads the globals, binds one, and checks the bind
// request and the ids.
func TestRegistryBind(t *testing.T) {
	c, _, reqs := pair(t, Global{1, "wl_seat", 7}, Global{2, "wl_output", 4}, Global{3, "wl_output", 4})
	if got := c.Find("wl_output"); len(got) != 2 || got[0].Name != 2 || got[1].Name != 3 {
		t.Fatalf("outputs %+v", got)
	}
	if _, err := c.Bind(c.Find("wl_seat")[0], 8, nil); err == nil {
		t.Error("bound a version the compositor does not offer")
	}
	// The start's roundtrip ends with the callback's done; the delete_id
	// that frees its id comes after it and may not have been read yet.
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		c.mu.Lock()
		freed := len(c.free) > 0
		c.mu.Unlock()
		if freed {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the start's callback id was never freed")
		}
	}
	id, err := c.Bind(c.Find("wl_seat")[0], 5, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := recv(t, reqs)
	var want []byte
	want = ne.AppendUint32(want, 1)
	want = ne.AppendUint32(want, 8)
	want = append(want, "wl_seat\x00"...)
	want = ne.AppendUint32(want, 5)
	want = ne.AppendUint32(want, id)
	if r.obj != c.registry || r.opcode != 0 || !bytes.Equal(r.body, want) {
		t.Errorf("bind: object %d opcode %d body % x", r.obj, r.opcode, r.body)
	}
	// The ids of the registry and the start's callback are taken; the
	// callback's came back with delete_id and is used again.
	if c.registry != 2 || id != 3 {
		t.Errorf("registry %d, seat %d", c.registry, id)
	}
}

// TestFDs sends a descriptor with a request and receives one with an
// event, with the event's other arguments.
func TestFDs(t *testing.T) {
	c, s, reqs := pair(t)
	f := memfd(t, "keymap text")
	if err := c.Send(9, 0, uint32(1), FD(f.Fd()), uint32(11)); err != nil {
		t.Fatal(err)
	}
	r := recv(t, reqs)
	if r.obj != 9 || len(r.body) != 8 || len(s.fds) != 1 {
		t.Fatalf("request %d, %d bytes, %d descriptor(s)", r.obj, len(r.body), len(s.fds))
	}
	got := make([]byte, 64)
	n, _ := syscall.Pread(s.fds[0], got, 0)
	if string(got[:n]) != "keymap text" {
		t.Errorf("the descriptor holds %q", got[:n])
	}
	syscall.Close(s.fds[0])

	type event struct {
		u      uint32
		i      int32
		x      float64
		s      string
		a      []byte
		f      string
		err    error
		opcode uint16
	}
	events := make(chan event, 1)
	id := c.NewID(func(e *Event) {
		ev := event{opcode: e.Opcode, u: e.Uint(), i: e.Int(), x: e.Fixed(), s: e.Str(), a: e.Array()}
		if fd := e.FD(); fd != nil {
			b, _ := io.ReadAll(io.NewSectionReader(fd, 0, 100))
			ev.f = string(b)
			fd.Close()
		}
		ev.err = e.Err()
		events <- ev
	})
	g := memfd(t, "from the compositor")
	s.event(id, 4, []int{int(g.Fd())}, uint32(42), int32(-7), Fixed(-0.25), "héllo", []byte{9, 8, 7})
	select {
	case ev := <-events:
		if ev.opcode != 4 || ev.u != 42 || ev.i != -7 || ev.x != -0.25 || ev.s != "héllo" || !bytes.Equal(ev.a, []byte{9, 8, 7}) ||
			ev.f != "from the compositor" || ev.err != nil {
			t.Errorf("event %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}

	// An event shorter than what is read says so.
	s.event(id, 1, nil, uint32(1))
	if ev := <-events; ev.err == nil || ev.u != 1 {
		t.Errorf("short event: %+v", ev)
	}
}

// TestProtocolError: wl_display.error ends the connection with the
// compositor's message, and later requests fail with it.
func TestProtocolError(t *testing.T) {
	c, s, _ := pair(t)
	s.event(DisplayID, 0, nil, uint32(5), uint32(1), "no keymap")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := c.Roundtrip(ctx)
	var pe *ProtocolError
	if !errors.As(err, &pe) || pe.Object != 5 || pe.Code != 1 || pe.Message != "no keymap" {
		t.Fatalf("round trip: %v", err)
	}
	if err := c.Send(5, 0); !errors.As(err, &pe) {
		t.Errorf("send after the error: %v", err)
	}
}

// TestClosed: the compositor going away ends the connection, and Close
// says so.
func TestClosed(t *testing.T) {
	c, s, _ := pair(t)
	s.uc.Close()
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the connection did not end")
	}
	if err := c.Err(); err == nil || errors.Is(err, ErrClosed) {
		t.Errorf("err %v", err)
	}
	c2, _, _ := pair(t)
	c2.Close()
	if !errors.Is(c2.Err(), ErrClosed) {
		t.Errorf("after Close: %v", c2.Err())
	}
}
