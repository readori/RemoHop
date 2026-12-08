package desktop

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The host's own windows on Windows (the privacy cover, the drawing
// overlay): a window class registered once per process, and a thread of
// their own with a message loop. A window belongs to the thread that made
// it: only that thread gets its messages and may destroy it, so everything
// done to the windows runs there.

var (
	pvPeekMessageW = user32.NewProc("PeekMessageW")
)

const (
	// Thread messages of the UI thread (posted with no window).
	uiMsgStop = pvWmApp
	uiMsgCall = pvWmApp + 1

	pvPmNoRemove = 0
)

// winClass is a window class, registered the first time it is needed and
// kept for the life of the process (as is the callback of its window
// procedure: Windows callbacks are never freed).
type winClass struct {
	name string
	proc func(hwnd, msg, wp, lp uintptr) uintptr
	// brush is the GetStockObject index of the background brush, -1 for
	// none.
	brush int

	once sync.Once
	ptr  *uint16
	err  error
}

// register registers the class once and returns its name for
// CreateWindowExW.
func (c *winClass) register() (*uint16, error) {
	c.once.Do(func() {
		c.ptr, c.err = windows.UTF16PtrFromString(c.name)
		if c.err != nil {
			return
		}
		wc := pvWndClassEx{WndProc: windows.NewCallback(c.proc), Instance: moduleHandle(), ClassName: c.ptr}
		if c.brush >= 0 {
			b, _, _ := pvGetStockObject.Call(uintptr(c.brush))
			wc.Background = windows.Handle(b)
		}
		wc.Size = uint32(unsafe.Sizeof(wc))
		if r, _, err := pvRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
			c.err = fmt.Errorf("RegisterClassExW %s: %v", c.name, err)
		}
	})
	return c.ptr, c.err
}

// moduleHandle is this program's instance handle.
func moduleHandle() windows.Handle {
	var inst windows.Handle
	windows.GetModuleHandleEx(0, nil, &inst)
	return inst
}

// uiThread is a locked OS thread running a message loop, which owns the
// windows made on it.
type uiThread struct {
	tid  uint32
	done chan struct{}

	mu    sync.Mutex
	queue []func()

	stopOnce sync.Once
}

// startUIThread starts a UI thread and runs setup on it before its message
// loop; it returns once setup has, with setup's error (the thread has then
// ended). The cleanup setup returns runs on the thread when it stops.
func startUIThread(setup func() (cleanup func(), err error)) (*uiThread, error) {
	t := &uiThread{done: make(chan struct{})}
	ready := make(chan error, 1)
	go func() {
		defer close(t.done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		t.tid = windows.GetCurrentThreadId()
		// A thread gets its message queue with its first call to a
		// window function; from here on a stop or a call posted to it
		// cannot be lost.
		var m pvMsg
		pvPeekMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0, pvPmNoRemove)
		cleanup, err := setup()
		ready <- err
		if err != nil {
			return
		}
		if cleanup != nil {
			defer cleanup()
		}
		for {
			r, _, _ := pvGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(r) <= 0 {
				return
			}
			if m.Hwnd == 0 {
				switch m.Message {
				case uiMsgStop:
					return
				case uiMsgCall:
					t.runQueued()
					continue
				}
			}
			pvTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
			pvDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
		}
	}()
	if err := <-ready; err != nil {
		<-t.done
		return nil, err
	}
	return t, nil
}

// post posts the thread message msg, retrying briefly should the queue be
// full.
func (t *uiThread) post(msg uint32) bool {
	select {
	case <-t.done:
		return false // its ID may be another thread's by now
	default:
	}
	for range 50 {
		if r, _, _ := pvPostThreadMessageW.Call(uintptr(t.tid), uintptr(msg), 0, 0); r != 0 {
			return true
		}
		select {
		case <-t.done:
			return false
		case <-time.After(10 * time.Millisecond):
		}
	}
	return false
}

func (t *uiThread) runQueued() {
	t.mu.Lock()
	q := t.queue
	t.queue = nil
	t.mu.Unlock()
	for _, fn := range q {
		fn()
	}
}

// errUIGone: the UI thread has stopped.
var errUIGone = errors.New("the window's thread has stopped")

// call runs fn on the thread and returns its error, or an error of its own
// when the thread has stopped or does not get to fn within d.
func (t *uiThread) call(d time.Duration, fn func() error) error {
	res := make(chan error, 1)
	t.mu.Lock()
	t.queue = append(t.queue, func() { res <- fn() })
	t.mu.Unlock()
	if !t.post(uiMsgCall) {
		return errUIGone
	}
	select {
	case err := <-res:
		return err
	case <-t.done:
		select {
		case err := <-res:
			return err
		default:
			return errUIGone
		}
	case <-time.After(d):
		return fmt.Errorf("the window's thread did not answer within %s", d)
	}
}

// stop ends the thread's loop, which runs the cleanup, and waits up to d
// for it; it reports whether the thread ended in time. Calling it again
// only waits.
func (t *uiThread) stop(d time.Duration) bool {
	t.stopOnce.Do(func() { t.post(uiMsgStop) })
	select {
	case <-t.done:
		return true
	case <-time.After(d):
		return false
	}
}
