package webview

// Windows: WebView2 through its COM interface (github.com/jchv/go-webview2's
// edge package, which embeds Microsoft's BSD-licensed WebView2Loader and
// loads it from memory), in plain Win32 windows; the tray icon is
// Shell_NotifyIcon. All system calls, no cgo.

import (
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/jchv/go-webview2/pkg/edge"
	"github.com/jchv/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/dpiaware"
)

var (
	user32  = windows.NewLazySystemDLL("user32.dll")
	shell32 = windows.NewLazySystemDLL("shell32.dll")
	ole32   = windows.NewLazySystemDLL("ole32.dll")

	pDwmSetWindowAttribute = windows.NewLazySystemDLL("dwmapi.dll").NewProc("DwmSetWindowAttribute")

	pRegisterClassExW         = user32.NewProc("RegisterClassExW")
	pCreateWindowExW          = user32.NewProc("CreateWindowExW")
	pDefWindowProcW           = user32.NewProc("DefWindowProcW")
	pDestroyWindow            = user32.NewProc("DestroyWindow")
	pShowWindow               = user32.NewProc("ShowWindow")
	pSetForegroundWindow      = user32.NewProc("SetForegroundWindow")
	pIsIconic                 = user32.NewProc("IsIconic")
	pSetWindowTextW           = user32.NewProc("SetWindowTextW")
	pGetMessageW              = user32.NewProc("GetMessageW")
	pTranslateMessage         = user32.NewProc("TranslateMessage")
	pDispatchMessageW         = user32.NewProc("DispatchMessageW")
	pPostMessageW             = user32.NewProc("PostMessageW")
	pPostQuitMessage          = user32.NewProc("PostQuitMessage")
	pLoadImageW               = user32.NewProc("LoadImageW")
	pLoadIconW                = user32.NewProc("LoadIconW")
	pGetSystemMetrics         = user32.NewProc("GetSystemMetrics")
	pGetDpiForSystem          = user32.NewProc("GetDpiForSystem")
	pCreatePopupMenu          = user32.NewProc("CreatePopupMenu")
	pAppendMenuW              = user32.NewProc("AppendMenuW")
	pTrackPopupMenu           = user32.NewProc("TrackPopupMenu")
	pDestroyMenu              = user32.NewProc("DestroyMenu")
	pGetCursorPos             = user32.NewProc("GetCursorPos")
	pRegisterWindowMessageW   = user32.NewProc("RegisterWindowMessageW")
	pShellNotifyIconW         = shell32.NewProc("Shell_NotifyIconW")
	pCoInitializeEx           = ole32.NewProc("CoInitializeEx")
	pGetModuleHandleW         = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetModuleHandleW")
	pFlashWindow              = user32.NewProc("FlashWindow")
	pFlashWindowEx            = user32.NewProc("FlashWindowEx")
	pBringWindowToTop         = user32.NewProc("BringWindowToTop")
	pAllowSetForegroundWindow = user32.NewProc("AllowSetForegroundWindow")
	pSystemParametersInfoW    = user32.NewProc("SystemParametersInfoW")
	pFillRect                 = user32.NewProc("FillRect")
	pAdjustWindowRectEx       = user32.NewProc("AdjustWindowRectEx")
	pGetClientRect            = user32.NewProc("GetClientRect")
	pCreateSolidBrush         = windows.NewLazySystemDLL("gdi32.dll").NewProc("CreateSolidBrush")
	pDeleteObject             = windows.NewLazySystemDLL("gdi32.dll").NewProc("DeleteObject")
)

const (
	wmDestroy       = 0x0002
	wmMove          = 0x0003
	wmSize          = 0x0005
	wmClose         = 0x0010
	wmEraseBkgnd    = 0x0014
	wmNull          = 0x0000
	wmGetMinMaxInfo = 0x0024
	wmLButtonUp     = 0x0202
	wmRButtonUp     = 0x0205
	wmContextMenu   = 0x007B
	wmApp           = 0x8000
	wmDispatch      = wmApp + 1
	wmTray          = wmApp + 2

	wsExTopmost    = 0x00000008
	wsExToolWindow = 0x00000080
	wsExNoActivate = 0x08000000
	cwUseDefault   = 0x80000000

	swHide        = 0
	swShow        = 5
	swRestore     = 9
	swShowNoActiv = 4

	nimAdd     = 0
	nimModify  = 1
	nimDelete  = 2
	nifMessage = 0x1
	nifIcon    = 0x2
	nifTip     = 0x4
	nifInfo    = 0x10
	niifInfo   = 0x1

	flashwAll       = 0x3 // caption and task bar button
	flashwTimerNoFG = 0xc // until the window comes to the foreground

	mfString    = 0x0
	mfGrayed    = 0x1
	mfSeparator = 0x800
	tpmReturn   = 0x0100
	tpmRight    = 0x0002

	smCxScreen = 0
)

type wndClassExW struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   windows.Handle
	Icon       windows.Handle
	Cursor     windows.Handle
	Background windows.Handle
	MenuName   *uint16
	ClassName  *uint16
	IconSm     windows.Handle
}

type point struct{ X, Y int32 }

// flashWInfo is FLASHWINFO.
type flashWInfo struct {
	Size    uint32
	Hwnd    uintptr
	Flags   uint32
	Count   uint32
	Timeout uint32
}

type winMsg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      point
	Private uint32
}

type minMaxInfo struct {
	Reserved, MaxSize, MaxPosition, MinTrackSize, MaxTrackSize point
}

type notifyIconData struct {
	Size            uint32
	Wnd             uintptr
	ID              uint32
	Flags           uint32
	CallbackMessage uint32
	Icon            windows.Handle
	Tip             [128]uint16
	State           uint32
	StateMask       uint32
	Info            [256]uint16
	Version         uint32
	InfoTitle       [64]uint16
	InfoFlags       uint32
	GUID            windows.GUID
	BalloonIcon     windows.Handle
}

func probe() (Info, error) {
	v, err := webviewloader.GetInstalledVersion()
	if err != nil {
		return Info{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if v == "" {
		return Info{}, fmt.Errorf("%w: the Microsoft Edge WebView2 runtime is not installed", ErrUnavailable)
	}
	return Info{Engine: "WebView2", Version: v}, nil
}

type winApp struct {
	cfg      Config
	instance windows.Handle
	icon     uintptr
	helper   uintptr // hidden window: dispatch and tray messages
	dpi      int

	qmu   sync.Mutex
	queue []func()

	windows map[uintptr]*winWindow
	tray    *Tray
	trayOn  bool
	taskbar uint32 // "TaskbarCreated": Explorer restarted, add the icon again
	webErr  error  // WebView2 failed in a way that rules out more windows
}

type winWindow struct {
	app    *winApp
	hwnd   uintptr
	opts   Options
	web    *edge.Chromium
	closed bool
	zoom   float64 // the page's zoom, 0 before it is set (scalePage)
	// brush paints the page's background before the page has drawn (0:
	// none).
	brush uintptr
	// revealed: the window's first show is done or no longer due
	// (firstPaint).
	revealed bool
	// fs: the page has an element in full screen, and the window covers
	// its monitor (fullscreen_windows.go).
	fs winFullScreen
}

var (
	theApp     *winApp
	classOnce  sync.Once
	className  = windows.StringToUTF16Ptr("RemoHopWebView")
	helperName = windows.StringToUTF16Ptr("RemoHopHelper")
)

func run(cfg Config, setup func(App)) error {
	if _, err := probe(); err != nil {
		return err
	}
	dpiaware.Enable()
	pCoInitializeEx.Call(0, 2) // COINIT_APARTMENTTHREADED; WebView2 needs an STA
	inst, _, _ := pGetModuleHandleW.Call(0)
	a := &winApp{cfg: cfg, instance: windows.Handle(inst), windows: map[uintptr]*winWindow{}, dpi: 96}
	if d, _, _ := pGetDpiForSystem.Call(); d != 0 {
		a.dpi = int(d)
	}
	// The program's icon (resource 1, see packaging/quick/gen), else the
	// standard application icon.
	a.icon, _, _ = pLoadImageW.Call(inst, 1, 1 /* IMAGE_ICON */, 0, 0, 0x40|0x8000 /* LR_DEFAULTSIZE|LR_SHARED */)
	if a.icon == 0 {
		a.icon, _, _ = pLoadIconW.Call(0, 32512 /* IDI_APPLICATION */)
	}
	theApp = a
	var regErr error
	classOnce.Do(func() {
		proc := windows.NewCallback(wndProc)
		for _, name := range []*uint16{className, helperName} {
			wc := wndClassExW{WndProc: proc, Instance: a.instance, ClassName: name, Icon: windows.Handle(a.icon), IconSm: windows.Handle(a.icon)}
			wc.Size = uint32(unsafe.Sizeof(wc))
			wc.Cursor = loadCursor()
			if r, _, err := pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
				regErr = err
			}
		}
	})
	if regErr != nil {
		return fmt.Errorf("webview: RegisterClassEx: %v", regErr)
	}
	a.helper, _, _ = pCreateWindowExW.Call(0, uintptr(unsafe.Pointer(helperName)), 0, 0, 0, 0, 0, 0, 0, 0, inst, 0)
	if a.helper == 0 {
		return errors.New("webview: could not create the helper window")
	}
	tc := windows.StringToUTF16Ptr("TaskbarCreated")
	r, _, _ := pRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(tc)))
	a.taskbar = uint32(r)
	setup(a)
	var m winMsg
	for {
		r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	a.removeTray()
	return nil
}

func loadCursor() windows.Handle {
	r, _, _ := user32.NewProc("LoadCursorW").Call(0, 32512 /* IDC_ARROW */)
	return windows.Handle(r)
}

func (a *winApp) scale(v int) uintptr { return uintptr(v * a.dpi / 96) }

func wndProc(hwnd, msg, wp, lp uintptr) uintptr {
	a := theApp
	if a == nil {
		r, _, _ := pDefWindowProcW.Call(hwnd, msg, wp, lp)
		return r
	}
	if hwnd == a.helper {
		switch {
		case msg == wmDispatch:
			a.drain()
			return 0
		case msg == wmTray:
			switch lp & 0xffff {
			case wmLButtonUp:
				if a.tray != nil && a.tray.OnActivate != nil {
					a.tray.OnActivate()
				}
			case wmRButtonUp, wmContextMenu:
				a.showMenu()
			}
			return 0
		case a.taskbar != 0 && uint32(msg) == a.taskbar:
			if a.trayOn {
				a.trayOn = false
				a.SetTray(a.tray)
			}
			return 0
		}
	}
	if w := a.windows[hwnd]; w != nil {
		switch msg {
		case wmSize:
			if w.web != nil {
				w.scalePage()
				w.web.Resize()
			}
			return 0
		case wmMove:
			if w.web != nil {
				w.web.NotifyParentWindowPositionChanged()
			}
		case wmClose:
			if w.opts.OnClose == nil || w.opts.OnClose() {
				pDestroyWindow.Call(hwnd)
			}
			return 0
		case wmEraseBkgnd:
			if w.brush != 0 {
				var rc struct{ Left, Top, Right, Bottom int32 }
				pGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&rc)))
				pFillRect.Call(wp, uintptr(unsafe.Pointer(&rc)), w.brush)
				return 1
			}
		case wmDestroy:
			w.closed = true
			delete(a.windows, hwnd)
			if w.brush != 0 {
				pDeleteObject.Call(w.brush)
				w.brush = 0
			}
			return 0
		case wmGetMinMaxInfo:
			if w.opts.MinWidth > 0 || w.opts.MinHeight > 0 {
				mmi := *(**minMaxInfo)(unsafe.Pointer(&lp)) // lp is a pointer the system passes
				mmi.MinTrackSize = point{int32(a.scale(w.opts.MinWidth)), int32(a.scale(w.opts.MinHeight))}
			}
			return 0
		}
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wp, lp)
	return r
}

func (a *winApp) Dispatch(fn func()) {
	a.qmu.Lock()
	a.queue = append(a.queue, fn)
	a.qmu.Unlock()
	pPostMessageW.Call(a.helper, wmDispatch, 0, 0)
}

func (a *winApp) drain() {
	a.qmu.Lock()
	q := a.queue
	a.queue = nil
	a.qmu.Unlock()
	for _, fn := range q {
		fn()
	}
}

func (a *winApp) Quit() { a.Dispatch(func() { pPostQuitMessage.Call(0) }) }

func (a *winApp) NewWindow(o Options) (Window, error) {
	width, height := o.Size()
	title := windows.StringToUTF16Ptr(o.Title)
	style, ex := uintptr(wsOverlappedWindow), uintptr(0)
	x, y := uintptr(cwUseDefault), uintptr(cwUseDefault)
	if o.ScaleWidth > 0 {
		// The page has the size asked for, so that it is not zoomed at
		// first; the title bar and the border come on top.
		var rc struct{ Left, Top, Right, Bottom int32 }
		if r, _, _ := pAdjustWindowRectEx.Call(uintptr(unsafe.Pointer(&rc)), style, 0, ex); r != 0 && a.dpi > 0 {
			fw, fh := (int(rc.Right-rc.Left)*96+a.dpi-1)/a.dpi, (int(rc.Bottom-rc.Top)*96+a.dpi-1)/a.dpi
			width, height = width+fw, height+fh
			if o.MinWidth > 0 && o.MinHeight > 0 {
				o.MinWidth, o.MinHeight = o.MinWidth+fw, o.MinHeight+fh
			}
		}
	}
	if !o.Overlay {
		// Fit the work area (a 1366x768 laptop is smaller than the size
		// asked for) and centre the window in it.
		var wa struct{ Left, Top, Right, Bottom int32 }
		if r, _, _ := pSystemParametersInfoW.Call(0x0030 /* SPI_GETWORKAREA */, 0, uintptr(unsafe.Pointer(&wa)), 0); r != 0 && a.dpi > 0 {
			aw, ah := int(wa.Right-wa.Left)*96/a.dpi, int(wa.Bottom-wa.Top)*96/a.dpi
			width, height, o.MinWidth, o.MinHeight = fitArea(width, height, o.MinWidth, o.MinHeight, aw, ah)
			x = uintptr(int(wa.Left) + (int(wa.Right-wa.Left)-int(a.scale(width)))/2)
			y = uintptr(int(wa.Top) + (int(wa.Bottom-wa.Top)-int(a.scale(height)))/2)
		}
	}
	if o.Overlay {
		// The bottom-right corner of the work area (above the task bar),
		// where notifications appear, away from the app's window.
		// No WS_BORDER: the page draws the card's edge, and Windows 11
		// its rounded one (roundCorners).
		style, ex = wsPopup, wsExTopmost|wsExToolWindow|wsExNoActivate
		ox, oy := a.overlayOrigin(o.Corner, width, height)
		x, y = uintptr(ox), uintptr(oy)
	}
	hwnd, _, err := pCreateWindowExW.Call(ex, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(title)), style,
		x, y, a.scale(width), a.scale(height), 0, 0, uintptr(a.instance), 0)
	if hwnd == 0 {
		return nil, fmt.Errorf("webview: CreateWindowEx: %v", err)
	}
	if o.Overlay {
		roundCorners(hwnd)
	}
	w := &winWindow{app: a, hwnd: hwnd, opts: o}
	a.windows[hwnd] = w
	// Until its page has drawn, the window shows the page's own background
	// (WM_ERASEBKGND, and WebView2's default background), not white.
	rgb, dark, hasBg := o.BackgroundFor(systemDark())
	if hasBg {
		w.brush, _, _ = pCreateSolidBrush.Call(uintptr(rgb[0]) | uintptr(rgb[1])<<8 | uintptr(rgb[2])<<16)
	}
	if dark {
		darkTitleBar(hwnd)
	}
	// The window is shown once the page has loaded (firstPaint), not
	// before WebView2 starts: creating its environment and loading the
	// page take seconds on a cold start, and the window was blank until
	// then. If the page is slow, it shows after firstPaintWait anyway, in
	// the page's colour.
	//
	// On a cold start the fallback can come while Embed still waits for
	// WebView2: Embed's own message loop dispatches it, and the window then
	// shows in the page's colour (w.web is still nil; it is set up below).
	// If WebView2 fails, the window is destroyed (WM_DESTROY takes it out
	// of a.windows and marks it closed) and the fallback does nothing.
	if !o.Hidden {
		time.AfterFunc(firstPaintWait, func() { a.Dispatch(w.firstPaint) })
	}
	web, err := a.newWebView(hwnd, func(web *edge.Chromium) {
		// Called on every navigation (a reload, a language change);
		// firstPaint acts only on the first (revealed).
		web.NavigationCompletedCallback = func(*edge.ICoreWebView2, *edge.ICoreWebView2NavigationCompletedEventArgs) {
			w.firstPaint()
		}
	})
	if err != nil {
		pDestroyWindow.Call(hwnd)
		return nil, err
	}
	if hasBg {
		if c2 := web.GetController().GetICoreWebView2Controller2(); c2 != nil {
			c2.PutDefaultBackgroundColor(edge.COREWEBVIEW2_COLOR{A: 255, R: rgb[0], G: rgb[1], B: rgb[2]})
		}
	}
	if s, err := web.GetSettings(); err == nil {
		s.PutAreDefaultContextMenusEnabled(false)
		s.PutAreDevToolsEnabled(false)
		s.PutIsStatusBarEnabled(false)
		s.PutAreHostObjectsAllowed(false)
		s.PutIsWebMessageEnabled(false)
	}
	w.web = web
	if !o.Overlay {
		// An element in full screen (the remote desktop's Full screen) takes
		// the whole monitor, not only the web view. Without it the page still
		// works, in a window with its title bar.
		_ = w.watchFullScreen()
	}
	w.scalePage()
	web.Resize()
	// The window is not on screen yet. WebView2 starts out visible; told it
	// is hidden, the show that follows (firstPaint, or Show for a window
	// created hidden) is a change it acts on. A web view made under a hidden
	// window and never told so stayed blank when the window was shown (the
	// app started hidden at logon and opened from the tray later).
	if !w.revealed {
		w.webVisible(false)
	}
	web.Navigate(o.URL)
	return w, nil
}

// newWebView starts WebView2 in hwnd, with its data in the app's DataDir.
//
// go-webview2 does not report every failure: it reads the HRESULT its
// completion handlers get as an int64 (pkg/edge/chromium.go,
// EnvironmentCompleted and CreateCoreWebView2ControllerCompleted), which
// on a 64-bit uintptr is never negative, so a failed environment or
// controller goes on as a success with a nil pointer and panics inside
// the handler, called from Windows. The commonest cause is a data
// directory this process cannot write (an access list from another
// elevation, see config.MakePrivate), so that is checked first and
// reported by name; anything else is caught by embed. After a panic in
// WebView2's handlers its state is unknown, so no other window tries it.
func (a *winApp) newWebView(hwnd uintptr, configure func(*edge.Chromium)) (*edge.Chromium, error) {
	if a.webErr != nil {
		return nil, a.webErr
	}
	dir := a.cfg.DataDir
	if err := checkDataDir(dir); err != nil {
		return nil, err
	}
	web := edge.NewChromium()
	web.DataPath = dir
	configure(web)
	if err := embed(web, hwnd); err != nil {
		if errors.Is(err, errWebViewPanic) {
			a.webErr = err
		}
		return nil, fmt.Errorf("%w: WebView2 could not start (its data is in %s): %v", ErrUnavailable, dir, err)
	}
	return web, nil
}

// errWebViewPanic: go-webview2 panicked while WebView2 started.
var errWebViewPanic = errors.New("WebView2 failed while starting")

// embedder is what embed needs of an *edge.Chromium (a fake in tests).
type embedder interface {
	Embed(hwnd uintptr) bool
	GetController() *edge.ICoreWebView2Controller
}

// embed runs w.Embed, turning a panic in it (go-webview2 going on with
// a nil controller or web view, see newWebView) into an error, and checks
// that it ended with a controller: a web view without one would panic at
// its first use. The web view itself is set together with the
// controller, by go-webview2's handler, which dereferences it at once:
// had it been nil, that would have panicked.
func embed(w embedder, hwnd uintptr) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: %v", errWebViewPanic, r)
		}
	}()
	growStack()
	if !w.Embed(hwnd) {
		return errors.New("WebView2 could not create its environment")
	}
	if w.GetController() == nil {
		return errors.New("WebView2 created no controller")
	}
	return nil
}

// embedStack is how much stack growStack makes room for.
const embedStack = 64 << 10

// growStack makes the calling goroutine's stack big enough for Windows to
// report a memory fault on it.
//
// The panics embed turns into errors are nil pointer dereferences: memory
// faults, which Windows reports on the stack of the code that faulted,
// here the goroutine's own. Before calling Go's handler it writes there
// the processor's whole register state, which on recent server processors
// (AVX-512, AMX) is up to about 11 KB; on some GitHub Windows runners
// the report took about 12.6 KB below the faulting code. Go keeps only
// 4 to 5 KB free under a goroutine's frames for this, and a new goroutine
// starts with an 8 KB stack, so Windows wrote past its end. Go 1.26.12
// checks for that and stops the process ("exception dispatched below
// goroutine stack bottom") instead of recovering the panic, as this
// package's tests did on those runners. A frame of embedStack bytes makes
// Go move the goroutine to a stack at least twice that size, which it
// keeps while go-webview2 starts: a stack is shrunk only by a garbage
// collection, by half each time, and not while the goroutine waits in a
// system call (GetMessage), where it spends that time.
//
//go:noinline
func growStack() {
	var buf [embedStack]byte
	touchStack(buf[:])
}

// touchStack keeps growStack's frame from being optimised away.
//
//go:noinline
func touchStack(b []byte) { b[len(b)-1] = 0 }

// checkDataDir makes sure WebView2 can keep its data in dir, and says
// why not, and what to do, if it cannot.
func checkDataDir(dir string) error {
	if dir == "" {
		return nil // WebView2 picks a directory next to the program
	}
	err := os.MkdirAll(dir, 0o700)
	if err == nil {
		err = config.CanWrite(dir)
	}
	if err != nil {
		return fmt.Errorf("%w: WebView2 could not create its data in %s (%v); this Windows account needs full control of that folder: "+
			"start RemoHop once as administrator (Run as administrator) to repair it, or delete the folder (it holds only the window's cache)",
			ErrUnavailable, dir, err)
	}
	return nil
}

// firstPaintWait is how long a new window waits for its page before it
// shows anyway.
const firstPaintWait = 3 * time.Second

// firstPaint shows a new window once, when its page has loaded or
// firstPaintWait has passed. A window created hidden, or already shown or
// hidden by the program, is left as it is.
func (w *winWindow) firstPaint() {
	if w.closed || w.revealed {
		return
	}
	w.revealed = true
	if w.opts.Hidden {
		return
	}
	if w.opts.Overlay {
		pShowWindow.Call(w.hwnd, swShowNoActiv)
		w.webVisible(true)
		return
	}
	pShowWindow.Call(w.hwnd, swShow)
	pSetForegroundWindow.Call(w.hwnd)
	w.webVisible(true)
	if w.web != nil {
		w.web.Resize()
		w.web.Focus()
	}
}

// systemDark reports whether Windows is set to dark mode for apps.
func systemDark() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue("AppsUseLightTheme")
	return err == nil && v == 0
}

// darkTitleBar asks Windows 10 2004+ and 11 for a dark title bar
// (DWMWA_USE_IMMERSIVE_DARK_MODE); earlier versions ignore it.
func darkTitleBar(hwnd uintptr) {
	if pDwmSetWindowAttribute.Find() != nil {
		return
	}
	on := uint32(1)
	pDwmSetWindowAttribute.Call(hwnd, 20 /* DWMWA_USE_IMMERSIVE_DARK_MODE */, uintptr(unsafe.Pointer(&on)), unsafe.Sizeof(on))
}

// roundCorners asks Windows 11 to round a popup window's corners, as it
// does other windows', and draw its edge (DWMWA_WINDOW_CORNER_PREFERENCE,
// DWMWCP_ROUND). Earlier versions refuse it and keep square corners.
func roundCorners(hwnd uintptr) {
	if pDwmSetWindowAttribute.Find() != nil {
		return
	}
	pref := uint32(2) // DWMWCP_ROUND
	pDwmSetWindowAttribute.Call(hwnd, 33 /* DWMWA_WINDOW_CORNER_PREFERENCE */, uintptr(unsafe.Pointer(&pref)), unsafe.Sizeof(pref))
}

// overlayOrigin is where an overlay window of width x height (logical
// pixels) goes: corner c of the work area (the screen above the task bar),
// in physical pixels.
func (a *winApp) overlayOrigin(c Corner, width, height int) (int32, int32) {
	var wa struct{ Left, Top, Right, Bottom int32 }
	if r, _, _ := pSystemParametersInfoW.Call(0x0030 /* SPI_GETWORKAREA */, 0, uintptr(unsafe.Pointer(&wa)), 0); r == 0 {
		sw, _, _ := pGetSystemMetrics.Call(smCxScreen)
		sh, _, _ := pGetSystemMetrics.Call(1 /* SM_CYSCREEN */)
		wa.Right, wa.Bottom = int32(sw), int32(sh)-int32(a.scale(48))
	}
	dx, dy := overlayOffset(c, int(wa.Right-wa.Left), int(wa.Bottom-wa.Top),
		int(a.scale(width)), int(a.scale(height)), int(a.scale(overlayMargin)))
	return wa.Left + int32(dx), wa.Top + int32(dy)
}

// Place moves an overlay window to corner c, resized to width x height
// (nativeui.Placer).
func (w *winWindow) Place(c Corner, width, height int) {
	if w.closed || !w.opts.Overlay {
		return
	}
	w.opts.Corner = c
	x, y := w.app.overlayOrigin(c, width, height)
	pSetWindowPos.Call(w.hwnd, ^uintptr(0) /* HWND_TOPMOST */, uintptr(x), uintptr(y),
		w.app.scale(width), w.app.scale(height), 0x0010 /* SWP_NOACTIVATE */)
}

// slotPutZoomFactor is ICoreWebView2Controller::put_ZoomFactor, which
// go-webview2 has in its table but no method for.
const slotPutZoomFactor = 8

// scalePage zooms the page to the window's size (Options.PageZoom). The
// zoom is a double, which Go passes to Windows only on amd64 (SyscallN puts
// the first four arguments in the floating point registers too); elsewhere
// the page is not scaled and its narrow layout remains.
func (w *winWindow) scalePage() {
	if runtime.GOARCH != "amd64" || w.closed || w.web == nil || w.app.dpi <= 0 {
		return
	}
	var rc struct{ Left, Top, Right, Bottom int32 }
	if r, _, _ := pGetClientRect.Call(w.hwnd, uintptr(unsafe.Pointer(&rc))); r == 0 {
		return
	}
	dip := func(px int32) float64 { return float64(px) * 96 / float64(w.app.dpi) }
	z, ok := w.opts.PageZoom(dip(rc.Right-rc.Left), dip(rc.Bottom-rc.Top))
	c := w.web.GetController()
	if !ok || z == w.zoom || c == nil {
		return
	}
	if !failed(comCall(unsafe.Pointer(c), slotPutZoomFactor, uintptr(math.Float64bits(z)))) {
		w.zoom = z
	}
}

func (w *winWindow) Navigate(url string) {
	if !w.closed {
		w.web.Navigate(url)
	}
}

func (w *winWindow) SetTitle(t string) {
	if !w.closed {
		pSetWindowTextW.Call(w.hwnd, uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(t))))
	}
}

func (w *winWindow) Show() {
	if w.closed {
		return
	}
	w.revealed = true
	if w.opts.Overlay {
		pShowWindow.Call(w.hwnd, swShowNoActiv)
		w.webVisible(true)
		return
	}
	if r, _, _ := pIsIconic.Call(w.hwnd); r != 0 {
		pShowWindow.Call(w.hwnd, swRestore)
	} else {
		pShowWindow.Call(w.hwnd, swShow)
	}
	w.webVisible(true)
	// Windows lets a background process take the foreground only in some
	// cases; when it refuses, the task bar button flashes instead.
	pAllowSetForegroundWindow.Call(uintptr(windows.GetCurrentProcessId()))
	pBringWindowToTop.Call(w.hwnd)
	if r, _, _ := pSetForegroundWindow.Call(w.hwnd); r == 0 {
		// Flash the task bar button until the window comes to the front,
		// not once: a single flash is easily missed.
		fi := flashWInfo{Hwnd: w.hwnd, Flags: flashwAll | flashwTimerNoFG}
		fi.Size = uint32(unsafe.Sizeof(fi))
		if r, _, _ := pFlashWindowEx.Call(uintptr(unsafe.Pointer(&fi))); r == 0 {
			pFlashWindow.Call(w.hwnd, 1)
		}
	}
	if w.web != nil {
		w.web.Focus()
	}
}

func (w *winWindow) Hide() {
	if !w.closed {
		w.revealed = true
		pShowWindow.Call(w.hwnd, swHide)
		w.webVisible(false)
	}
}

// webVisible tells WebView2 whether its page shows. Hiding the window
// alone does not: the page would go on reporting itself visible
// (document.hidden false), and act as if the user could see it (the chat
// card marking messages read). Hidden, WebView2 also throttles the page.
func (w *winWindow) webVisible(on bool) {
	if w.web == nil || w.web.GetController() == nil {
		return
	}
	// An error leaves the page as it was; the app does not rely on it
	// (internal/desktop ignores chat/read while the window is hidden).
	if on {
		w.web.Show()
	} else {
		w.web.Hide()
	}
}

func (w *winWindow) Close() {
	if !w.closed {
		pDestroyWindow.Call(w.hwnd)
	}
}

func (a *winApp) nid() notifyIconData {
	n := notifyIconData{Wnd: a.helper, ID: 1}
	n.Size = uint32(unsafe.Sizeof(n))
	return n
}

func (a *winApp) SetTray(t *Tray) error {
	if t == nil {
		a.removeTray()
		a.tray = nil
		return nil
	}
	a.tray = t
	n := a.nid()
	n.Flags = nifMessage | nifIcon | nifTip
	n.CallbackMessage = wmTray
	n.Icon = windows.Handle(a.icon)
	tip, _ := windows.UTF16FromString(t.Tooltip)
	copy(n.Tip[:len(n.Tip)-1], tip)
	op := uintptr(nimModify)
	if !a.trayOn {
		op = nimAdd
	}
	if r, _, err := pShellNotifyIconW.Call(op, uintptr(unsafe.Pointer(&n))); r == 0 {
		return fmt.Errorf("webview: Shell_NotifyIcon: %v", err)
	}
	a.trayOn = true
	return nil
}

// Notify shows a notification from the tray icon (a toast on Windows 10
// and later). Without a tray icon it does nothing.
func (a *winApp) Notify(title, text string) {
	if !a.trayOn {
		return
	}
	n := a.nid()
	n.Flags = nifInfo
	ti, _ := windows.UTF16FromString(title)
	copy(n.InfoTitle[:len(n.InfoTitle)-1], ti)
	tx, _ := windows.UTF16FromString(text)
	copy(n.Info[:len(n.Info)-1], tx)
	n.InfoFlags = niifInfo
	pShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&n)))
}

func (a *winApp) removeTray() {
	if !a.trayOn {
		return
	}
	n := a.nid()
	pShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&n)))
	a.trayOn = false
}

func (a *winApp) showMenu() {
	if a.tray == nil {
		return
	}
	menu, _, _ := pCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer pDestroyMenu.Call(menu)
	items := a.tray.Menu
	for i, m := range items {
		if m.Label == "" {
			pAppendMenuW.Call(menu, mfSeparator, 0, 0)
			continue
		}
		flags := uintptr(mfString)
		if m.Disabled {
			flags |= mfGrayed
		}
		pAppendMenuW.Call(menu, flags, uintptr(i+1), uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(m.Label))))
	}
	var pt point
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	// The menu closes when the user clicks elsewhere only if its owner is
	// the foreground window (a documented quirk of TrackPopupMenu).
	pSetForegroundWindow.Call(a.helper)
	cmd, _, _ := pTrackPopupMenu.Call(menu, tpmReturn|tpmRight, uintptr(pt.X), uintptr(pt.Y), 0, a.helper, 0)
	pPostMessageW.Call(a.helper, wmNull, 0, 0)
	if i := int(cmd) - 1; i >= 0 && i < len(items) && items[i].OnClick != nil && !items[i].Disabled {
		items[i].OnClick()
	}
}
