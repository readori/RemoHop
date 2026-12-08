package desktop

import (
	"bufio"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// The drawing on a macOS host is shown by a process of its own, like the
// privacy cover (privacycover_darwin.go): this program started again with
// annotOverlayEnv set (a macChild), since a window needs AppKit on a main
// thread with its run loop, which the host does not have to give. It puts
// one borderless, transparent window over the drawing, which ignores the
// mouse (clicks land on the windows under it), sits above normal windows,
// the Dock and the menu bar on every Space, and never becomes active. The
// picture is the content of the window's layer.
//
// As on X11 the window is on the screen and in the picture: the capture
// sees it, so the viewer that drew, other viewers and recordings get the
// strokes with the video (the viewer's own copy of a stroke fades once
// the host's should be in the video). ScreenCaptureKit leaves out only the
// privacy cover's process (sckSetExcluded), not this one, and AVFoundation
// captures every window. The window's sharing type is the default
// (read-only), which screen capture may record.
//
// The host writes "show" with the window's frame and the picture
// (writeAnnotShow) for every change and waits for "shown" (or "error
// TEXT"); the process writes "ready" once its window is made. It exits
// when its standard input closes: the host took the drawing down, or the
// host is gone.

// annotOverlayEnv starts a process as the drawing overlay.
const annotOverlayEnv = "REMOHOP_ANNOTATE_OVERLAY"

// How long the overlay process may take to start, and to show a picture.
var (
	macOverlayStart = 10 * time.Second
	macOverlayShow  = 5 * time.Second
)

// annotWindowLevel is the overlay window's level: one above
// kCGScreenSaverWindowLevel (1000), so above normal and floating windows,
// the Dock, the menu bar and pop-up menus, and below the privacy cover
// (the shielding level).
const annotWindowLevel = 1001

// platformAnnot: every macOS host that captures its screen can show the
// drawing, whichever capture it uses (see above).
func platformAnnot() (annotOpen, string) {
	return openMacOverlay, ""
}

// macOverlay is the host's end of the overlay process.
type macOverlay struct {
	child *macChild
	spec  captureSpec
}

func openMacOverlay(spec captureSpec) (annotOverlay, error) {
	if macGeometry(spec) == nil {
		return nil, fmt.Errorf("cannot find display %d", spec.screen+1)
	}
	child, err := startMacChild(annotOverlayEnv, "drawing overlay")
	if err != nil {
		return nil, fmt.Errorf("drawing overlay: %w", err)
	}
	o := &macOverlay{child: child, spec: spec}
	if err := o.wait("ready", macOverlayStart); err != nil {
		child.kill()
		return nil, fmt.Errorf("drawing overlay: %w", err)
	}
	return o, nil
}

// wait waits up to d for the line want; anything else is an error.
func (o *macOverlay) wait(want string, d time.Duration) error {
	select {
	case l, ok := <-o.child.lines:
		switch {
		case !ok:
			return errors.New("the overlay process ended")
		case l == want:
			return nil
		case strings.HasPrefix(l, "error "):
			return errors.New(strings.TrimPrefix(l, "error "))
		default:
			return fmt.Errorf("the overlay process said %q", l)
		}
	case <-time.After(d):
		return fmt.Errorf("the overlay process did not say %s within %s", want, d)
	}
}

func (o *macOverlay) show(img *image.RGBA) error {
	g := macGeometry(o.spec)
	if g == nil {
		return errors.New("the captured display is gone")
	}
	// A process that hangs is killed, which ends the write and the
	// wait: the hub then closes this overlay and opens another.
	t := time.AfterFunc(macOverlayShow, func() { _ = o.child.cmd.Process.Kill() })
	defer t.Stop()
	if err := writeAnnotShow(o.child.stdin, macOverlayFrame(*g, img.Rect), img); err != nil {
		return fmt.Errorf("drawing overlay: %w", err)
	}
	if err := o.wait("shown", macOverlayShow); err != nil {
		return fmt.Errorf("drawing overlay: %w", err)
	}
	return nil
}

func (o *macOverlay) close() { o.child.kill() }

// The overlay process.

func init() {
	if os.Getenv(annotOverlayEnv) != "1" {
		return
	}
	os.Unsetenv(annotOverlayEnv)
	// Package initialisation runs on the main thread, which AppKit
	// needs; the overlay never returns to let anything else run.
	os.Exit(annotOverlayMain())
}

var (
	ovColorSpaceRGB     func() uintptr
	ovColorSpaceRelease func(cs uintptr)
	ovBitmapCreate      func(data, w, h, bitsPerComponent, bytesPerRow, space uintptr, info uint32) uintptr
	ovBitmapData        func(ctx uintptr) unsafe.Pointer
	ovBitmapImage       func(ctx uintptr) uintptr
	ovContextRelease    func(ctx uintptr)
	ovImageRelease      func(img uintptr)
)

func annotOverlayLoad() error {
	cg, err := purego.Dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return err
	}
	// QuartzCore has CALayer and CATransaction (AppKit loads it too).
	if _, err := purego.Dlopen("/System/Library/Frameworks/QuartzCore.framework/QuartzCore", purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
		return err
	}
	// Only functions whose arguments all go in registers: Apple's arm64
	// calling convention packs arguments on the stack in a way of its own.
	for _, f := range []struct {
		name string
		fptr any
	}{
		{"CGColorSpaceCreateDeviceRGB", &ovColorSpaceRGB},
		{"CGColorSpaceRelease", &ovColorSpaceRelease},
		{"CGBitmapContextCreate", &ovBitmapCreate},
		{"CGBitmapContextGetData", &ovBitmapData},
		{"CGBitmapContextCreateImage", &ovBitmapImage},
		{"CGContextRelease", &ovContextRelease},
		{"CGImageRelease", &ovImageRelease},
	} {
		sym, err := purego.Dlsym(cg, f.name)
		if err != nil {
			return fmt.Errorf("macOS symbol %s: %v", f.name, err)
		}
		purego.RegisterFunc(f.fptr, sym)
	}
	return nil
}

// macDrawing is the overlay process's state; win and layer are used on
// the main thread only.
type macDrawing struct {
	hostPID int
	outMu   sync.Mutex

	win   objc.ID
	layer objc.ID
}

func (d *macDrawing) say(line string) {
	d.outMu.Lock()
	defer d.outMu.Unlock()
	fmt.Fprintln(os.Stdout, line)
}

func annotOverlayMain() int {
	d := &macDrawing{hostPID: os.Getppid()}
	if err := macUILoad(); err != nil {
		d.say("error " + err.Error())
		return 1
	}
	if err := annotOverlayLoad(); err != nil {
		d.say("error " + err.Error())
		return 1
	}
	pool := calloc("NSAutoreleasePool").Send(csel("init"))
	app := ccls("NSApplication").Send(csel("sharedApplication"))
	// Prohibited: no Dock icon, no menu bar, never the active
	// application, so the keyboard stays where it is.
	app.Send(csel("setActivationPolicy:"), 2)
	if err := d.makeWindow(); err != nil {
		d.say("error " + err.Error())
		return 1
	}
	pool.Send(csel("drain"))
	go d.readHost()
	go d.watch()
	d.say("ready")
	app.Send(csel("run"))
	return 0
}

// makeWindow makes the window, still hidden, with a layer of its own as
// the content view's (a layer-hosting view: AppKit leaves its contents
// alone).
func (d *macDrawing) makeWindow() error {
	w := calloc("NSWindow").Send(csel("initWithContentRect:styleMask:backing:defer:"),
		nsRect{nsPoint{0, 0}, nsSize{1, 1}}, uint(0) /* borderless */, uint(2) /* buffered */, false)
	if w == 0 {
		return errors.New("cannot make a window")
	}
	w.Send(csel("setReleasedWhenClosed:"), false)
	w.Send(csel("setLevel:"), annotWindowLevel)
	w.Send(csel("setOpaque:"), false)
	w.Send(csel("setBackgroundColor:"), ccls("NSColor").Send(csel("clearColor")))
	w.Send(csel("setHasShadow:"), false)
	w.Send(csel("setIgnoresMouseEvents:"), true)
	// All Spaces, stationary, out of the Cmd-` cycle, beside full-screen
	// windows.
	w.Send(csel("setCollectionBehavior:"), uint(1|16|64|256))
	w.Send(csel("setHidesOnDeactivate:"), false)
	// NSWindowSharingReadOnly, the default: in the capture (see above).
	w.Send(csel("setSharingType:"), uint(1))
	view := w.Send(csel("contentView"))
	layer := ccls("CALayer").Send(csel("layer"))
	if view == 0 || layer == 0 {
		return errors.New("cannot make the window's layer")
	}
	view.Send(csel("setLayer:"), layer)
	view.Send(csel("setWantsLayer:"), true)
	d.win, d.layer = w, layer
	return nil
}

// readHost follows the host's commands; the overlay exits when they end.
func (d *macDrawing) readHost() {
	r := bufio.NewReaderSize(os.Stdin, 1<<16)
	for {
		cmd, f, pix, err := readAnnotCommand(r)
		if err == io.EOF {
			os.Exit(0)
		}
		if err != nil {
			// The stream cannot be followed any further.
			d.say("error " + err.Error())
			os.Exit(1)
		}
		switch cmd {
		case "show":
			done := make(chan error, 1)
			macMain.dispatch(func() { done <- d.show(f, pix) })
			if err := <-done; err != nil {
				d.say("error " + err.Error())
			} else {
				d.say("shown")
			}
		case "quit":
			os.Exit(0)
		}
	}
}

// watch exits when the host is gone, and keeps the window in front of
// other windows of its level.
func (d *macDrawing) watch() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for range t.C {
		if os.Getppid() != d.hostPID {
			os.Exit(0)
		}
		macMain.dispatch(func() {
			if objc.Send[bool](d.win, csel("isVisible")) {
				d.win.Send(csel("orderFrontRegardless"))
			}
		})
	}
}

// show puts the picture pix (premultiplied RGBA) in the window and the
// window at f (on the main thread).
func (d *macDrawing) show(f annotFrame, pix []byte) error {
	pool := calloc("NSAutoreleasePool").Send(csel("init"))
	defer pool.Send(csel("drain"))
	screens := screenFrames()
	if len(screens) == 0 {
		return errors.New("no display")
	}
	img, err := annotCGImage(pix, f.PW, f.PH)
	if err != nil {
		return err
	}
	defer ovImageRelease(img)
	frame := nsRect{nsPoint{f.X, appKitY(screens[0].Size.H, f.Y, f.H)}, nsSize{f.W, f.H}}
	tx := ccls("CATransaction")
	tx.Send(csel("begin"))
	// No fade from the old picture to the new one.
	tx.Send(csel("setDisableActions:"), true)
	d.win.Send(csel("setFrame:display:"), frame, false)
	d.layer.Send(csel("setFrame:"), nsRect{nsPoint{0, 0}, nsSize{f.W, f.H}})
	d.layer.Send(csel("setContents:"), objc.ID(img))
	tx.Send(csel("commit"))
	d.win.Send(csel("orderFrontRegardless"))
	return nil
}

// annotCGImage makes a CGImage of w x h premultiplied RGBA pixels; the
// caller releases it.
func annotCGImage(pix []byte, w, h int) (uintptr, error) {
	cs := ovColorSpaceRGB()
	if cs == 0 {
		return 0, errors.New("no RGB colour space")
	}
	defer ovColorSpaceRelease(cs)
	ctx := ovBitmapCreate(0, uintptr(w), uintptr(h), 8, uintptr(w*4), cs, cgImageAlphaPremultipliedLast)
	if ctx == 0 {
		return 0, fmt.Errorf("cannot make a %dx%d picture", w, h)
	}
	defer ovContextRelease(ctx)
	data := ovBitmapData(ctx)
	if data == nil {
		return 0, errors.New("the picture has no pixels")
	}
	copy(unsafe.Slice((*byte)(data), w*h*4), pix)
	img := ovBitmapImage(ctx)
	if img == 0 {
		return 0, errors.New("cannot make an image of the picture")
	}
	return img, nil
}
