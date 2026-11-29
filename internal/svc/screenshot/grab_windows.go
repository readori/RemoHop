//go:build windows

package screenshot

import (
	"context"
	"errors"
	"fmt"
	"image"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/readori/RemoHop/internal/dpiaware"
)

var (
	user32 = windows.NewLazySystemDLL("user32.dll")
	gdi32  = windows.NewLazySystemDLL("gdi32.dll")

	procGetDC               = user32.NewProc("GetDC")
	procReleaseDC           = user32.NewProc("ReleaseDC")
	procGetSystemMetrics    = user32.NewProc("GetSystemMetrics")
	procEnumDisplayMonitors = user32.NewProc("EnumDisplayMonitors")
	procGetMonitorInfoW     = user32.NewProc("GetMonitorInfoW")
	procCreateCompatibleDC  = gdi32.NewProc("CreateCompatibleDC")
	procCreateDIBSection    = gdi32.NewProc("CreateDIBSection")
	procSelectObject        = gdi32.NewProc("SelectObject")
	procBitBlt              = gdi32.NewProc("BitBlt")
	procGdiFlush            = gdi32.NewProc("GdiFlush")
	procDeleteObject        = gdi32.NewProc("DeleteObject")
	procDeleteDC            = gdi32.NewProc("DeleteDC")
)

const (
	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCXVirtualScreen = 78
	smCYVirtualScreen = 79

	srcCopy            = 0x00CC0020
	captureBlt         = 0x40000000
	monitorInfoPrimary = 1
	dibRGBColors       = 0
	biRGB              = 0
)

type rect struct{ left, top, right, bottom int32 }

type monitorInfo struct {
	size    uint32
	monitor rect
	work    rect
	flags   uint32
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

type winGrabber struct{}

func platformGrabber() grabber { return winGrabber{} }

// The EnumDisplayMonitors callback. A Windows callback made with
// syscall.NewCallback is never freed and a process gets about 2000 of
// them, so there is one for the life of the process, not one per call:
// the unattended service's session helper asks for the displays on every
// capture tick, and with a callback per call it died after about 20
// minutes ("fatal error: too many callback functions"). It fills
// enumFound while enumMu is held (EnumDisplayMonitors calls it on the
// calling thread, before it returns).
var (
	enumMu    sync.Mutex
	enumFound []Display
	enumOnce  sync.Once
	enumCB    uintptr
)

func enumMonitor(hmon, hdc, rc, data uintptr) uintptr {
	mi := monitorInfo{size: uint32(unsafe.Sizeof(monitorInfo{}))}
	if r, _, _ := procGetMonitorInfoW.Call(hmon, uintptr(unsafe.Pointer(&mi))); r != 0 {
		enumFound = append(enumFound, Display{
			X: int(mi.monitor.left), Y: int(mi.monitor.top),
			Width: int(mi.monitor.right - mi.monitor.left), Height: int(mi.monitor.bottom - mi.monitor.top),
			Primary: mi.flags&monitorInfoPrimary != 0,
		})
	}
	return 1
}

// enumDisplays lists the monitors as Windows reports them.
func enumDisplays() ([]Display, error) {
	enumOnce.Do(func() { enumCB = syscall.NewCallback(enumMonitor) })
	enumMu.Lock()
	defer enumMu.Unlock()
	enumFound = nil
	if r, _, err := procEnumDisplayMonitors.Call(0, 0, enumCB, 0); r == 0 {
		return nil, fmt.Errorf("screenshot: EnumDisplayMonitors: %v", err)
	}
	ds := enumFound
	enumFound = nil
	return ds, nil
}

func (winGrabber) Displays(ctx context.Context) ([]Display, error) {
	dpiaware.Enable() // report real pixels, not scaled ones
	ds, err := enumDisplays()
	if err != nil {
		return nil, err
	}
	if len(ds) == 0 {
		return nil, errors.New("no display available on the host: Windows reports no monitors (is the daemon running in an interactive desktop session, not a service?)")
	}
	return orderDisplays(ds), nil
}

func (g winGrabber) Grab(ctx context.Context, display int) (image.Image, error) {
	dpiaware.Enable()
	var x, y, w, h int
	if display == AllDisplays {
		x, y = metric(smXVirtualScreen), metric(smYVirtualScreen)
		w, h = metric(smCXVirtualScreen), metric(smCYVirtualScreen)
	} else {
		ds, err := g.Displays(ctx)
		if err != nil {
			return nil, err
		}
		if display >= len(ds) {
			return nil, fmt.Errorf("screenshot: no display %d (the host has %d)", display, len(ds))
		}
		d := ds[display]
		x, y, w, h = d.X, d.Y, d.Width, d.Height
	}
	if w <= 0 || h <= 0 {
		return nil, errors.New("no display available on the host: empty virtual screen")
	}
	return bitBlt(x, y, w, h)
}

func metric(i uintptr) int {
	r, _, _ := procGetSystemMetrics.Call(i)
	return int(int32(r))
}

// bitBlt copies a screen region through GDI into a DIB section and
// converts its BGRX pixels to RGBA. (A compatible bitmap read back with
// GetDIBits failed without an error code on a laptop with Intel HD 520
// graphics; a DIB section needs no read-back, as in ffmpeg's gdigrab and
// the unattended service's helper.)
func bitBlt(x, y, w, h int) (image.Image, error) {
	screen, _, err := procGetDC.Call(0)
	if screen == 0 {
		return nil, fmt.Errorf("screenshot: GetDC: %v", err)
	}
	defer procReleaseDC.Call(0, screen)
	mem, _, err := procCreateCompatibleDC.Call(screen)
	if mem == 0 {
		return nil, fmt.Errorf("screenshot: CreateCompatibleDC: %v", err)
	}
	defer procDeleteDC.Call(mem)
	// BITMAPINFO: the header and a color table a 32-bit BI_RGB bitmap does
	// not use.
	bi := struct {
		header bitmapInfoHeader
		colors [1]uint32
	}{header: bitmapInfoHeader{size: uint32(unsafe.Sizeof(bitmapInfoHeader{})), width: int32(w), height: -int32(h), planes: 1, bits: 32, compression: biRGB}}
	var bits unsafe.Pointer
	bmp, _, err := procCreateDIBSection.Call(screen, uintptr(unsafe.Pointer(&bi)), dibRGBColors, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if bmp == 0 || bits == nil {
		return nil, fmt.Errorf("screenshot: CreateDIBSection (%dx%d): %v", w, h, err)
	}
	defer procDeleteObject.Call(bmp)
	old, _, _ := procSelectObject.Call(mem, bmp)
	defer procSelectObject.Call(mem, old)
	if r, _, err := procBitBlt.Call(mem, 0, 0, uintptr(w), uintptr(h), screen, uintptr(x), uintptr(y), srcCopy|captureBlt); r == 0 {
		return nil, fmt.Errorf("screenshot: BitBlt: %v", err)
	}
	procGdiFlush.Call()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	src := unsafe.Slice((*byte)(bits), w*h*4)
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = src[i+2], src[i+1], src[i], 255
	}
	return img, nil
}
