package desktop

import (
	"fmt"
	"image"
	"log/slog"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/readori/RemoHop/internal/dpiaware"
	"github.com/readori/RemoHop/internal/unattended"
)

// The drawing on a Windows host: on each monitor the drawing covers, a
// topmost layered window (WS_EX_LAYERED | WS_EX_TRANSPARENT, so every
// click goes to the window under it; WS_EX_NOACTIVATE and WS_EX_TOOLWINDOW,
// so it never takes the focus and has no taskbar button) whose picture,
// with its alpha, is set with UpdateLayeredWindow. The windows live on a
// UI thread of their own (winui_windows.go) and belong to this process, so
// they go with it.
//
// Unlike the privacy cover the windows are not hidden from capture:
// Desktop Duplication and GDI (with CAPTUREBLT, as gdigrab and the
// screenshot service do) see layered windows, so the picture carries the
// drawing, as on X11. Like the capture, the process is per-monitor DPI
// aware, so the windows are placed in the physical pixels the capture's
// area is in. One window per monitor keeps each within one monitor's
// scale.

var (
	pvGetDC               = user32.NewProc("GetDC")
	pvReleaseDC           = user32.NewProc("ReleaseDC")
	pvUpdateLayeredWindow = user32.NewProc("UpdateLayeredWindow")
	pvKillTimer           = user32.NewProc("KillTimer")
	pvCreateCompatibleDC  = gdi32.NewProc("CreateCompatibleDC")
	pvDeleteDC            = gdi32.NewProc("DeleteDC")
	pvCreateDIBSection    = gdi32.NewProc("CreateDIBSection")
	pvGdiFlush            = gdi32.NewProc("GdiFlush")
)

const (
	pvUlwAlpha   = 0x2 // ULW_ALPHA
	pvAcSrcOver  = 0x0
	pvAcSrcAlpha = 0x1

	// annotTopTimer puts the drawing on top again, above a topmost
	// window that went up since.
	annotTopTimer = 1
	annotTopEvery = time.Second

	// annotWinCall bounds how long a change to the windows may take.
	annotWinCall = 5 * time.Second
)

// pvBitmapInfo is a BITMAPINFO: its header, and a colour table that
// 32-bit pixels do not use (as the screenshot service's).
type pvBitmapInfo struct {
	Size          uint32
	Width, Height int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPels, YPels  int32
	ClrUsed       uint32
	ClrImportant  uint32
	Colors        [1]uint32
}

// pvBitmapHeaderSize is the size of BITMAPINFOHEADER, the part of
// pvBitmapInfo before Colors.
const pvBitmapHeaderSize = 40

type pvPoint struct{ X, Y int32 }
type pvSize struct{ CX, CY int32 }

// platformAnnot: a host in the user's session shows the drawing. The
// unattended service runs in session 0 and captures through a helper in
// the user's session, which would have to show it: not built, as for the
// privacy cover.
func platformAnnot() (annotOpen, string) {
	if unattended.Active() {
		return nil, "not available through the RemoHop service with unattended access yet: " +
			"the drawing has to be shown by its helper in the user's session, which is not built"
	}
	var session uint32
	if windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session) == nil && session == 0 {
		return nil, "not available to a host running as a Windows service (session 0), which has no desktop to draw on"
	}
	return openWinOverlay, ""
}

var annotClass = &winClass{name: "RemoHopDrawing", proc: annotWndProc, brush: -1}

func annotWndProc(hwnd, msg, wp, lp uintptr) uintptr {
	switch msg {
	case pvWmMouseActivate:
		return pvMaNoActivate
	case pvWmNcHitTest:
		return pvHtTransparent
	case pvWmTimer:
		if wp == annotTopTimer {
			annotOnTop(hwnd)
		}
		return 0
	case pvWmClose:
		return 0 // only the host takes the drawing down
	}
	r, _, _ := pvDefWindowProcW.Call(hwnd, msg, wp, lp)
	return r
}

// winOverlay is the drawing's windows.
type winOverlay struct {
	ui *uiThread
	// monitors are the monitors' areas, one window each; none: one
	// window wherever the drawing is.
	monitors []image.Rectangle
	// wins are on the UI thread only, one per monitor (nil until a
	// drawing first reaches it).
	wins []*winLayer
}

// winLayer is one layered window and the picture it is given.
type winLayer struct {
	hwnd  uintptr
	dc    uintptr // a memory DC with bmp selected
	bmp   uintptr // a top-down 32-bit DIB section of size
	old   uintptr // what dc had selected before bmp
	bits  unsafe.Pointer
	size  image.Point
	shown bool
}

func openWinOverlay(spec captureSpec) (annotOverlay, error) {
	dpiaware.Enable() // the capture's pixels
	ds := spec.displays
	if len(ds) == 0 {
		ds = windowsMonitors()
	}
	o := &winOverlay{}
	for _, d := range ds {
		o.monitors = append(o.monitors, image.Rect(d.X, d.Y, d.X+d.Width, d.Y+d.Height))
	}
	n := max(len(o.monitors), 1)
	o.wins = make([]*winLayer, n)
	ui, err := startUIThread(func() (func(), error) {
		if _, err := annotClass.register(); err != nil {
			return nil, fmt.Errorf("drawing overlay: %w", err)
		}
		return o.destroy, nil
	})
	if err != nil {
		return nil, err
	}
	o.ui = ui
	return o, nil
}

func (o *winOverlay) show(img *image.RGBA) error {
	parts := annotMonitorParts(img.Rect, o.monitors)
	return o.ui.call(annotWinCall, func() error {
		for i, part := range parts {
			l := o.wins[i]
			if part.Empty() {
				if l != nil && l.shown {
					pvShowWindow.Call(l.hwnd, pvSwHide)
					l.shown = false
				}
				continue
			}
			if l == nil {
				var err error
				if l, err = newWinLayer(); err != nil {
					return err
				}
				o.wins[i] = l
			}
			if err := l.update(img, part); err != nil {
				return err
			}
		}
		return nil
	})
}

func (o *winOverlay) close() {
	if !o.ui.stop(annotWinCall) {
		// The windows go with the process at the latest.
		slog.Warn("desktop: the drawing on the screen did not confirm it was taken down within 5 s")
	}
}

// destroy takes every window down (on the UI thread, as it stops).
func (o *winOverlay) destroy() {
	for i, l := range o.wins {
		if l != nil {
			l.destroy()
			o.wins[i] = nil
		}
	}
}

// newWinLayer makes a window, hidden until its first picture (on the UI
// thread).
func newWinLayer() (*winLayer, error) {
	class, err := annotClass.register()
	if err != nil {
		return nil, err
	}
	title, _ := windows.UTF16PtrFromString("RemoHop drawing")
	hwnd, _, err := pvCreateWindowExW.Call(
		pvWsExTopmost|pvWsExTransparent|pvWsExToolWindow|pvWsExLayered|pvWsExNoActivate,
		uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(title)), pvWsPopup,
		0, 0, 1, 1, 0, 0, uintptr(moduleHandle()), 0)
	if hwnd == 0 {
		return nil, fmt.Errorf("drawing overlay: CreateWindowExW: %v", err)
	}
	dc, _, err := pvCreateCompatibleDC.Call(0)
	if dc == 0 {
		pvDestroyWindow.Call(hwnd)
		return nil, fmt.Errorf("drawing overlay: CreateCompatibleDC: %v", err)
	}
	pvSetTimer.Call(hwnd, annotTopTimer, uintptr(annotTopEvery.Milliseconds()), 0)
	return &winLayer{hwnd: hwnd, dc: dc}, nil
}

// update shows part of img (screen pixels) in the window, at part.
func (l *winLayer) update(img *image.RGBA, part image.Rectangle) error {
	size := part.Size()
	if l.bmp == 0 || l.size != size {
		bi := pvBitmapInfo{Width: int32(size.X), Height: -int32(size.Y) /* top-down */, Planes: 1, BitCount: 32}
		bi.Size = pvBitmapHeaderSize
		var bits unsafe.Pointer
		bmp, _, err := pvCreateDIBSection.Call(l.dc, uintptr(unsafe.Pointer(&bi)), 0 /* DIB_RGB_COLORS */, uintptr(unsafe.Pointer(&bits)), 0, 0)
		if bmp == 0 || bits == nil {
			return fmt.Errorf("drawing overlay: CreateDIBSection %dx%d: %v", size.X, size.Y, err)
		}
		old, _, _ := pvSelectObject.Call(l.dc, bmp)
		if l.bmp != 0 {
			pvDeleteObject.Call(l.bmp)
		} else {
			l.old = old
		}
		l.bmp, l.bits, l.size = bmp, bits, size
	}
	pvGdiFlush.Call()
	annotToBGRA(unsafe.Slice((*byte)(l.bits), size.X*size.Y*4), img, part)
	screen, _, _ := pvGetDC.Call(0)
	defer pvReleaseDC.Call(0, screen)
	dst := pvPoint{int32(part.Min.X), int32(part.Min.Y)}
	sz := pvSize{int32(size.X), int32(size.Y)}
	src := pvPoint{}
	// BLENDFUNCTION: AC_SRC_OVER, 0, 255 (the picture's own alpha only),
	// AC_SRC_ALPHA (premultiplied per-pixel alpha), packed in a DWORD.
	blend := uint32(pvAcSrcOver) | 255<<16 | pvAcSrcAlpha<<24
	if r, _, err := pvUpdateLayeredWindow.Call(l.hwnd, screen, uintptr(unsafe.Pointer(&dst)), uintptr(unsafe.Pointer(&sz)),
		l.dc, uintptr(unsafe.Pointer(&src)), 0, uintptr(unsafe.Pointer(&blend)), pvUlwAlpha); r == 0 {
		return fmt.Errorf("drawing overlay: UpdateLayeredWindow: %v", err)
	}
	if !l.shown {
		pvShowWindow.Call(l.hwnd, pvSwShowNoActivate)
		l.shown = true
	}
	annotOnTop(l.hwnd)
	return nil
}

// annotOnTop puts a drawing window above every other window, a topmost
// one that went up since too, except the privacy cover: the drawing goes
// right under it, so that the two do not swap places every second. (The
// capture leaves the cover out and shows the drawing either way.)
func annotOnTop(hwnd uintptr) {
	after := pvHwndTopmost
	if c := pvShownHwnd.Load(); c != 0 {
		after = c
	}
	pvSetWindowPos.Call(hwnd, after, 0, 0, 0, 0, pvSwpNoMove|pvSwpNoSize|pvSwpNoActivate)
}

func (l *winLayer) destroy() {
	pvKillTimer.Call(l.hwnd, annotTopTimer)
	pvDestroyWindow.Call(l.hwnd)
	if l.bmp != 0 {
		pvSelectObject.Call(l.dc, l.old)
		pvDeleteObject.Call(l.bmp)
	}
	pvDeleteDC.Call(l.dc)
}
