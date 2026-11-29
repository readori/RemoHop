package unattended

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32 = windows.NewLazySystemDLL("user32.dll")
	gdi32  = windows.NewLazySystemDLL("gdi32.dll")

	procOpenInputDesktop   = user32.NewProc("OpenInputDesktop")
	procSetThreadDesktop   = user32.NewProc("SetThreadDesktop")
	procCloseDesktop       = user32.NewProc("CloseDesktop")
	procGetUserObjectInfoW = user32.NewProc("GetUserObjectInformationW")
	procLockWorkStation    = user32.NewProc("LockWorkStation")
	procGetDC              = user32.NewProc("GetDC")
	procReleaseDC          = user32.NewProc("ReleaseDC")
	procGetCursorInfo      = user32.NewProc("GetCursorInfo")
	procGetIconInfo        = user32.NewProc("GetIconInfo")
	procDrawIconEx         = user32.NewProc("DrawIconEx")
	procCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	procCreateDIBSection   = gdi32.NewProc("CreateDIBSection")
	procSelectObject       = gdi32.NewProc("SelectObject")
	procBitBlt             = gdi32.NewProc("BitBlt")
	procGdiFlush           = gdi32.NewProc("GdiFlush")
	procDeleteObject       = gdi32.NewProc("DeleteObject")
	procDeleteDC           = gdi32.NewProc("DeleteDC")
)

const (
	// desktopAccess is what a thread needs to capture and inject on a
	// desktop: read and write objects, enumerate, create windows and
	// menus (some GDI and input paths ask for it), hooks, switch.
	desktopAccess = 0x0001 | 0x0002 | 0x0004 | 0x0040 | 0x0080 | 0x0008 | 0x0100 | windows.GENERIC_WRITE

	uoiName       = 2
	srcCopy       = 0x00CC0020
	captureBlt    = 0x40000000
	cursorShowing = 0x00000001
	diNormal      = 0x0003
)

var errThreadDone = errors.New("unattended: desktop thread stopped")

// deskThread is an OS thread that attaches itself to the input desktop
// before each job, so that GDI capture and SendInput act on whatever the
// user sees: the Default desktop, Winlogon (sign-in, lock screen, UAC) or
// the screen saver. SetThreadDesktop works only on a thread without windows
// or hooks; this one never creates any. The thread is never unlocked from
// its goroutine, so it ends with it.
type deskThread struct {
	jobs     chan func()
	quit     chan struct{}
	stopOnce sync.Once

	// Owned by the thread.
	cur  uintptr // desktop handle set on the thread; 0 = the one it started on
	name string
	gen  int   // incremented on every switch
	err  error // why the input desktop could not be opened last time
	note func(name string)
}

// startDeskThread starts a thread; note is told the name of each desktop
// the thread moves to.
func startDeskThread(note func(name string)) *deskThread {
	d := &deskThread{jobs: make(chan func()), quit: make(chan struct{}), note: note}
	go func() {
		runtime.LockOSThread()
		for {
			select {
			case f := <-d.jobs:
				f()
			case <-d.quit:
				if d.cur != 0 {
					procCloseDesktop.Call(d.cur)
				}
				return
			}
		}
	}()
	return d
}

func (d *deskThread) stop() { d.stopOnce.Do(func() { close(d.quit) }) }

// do runs f on the thread, attached to the current input desktop.
func (d *deskThread) do(f func() error) error {
	errc := make(chan error, 1)
	job := func() {
		defer func() {
			if r := recover(); r != nil {
				errc <- fmt.Errorf("unattended: panic: %v", r)
			}
		}()
		d.follow()
		errc <- f()
	}
	select {
	case d.jobs <- job:
	case <-d.quit:
		return errThreadDone
	}
	return <-errc
}

// follow attaches the thread to the input desktop if it is not on it.
func (d *deskThread) follow() {
	h, _, err := procOpenInputDesktop.Call(0, 0, desktopAccess)
	if h == 0 {
		// While the session is disconnected, or during a switch, there
		// is no input desktop to open; stay where we are.
		d.err = fmt.Errorf("OpenInputDesktop: %v", err)
		return
	}
	d.err = nil
	name := objectName(h)
	if name == d.name && d.cur != 0 {
		procCloseDesktop.Call(h)
		return
	}
	if r, _, err := procSetThreadDesktop.Call(h); r == 0 {
		procCloseDesktop.Call(h)
		d.err = fmt.Errorf("SetThreadDesktop(%s): %v", name, err)
		return
	}
	if d.cur != 0 {
		procCloseDesktop.Call(d.cur)
	}
	d.cur, d.name = h, name
	d.gen++
	if d.note != nil {
		d.note(name)
	}
}

func objectName(h uintptr) string {
	var buf [256]uint16
	var n uint32
	if r, _, _ := procGetUserObjectInfoW.Call(h, uoiName, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2), uintptr(unsafe.Pointer(&n))); r == 0 {
		return ""
	}
	return windows.UTF16ToString(buf[:])
}

type bitmapInfoHeader struct {
	size          uint32
	width, height int32
	planes, bits  uint16
	compression   uint32
	sizeImage     uint32
	xPels, yPels  int32
	clrUsed       uint32
	clrImportant  uint32
}

type cursorInfo struct {
	size   uint32
	flags  uint32
	cursor uintptr
	x, y   int32
}

type iconInfo struct {
	isIcon     int32
	hotX, hotY uint32
	mask       uintptr
	color      uintptr
}

// gdiCapture copies screen areas with BitBlt on its desk thread, into a
// DIB section: a bitmap in the process's own memory whose pixels it reads
// directly. It keeps its memory DC and bitmap between frames of one size
// on one desktop.
//
// It used a compatible bitmap (a DDB, which the display driver may keep in
// video memory) read back with GetDIBits. On a laptop with Intel HD 520
// graphics, GetDIBits failed on every frame there, without an error code
// ("The operation completed successfully"), so the unattended service never
// showed the desktop (2026-11-29); a DIB section needs no read-back.
type gdiCapture struct {
	mem, bmp, old uintptr
	bits          unsafe.Pointer // the section's pixels, owned by GDI
	w, h          int
	gen           int
}

// bitmapInfo is BITMAPINFO with room for its one-entry color table, which
// a 32-bit BI_RGB bitmap does not use.
type bitmapInfo struct {
	header bitmapInfoHeader
	colors [1]uint32
}

func (g *gdiCapture) free() {
	if g.mem != 0 && g.old != 0 {
		procSelectObject.Call(g.mem, g.old)
	}
	g.old = 0
	if g.bmp != 0 {
		procDeleteObject.Call(g.bmp)
		g.bmp = 0
	}
	g.bits = nil
	if g.mem != 0 {
		procDeleteDC.Call(g.mem)
		g.mem = 0
	}
}

// gdiErr is a GDI failure with what GetLastError said, which is often
// nothing: GDI functions mostly do not set it.
func gdiErr(call string, err error) error {
	if errno, ok := err.(windows.Errno); !ok || errno == 0 {
		return fmt.Errorf("%s failed", call)
	}
	return fmt.Errorf("%s: %v", call, err)
}

// grab copies r into dst as 32-bit BGRX pixels, top row first, drawing the
// pointer if cursor is set. It must run on d's thread (inside d.do).
func (g *gdiCapture) grab(d *deskThread, r rect, cursor bool, dst []byte) error {
	if len(dst) != r.W*r.H*4 || r.W <= 0 || r.H <= 0 {
		return fmt.Errorf("capture of %dx%d into %d bytes", r.W, r.H, len(dst))
	}
	screen, _, err := procGetDC.Call(0)
	if screen == 0 {
		return fmt.Errorf("%v (%v)", gdiErr("GetDC", err), d.err)
	}
	defer procReleaseDC.Call(0, screen)
	if g.mem == 0 || g.w != r.W || g.h != r.H || g.gen != d.gen {
		g.free()
		if g.mem, _, err = procCreateCompatibleDC.Call(screen); g.mem == 0 {
			return gdiErr("CreateCompatibleDC", err)
		}
		bi := bitmapInfo{header: bitmapInfoHeader{size: uint32(unsafe.Sizeof(bitmapInfoHeader{})), width: int32(r.W), height: -int32(r.H), planes: 1, bits: 32}}
		var bits unsafe.Pointer
		g.bmp, _, err = procCreateDIBSection.Call(screen, uintptr(unsafe.Pointer(&bi)), 0 /* DIB_RGB_COLORS */, uintptr(unsafe.Pointer(&bits)), 0, 0)
		if g.bmp == 0 || bits == nil {
			g.free()
			return fmt.Errorf("%v (%dx%d)", gdiErr("CreateDIBSection", err), r.W, r.H)
		}
		g.bits = bits
		if g.old, _, err = procSelectObject.Call(g.mem, g.bmp); g.old == 0 {
			g.free()
			return gdiErr("SelectObject", err)
		}
		g.w, g.h, g.gen = r.W, r.H, d.gen
	}
	ok, _, err := procBitBlt.Call(g.mem, 0, 0, uintptr(r.W), uintptr(r.H), screen, uintptr(r.X), uintptr(r.Y), srcCopy|captureBlt)
	if ok == 0 {
		if d.err != nil {
			return fmt.Errorf("%v (%v)", gdiErr("BitBlt", err), d.err)
		}
		return gdiErr("BitBlt", err)
	}
	if cursor {
		drawCursor(g.mem, r)
	}
	// GDI may batch the drawing: it must be done before the pixels are read.
	procGdiFlush.Call()
	copy(dst, unsafe.Slice((*byte)(g.bits), r.W*r.H*4))
	return nil
}

// drawCursor paints the pointer onto the captured picture: GDI captures
// do not include it.
func drawCursor(dc uintptr, r rect) {
	ci := cursorInfo{size: uint32(unsafe.Sizeof(cursorInfo{}))}
	if ok, _, _ := procGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci))); ok == 0 || ci.flags&cursorShowing == 0 || ci.cursor == 0 {
		return
	}
	var ii iconInfo
	if ok, _, _ := procGetIconInfo.Call(ci.cursor, uintptr(unsafe.Pointer(&ii))); ok == 0 {
		return
	}
	if ii.mask != 0 {
		procDeleteObject.Call(ii.mask)
	}
	if ii.color != 0 {
		procDeleteObject.Call(ii.color)
	}
	x := int(ci.x) - int(ii.hotX) - r.X
	y := int(ci.y) - int(ii.hotY) - r.Y
	procDrawIconEx.Call(dc, uintptr(int32(x)), uintptr(int32(y)), ci.cursor, 0, 0, 0, 0, diNormal)
}
