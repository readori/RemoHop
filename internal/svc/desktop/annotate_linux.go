package desktop

import (
	"context"
	"errors"
	"fmt"
	"image"
	"log/slog"
	"os"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/shape"
	"github.com/jezek/xgb/xproto"

	"github.com/readori/RemoHop/internal/x11disp"
)

// platformAnnot: X11 hosts show the drawing in a window of their own; a
// Wayland session has no such window that this code could put up yet.
func platformAnnot() (annotOpen, string) {
	if waylandBackend() != "" || os.Getenv("WAYLAND_DISPLAY") != "" {
		return nil, "not supported on Wayland hosts yet: drawing on the screen needs an X11 session"
	}
	return openX11Overlay, ""
}

// x11Overlay is the drawing on an X11 screen: an override-redirect window
// above every other, whose input region is empty, so every click and
// key goes to what is under it. Its picture is its background pixmap, so
// the X server repaints it by itself whenever part of it is uncovered.
//
// Under a compositing manager the window has a 32-bit ARGB visual and
// the screen shows through it, highlights included. Without one an ARGB
// window would show black where it is transparent, so the window has the
// screen's own visual instead, and a bounding shape cut to the strokes:
// everything drawn is opaque then, highlights too.
type x11Overlay struct {
	c     *xgb.Conn
	root  xproto.Window
	win   xproto.Window
	gc    xproto.Gcontext
	pix   xproto.Pixmap // 0 until the first show
	depth byte
	argb  bool
	lsb   bool // the server's images are least significant byte first
	// maxReq is the most bytes one request may carry.
	maxReq int
	rect   image.Rectangle
	mapped bool
}

func openX11Overlay(spec captureSpec) (annotOverlay, error) {
	if spec.x11 == nil {
		return nil, errors.New("no X display")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := spec.x11.Open(ctx)
	if err != nil {
		return nil, fmt.Errorf("connect to %w", err)
	}
	o, err := newX11Overlay(c)
	if err != nil {
		c.Close()
		return nil, err
	}
	return o, nil
}

// newX11Overlay sets the overlay up on c; on an error the caller closes c,
// which frees whatever was made on it.
func newX11Overlay(c *xgb.Conn) (*x11Overlay, error) {
	if err := x11disp.EnableShape(c); err != nil {
		return nil, fmt.Errorf("the X server cannot shape windows, which keeps the drawing from taking clicks: %w", err)
	}
	// Nothing is asked for, but the server sends some events to every
	// client (MappingNotify when the injector changes the keymap), and
	// xgb stops reading replies once its event queue is full.
	go func() {
		for {
			ev, err := c.WaitForEvent()
			if ev == nil && err == nil {
				return
			}
			if err != nil {
				slog.Debug("desktop: drawing overlay", "err", err)
			}
		}
	}()
	setup := xproto.Setup(c)
	scr := setup.DefaultScreen(c)
	o := &x11Overlay{c: c, root: scr.Root, lsb: setup.ImageByteOrder == xproto.ImageOrderLSBFirst,
		maxReq: min(int(setup.MaximumRequestLength)*4, 0xffff*4)}
	visual, depth := scr.RootVisual, scr.RootDepth
	var cmap xproto.Colormap
	if v := argbVisual(scr); v != 0 && compositing(c) {
		var err error
		if cmap, err = xproto.NewColormapId(c); err != nil {
			return nil, err
		}
		if err := xproto.CreateColormapChecked(c, xproto.ColormapAllocNone, cmap, scr.Root, v).Check(); err != nil {
			return nil, fmt.Errorf("colormap: %w", err)
		}
		visual, depth, o.argb = v, 32, true
	} else if !rgb888(scr, visual) {
		return nil, errors.New("the screen's visual is not 24-bit TrueColor")
	}
	if !zpixmap32(setup, depth) {
		return nil, fmt.Errorf("the X server stores %d-bit pictures in an unusual format", depth)
	}
	o.depth = depth
	var err error
	if o.win, err = xproto.NewWindowId(c); err != nil {
		return nil, err
	}
	// The values go in the order of their bits: back pixel, border
	// pixel, override redirect, colormap.
	mask := uint32(xproto.CwBackPixel | xproto.CwBorderPixel | xproto.CwOverrideRedirect)
	values := []uint32{0, 0, 1}
	if o.argb {
		mask |= xproto.CwColormap
		values = append(values, uint32(cmap))
	}
	if err := xproto.CreateWindowChecked(c, depth, o.win, scr.Root, 0, 0, 1, 1, 0,
		xproto.WindowClassInputOutput, visual, mask, values).Check(); err != nil {
		return nil, fmt.Errorf("create the window: %w", err)
	}
	if o.argb {
		xproto.FreeColormap(c, cmap) // the window keeps it
	}
	// Every click passes through: an empty input region.
	if err := shape.RectanglesChecked(c, shape.SoSet, shape.SkInput, xproto.ClipOrderingUnsorted, o.win, 0, 0, nil).Check(); err != nil {
		return nil, fmt.Errorf("let clicks through the window: %w", err)
	}
	title := "RemoHop drawing"
	xproto.ChangeProperty(c, xproto.PropModeReplace, o.win, xproto.AtomWmName, xproto.AtomString, 8, uint32(len(title)), []byte(title))
	if o.gc, err = xproto.NewGcontextId(c); err != nil {
		return nil, err
	}
	if err := xproto.CreateGCChecked(c, o.gc, xproto.Drawable(o.win), 0, nil).Check(); err != nil {
		return nil, err
	}
	return o, nil
}

// compositing reports whether a compositing manager runs on the default
// screen (it owns the _NET_WM_CM_Sn selection).
func compositing(c *xgb.Conn) bool {
	name := fmt.Sprintf("_NET_WM_CM_S%d", c.DefaultScreen)
	a, err := xproto.InternAtom(c, true, uint16(len(name)), name).Reply()
	if err != nil || a.Atom == 0 {
		return false
	}
	o, err := xproto.GetSelectionOwner(c, a.Atom).Reply()
	return err == nil && o.Owner != 0
}

// argbVisual finds a 32-bit TrueColor visual with 8-bit red, green and
// blue (the rest is alpha), or 0.
func argbVisual(scr *xproto.ScreenInfo) xproto.Visualid {
	for _, d := range scr.AllowedDepths {
		if d.Depth != 32 {
			continue
		}
		for _, v := range d.Visuals {
			if v.Class == xproto.VisualClassTrueColor && v.RedMask == 0xff0000 && v.GreenMask == 0xff00 && v.BlueMask == 0xff {
				return v.VisualId
			}
		}
	}
	return 0
}

// rgb888 reports whether visual is TrueColor with 8-bit red, green, blue.
func rgb888(scr *xproto.ScreenInfo, visual xproto.Visualid) bool {
	for _, d := range scr.AllowedDepths {
		for _, v := range d.Visuals {
			if v.VisualId == visual {
				return v.Class == xproto.VisualClassTrueColor && v.RedMask == 0xff0000 && v.GreenMask == 0xff00 && v.BlueMask == 0xff
			}
		}
	}
	return false
}

// zpixmap32 reports whether pictures of depth are 32 bits a pixel, which
// is all show writes.
func zpixmap32(setup *xproto.SetupInfo, depth byte) bool {
	for _, f := range setup.PixmapFormats {
		if f.Depth == depth {
			return f.BitsPerPixel == 32
		}
	}
	return false
}

// shapeAlpha is the coverage from which a pixel is part of the bounding
// shape without a compositing manager: the soft edges are left out, a
// highlight (40 %) is in.
const shapeAlpha = 0x40

func (o *x11Overlay) show(img *image.RGBA) error {
	r := img.Rect
	w, h := r.Dx(), r.Dy()
	if w > 0x7fff || h > 0x7fff {
		return fmt.Errorf("a drawing of %dx%d is too big for X11", w, h)
	}
	if o.pix == 0 || r.Size() != o.rect.Size() {
		pix, err := xproto.NewPixmapId(o.c)
		if err != nil {
			return err
		}
		if err := xproto.CreatePixmapChecked(o.c, o.depth, pix, xproto.Drawable(o.win), uint16(w), uint16(h)).Check(); err != nil {
			return fmt.Errorf("pixmap: %w", err)
		}
		if o.pix != 0 {
			xproto.FreePixmap(o.c, o.pix)
		}
		o.pix = pix
	}
	if err := o.putImage(img); err != nil {
		return err
	}
	if !o.argb {
		if err := o.setShape(img); err != nil {
			return err
		}
	}
	if err := xproto.ChangeWindowAttributesChecked(o.c, o.win, xproto.CwBackPixmap, []uint32{uint32(o.pix)}).Check(); err != nil {
		return err
	}
	// Where the drawing is, and above every other window (one that went
	// up since is put under it again).
	if err := xproto.ConfigureWindowChecked(o.c, o.win,
		xproto.ConfigWindowX|xproto.ConfigWindowY|xproto.ConfigWindowWidth|xproto.ConfigWindowHeight|xproto.ConfigWindowStackMode,
		[]uint32{uint32(int32(r.Min.X)), uint32(int32(r.Min.Y)), uint32(w), uint32(h), xproto.StackModeAbove}).Check(); err != nil {
		return err
	}
	o.rect = r
	if !o.mapped {
		if err := xproto.MapWindowChecked(o.c, o.win).Check(); err != nil {
			return err
		}
		o.mapped = true
	}
	// Repaint from the new background.
	return xproto.ClearAreaChecked(o.c, false, o.win, 0, 0, 0, 0).Check()
}

// putImage writes img into the pixmap, in requests of at most o.maxReq
// bytes.
func (o *x11Overlay) putImage(img *image.RGBA) error {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	rows := max(1, (o.maxReq-24)/(w*4))
	buf := make([]byte, 0, min(rows, h)*w*4)
	for y0 := 0; y0 < h; y0 += rows {
		n := min(rows, h-y0)
		buf = buf[:0]
		for y := y0; y < y0+n; y++ {
			line := img.Pix[y*img.Stride : y*img.Stride+w*4]
			for i := 0; i < len(line); i += 4 {
				r, g, b, a := line[i], line[i+1], line[i+2], line[i+3]
				if !o.argb && a != 0 && a != 255 {
					// Opaque on a window without alpha.
					r, g, b = unpremul(r, a), unpremul(g, a), unpremul(b, a)
				}
				if o.lsb {
					buf = append(buf, b, g, r, a)
				} else {
					buf = append(buf, a, r, g, b)
				}
			}
		}
		if err := xproto.PutImageChecked(o.c, xproto.ImageFormatZPixmap, xproto.Drawable(o.pix), o.gc,
			uint16(w), uint16(n), 0, int16(y0), 0, o.depth, buf).Check(); err != nil {
			return fmt.Errorf("draw: %w", err)
		}
	}
	return nil
}

func unpremul(c, a uint8) uint8 { return uint8(min(255, (int(c)*255+int(a)/2)/int(a))) }

// setShape cuts the window to the pixels drawn (at least shapeAlpha).
func (o *x11Overlay) setShape(img *image.RGBA) error {
	rects := shapeRects(img, shapeAlpha)
	// 16 bytes of request and 8 a rectangle.
	per := (o.maxReq - 16) / 8
	op := shape.Op(shape.SoSet)
	for i := 0; i == 0 || i < len(rects); i += per {
		chunk := rects[i:min(i+per, len(rects))]
		if err := shape.RectanglesChecked(o.c, op, shape.SkBounding, xproto.ClipOrderingUnsorted, o.win, 0, 0, chunk).Check(); err != nil {
			return fmt.Errorf("shape the window: %w", err)
		}
		op = shape.SoUnion
	}
	return nil
}

// shapeRects is the pixels of img whose alpha is at least min, as
// rectangles relative to its top-left: the runs of each row, a run that
// repeats the one above it making that one taller.
func shapeRects(img *image.RGBA, minAlpha uint8) []xproto.Rectangle {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	var out []xproto.Rectangle
	// open maps a run (its start and end) of the row above to its
	// rectangle in out.
	type run struct{ x0, x1 int }
	open := map[run]int{}
	for y := 0; y < h; y++ {
		next := map[run]int{}
		line := img.Pix[y*img.Stride:]
		for x := 0; x < w; {
			if line[x*4+3] < minAlpha {
				x++
				continue
			}
			x0 := x
			for x < w && line[x*4+3] >= minAlpha {
				x++
			}
			k := run{x0, x}
			if i, ok := open[k]; ok {
				out[i].Height++
				next[k] = i
			} else {
				next[k] = len(out)
				out = append(out, xproto.Rectangle{X: int16(x0), Y: int16(y), Width: uint16(x - x0), Height: 1})
			}
		}
		open = next
	}
	return out
}

func (o *x11Overlay) close() {
	if o.win != 0 {
		xproto.DestroyWindow(o.c, o.win)
	}
	if o.pix != 0 {
		xproto.FreePixmap(o.c, o.pix)
	}
	// A round trip, so that the window is gone before the connection.
	xproto.GetInputFocus(o.c).Reply()
	o.c.Close()
}
