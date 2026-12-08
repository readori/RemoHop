package desktop

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// The macOS privacy cover (docs/design/privacy-mode.md, "macOS") runs in a
// process of its own: the host started again with privacyCoverEnv set. A
// window needs AppKit on the main thread with its run loop running, which a
// host started from a terminal (`remohop host`) does not have, and a process
// of its own also gives the cover's fail-safe for free: its windows and its
// event tap go with it, and it exits when the host does (its standard input
// closes).
//
// It puts a borderless black window at the shielding level (above
// everything, the menu bar and the Dock included) on every display, which
// ignores the mouse (injected clicks land on the windows below), and an
// event tap that drops local key presses, mouse moves, button presses and
// wheel turns while passing what the host injects. macOS moves the pointer
// before a tap sees the move, so the cover puts the pointer back where the
// host last had it. The host leaves the
// whole process out of its ScreenCaptureKit capture (sck_darwin.go), so the
// viewer sees the desktop under the cover.
//
// It talks to the host in lines. The host writes "show" (on its standard
// input) once its capture leaves the process out, then "alive" every second
// while it looks after the cover; the cover writes:
//
//	ready          the windows are made, still transparent, and the tap is in place
//	shown          the cover is visible and local input is blocked
//	ended locked   the screen locked (or the session lost the console): the
//	               cover took itself down and exits
//	ended cover    the host wrote nothing for coverQuiet: it hangs, so the
//	               cover took itself down and exits
//	error TEXT     it could not start
//
// It exits when its standard input closes or the host is gone.

// privacyCoverEnv starts a process as the privacy cover.
const privacyCoverEnv = "REMOHOP_PRIVACY_COVER"

func init() {
	if os.Getenv(privacyCoverEnv) != "1" {
		return
	}
	os.Unsetenv(privacyCoverEnv)
	// Package initialisation runs on the main thread (the runtime locks
	// it there until main.main), which AppKit requires; the cover never
	// returns to let anything else run.
	os.Exit(privacyCoverMain())
}

// CGEventType values the cover looks at (CGEventTypes.h).
const (
	cgEventLeftMouseDown      = 1
	cgEventLeftMouseUp        = 2
	cgEventRightMouseDown     = 3
	cgEventRightMouseUp       = 4
	cgEventMouseMoved         = 5
	cgEventLeftMouseDragged   = 6
	cgEventRightMouseDragged  = 7
	cgEventKeyDown            = 10
	cgEventKeyUp              = 11
	cgEventFlagsChanged       = 12
	cgEventScrollWheel        = 22
	cgEventOtherMouseDown     = 25
	cgEventOtherMouseUp       = 26
	cgEventOtherMouseDragged  = 27
	cgEventTapDisabledTimeout = 0xFFFFFFFE
	cgEventTapDisabledInput   = 0xFFFFFFFF

	// kCGEventSourceUnixProcessID: the process that posted the event, 0
	// for the keyboard and mouse themselves.
	cgFieldSourcePID = 41
)

// coverDrops says whether the cover's event tap drops an event of type typ
// posted by the process srcPID, while the host (hostPID) injects. Presses,
// moves and wheel turns from anyone but the host are dropped; releases and
// modifier changes always pass, so that a key or button held when the
// cover went up is not left stuck.
func coverDrops(typ uint32, srcPID int64, hostPID int) bool {
	if srcPID != 0 && srcPID == int64(hostPID) {
		return false
	}
	switch typ {
	case cgEventKeyDown,
		cgEventLeftMouseDown, cgEventRightMouseDown, cgEventOtherMouseDown,
		cgEventMouseMoved, cgEventLeftMouseDragged, cgEventRightMouseDragged, cgEventOtherMouseDragged,
		cgEventScrollWheel:
		return true
	}
	return false
}

// coverMove: a move or drag, which moves the pointer.
func coverMove(typ uint32) bool {
	switch typ {
	case cgEventMouseMoved, cgEventLeftMouseDragged, cgEventRightMouseDragged, cgEventOtherMouseDragged:
		return true
	}
	return false
}

// coverEventMask is the events the tap sees: those coverDrops may drop.
func coverEventMask() uint64 {
	var m uint64
	for _, t := range []uint{cgEventKeyDown,
		cgEventLeftMouseDown, cgEventRightMouseDown, cgEventOtherMouseDown,
		cgEventMouseMoved, cgEventLeftMouseDragged, cgEventRightMouseDragged, cgEventOtherMouseDragged,
		cgEventScrollWheel} {
		m |= 1 << t
	}
	return m
}

type nsPoint struct{ X, Y float64 }
type nsSize struct{ W, H float64 }
type nsRect struct {
	Origin nsPoint
	Size   nsSize
}

// The cover process's state, all of it on the main thread except where
// said.
type macCover struct {
	hostPID int
	out     *os.File
	outMu   sync.Mutex

	level   int
	text    [2]string
	windows []objc.ID
	frames  []nsRect
	shown   bool
	ended   bool

	tap uintptr
	// heard is when the host last wrote a line (UnixNano).
	heard atomic.Int64
	// pointer is where the host last put the pointer (or where it was when
	// the cover went up). Dropping a local move does not stop the pointer:
	// macOS moves it before any tap sees the event. The cover puts it back.
	pointer nsPoint

	debug bool
}

var (
	cvDispatchAsyncF   func(queue, ctx, fn uintptr)
	cvMainQueue        uintptr
	cvShieldingLevel   func() int32
	cvEventTapCreate   func(tap, place, options uint32, mask uint64, cb, refcon uintptr) uintptr
	cvEventTapEnable   func(tap uintptr, on bool)
	cvEventGetField    func(ev uintptr, field uint32) int64
	cvEventCreate      func(source uintptr) uintptr
	cvEventLocation    func(ev uintptr) nsPoint
	cvWarpPointer      func(to nsPoint) int32
	cvCFRelease        func(uintptr)
	cvMachPortSource   func(alloc, port uintptr, order int) uintptr
	cvRunLoopGetMain   func() uintptr
	cvRunLoopAddSource func(rl, src, mode uintptr)
	cvCommonModes      uintptr

	theCover *macCover
)

func csel(name string) objc.SEL   { return objc.RegisterName(name) }
func ccls(name string) objc.ID    { return objc.ID(objc.GetClass(name)) }
func cstr(s string) objc.ID       { return ccls("NSString").Send(csel("stringWithUTF8String:"), s) }
func calloc(class string) objc.ID { return ccls(class).Send(csel("alloc")) }

func (c *macCover) say(line string) {
	c.outMu.Lock()
	defer c.outMu.Unlock()
	fmt.Fprintln(c.out, line)
}

func (c *macCover) logf(format string, args ...any) {
	if c.debug {
		fmt.Fprintf(os.Stderr, "privacy cover: "+format+"\n", args...)
	}
}

// dispatch runs fn on the main thread.
func (c *macCover) dispatch(fn func()) { macMain.dispatch(fn) }

// macMainQueue runs functions on the main thread of a process of the
// host's own (the privacy cover, the drawing overlay), in order, through
// libdispatch's main queue, which the application's run loop drains.
type macMainQueue struct {
	mu  sync.Mutex
	fns []func()
}

var (
	macMain   macMainQueue
	cvDrainCB uintptr
)

func (q *macMainQueue) dispatch(fn func()) {
	q.mu.Lock()
	q.fns = append(q.fns, fn)
	q.mu.Unlock()
	cvDispatchAsyncF(cvMainQueue, 0, cvDrainCB)
}

func (q *macMainQueue) drain() {
	q.mu.Lock()
	fns := q.fns
	q.fns = nil
	q.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// macUILoad loads what the host's own AppKit processes call, and makes
// macMain work.
func macUILoad() error {
	libs := map[string]string{
		"appkit": "/System/Library/Frameworks/AppKit.framework/AppKit",
		"cg":     "/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics",
		"cf":     "/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation",
		"system": "/usr/lib/libSystem.B.dylib",
	}
	h := map[string]uintptr{}
	for k, p := range libs {
		lib, err := purego.Dlopen(p, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return fmt.Errorf("load %s: %v", p, err)
		}
		h[k] = lib
	}
	for _, f := range []struct {
		lib, name string
		fptr      any
	}{
		{"system", "dispatch_async_f", &cvDispatchAsyncF},
		{"cg", "CGShieldingWindowLevel", &cvShieldingLevel},
		{"cg", "CGEventTapCreate", &cvEventTapCreate},
		{"cg", "CGEventTapEnable", &cvEventTapEnable},
		{"cg", "CGEventGetIntegerValueField", &cvEventGetField},
		{"cg", "CGEventCreate", &cvEventCreate},
		{"cg", "CGEventGetLocation", &cvEventLocation},
		{"cg", "CGWarpMouseCursorPosition", &cvWarpPointer},
		{"cf", "CFRelease", &cvCFRelease},
		{"cf", "CFMachPortCreateRunLoopSource", &cvMachPortSource},
		{"cf", "CFRunLoopGetMain", &cvRunLoopGetMain},
		{"cf", "CFRunLoopAddSource", &cvRunLoopAddSource},
	} {
		sym, err := purego.Dlsym(h[f.lib], f.name)
		if err != nil {
			return fmt.Errorf("macOS symbol %s: %v", f.name, err)
		}
		purego.RegisterFunc(f.fptr, sym)
	}
	var err error
	// dispatch_get_main_queue() is a macro for &_dispatch_main_q.
	if cvMainQueue, err = purego.Dlsym(h["system"], "_dispatch_main_q"); err != nil {
		return err
	}
	modes, err := purego.Dlsym(h["cf"], "kCFRunLoopCommonModes")
	if err != nil {
		return err
	}
	cvCommonModes = **(**uintptr)(unsafe.Pointer(&modes)) // the CFStringRef stored at the symbol
	cvDrainCB = purego.NewCallback(func(ctx uintptr) uintptr {
		macMain.drain()
		return 0
	})
	return nil
}

// privacyCoverMain runs the cover process and returns its exit code.
func privacyCoverMain() int {
	c := &macCover{hostPID: os.Getppid(), out: os.Stdout, debug: os.Getenv("REMOHOP_PRIVACY_COVER_DEBUG") == "1"}
	theCover = c
	if err := macUILoad(); err != nil {
		c.say("error " + err.Error())
		return 1
	}
	tapCB := purego.NewCallback(func(proxy uintptr, typ uint32, ev uintptr, refcon uintptr) uintptr {
		return theCover.onEvent(typ, ev)
	})
	if locked, away := macSessionLocked(); locked || away {
		c.say("error the screen is locked")
		return 1
	}

	pool := calloc("NSAutoreleasePool").Send(csel("init"))
	app := ccls("NSApplication").Send(csel("sharedApplication"))
	// prohibited: no Dock icon, no menu bar, and never the active
	// application, so the keyboard stays with the one the viewer works in
	// (accessory, 1, is made active when it starts).
	app.Send(csel("setActivationPolicy:"), 2)
	c.level = int(cvShieldingLevel())
	c.text = privacyCoverText(macChinese())
	c.makeWindows()
	if len(c.windows) == 0 {
		c.say("error no display to cover")
		return 1
	}

	// The tap is made now and switched on with "show": a host that cannot
	// leave the cover out of its capture takes it down again before anyone
	// saw it or lost their input. kCGHIDEventTap is where the keyboard
	// and mouse come in, before the pointer moves; the host injects there
	// too (inject_darwin.go).
	c.tap = cvEventTapCreate(0 /* kCGHIDEventTap */, 0 /* head insert */, 0 /* default: may drop */, coverEventMask(), tapCB, 0)
	if c.tap == 0 {
		c.say("error macOS does not let RemoHop hold back the local keyboard and mouse: it needs the Accessibility permission (System Settings > Privacy & Security > Accessibility)")
		return 1
	}
	cvEventTapEnable(c.tap, false)
	src := cvMachPortSource(0, c.tap, 0)
	cvRunLoopAddSource(cvRunLoopGetMain(), src, cvCommonModes)
	pool.Send(csel("drain"))

	go c.readHost()
	go c.watch()
	c.say("ready")
	app.Send(csel("run"))
	return 0
}

// readHost follows the host's lines; the cover exits when they end.
func (c *macCover) readHost() {
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		c.heard.Store(time.Now().UnixNano())
		switch strings.TrimSpace(sc.Text()) {
		case "show":
			c.dispatch(c.show)
		case "quit":
			os.Exit(0)
		}
	}
	os.Exit(0)
}

// coverQuiet: the host writes "alive" every second while it looks after
// the cover (macCoverHeartbeat); a cover that has heard nothing from it
// for this long since "show" takes itself down.
const coverQuiet = 6 * time.Second

// coverHostQuiet: heard (UnixNano, 0 before the first line) is too long
// ago at now.
func coverHostQuiet(heard int64, now time.Time) bool {
	return heard != 0 && now.Sub(time.Unix(0, heard)) > coverQuiet
}

// watch ends the cover when the screen locks or the host is gone or hangs,
// and keeps it on top of every display.
func (c *macCover) watch() {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for n := 0; ; n++ {
		<-t.C
		if os.Getppid() != c.hostPID {
			os.Exit(0)
		}
		if locked, away := macSessionLocked(); locked || away {
			c.dispatch(func() { c.end("locked") })
			return
		}
		if coverHostQuiet(c.heard.Load(), time.Now()) {
			// The host hangs: it no longer looks after the cover.
			c.logf("nothing heard from the host for %s", coverQuiet)
			c.dispatch(func() { c.end("cover") })
			return
		}
		if n%4 == 3 {
			c.dispatch(c.refresh)
		}
	}
}

// show makes the cover visible and starts blocking local input.
func (c *macCover) show() {
	if c.ended || c.shown {
		return
	}
	c.shown = true
	if ev := cvEventCreate(0); ev != 0 {
		c.pointer = cvEventLocation(ev)
		cvCFRelease(ev)
	}
	for _, w := range c.windows {
		w.Send(csel("setAlphaValue:"), 1.0)
		w.Send(csel("orderFrontRegardless"))
	}
	cvEventTapEnable(c.tap, true)
	c.say("shown")
}

// end takes the cover down on its own: input first, then the windows, then
// tells the host and exits.
func (c *macCover) end(code string) {
	if c.ended {
		return
	}
	c.ended = true
	cvEventTapEnable(c.tap, false)
	for _, w := range c.windows {
		w.Send(csel("orderOut:"), objc.ID(0))
	}
	c.say("ended " + code)
	os.Exit(0)
}

// onEvent is the event tap (on the main thread's run loop).
func (c *macCover) onEvent(typ uint32, ev uintptr) uintptr {
	if typ == cgEventTapDisabledTimeout || typ == cgEventTapDisabledInput {
		// macOS switches a slow tap off; switch it on again while the
		// cover is up.
		if c.shown && !c.ended {
			cvEventTapEnable(c.tap, true)
		}
		return ev
	}
	if !c.shown || c.ended {
		return ev
	}
	pid := cvEventGetField(ev, cgFieldSourcePID)
	if coverDrops(typ, pid, c.hostPID) {
		c.logf("drop type %d from pid %d", typ, pid)
		if coverMove(typ) {
			cvWarpPointer(c.pointer)
		}
		return 0
	}
	c.logf("pass type %d from pid %d", typ, pid)
	if coverMove(typ) || typ == cgEventLeftMouseDown || typ == cgEventRightMouseDown || typ == cgEventOtherMouseDown {
		c.pointer = cvEventLocation(ev)
	}
	return ev
}

// screenFrames is the frame of every display, in AppKit's global
// coordinates.
func screenFrames() []nsRect {
	screens := ccls("NSScreen").Send(csel("screens"))
	n := objc.Send[int](screens, csel("count"))
	var fs []nsRect
	for i := 0; i < n; i++ {
		fs = append(fs, objc.Send[nsRect](screens.Send(csel("objectAtIndex:"), i), csel("frame")))
	}
	return fs
}

// makeWindows puts a cover window on every display.
func (c *macCover) makeWindows() {
	c.frames = screenFrames()
	black := ccls("NSColor").Send(csel("blackColor"))
	for _, f := range c.frames {
		w := calloc("NSWindow").Send(csel("initWithContentRect:styleMask:backing:defer:"), f, uint(0) /* borderless */, uint(2) /* buffered */, false)
		if w == 0 {
			continue
		}
		w.Send(csel("setReleasedWhenClosed:"), false)
		w.Send(csel("setFrame:display:"), f, true)
		w.Send(csel("setLevel:"), c.level)
		w.Send(csel("setBackgroundColor:"), black)
		w.Send(csel("setOpaque:"), true)
		w.Send(csel("setHasShadow:"), false)
		w.Send(csel("setIgnoresMouseEvents:"), true)
		// All spaces, stationary, out of the Cmd-` cycle, beside
		// full-screen windows.
		w.Send(csel("setCollectionBehavior:"), uint(1|16|64|256))
		w.Send(csel("setHidesOnDeactivate:"), false)
		c.addText(w, f.Size)
		alpha := 0.0
		if c.shown {
			alpha = 1
		}
		w.Send(csel("setAlphaValue:"), alpha)
		w.Send(csel("orderFrontRegardless"))
		c.windows = append(c.windows, w)
	}
}

// addText writes the cover's two lines in the middle of window w.
func (c *macCover) addText(w objc.ID, size nsSize) {
	view := w.Send(csel("contentView"))
	if view == 0 {
		return
	}
	white := ccls("NSColor").Send(csel("colorWithWhite:alpha:"), 0.88, 1.0)
	grey := ccls("NSColor").Send(csel("colorWithWhite:alpha:"), 0.7, 1.0)
	width := size.W * 0.7
	x := (size.W - width) / 2
	title := ccls("NSTextField").Send(csel("labelWithString:"), cstr(c.text[0]))
	title.Send(csel("setFont:"), ccls("NSFont").Send(csel("boldSystemFontOfSize:"), 34.0))
	title.Send(csel("setTextColor:"), white)
	title.Send(csel("setAlignment:"), uint(2)) // centre
	title.Send(csel("setFrame:"), nsRect{nsPoint{x, size.H/2 + 10}, nsSize{width, 48}})
	view.Send(csel("addSubview:"), title)
	body := ccls("NSTextField").Send(csel("wrappingLabelWithString:"), cstr(c.text[1]))
	body.Send(csel("setFont:"), ccls("NSFont").Send(csel("systemFontOfSize:"), 18.0))
	body.Send(csel("setTextColor:"), grey)
	body.Send(csel("setAlignment:"), uint(2))
	body.Send(csel("setFrame:"), nsRect{nsPoint{x, size.H/2 - 90}, nsSize{width, 90}})
	view.Send(csel("addSubview:"), body)
}

// refresh keeps the cover above everything and fits it again when the
// displays changed.
func (c *macCover) refresh() {
	if c.ended {
		return
	}
	fs := screenFrames()
	same := len(fs) == len(c.frames)
	for i := 0; same && i < len(fs); i++ {
		same = fs[i] == c.frames[i]
	}
	if !same {
		c.logf("displays changed: %v", fs)
		for _, w := range c.windows {
			w.Send(csel("orderOut:"), objc.ID(0))
			w.Send(csel("close"))
		}
		c.windows = nil
		c.makeWindows()
		return
	}
	for _, w := range c.windows {
		w.Send(csel("orderFrontRegardless"))
	}
}

// macChinese reports whether the user's first preferred language is
// Chinese.
func macChinese() bool {
	langs := ccls("NSLocale").Send(csel("preferredLanguages"))
	if langs == 0 || objc.Send[int](langs, csel("count")) == 0 {
		return false
	}
	return strings.HasPrefix(sckGoString(langs.Send(csel("objectAtIndex:"), 0)), "zh")
}
