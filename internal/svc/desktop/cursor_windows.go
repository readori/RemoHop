package desktop

import (
	"context"
	"time"

	"github.com/readori/RemoHop/internal/dpiaware"
	"github.com/readori/RemoHop/internal/unattended"
	"github.com/readori/RemoHop/internal/wincursor"
)

func init() { newCursorSource = newWinCursor }

// winCursor reads the pointer with GetCursorInfo (position, handle,
// whether it shows) and its image with GetIconInfo and GetDIBits when the
// handle changes (wincursor). The host runs DPI aware (dpiaware), so the
// position is in physical pixels of the virtual desktop, as the capture
// area is. Pointer images are as large as Windows made them, which follows
// the pointer size setting and the display scale.
//
// The unattended service, in session 0, cannot see the console session's
// pointer: its helper reads it there (unattended.Pointer), on whatever
// desktop has the input, the sign-in and lock screens included.
type winCursor struct {
	cur uintptr
	svc *unattended.Pointer
}

func newWinCursor(spec captureSpec) (cursorSource, error) {
	w := &winCursor{}
	if unattended.Active() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		p, err := unattended.OpenPointer(ctx)
		if err != nil {
			return nil, err
		}
		w.svc = p
	} else {
		dpiaware.Enable()
	}
	if _, err := w.read(); err != nil {
		w.close()
		return nil, err
	}
	return w, nil
}

func (w *winCursor) read() (cursorReading, error) {
	var r wincursor.Reading
	var err error
	if w.svc != nil {
		r, err = w.svc.Read()
	} else {
		r, err = wincursor.Read()
	}
	if err != nil {
		// Also while the secure desktop has the input (outside the
		// service).
		return cursorReading{}, err
	}
	w.cur = r.Handle
	return cursorReading{x: r.X, y: r.Y, visible: r.Visible, shape: uint64(r.Handle)}, nil
}

func (w *winCursor) image() (cursorImage, error) {
	var b wincursor.Bitmaps
	var err error
	if w.svc != nil {
		b, err = w.svc.Image(w.cur)
	} else {
		b, err = wincursor.Image(w.cur)
	}
	if err != nil {
		return cursorImage{}, err
	}
	pix, err := dibCursor(b.W, b.H, b.Mask, b.Color)
	if err != nil {
		return cursorImage{}, err
	}
	return cursorImage{w: b.W, h: b.H, hx: b.HX, hy: b.HY, pix: pix}, nil
}

func (w *winCursor) close() {
	if w.svc != nil {
		w.svc.Close()
	}
}
