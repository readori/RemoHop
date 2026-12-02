package desktop

import (
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/readori/RemoHop/internal/dpiaware"
	"github.com/readori/RemoHop/internal/unattended"
)

// Privacy mode on Windows (docs/design/privacy-mode.md): one black window
// over every monitor, left out of every capture with
// SetWindowDisplayAffinity(WDA_EXCLUDEFROMCAPTURE), and low-level keyboard
// and mouse hooks that drop local input but pass injected input (RemoHop's
// own, from SendInput). The window and the hooks live on one locked OS
// thread with its own message loop, and belong to this process: if it
// exits or crashes, Windows removes them with it.

var (
	gdi32    = windows.NewLazySystemDLL("gdi32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	wtsapi32 = windows.NewLazySystemDLL("wtsapi32.dll")

	pvRegisterClassExW         = user32.NewProc("RegisterClassExW")
	pvCreateWindowExW          = user32.NewProc("CreateWindowExW")
	pvDestroyWindow            = user32.NewProc("DestroyWindow")
	pvDefWindowProcW           = user32.NewProc("DefWindowProcW")
	pvShowWindow               = user32.NewProc("ShowWindow")
	pvSetWindowPos             = user32.NewProc("SetWindowPos")
	pvSetLayeredWindowAttrs    = user32.NewProc("SetLayeredWindowAttributes")
	pvSetWindowDisplayAffinity = user32.NewProc("SetWindowDisplayAffinity")
	pvGetMessageW              = user32.NewProc("GetMessageW")
	pvTranslateMessage         = user32.NewProc("TranslateMessage")
	pvDispatchMessageW         = user32.NewProc("DispatchMessageW")
	pvPostThreadMessageW       = user32.NewProc("PostThreadMessageW")
	pvSetWindowsHookExW        = user32.NewProc("SetWindowsHookExW")
	pvUnhookWindowsHookEx      = user32.NewProc("UnhookWindowsHookEx")
	pvCallNextHookEx           = user32.NewProc("CallNextHookEx")
	pvSetTimer                 = user32.NewProc("SetTimer")
	pvInvalidateRect           = user32.NewProc("InvalidateRect")
	pvBeginPaint               = user32.NewProc("BeginPaint")
	pvEndPaint                 = user32.NewProc("EndPaint")
	pvFillRect                 = user32.NewProc("FillRect")
	pvDrawTextW                = user32.NewProc("DrawTextW")
	pvGetStockObject           = gdi32.NewProc("GetStockObject")
	pvSetTextColor             = gdi32.NewProc("SetTextColor")
	pvSetBkMode                = gdi32.NewProc("SetBkMode")
	pvCreateFontW              = gdi32.NewProc("CreateFontW")
	pvSelectObject             = gdi32.NewProc("SelectObject")
	pvDeleteObject             = gdi32.NewProc("DeleteObject")
	pvGetUserDefaultUILanguage = kernel32.NewProc("GetUserDefaultUILanguage")
	pvWTSRegister              = wtsapi32.NewProc("WTSRegisterSessionNotification")
	pvWTSUnRegister            = wtsapi32.NewProc("WTSUnRegisterSessionNotification")
	pvWTSQuery                 = wtsapi32.NewProc("WTSQuerySessionInformationW")
	pvWTSFree                  = wtsapi32.NewProc("WTSFreeMemory")
)

const (
	pvWsPopup          = 0x80000000
	pvWsExTopmost      = 0x00000008
	pvWsExTransparent  = 0x00000020
	pvWsExToolWindow   = 0x00000080
	pvWsExLayered      = 0x00080000
	pvWsExNoActivate   = 0x08000000
	pvLwaAlpha         = 0x2
	pvWdaExcludeFromCC = 0x11 // WDA_EXCLUDEFROMCAPTURE
	pvSwHide           = 0
	pvSwShowNoActivate = 4
	pvSwpNoSize        = 0x0001
	pvSwpNoMove        = 0x0002
	pvSwpNoActivate    = 0x0010
	pvSwpShowWindow    = 0x0040
	pvHwndTopmost      = ^uintptr(0) // (HWND)-1

	pvSmCxScreen        = 0
	pvSmCyScreen        = 1
	pvSmXVirtualScreen  = 76
	pvSmYVirtualScreen  = 77
	pvSmCxVirtualScreen = 78
	pvSmCyVirtualScreen = 79

	pvWmDestroy       = 0x0002
	pvWmClose         = 0x0010
	pvWmPaint         = 0x000F
	pvWmEraseBkgnd    = 0x0014
	pvWmMouseActivate = 0x0021
	pvWmDisplayChange = 0x007E
	pvWmNcHitTest     = 0x0084
	pvWmTimer         = 0x0113
	pvWmWTSSession    = 0x02B1 // WM_WTSSESSION_CHANGE
	pvWmApp           = 0x8000
	pvMaNoActivate    = 3
	pvHtTransparent   = ^uintptr(0) // HTTRANSPARENT, -1

	pvWhKeyboardLL = 13
	pvWhMouseLL    = 14
	pvLLKHInjected = 0x10 // LLKHF_INJECTED
	pvLLMHInjected = 0x01 // LLMHF_INJECTED

	pvWmKeyUp     = 0x0101
	pvWmSysKeyUp  = 0x0105
	pvWmLButtonUp = 0x0202
	pvWmRButtonUp = 0x0205
	pvWmMButtonUp = 0x0208
	pvWmXButtonUp = 0x020C

	pvBlackBrush  = 4
	pvBkTransp    = 1
	pvDtCenter    = 0x0001
	pvDtWordBreak = 0x0010
	pvDtNoPrefix  = 0x0800

	// pvTimer re-asserts the cover's place on top and its size.
	pvTimerID    = 1
	pvTimerEvery = time.Second
	// pvDeskTimer checks that the input desktop is still the user's:
	// the lock screen, Ctrl+Alt+Del and UAC prompts switch to the
	// secure one, where local input must never be blocked.
	pvDeskTimerID    = 2
	pvDeskTimerEvery = 250 * time.Millisecond

	// pvMinBuild is Windows 10 2004, the first with WDA_EXCLUDEFROMCAPTURE.
	pvMinBuild = 19041
)

type pvWndClassEx struct {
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

type pvRect struct{ Left, Top, Right, Bottom int32 }

type pvMsg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	X, Y    int32
	Private uint32
}

type pvPaint struct {
	Hdc       uintptr
	Erase     int32
	Paint     pvRect
	Restore   int32
	IncUpdate int32
	Reserved  [32]byte
}

// KBDLLHOOKSTRUCT and MSLLHOOKSTRUCT.
type pvKbdLL struct {
	VkCode, ScanCode, Flags, Time uint32
	ExtraInfo                     uintptr
}

type pvMouseLL struct {
	X, Y                   int32
	MouseData, Flags, Time uint32
	ExtraInfo              uintptr
}

// platformPrivacy: privacy mode needs Windows 10 2004 or later, and a host
// in the user's session (not the unattended-access service, whose session-0
// process cannot show a window on the user's desktop).
func platformPrivacy() (privacyStart, string) {
	if unattended.Active() {
		return nil, "not available through the RemoHop service with unattended access yet: " +
			"the cover has to be shown by its helper in the user's session, which is not built"
	}
	if v := windows.RtlGetVersion(); v.MajorVersion < 10 || (v.MajorVersion == 10 && v.BuildNumber < pvMinBuild) {
		return nil, fmt.Sprintf("needs Windows 10 version 2004 (build %d) or later, which can hide a window from screen capture; this host runs build %d",
			pvMinBuild, v.BuildNumber)
	}
	return startPrivacyCover, ""
}

// The cover's state. Only one cover exists at a time (privacyHub), and
// these are touched only on its thread (the callbacks once, under a
// sync.Once).
var (
	pvCallbacks sync.Once
	pvWndProcCB uintptr
	pvKbdCB     uintptr
	pvMouseCB   uintptr
	pvClass     *uint16
	pvClassErr  error

	pvHwnd  uintptr
	pvHooks []uintptr
	// pvEnded is set once the cover ended privacy mode on its own (the
	// session locked): the hooks are gone and pass everything meanwhile;
	// pvEndedCB is the hub's ended.
	pvEnded   bool
	pvEndedCB func(code string)
	pvFont    uintptr
	pvSmall   uintptr
	pvVX      int32
	pvVY      int32
	pvLines   [2]string
)

// startPrivacyCover puts the cover up on a thread of its own and returns
// once it is up (or failed), with the function that takes it down. ended is
// called when the cover ends privacy mode on its own (the session locked, a
// secure screen came up), after the hooks are already gone.
func startPrivacyCover(ended func(code string)) (func(), error) {
	type started struct {
		tid uint32
		err error
	}
	ready := make(chan started, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		tid := windows.GetCurrentThreadId()
		pvEnded, pvEndedCB = false, ended
		cleanup, err := pvSetUp()
		ready <- started{tid, err}
		if err != nil {
			return
		}
		defer cleanup()
		var m pvMsg
		for {
			r, _, _ := pvGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(r) <= 0 || m.Message == pvWmApp {
				return
			}
			pvTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
			pvDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
		}
	}()
	s := <-ready
	if s.err != nil {
		<-done
		return nil, s.err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			// The thread has its message queue (made with the
			// window, before ready was sent), so the post cannot
			// be lost. Retry briefly should the queue be full.
			for range 50 {
				if r, _, _ := pvPostThreadMessageW.Call(uintptr(s.tid), pvWmApp, 0, 0); r != 0 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				// The cover goes with the process at the
				// latest; say so rather than wait for ever.
				slog.Warn("desktop: the privacy cover did not confirm it was taken down within 5 s")
			}
		})
	}, nil
}

// pvSetUp creates the window and the hooks on the calling (locked) thread,
// and returns what undoes them. It fails, leaving nothing behind, when the
// window cannot be hidden from capture.
func pvSetUp() (func(), error) {
	dpiaware.Enable() // the window must cover physical pixels
	pvCallbacks.Do(func() {
		pvWndProcCB = windows.NewCallback(pvWndProc)
		pvKbdCB = windows.NewCallback(pvKbdHook)
		pvMouseCB = windows.NewCallback(pvMouseHook)
		pvClass, pvClassErr = windows.UTF16PtrFromString("RemoHopPrivacyCover")
		if pvClassErr != nil {
			return
		}
		var inst windows.Handle
		windows.GetModuleHandleEx(0, nil, &inst)
		brush, _, _ := pvGetStockObject.Call(pvBlackBrush)
		wc := pvWndClassEx{WndProc: pvWndProcCB, Instance: inst, ClassName: pvClass, Background: windows.Handle(brush)}
		wc.Size = uint32(unsafe.Sizeof(wc))
		if r, _, err := pvRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
			pvClassErr = fmt.Errorf("RegisterClassExW: %v", err)
		}
	})
	if pvClassErr != nil {
		return nil, fmt.Errorf("privacy cover: %w", pvClassErr)
	}
	pvLines = pvText()
	// Creating the window also gives the thread its message queue, so
	// that a stop posted once this returns cannot be lost.
	var inst windows.Handle
	windows.GetModuleHandleEx(0, nil, &inst)
	x, y, w, h := pvVirtualScreen()
	pvVX, pvVY = x, y
	hwnd, _, err := pvCreateWindowExW.Call(
		pvWsExTopmost|pvWsExTransparent|pvWsExToolWindow|pvWsExLayered|pvWsExNoActivate,
		uintptr(unsafe.Pointer(pvClass)), 0, pvWsPopup,
		uintptr(x), uintptr(y), uintptr(w), uintptr(h), 0, 0, uintptr(inst), 0)
	if hwnd == 0 {
		return nil, fmt.Errorf("privacy cover: CreateWindowExW: %v", err)
	}
	pvHwnd = hwnd
	fail := func(e error) (func(), error) {
		pvDestroyWindow.Call(hwnd)
		pvHwnd = 0
		return nil, e
	}
	// Opaque, yet layered: with WS_EX_TRANSPARENT that makes it let
	// clicks through to the windows below.
	if r, _, err := pvSetLayeredWindowAttrs.Call(hwnd, 0, 255, pvLwaAlpha); r == 0 {
		return fail(fmt.Errorf("privacy cover: SetLayeredWindowAttributes: %v", err))
	}
	// Without this the cover would black out the picture too: refuse.
	if r, _, err := pvSetWindowDisplayAffinity.Call(hwnd, pvWdaExcludeFromCC); r == 0 {
		return fail(fmt.Errorf("privacy cover: Windows would not hide the cover from screen capture (SetWindowDisplayAffinity: %v)", err))
	}
	pvFont = pvMakeFont(-40, 600)
	pvSmall = pvMakeFont(-22, 400)
	pvShowWindow.Call(hwnd, pvSwShowNoActivate)
	pvSetWindowPos.Call(hwnd, pvHwndTopmost, 0, 0, 0, 0, pvSwpNoMove|pvSwpNoSize|pvSwpNoActivate|pvSwpShowWindow)
	pvSetTimer.Call(hwnd, pvTimerID, uintptr(pvTimerEvery.Milliseconds()), 0)
	pvSetTimer.Call(hwnd, pvDeskTimerID, uintptr(pvDeskTimerEvery.Milliseconds()), 0)
	// Lock, log-off and console disconnects of this session end privacy
	// mode (WM_WTSSESSION_CHANGE); the desktop timer is the second line.
	wts := false
	if r, _, err := pvWTSRegister.Call(hwnd, 0 /* NOTIFY_FOR_THIS_SESSION */); r != 0 {
		wts = true
	} else {
		slog.Warn("desktop: privacy mode cannot be told when the session locks; it watches the input desktop instead", "err", err)
	}

	// Hooks last: local input is blocked only once the cover shows.
	pvHooks = nil
	for _, hk := range []struct {
		id uintptr
		cb uintptr
	}{{pvWhKeyboardLL, pvKbdCB}, {pvWhMouseLL, pvMouseCB}} {
		r, _, err := pvSetWindowsHookExW.Call(hk.id, hk.cb, uintptr(inst), 0)
		if r == 0 {
			// The cover without blocked input is still privacy
			// for the screen; say so in the log, not fail.
			privacyHookFailed(hk.id, err)
			continue
		}
		pvHooks = append(pvHooks, r)
	}
	return func() {
		pvUnhook()
		if wts {
			pvWTSUnRegister.Call(pvHwnd)
		}
		pvEndedCB = nil
		pvDestroyWindow.Call(pvHwnd)
		pvHwnd = 0
		for _, f := range []*uintptr{&pvFont, &pvSmall} {
			if *f != 0 {
				pvDeleteObject.Call(*f)
				*f = 0
			}
		}
	}, nil
}

// pvUnhook removes the input hooks (on the cover's thread).
func pvUnhook() {
	for _, h := range pvHooks {
		pvUnhookWindowsHookEx.Call(h)
	}
	pvHooks = nil
}

// pvEnd ends privacy mode from the cover's own thread: local input is
// unblocked and the cover hidden at once, before the hub takes the rest
// down.
func pvEnd(code string) {
	if pvEnded {
		return
	}
	pvEnded = true
	pvUnhook()
	if pvHwnd != 0 {
		pvShowWindow.Call(pvHwnd, pvSwHide)
	}
	if pvEndedCB != nil {
		pvEndedCB(code) // the hub's, which returns at once
	}
}

func privacyHookFailed(id uintptr, err error) {
	kind := "keyboard"
	if id == pvWhMouseLL {
		kind = "mouse"
	}
	slog.Warn("desktop: privacy mode cannot block the local "+kind, "err", err)
}

func pvVirtualScreen() (x, y, w, h int32) {
	m := func(i uintptr) int32 { r, _, _ := procGetSystemMetrics.Call(i); return int32(r) }
	return m(pvSmXVirtualScreen), m(pvSmYVirtualScreen), m(pvSmCxVirtualScreen), m(pvSmCyVirtualScreen)
}

func pvMakeFont(height, weight int32) uintptr {
	face, _ := windows.UTF16PtrFromString("Segoe UI")
	f, _, _ := pvCreateFontW.Call(uintptr(height), 0, 0, 0, uintptr(weight), 0, 0, 0,
		1 /* DEFAULT_CHARSET */, 0, 0, 5 /* CLEARTYPE_QUALITY */, 0, uintptr(unsafe.Pointer(face)))
	return f
}

// pvText is what the cover says, in Chinese where the user's Windows
// language is Chinese, else in English.
func pvText() [2]string {
	lang, _, _ := pvGetUserDefaultUILanguage.Call()
	if lang&0x3ff == 0x04 { // LANG_CHINESE
		return [2]string{
			"这台电脑正在被远程控制",
			"RemoHop 隐私模式已开启：远程会话期间，屏幕被遮挡，本地键盘和鼠标暂停使用。会话结束后自动恢复。",
		}
	}
	return [2]string{
		"This computer is being controlled remotely",
		"RemoHop privacy mode is on: the screen is covered and the local keyboard and mouse are paused during the remote session. Everything comes back when it ends.",
	}
}

func pvWndProc(hwnd, msg, wp, lp uintptr) uintptr {
	switch msg {
	case pvWmMouseActivate:
		return pvMaNoActivate
	case pvWmNcHitTest:
		return pvHtTransparent
	case pvWmEraseBkgnd:
		return 1 // WM_PAINT fills it
	case pvWmWTSSession:
		if privacySessionEnd(wp) {
			pvEnd(PrivacyEndedLocked)
		}
		return 0
	case pvWmTimer, pvWmDisplayChange:
		if msg == pvWmTimer && wp == pvDeskTimerID {
			// The lock event can be missed, and on Windows 10
			// and 11 the lock screen (LockApp) can stay on the
			// Default desktop: ask for the lock state too.
			if code, _ := privacyBlocked(); code != "" {
				pvEnd(code)
			}
			return 0
		}
		if pvEnded {
			return 0 // hidden for good
		}
		x, y, w, h := pvVirtualScreen()
		moved := x != pvVX || y != pvVY
		pvVX, pvVY = x, y
		pvSetWindowPos.Call(hwnd, pvHwndTopmost, uintptr(x), uintptr(y), uintptr(w), uintptr(h), pvSwpNoActivate|pvSwpShowWindow)
		if moved || msg == pvWmDisplayChange {
			pvInvalidateRect.Call(hwnd, 0, 1)
		}
		return 0
	case pvWmPaint:
		pvPaintCover(hwnd)
		return 0
	case pvWmClose:
		return 0 // only taking privacy mode down closes it
	case pvWmDestroy:
		return 0
	}
	r, _, _ := pvDefWindowProcW.Call(hwnd, msg, wp, lp)
	return r
}

// pvPaintCover fills the cover black and writes the two lines in the middle
// of the primary monitor.
func pvPaintCover(hwnd uintptr) {
	var ps pvPaint
	hdc, _, _ := pvBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
	if hdc == 0 {
		return
	}
	defer pvEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
	brush, _, _ := pvGetStockObject.Call(pvBlackBrush)
	pvFillRect.Call(hdc, uintptr(unsafe.Pointer(&ps.Paint)), brush)
	pvSetBkMode.Call(hdc, pvBkTransp)
	pvSetTextColor.Call(hdc, 0x00E0E0E0)
	cx, _, _ := procGetSystemMetrics.Call(pvSmCxScreen)
	cy, _, _ := procGetSystemMetrics.Call(pvSmCyScreen)
	// The primary monitor's top-left is (0,0) on the screen, so
	// (-pvVX,-pvVY) in the window.
	left, top := -pvVX, -pvVY
	mid := top + int32(cy)/2
	margin := int32(cx) / 8
	draw := func(s string, font uintptr, t, b int32) {
		u, err := windows.UTF16FromString(s)
		if err != nil {
			return
		}
		if font != 0 {
			old, _, _ := pvSelectObject.Call(hdc, font)
			defer pvSelectObject.Call(hdc, old)
		}
		r := pvRect{Left: left + margin, Top: t, Right: left + int32(cx) - margin, Bottom: b}
		pvDrawTextW.Call(hdc, uintptr(unsafe.Pointer(&u[0])), uintptr(len(u)-1), uintptr(unsafe.Pointer(&r)), pvDtCenter|pvDtWordBreak|pvDtNoPrefix)
	}
	draw(pvLines[0], pvFont, mid-70, mid-10)
	draw(pvLines[1], pvSmall, mid+10, mid+120)
}

// The hooks drop local input and pass injected input. Releases always pass,
// so that a key or button held when the cover went up is not left stuck.
// Windows passes the event's structure as lParam, a pointer, which is how
// the callbacks take it.
func pvKbdHook(code, wp uintptr, k *pvKbdLL) uintptr {
	if int32(code) == 0 && !pvEnded && k.Flags&pvLLKHInjected == 0 && wp != pvWmKeyUp && wp != pvWmSysKeyUp {
		return 1
	}
	r, _, _ := pvCallNextHookEx.Call(0, code, wp, uintptr(unsafe.Pointer(k)))
	return r
}

func pvMouseHook(code, wp uintptr, m *pvMouseLL) uintptr {
	if int32(code) == 0 && !pvEnded && m.Flags&pvLLMHInjected == 0 && !pvMouseRelease(wp) {
		return 1
	}
	r, _, _ := pvCallNextHookEx.Call(0, code, wp, uintptr(unsafe.Pointer(m)))
	return r
}

func pvMouseRelease(wp uintptr) bool {
	switch wp {
	case pvWmLButtonUp, pvWmRButtonUp, pvWmMButtonUp, pvWmXButtonUp:
		return true
	}
	return false
}

// platformPrivacyBlocked: the session is locked (WTSSessionInfoEx; the lock
// screen can stay on the Default desktop, so the desktop alone does not
// tell), or the input desktop is not the user's (the lock or sign-in
// screen, Ctrl+Alt+Del, a UAC prompt).
func platformPrivacyBlocked() (code, why string) {
	if locked, known := pvSessionLocked(); known && locked {
		return PrivacyEndedLocked, privacyBlockedWhy(PrivacyEndedLocked)
	}
	if secureDesktop() != "" {
		return PrivacyEndedSecure, privacyBlockedWhy(PrivacyEndedSecure)
	}
	return "", ""
}

// pvSessionLocked asks Windows whether this process's session is locked.
func pvSessionLocked() (locked, known bool) {
	var buf *byte
	var n uint32
	r, _, _ := pvWTSQuery.Call(0 /* WTS_CURRENT_SERVER_HANDLE */, 0xFFFFFFFF, /* WTS_CURRENT_SESSION */
		25 /* WTSSessionInfoEx */, uintptr(unsafe.Pointer(&buf)), uintptr(unsafe.Pointer(&n)))
	if r == 0 || buf == nil {
		return false, false
	}
	defer pvWTSFree.Call(uintptr(unsafe.Pointer(buf)))
	return wtsLockState(unsafe.Slice(buf, n))
}
