package desktop

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// The pointer's image from the window server, without AppKit.
//
// Asking NSCursor for the pointer registers the process with LaunchServices
// as an application, and which one it is goes by the bundle its program is
// in. The background service of the desktop app is the program in
// RemoHop.app, so after the first remote desktop session it was taken for
// RemoHop itself: opening RemoHop.app then only "activated" the service,
// which has no window, and nothing appeared until the service was restarted.
// Measured on macOS 27 with a small program: loading AppKit and reading the
// pointer's position do not register a process, NSCursor does, whatever is
// done to keep it from it.
//
// CoreGraphics has the image too, as private API, and does not register the
// process. Where it is missing the pointer stays in the picture, as it does
// for viewers that do not draw it themselves; the service never falls back
// to NSCursor.

const (
	cgImageAlphaPremultipliedFirst = 2
	cgBitmapByteOrder32Little      = 2 << 12

	// maxWSCursor bounds the image's size in bytes: 512 x 512 pixels.
	maxWSCursor = 512 * 512 * 4
)

var (
	cgBitmapContextCreateImage func(ctx uintptr) uintptr

	wsConnection     func() int32
	wsCursorDataSize func(conn int32, size *int32) int32
	wsCursorData     func(conn int32, data unsafe.Pointer, size, rowBytes *int32, rect *cgRect, hot *cgPoint, depth, components, bits *int32) int32

	// nsApp is AppKit's NSApp: not 0 in a process that is an application.
	nsApp *uintptr
)

// loadWindowServerCursor looks the calls up; those that are missing stay nil.
func loadWindowServerCursor(cg, appkit uintptr) {
	find := func(fptr any, name string) {
		if sym, err := purego.Dlsym(cg, name); err == nil && sym != 0 {
			purego.RegisterFunc(fptr, sym)
		}
	}
	find(&cgBitmapContextCreateImage, "CGBitmapContextCreateImage")
	find(&wsConnection, "CGSMainConnectionID")
	find(&wsCursorDataSize, "CGSGetGlobalCursorDataSize")
	find(&wsCursorData, "CGSGetGlobalCursorData")
	if sym, err := purego.Dlsym(appkit, "NSApp"); err == nil && sym != 0 {
		nsApp = *(**uintptr)(unsafe.Pointer(&sym))
	}
}

// macInBundle reports whether this program is the one of an application
// bundle.
var macInBundle = sync.OnceValue(func() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	return strings.HasSuffix(filepath.Dir(exe), ".app/Contents/MacOS")
})

// macBundledService reports whether this process runs from an application
// bundle without being the application: the desktop app's background
// service. The app itself is registered already, and a remohop outside a
// bundle can be taken for nothing.
func macBundledService() bool {
	return macInBundle() && (nsApp == nil || *nsApp == 0)
}

// readWindowServerCursor is readMacCursorImage with the window server's
// image.
func readWindowServerCursor(sx, sy float64) (img cursorImage, ok bool, err error) {
	if cgBitmapContextCreateImage == nil || wsConnection == nil || wsCursorDataSize == nil || wsCursorData == nil {
		return cursorImage{}, false, errors.New("this macOS does not give the pointer's image to a background service")
	}
	macCursorMu.Lock()
	defer macCursorMu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := objcAutoreleasePoolPush()
	defer objcAutoreleasePoolPop(pool)

	conn := wsConnection()
	var size int32
	if e := wsCursorDataSize(conn, &size); e != 0 {
		return cursorImage{}, false, fmt.Errorf("the size of the pointer's image: error %d", e)
	}
	if size <= 0 {
		return cursorImage{}, false, nil // no pointer now
	}
	if size > maxWSCursor {
		return cursorImage{}, false, fmt.Errorf("a pointer image of %d bytes", size)
	}
	// The pointer may change between the two calls: there is room for any,
	// and one that does not fit the size is read again at the next look.
	data := make([]byte, maxWSCursor)
	var row, depth, components, bits int32
	var rect cgRect
	var hot cgPoint
	if e := wsCursorData(conn, unsafe.Pointer(&data[0]), &size, &row, &rect, &hot, &depth, &components, &bits); e != 0 {
		return cursorImage{}, false, fmt.Errorf("the pointer's image: error %d", e)
	}
	if depth != 32 || components != 4 || bits != 8 || row < 4 || row%4 != 0 || size < row || size > maxWSCursor {
		return cursorImage{}, false, fmt.Errorf("a pointer image of %d bytes, %d a row, %d bits a pixel", size, row, depth)
	}
	w, h, hx, hy, sizeOK := macCursorSize(rect.Size.W, rect.Size.H, hot.X, hot.Y, sx, sy)
	if !sizeOK {
		return cursorImage{}, false, fmt.Errorf("pointer image of %vx%v points", rect.Size.W, rect.Size.H)
	}
	// Premultiplied BGRA, copied into a context of that kind so that
	// CoreGraphics brings it to the display's scale.
	pw, ph := uintptr(row/4), uintptr(size/row)
	src := cgBitmapContextCreate(0, pw, ph, 8, uintptr(row), macRGB, cgImageAlphaPremultipliedFirst|cgBitmapByteOrder32Little)
	if src == 0 {
		return cursorImage{}, false, errors.New("CGBitmapContextCreate failed")
	}
	defer cgContextRelease(src)
	p := cgBitmapContextGetData(src)
	if p == nil {
		return cursorImage{}, false, errors.New("the pointer bitmap has no data")
	}
	copy(unsafe.Slice((*byte)(p), int(size/row)*int(row)), data)
	cg := cgBitmapContextCreateImage(src)
	if cg == 0 {
		return cursorImage{}, false, errors.New("CGBitmapContextCreateImage failed")
	}
	defer cfRelease(cg)
	return drawMacCursor(cg, w, h, hx, hy)
}
