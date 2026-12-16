package webview

// True full screen on Windows. Without a handler for WebView2's
// ContainsFullScreenElementChanged event, an element that goes full screen
// (Element.requestFullscreen) fills only the web view: the window keeps its
// title bar and border, and the taskbar stays. With one, the window itself
// covers the monitor while the page has a full screen element.
//
// go-webview2 keeps the ICoreWebView2 interface to itself and has no
// binding for this event, so it is called here through the interfaces'
// method tables, by slot number (WebView2.h in the WebView2 SDK; the test
// checks the numbers against go-webview2's own tables).

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	pGetWindowLongW     = user32.NewProc("GetWindowLongW")
	pSetWindowLongW     = user32.NewProc("SetWindowLongW")
	pGetWindowPlacement = user32.NewProc("GetWindowPlacement")
	pSetWindowPlacement = user32.NewProc("SetWindowPlacement")
	pSetWindowPos       = user32.NewProc("SetWindowPos")
	pMonitorFromWindow  = user32.NewProc("MonitorFromWindow")
	pGetMonitorInfoW    = user32.NewProc("GetMonitorInfoW")
)

// Method slots: IUnknown's three methods first, then the interface's own,
// in the order WebView2.h declares them.
const (
	slotRelease = 2
	// ICoreWebView2Controller::get_CoreWebView2
	slotControllerCoreWebView2 = 25
	// ICoreWebView2::add_ContainsFullScreenElementChanged
	slotAddContainsFullScreenElementChanged = 52
	// ICoreWebView2::get_ContainsFullScreenElement
	slotContainsFullScreenElement = 54
)

const (
	gwlStyle   = -16
	gwlExStyle = -20

	monitorDefaultToNearest = 2

	swpNoSize        = 0x0001
	swpNoMove        = 0x0002
	swpNoZOrder      = 0x0004
	swpFrameChanged  = 0x0020
	swpShowWindow    = 0x0040
	swpNoOwnerZOrder = 0x0200
	hwndTop          = 0

	sOK          = 0
	eNoInterface = 0x80004002
	ePointer     = 0x80004003
)

const errFullScreenSlot = "webview: WebView2 full screen: %s failed (0x%08x)"

var (
	iidIUnknown = windows.GUID{Data1: 0x00000000, Data2: 0x0000, Data3: 0x0000, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	// ICoreWebView2ContainsFullScreenElementChangedEventHandler
	iidFullScreenHandler = windows.GUID{Data1: 0xe45d98b1, Data2: 0xafef, Data3: 0x45be, Data4: [8]byte{0x8b, 0xaf, 0x6c, 0x77, 0x28, 0x86, 0x7f, 0x73}}
)

// windowPlacement is WINDOWPLACEMENT: a window's normal size and place,
// and whether it is maximised, which full screen puts back.
type windowPlacement struct {
	Length         uint32
	Flags          uint32
	ShowCmd        uint32
	MinPosition    point
	MaxPosition    point
	NormalPosition screenRect
}

// monitorInfo is MONITORINFO.
type monitorInfo struct {
	Size    uint32
	Monitor screenRect // the whole monitor, taskbar included
	Work    screenRect // without the taskbar
	Flags   uint32
}

// winFullScreen is a window's full screen state: whether it is on, and
// what to put back when it ends.
type winFullScreen struct {
	on        bool
	style, ex uint32
	place     windowPlacement
}

// comCall calls method slot of the COM object obj with obj and args and
// returns the HRESULT. Like go-webview2's ComProc.Call, it keeps pointers
// passed as uintptr alive and in place for the call.
//
//go:uintptrescapes
func comCall(obj unsafe.Pointer, slot int, args ...uintptr) uint32 {
	vtbl := *(*unsafe.Pointer)(obj)
	fn := *(*uintptr)(unsafe.Add(vtbl, uintptr(slot)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{uintptr(obj)}, args...)...)
	return uint32(r)
}

// failed reports whether an HRESULT is an error.
func failed(hr uint32) bool { return int32(hr) < 0 }

// fsHandler is a COM object, an
// ICoreWebView2ContainsFullScreenElementChangedEventHandler, for one window.
type fsHandler struct {
	vtbl *fsHandlerVtbl
	hwnd uintptr
	refs int32
}

type fsHandlerVtbl struct{ QueryInterface, AddRef, Release, Invoke uintptr }

var (
	fsVtblOnce sync.Once
	fsVtbl     fsHandlerVtbl

	// fsLive holds every handler that WebView2 may still call: the
	// garbage collector cannot see WebView2's references. A handler leaves
	// it when its last reference is released.
	fsMu   sync.Mutex
	fsLive = map[*fsHandler]struct{}{}
)

// newFSHandler makes a handler for the window hwnd, with one reference:
// the caller's. The method table's callbacks are made once per process,
// since Windows allows only so many.
func newFSHandler(hwnd uintptr) *fsHandler {
	fsVtblOnce.Do(func() {
		fsVtbl = fsHandlerVtbl{
			QueryInterface: windows.NewCallback(fsQueryInterface),
			AddRef:         windows.NewCallback(fsAddRef),
			Release:        windows.NewCallback(fsRelease),
			Invoke:         windows.NewCallback(fsInvoke),
		}
	})
	h := &fsHandler{vtbl: &fsVtbl, hwnd: hwnd, refs: 1}
	fsMu.Lock()
	fsLive[h] = struct{}{}
	fsMu.Unlock()
	return h
}

func fsQueryInterface(h *fsHandler, iid *windows.GUID, out *unsafe.Pointer) uintptr {
	if out == nil {
		return ePointer
	}
	if iid != nil && (*iid == iidIUnknown || *iid == iidFullScreenHandler) {
		*out = unsafe.Pointer(h)
		fsAddRef(h)
		return sOK
	}
	*out = nil
	return eNoInterface
}

func fsAddRef(h *fsHandler) uintptr { return uintptr(atomic.AddInt32(&h.refs, 1)) }

func fsRelease(h *fsHandler) uintptr {
	n := atomic.AddInt32(&h.refs, -1)
	if n == 0 {
		fsMu.Lock()
		delete(fsLive, h)
		fsMu.Unlock()
	}
	return uintptr(n)
}

// fsInvoke is the event: sender, the ICoreWebView2, now has a full screen
// element or no longer has one. WebView2 calls it on the UI thread.
func fsInvoke(h *fsHandler, sender, _ unsafe.Pointer) uintptr {
	var on int32 // BOOL
	if sender == nil || failed(comCall(sender, slotContainsFullScreenElement, uintptr(unsafe.Pointer(&on)))) {
		return sOK
	}
	if a := theApp; a != nil {
		if w := a.windows[h.hwnd]; w != nil {
			w.setFullScreen(on != 0)
		}
	}
	return sOK
}

// watchFullScreen has WebView2 tell the window when its page goes in or out
// of full screen.
func (w *winWindow) watchFullScreen() error {
	if w.web == nil || w.web.GetController() == nil {
		return errors.New("webview: WebView2 full screen: no controller")
	}
	var core unsafe.Pointer // ICoreWebView2, with a reference for us
	if hr := comCall(unsafe.Pointer(w.web.GetController()), slotControllerCoreWebView2, uintptr(unsafe.Pointer(&core))); failed(hr) || core == nil {
		return fmt.Errorf(errFullScreenSlot, "get_CoreWebView2", hr)
	}
	defer comCall(core, slotRelease)
	h := newFSHandler(w.hwnd)
	// WebView2 takes its own reference when it accepts the handler.
	defer fsRelease(h)
	var token int64 // EventRegistrationToken; the handler stays for the web view's life
	if hr := comCall(core, slotAddContainsFullScreenElementChanged, uintptr(unsafe.Pointer(h)), uintptr(unsafe.Pointer(&token))); failed(hr) {
		return fmt.Errorf(errFullScreenSlot, "add_ContainsFullScreenElementChanged", hr)
	}
	return nil
}

// setFullScreen puts the window into full screen, borderless over the whole
// monitor it is mostly on, or back to the style, size and place it had (a
// maximised window comes back maximised). The web view follows the window
// (WM_SIZE).
func (w *winWindow) setFullScreen(on bool) {
	if w.closed {
		return
	}
	enter, leave := fullScreenChange(w.fs.on, on, w.opts.Overlay)
	switch {
	case enter:
		mon, _, _ := pMonitorFromWindow.Call(w.hwnd, monitorDefaultToNearest)
		mi := monitorInfo{}
		mi.Size = uint32(unsafe.Sizeof(mi))
		if mon == 0 {
			return
		}
		if r, _, _ := pGetMonitorInfoW.Call(mon, uintptr(unsafe.Pointer(&mi))); r == 0 {
			return
		}
		fs := winFullScreen{on: true}
		fs.place.Length = uint32(unsafe.Sizeof(fs.place))
		if r, _, _ := pGetWindowPlacement.Call(w.hwnd, uintptr(unsafe.Pointer(&fs.place))); r == 0 {
			return
		}
		fs.style, fs.ex = w.windowLong(gwlStyle), w.windowLong(gwlExStyle)
		w.fs = fs
		style, ex := fullScreenStyles(fs.style, fs.ex)
		w.setWindowLong(gwlStyle, style)
		w.setWindowLong(gwlExStyle, ex)
		x, y, cx, cy := mi.Monitor.bounds()
		pSetWindowPos.Call(w.hwnd, hwndTop, uintptr(x), uintptr(y), uintptr(cx), uintptr(cy),
			swpNoOwnerZOrder|swpFrameChanged|swpShowWindow)
	case leave:
		fs := w.fs
		w.fs = winFullScreen{}
		w.setWindowLong(gwlStyle, fs.style)
		w.setWindowLong(gwlExStyle, fs.ex)
		pSetWindowPlacement.Call(w.hwnd, uintptr(unsafe.Pointer(&fs.place)))
		pSetWindowPos.Call(w.hwnd, 0, 0, 0, 0, 0,
			swpNoMove|swpNoSize|swpNoZOrder|swpNoOwnerZOrder|swpFrameChanged)
	}
	if w.web != nil {
		w.web.Resize()
		w.web.NotifyParentWindowPositionChanged()
	}
}

// windowLong reads a window's style or extended style. Both are 32 bits,
// so GetWindowLongW serves on 32-bit and 64-bit Windows alike.
func (w *winWindow) windowLong(index int32) uint32 {
	r, _, _ := pGetWindowLongW.Call(w.hwnd, uintptr(index))
	return uint32(r)
}

func (w *winWindow) setWindowLong(index int32, v uint32) {
	pSetWindowLongW.Call(w.hwnd, uintptr(index), uintptr(v))
}
