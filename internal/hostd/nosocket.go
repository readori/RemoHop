package hostd

import (
	"net"
	"os"
	"sync"
	"time"
)

// noSocket is the socket of a host that has none (a front end, front.go):
// nothing ever arrives on it, and what is sent to it is dropped.
type noSocket struct {
	done chan struct{}
	once sync.Once

	mu sync.Mutex
	dl time.Time
	ch chan struct{} // closed when dl changes
}

func newNoSocket() *noSocket {
	return &noSocket{done: make(chan struct{}), ch: make(chan struct{})}
}

type noAddr struct{}

func (noAddr) Network() string { return "none" }
func (noAddr) String() string  { return "none" }

func (s *noSocket) ReadFrom([]byte) (int, net.Addr, error) {
	for {
		s.mu.Lock()
		dl, changed := s.dl, s.ch
		s.mu.Unlock()
		var tm *time.Timer
		var timer <-chan time.Time
		if !dl.IsZero() {
			d := time.Until(dl)
			if d <= 0 {
				return 0, nil, os.ErrDeadlineExceeded
			}
			tm = time.NewTimer(d)
			timer = tm.C
		}
		select {
		case <-s.done:
			if tm != nil {
				tm.Stop()
			}
			return 0, nil, net.ErrClosed
		case <-timer:
			return 0, nil, os.ErrDeadlineExceeded
		case <-changed:
			if tm != nil {
				tm.Stop()
			}
		}
	}
}

func (s *noSocket) WriteTo(p []byte, _ net.Addr) (int, error) { return len(p), nil }

func (s *noSocket) Close() error {
	s.once.Do(func() { close(s.done) })
	return nil
}

func (s *noSocket) LocalAddr() net.Addr { return noAddr{} }

func (s *noSocket) SetDeadline(t time.Time) error { return s.SetReadDeadline(t) }

func (s *noSocket) SetReadDeadline(t time.Time) error {
	s.mu.Lock()
	s.dl = t
	close(s.ch)
	s.ch = make(chan struct{})
	s.mu.Unlock()
	return nil
}

func (s *noSocket) SetWriteDeadline(time.Time) error { return nil }

// SetReadBuffer and SetWriteBuffer exist so quic-go does not warn about a
// socket whose buffers it cannot size.
func (s *noSocket) SetReadBuffer(int) error  { return nil }
func (s *noSocket) SetWriteBuffer(int) error { return nil }
