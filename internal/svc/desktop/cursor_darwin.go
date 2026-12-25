package desktop

import (
	"errors"
	"fmt"
	"hash/fnv"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/readori/RemoHop/internal/inject"
)

func init() { newCursorSource = newMacCursor }

// macCursor reads the macOS pointer without cgo, through purego:
//
//   - the position with CGEventCreate(NULL) and CGEventGetLocation, in
//     global points, mapped to the pixels of the captured display (its
//     origin and its scale, two pixels per point on a Retina display);
//   - the image with +[NSCursor currentSystemCursor], which is the pointer
//     on screen whichever application set it, drawn at the display's
//     scale into a CoreGraphics bitmap (premultiplied RGBA), and its
//     -hotSpot. Not in the background service of the desktop app, which
//     asks the window server for it (cursor_ws_darwin.go says why).
//
// Reading the image is the expensive part, so it is read again only when
// the pointer may have changed: when the window server's cursor seed
// changes (CGSCurrentCursorSeed, which is not public API, so it is looked
// up and used only where it exists), and in any case every
// macCursorRecheck; without the seed, every macCursorPoll. The image's key
// is a hash of its pixels, so a pointer read again unchanged sends nothing.
//
// macOS has no public, reliable way to ask whether another application
// hid the pointer (CGCursorIsVisible is deprecated and not to be relied
// on). The pointer counts as visible, except while currentSystemCursor has
// no pointer to give; an application that hides it by showing an empty
// image is recognised by the tracker.
//
// Not yet run on a real Mac: TestMacPointer (cursor_darwin_test.go,
// opt-in) checks it there.
type macCursor struct {
	screen int
	// shown reports the pointer drawn into the picture anyway (a capture
	// shared with a session that needs it there); nil when it never is.
	shown func() bool

	geom   inject.DisplayGeometry
	geomAt time.Time

	seed     int32
	seedOK   bool // seed holds a reading
	readAt   time.Time
	img      cursorImage // the last image read; shape is its key
	haveImg  bool
	nothing  bool // currentSystemCursor had no pointer at the last read
	imageErr error
}

const (
	// macCursorPoll is how often the image is read where the cursor seed
	// is not available.
	macCursorPoll = 50 * time.Millisecond
	// macCursorRecheck reads the image even when the seed did not change.
	macCursorRecheck = time.Second
	// macGeometryEvery is how often the display's geometry is read again
	// (it changes with the display's arrangement or mode).
	macGeometryEvery = time.Second
)

func newMacCursor(spec captureSpec) (cursorSource, error) {
	if err := loadMacCursor(); err != nil {
		return nil, err
	}
	// Without the permission the picture lacks other applications'
	// windows, and their pointers may not be readable either: the pointer
	// stays in the picture.
	if granted, known := screenCaptureAccess(); known && !granted {
		return nil, errors.New("no Screen Recording permission")
	}
	m := &macCursor{screen: spec.screen, shown: spec.cursorShown}
	if err := m.refreshGeometry(time.Now()); err != nil {
		return nil, err
	}
	img, ok, err := readMacCursor(macScale(m.geom))
	switch {
	case err != nil:
		return nil, err
	case !ok:
		return nil, errors.New("macOS gives no current pointer (NSCursor currentSystemCursor is nil)")
	}
	m.img, m.haveImg, m.readAt = img, true, time.Now()
	if macCursorSeed != nil {
		m.seed, m.seedOK = macCursorSeed(), true
	}
	return m, nil
}

func (m *macCursor) refreshGeometry(now time.Time) error {
	ds, err := inject.MacDisplays()
	if err != nil {
		return err
	}
	if m.screen < 0 || m.screen >= len(ds) {
		return fmt.Errorf("display %d is gone", m.screen+1)
	}
	m.geom, m.geomAt = ds[m.screen], now
	return nil
}

func (m *macCursor) read() (cursorReading, error) {
	now := time.Now()
	if now.Sub(m.geomAt) >= macGeometryEvery {
		if err := m.refreshGeometry(now); err != nil {
			// A display that went away keeps its last geometry: the
			// capture restarts for it.
			m.geomAt = now
		}
	}
	ev := cgEventCreate(0)
	if ev == 0 {
		return cursorReading{}, errors.New("CGEventCreate failed")
	}
	p := cgEventGetLocation(ev)
	cfRelease(ev)
	var r cursorReading
	r.x, r.y = macPointToPixel(m.geom, p.X, p.Y)
	if m.shown != nil && m.shown() {
		return r, nil // in the picture: the client draws none
	}
	if m.changed(now) {
		img, ok, err := readMacCursor(macScale(m.geom))
		m.readAt, m.imageErr = now, err
		switch {
		case err != nil:
			// Keep the last image; the next check tries again.
		case !ok:
			m.nothing = true
		default:
			m.img, m.haveImg, m.nothing = img, true, false
		}
	}
	if m.nothing {
		return r, nil
	}
	r.visible = true
	if m.haveImg {
		r.shape = m.img.shape
	}
	return r, nil
}

// changed reports whether the pointer's image should be read again.
func (m *macCursor) changed(now time.Time) bool {
	if macCursorSeed == nil {
		return now.Sub(m.readAt) >= macCursorPoll
	}
	s := macCursorSeed()
	if !m.seedOK || s != m.seed {
		m.seed, m.seedOK = s, true
		return true
	}
	return now.Sub(m.readAt) >= macCursorRecheck
}

func (m *macCursor) image() (cursorImage, error) {
	if !m.haveImg {
		if m.imageErr != nil {
			return cursorImage{}, m.imageErr
		}
		return cursorImage{}, errors.New("no pointer image read")
	}
	return m.img, nil
}

func (m *macCursor) close() {}

// readMacCursorImage reads the current pointer's image at scale (sx, sy)
// pixels per point. ok is false when macOS has no current pointer.
func readMacCursorImage(sx, sy float64) (img cursorImage, ok bool, err error) {
	// One at a time (sessions read the pointer each on their own), and
	// the autorelease pool must be popped on the thread that pushed it.
	macCursorMu.Lock()
	defer macCursorMu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := objcAutoreleasePoolPush()
	defer objcAutoreleasePoolPop(pool)

	cur := objc.ID(nsCursorClass).Send(selCurrentSystemCursor)
	if cur == 0 {
		return cursorImage{}, false, nil
	}
	nsImage := cur.Send(selImage)
	if nsImage == 0 {
		return cursorImage{}, false, errors.New("the pointer has no image")
	}
	hot := objc.Send[cgPoint](cur, selHotSpot)
	size := objc.Send[cgSize](nsImage, selSize)
	w, h, hx, hy, sizeOK := macCursorSize(size.W, size.H, hot.X, hot.Y, sx, sy)
	if !sizeOK {
		return cursorImage{}, false, fmt.Errorf("pointer image of %vx%v points", size.W, size.H)
	}
	// The rectangle the image is to fill steers which representation the
	// image picks (the 2x one for a Retina display); the CGImage belongs
	// to the image.
	rect := cgRect{Size: cgSize{W: float64(w), H: float64(h)}}
	cg := nsImage.Send(selCGImageForProposedRect, &rect, objc.ID(0), objc.ID(0))
	if cg == 0 {
		return cursorImage{}, false, errors.New("the pointer image has no bitmap")
	}
	return drawMacCursor(uintptr(cg), w, h, hx, hy)
}

// readMacCursor reads the pointer's image the way that suits this process.
func readMacCursor(sx, sy float64) (img cursorImage, ok bool, err error) {
	if macBundledService() {
		return readWindowServerCursor(sx, sy)
	}
	return readMacCursorImage(sx, sy)
}

// drawMacCursor draws the CGImage cg w x h pixels large, for a pointer with
// its hot spot at (hx, hy).
func drawMacCursor(cg uintptr, w, h, hx, hy int) (img cursorImage, ok bool, err error) {
	ctx := cgBitmapContextCreate(0, uintptr(w), uintptr(h), 8, uintptr(w*4), macRGB, cgImageAlphaPremultipliedLast)
	if ctx == 0 {
		return cursorImage{}, false, errors.New("CGBitmapContextCreate failed")
	}
	defer cgContextRelease(ctx)
	full := cgRect{Size: cgSize{W: float64(w), H: float64(h)}}
	cgContextClearRect(ctx, full)
	cgContextSetInterpolationQuality(ctx, cgInterpolationHigh)
	cgContextDrawImage(ctx, full, cg)
	data := cgBitmapContextGetData(ctx)
	if data == nil {
		return cursorImage{}, false, errors.New("the pointer bitmap has no data")
	}
	// The first row in memory is the top one.
	pix := make([]byte, w*h*4)
	copy(pix, unsafe.Slice((*byte)(data), len(pix)))
	unpremultiplyRGBA(pix)
	f := fnv.New64a()
	fmt.Fprintf(f, "%d %d %d %d ", w, h, hx, hy)
	f.Write(pix)
	key := f.Sum64()
	if key == 0 {
		key = 1
	}
	return cursorImage{w: w, h: h, hx: hx, hy: hy, pix: pix, shape: key}, true, nil
}

// CoreGraphics types and constants.
type cgPoint struct{ X, Y float64 }

type cgSize struct{ W, H float64 }

type cgRect struct {
	Origin cgPoint
	Size   cgSize
}

const (
	cgImageAlphaPremultipliedLast = 1 // RGBA bytes, premultiplied
	cgInterpolationHigh           = 3
)

var (
	macCursorOnce sync.Once
	macCursorErr  error
	macCursorMu   sync.Mutex

	cfRelease                        func(ref uintptr)
	cgEventCreate                    func(source uintptr) uintptr
	cgEventGetLocation               func(ev uintptr) cgPoint
	cgColorSpaceCreateDeviceRGB      func() uintptr
	cgBitmapContextCreate            func(data, w, h, bitsPerComponent, bytesPerRow, space uintptr, info uint32) uintptr
	cgBitmapContextGetData           func(ctx uintptr) unsafe.Pointer
	cgContextRelease                 func(ctx uintptr)
	cgContextClearRect               func(ctx uintptr, r cgRect)
	cgContextSetInterpolationQuality func(ctx uintptr, q int32)
	cgContextDrawImage               func(ctx uintptr, r cgRect, img uintptr)
	objcAutoreleasePoolPush          func() uintptr
	objcAutoreleasePoolPop           func(pool uintptr)
	// macCursorSeed is the window server's cursor seed, which changes
	// whenever the pointer does; nil where the system does not have it.
	macCursorSeed func() int32

	macRGB                                                uintptr
	nsCursorClass                                         objc.Class
	selCurrentSystemCursor, selImage, selHotSpot, selSize objc.SEL
	selCGImageForProposedRect                             objc.SEL
)

func loadMacCursor() error {
	macCursorOnce.Do(func() {
		libs := map[string]string{
			"cf":   "/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation",
			"cg":   "/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics",
			"objc": "/usr/lib/libobjc.A.dylib",
			// For NSCursor and NSImage.
			"appkit": "/System/Library/Frameworks/AppKit.framework/AppKit",
		}
		h := map[string]uintptr{}
		for k, path := range libs {
			lib, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
			if err != nil {
				macCursorErr = fmt.Errorf("load %s: %w", path, err)
				return
			}
			h[k] = lib
		}
		for _, f := range []struct {
			lib, name string
			fptr      any
		}{
			{"cf", "CFRelease", &cfRelease},
			{"cg", "CGEventCreate", &cgEventCreate},
			{"cg", "CGEventGetLocation", &cgEventGetLocation},
			{"cg", "CGColorSpaceCreateDeviceRGB", &cgColorSpaceCreateDeviceRGB},
			{"cg", "CGBitmapContextCreate", &cgBitmapContextCreate},
			{"cg", "CGBitmapContextGetData", &cgBitmapContextGetData},
			{"cg", "CGContextRelease", &cgContextRelease},
			{"cg", "CGContextClearRect", &cgContextClearRect},
			{"cg", "CGContextSetInterpolationQuality", &cgContextSetInterpolationQuality},
			{"cg", "CGContextDrawImage", &cgContextDrawImage},
			{"objc", "objc_autoreleasePoolPush", &objcAutoreleasePoolPush},
			{"objc", "objc_autoreleasePoolPop", &objcAutoreleasePoolPop},
		} {
			sym, err := purego.Dlsym(h[f.lib], f.name)
			if err != nil {
				macCursorErr = fmt.Errorf("macOS symbol %s: %w", f.name, err)
				return
			}
			purego.RegisterFunc(f.fptr, sym)
		}
		// The seed is private API: used where it exists, polled where not.
		if sym, err := purego.Dlsym(h["cg"], "CGSCurrentCursorSeed"); err == nil && sym != 0 {
			purego.RegisterFunc(&macCursorSeed, sym)
		} else if sl, err := purego.Dlopen("/System/Library/PrivateFrameworks/SkyLight.framework/SkyLight", purego.RTLD_NOW|purego.RTLD_GLOBAL); err == nil {
			if sym, err := purego.Dlsym(sl, "SLSCurrentCursorSeed"); err == nil && sym != 0 {
				purego.RegisterFunc(&macCursorSeed, sym)
			}
		}
		loadWindowServerCursor(h["cg"], h["appkit"])
		if nsCursorClass = objc.GetClass("NSCursor"); nsCursorClass == 0 {
			macCursorErr = errors.New("AppKit has no NSCursor")
			return
		}
		selCurrentSystemCursor = objc.RegisterName("currentSystemCursor")
		selImage = objc.RegisterName("image")
		selHotSpot = objc.RegisterName("hotSpot")
		selSize = objc.RegisterName("size")
		selCGImageForProposedRect = objc.RegisterName("CGImageForProposedRect:context:hints:")
		if macRGB = cgColorSpaceCreateDeviceRGB(); macRGB == 0 {
			macCursorErr = errors.New("CGColorSpaceCreateDeviceRGB failed")
		}
	})
	return macCursorErr
}
