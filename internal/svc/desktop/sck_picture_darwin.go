package desktop

import (
	"fmt"
	"sync"
	"unsafe"
)

// The picture of a Mac display through ScreenCaptureKit, as a capture hub
// producer (docs/design/macos-screencapturekit.md, "Picture"). SCK delivers
// NV12 ('420v', BT.709 limited range, as hubColor) at the hub's size, and
// a frame only when the screen changed: the producer is sparse, so the hub
// repeats the last frame for its readers while the screen is still.
//
// It is used when REMOHOP_MAC_CAPTURE=sck (phase 1 of the design); the
// default stays the AVFoundation ffmpeg until it has been measured.

// sckProducer captures the display with the CGDirectDisplayID id at w×h
// (even sizes).
func sckProducer(id uint32, w, h int) hubProducer {
	return hubProducer{
		name:   "screencapturekit",
		key:    fmt.Sprintf("screencapturekit:%d", id),
		sparse: true,
		start: func(fps int, cursor bool) (hubSource, error) {
			src := &sckPicture{w: w, h: h, relay: newFrameRelay(w * h * 3 / 2), ended: make(chan struct{})}
			st, err := sckStart(sckStreamConfig{display: id, width: w, height: h, fps: fps, cursor: cursor}, src)
			if err != nil {
				return nil, err
			}
			src.mu.Lock()
			src.stream = st
			src.mu.Unlock()
			return src, nil
		},
	}
}

// sckPicture is one running picture stream (a hubSource and an
// sckHandler).
type sckPicture struct {
	w, h     int
	relay    *frameRelay
	mu       sync.Mutex
	stream   *sckStream
	stopOnce sync.Once
	ended    chan struct{}
}

func (s *sckPicture) Read(p []byte) (int, error) { return s.relay.Read(p) }
func (s *sckPicture) errorText() string          { return s.relay.errText() }
func (s *sckPicture) wait()                      { <-s.ended }

// stop ends the capture. Read returns at once; the stream itself is
// stopped in the background, as SCK takes its time to answer.
func (s *sckPicture) stop() {
	s.relay.end(nil)
	s.stopOnce.Do(func() {
		go func() {
			defer close(s.ended)
			s.mu.Lock()
			st := s.stream
			s.stream = nil
			s.mu.Unlock()
			if st != nil {
				st.stop()
			}
		}()
	})
}

// stopped is SCK stopping the stream by itself.
func (s *sckPicture) stopped(err error) { s.relay.end(err) }

// sample runs on SCK's screen queue: the two planes are copied into a
// frame buffer, the pixel buffer is unlocked, and the frame is queued.
// Sample buffers without a pixel buffer are SCK saying nothing changed.
func (s *sckPicture) sample(sbuf uintptr, typ int) {
	if typ != sckOutputScreen {
		return
	}
	pb := sckCMSampleBufferGetImageBuffer(sbuf)
	if pb == 0 {
		return
	}
	const readOnly = 1 // kCVPixelBufferLock_ReadOnly
	if sckCVLock(pb, readOnly) != 0 {
		return
	}
	defer sckCVUnlock(pb, readOnly)
	if sckCVPlaneCount(pb) != 2 {
		s.relay.end(fmt.Errorf("ScreenCaptureKit delivered a picture with %d planes, not NV12", sckCVPlaneCount(pb)))
		return
	}
	b := s.relay.buffer()
	ySize := s.w * s.h
	for plane, dst := range [][]byte{b[:ySize], b[ySize:]} {
		pw, ph := int(sckCVPlaneWidth(pb, uintptr(plane))), int(sckCVPlaneHeight(pb, uintptr(plane)))
		stride := int(sckCVPlaneBytesPerRow(pb, uintptr(plane)))
		base := sckCVPlaneBase(pb, uintptr(plane))
		if base == nil || stride <= 0 || ph <= 0 {
			s.relay.recycle(b)
			return
		}
		rowBytes, rows := s.w, s.h
		if plane == 1 {
			// Interleaved Cb and Cr: as many bytes per row as luma, half
			// the rows.
			rows = s.h / 2
			pw *= 2
		}
		src := unsafe.Slice((*byte)(base), stride*ph)
		copyPlane(dst, rowBytes, rows, src, stride, ph, min(rowBytes, pw))
	}
	s.relay.put(b)
}
