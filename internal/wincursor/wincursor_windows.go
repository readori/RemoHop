// Package wincursor reads the Windows mouse pointer: where it is and what
// it looks like. The desktop host uses it in its own session; the
// unattended service's console-session helper uses it on the service's
// behalf (the service, in session 0, cannot see the console's pointer).
package wincursor

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32            = windows.NewLazySystemDLL("user32.dll")
	gdi32             = windows.NewLazySystemDLL("gdi32.dll")
	procGetCursorInfo = user32.NewProc("GetCursorInfo")
	procGetIconInfo   = user32.NewProc("GetIconInfo")
	procGetDC         = user32.NewProc("GetDC")
	procReleaseDC     = user32.NewProc("ReleaseDC")
	procGetDIBits     = gdi32.NewProc("GetDIBits")
	procGetObjectW    = gdi32.NewProc("GetObjectW")
	procDeleteObject  = gdi32.NewProc("DeleteObject")
)

// MaxSide bounds a pointer image's side (Windows makes them at most 256
// pixels for the largest pointer size at high display scales).
const MaxSide = 256

// CURSORINFO, ICONINFO, BITMAP and BITMAPINFOHEADER.
type cursorInfo struct {
	size, flags uint32
	cursor      uintptr
	x, y        int32
}

type iconInfo struct {
	icon             int32
	hotX, hotY       uint32
	hbmMask, hbmColr uintptr
}

type bitmap struct {
	typ, width, height, widthBytes int32
	planes, bitsPixel              uint16
	bits                           uintptr
}

type bitmapInfo struct {
	size                 uint32
	width, height        int32
	planes, bitCount     uint16
	compression, sizeImg uint32
	xPels, yPels         int32
	clrUsed, clrImp      uint32
	colors               [256]uint32 // room for a colour table GetDIBits may write
}

const cursorShowing = 1 // CURSOR_SHOWING

// Reading is one look at the pointer: its hotspot in physical pixels of
// the virtual desktop (for a DPI-aware process), whether it shows, and its
// handle, which names its image.
type Reading struct {
	X, Y    int
	Visible bool
	Handle  uintptr
}

// Read reads the pointer with GetCursorInfo. It fails while the calling
// thread is not on the input desktop (the secure desktop has the input,
// say).
func Read() (Reading, error) {
	ci := cursorInfo{size: uint32(unsafe.Sizeof(cursorInfo{}))}
	if r, _, err := procGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci))); r == 0 {
		return Reading{}, fmt.Errorf("GetCursorInfo: %v", err)
	}
	return Reading{X: int(ci.x), Y: int(ci.y), Visible: ci.flags&cursorShowing != 0 && ci.cursor != 0, Handle: ci.cursor}, nil
}

// Bitmaps are a pointer's bitmaps as GetDIBits returns them at 32 bits a
// pixel, top-down (BGRA): Color is nil for a monochrome pointer, whose
// Mask holds the AND mask above the XOR mask (W x 2H); otherwise Mask is
// the AND mask (W x H). HX, HY is the hotspot.
type Bitmaps struct {
	W, H, HX, HY int
	Mask, Color  []byte
}

// Image reads the bitmaps of the pointer with handle h.
func Image(h uintptr) (Bitmaps, error) {
	var ii iconInfo
	if r, _, err := procGetIconInfo.Call(h, uintptr(unsafe.Pointer(&ii))); r == 0 {
		return Bitmaps{}, fmt.Errorf("GetIconInfo: %v", err)
	}
	defer procDeleteObject.Call(ii.hbmMask)
	if ii.hbmColr != 0 {
		defer procDeleteObject.Call(ii.hbmColr)
	}
	dc, _, err := procGetDC.Call(0)
	if dc == 0 {
		return Bitmaps{}, fmt.Errorf("GetDC: %v", err)
	}
	defer procReleaseDC.Call(0, dc)
	mw, mh, mask, err := dibBits(dc, ii.hbmMask)
	if err != nil {
		return Bitmaps{}, err
	}
	b := Bitmaps{W: mw, H: mh / 2, HX: int(ii.hotX), HY: int(ii.hotY), Mask: mask}
	if ii.hbmColr != 0 {
		if b.W, b.H, b.Color, err = dibBits(dc, ii.hbmColr); err != nil {
			return Bitmaps{}, err
		}
	}
	return b, nil
}

// dibBits reads a bitmap as 32-bit top-down BGRA pixels.
func dibBits(dc, hbm uintptr) (w, h int, pix []byte, err error) {
	var bm bitmap
	if r, _, err := procGetObjectW.Call(hbm, unsafe.Sizeof(bm), uintptr(unsafe.Pointer(&bm))); r == 0 {
		return 0, 0, nil, fmt.Errorf("GetObject: %v", err)
	}
	w, h = int(bm.width), int(bm.height)
	if w <= 0 || h <= 0 || w > 2*MaxSide || h > 4*MaxSide {
		return 0, 0, nil, fmt.Errorf("pointer bitmap of %dx%d is out of range", w, h)
	}
	bi := bitmapInfo{width: int32(w), height: -int32(h), planes: 1, bitCount: 32}
	bi.size = uint32(unsafe.Offsetof(bi.colors))
	pix = make([]byte, w*h*4)
	if r, _, err := procGetDIBits.Call(dc, hbm, 0, uintptr(h), uintptr(unsafe.Pointer(&pix[0])), uintptr(unsafe.Pointer(&bi)), 0); r == 0 {
		return 0, 0, nil, fmt.Errorf("GetDIBits: %v", err)
	}
	return w, h, pix, nil
}
