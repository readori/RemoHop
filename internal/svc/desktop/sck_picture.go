package desktop

import (
	"errors"
	"io"
	"sync"
)

// The platform-independent part of the ScreenCaptureKit picture
// (sck_picture_darwin.go), tested on every OS: copying a frame's planes out
// of a padded pixel buffer, and handing frames from SCK's dispatch thread to
// the hub's reader.

// copyPlane copies rows rows of rowBytes bytes from src, whose rows are
// stride bytes apart, into dst (packed). A source smaller than the
// destination leaves the rest of dst as it was; a larger one is cut.
func copyPlane(dst []byte, dstRow, rows int, src []byte, stride, srcRows, rowBytes int) {
	n := min(rowBytes, dstRow, stride)
	for y := 0; y < min(rows, srcRows); y++ {
		o := y * stride
		if o+n > len(src) {
			return
		}
		copy(dst[y*dstRow:y*dstRow+n], src[o:o+n])
	}
}

// frameRelay hands whole frames of size bytes from a producer thread to a
// reader (a hubSource's Read). The reader always gets the newest frames:
// when it falls behind, the oldest queued frame is dropped. Buffers are
// reused.
type frameRelay struct {
	size   int
	frames chan []byte
	free   chan []byte
	done   chan struct{}
	once   sync.Once
	mu     sync.Mutex
	err    error
	// The frame being read.
	cur []byte
	off int
}

// relayQueue is how many frames wait for the reader.
const relayQueue = 2

func newFrameRelay(size int) *frameRelay {
	return &frameRelay{size: size, frames: make(chan []byte, relayQueue), free: make(chan []byte, relayQueue+2), done: make(chan struct{})}
}

// buffer returns a frame buffer to fill (reused if one is free).
func (r *frameRelay) buffer() []byte {
	select {
	case b := <-r.free:
		return b
	default:
		return make([]byte, r.size)
	}
}

// recycle gives a buffer back.
func (r *frameRelay) recycle(b []byte) {
	if len(b) != r.size {
		return
	}
	select {
	case r.free <- b:
	default:
	}
}

// put queues a filled frame, dropping the oldest when the reader is behind.
func (r *frameRelay) put(b []byte) {
	for {
		select {
		case r.frames <- b:
			return
		default:
		}
		select {
		case old := <-r.frames:
			r.recycle(old)
		default:
		}
	}
}

// end stops the relay: Read returns err (io.EOF if nil) once the current
// frame is read. Only the first call counts.
func (r *frameRelay) end(err error) {
	r.once.Do(func() {
		r.mu.Lock()
		r.err = err
		r.mu.Unlock()
		close(r.done)
	})
}

// errText is why the relay ended ("" when it was stopped or not ended).
func (r *frameRelay) errText() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err == nil {
		return ""
	}
	return r.err.Error()
}

var errRelayEnded = errors.New("the capture ended")

// Read reads the frames, one after the other, whole.
func (r *frameRelay) Read(p []byte) (int, error) {
	if r.off == len(r.cur) {
		if r.cur != nil {
			r.recycle(r.cur)
			r.cur = nil
		}
		select {
		case <-r.done:
			r.mu.Lock()
			err := r.err
			r.mu.Unlock()
			if err == nil {
				err = io.EOF
			}
			return 0, err
		default:
		}
		select {
		case b := <-r.frames:
			r.cur, r.off = b, 0
		case <-r.done:
			return 0, errRelayEnded
		}
	}
	n := copy(p, r.cur[r.off:])
	r.off += n
	return n, nil
}
