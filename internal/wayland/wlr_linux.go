package wayland

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/readori/RemoHop/internal/wayland/wlclient"
)

// The wlroots portal (xdg-desktop-portal-wlr) and Hyprland's record the
// screen but offer no RemoteDesktop. Those compositors take input from
// any of their clients through two protocols of their own instead:
//
//   - zwlr_virtual_pointer_manager_v1 (wlr-protocols,
//     virtual-pointer-unstable-v1): a pointer with absolute motion within an
//     output (version 2 binds the pointer to one), buttons and the wheel.
//   - zwp_virtual_keyboard_manager_v1 (virtual-keyboard-unstable-v1): a
//     keyboard with a keymap of its own (keymap_linux.go). The compositor
//     does not work out modifiers from the keys of a virtual keyboard, so
//     the client sends them.
//
// WlrInput is a client with one of each. Any program of the desktop's user
// can do this (wtype and ydotool's Wayland cousins do); the host only
// does it for a session that may send input.

// Interfaces WlrInput binds.
const (
	ifSeat         = "wl_seat"
	ifOutput       = "wl_output"
	ifXdgOutputs   = "zxdg_output_manager_v1"
	ifPointers     = "zwlr_virtual_pointer_manager_v1"
	ifKeyboards    = "zwp_virtual_keyboard_manager_v1"
	keymapFormatV1 = 1 // wl_keyboard.keymap_format.xkb_v1
)

// Requests of zwlr_virtual_pointer_v1, zwp_virtual_keyboard_v1 and their
// managers.
const (
	pointerManagerCreate           = 0 // (seat, id)
	pointerManagerCreateWithOutput = 2 // (seat, output, id), version 2
	pointerMotion                  = 0 // (time, dx, dy)
	pointerMotionAbsolute          = 1 // (time, x, y, x_extent, y_extent)
	pointerButton                  = 2 // (time, button, state)
	pointerFrame                   = 4
	pointerAxisSource              = 5 // (source)
	pointerAxisDiscrete            = 7 // (time, axis, value, discrete)
	pointerDestroy                 = 8
	keyboardManagerCreate          = 0 // (seat, id)
	keyboardKeymap                 = 0 // (format, fd, size)
	keyboardKey                    = 1 // (time, key, state)
	keyboardModifiers              = 2 // (depressed, latched, locked, group)
	axisSourceWheel                = 0
	// wheelStep is the axis value of one notch, as libinput reports a
	// wheel's (15 degrees).
	wheelStep = 15
)

// ErrNoVirtualInput is the error of WlrInput on a compositor without the
// virtual pointer and keyboard protocols (GNOME, KDE Plasma).
var ErrNoVirtualInput = errors.New("the compositor offers no virtual pointer and keyboard (the wlroots protocols)")

// CompositorSocket is the path of the Wayland compositor's socket:
// $WAYLAND_DISPLAY, a name in $XDG_RUNTIME_DIR or an absolute path. A host
// started from ssh or a user unit often lacks the variable; then it is the
// one wayland-N socket in the runtime directory (/run/user/<uid> when
// XDG_RUNTIME_DIR is not set either), as the host finds a Wayland desktop.
func CompositorSocket() (string, error) {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	if d := os.Getenv("WAYLAND_DISPLAY"); d != "" {
		if filepath.IsAbs(d) {
			return d, nil
		}
		return filepath.Join(dir, d), nil
	}
	all, _ := filepath.Glob(filepath.Join(dir, "wayland-*"))
	var socks []string
	for _, s := range all {
		if !strings.HasSuffix(s, ".lock") {
			socks = append(socks, s)
		}
	}
	switch len(socks) {
	case 0:
		return "", fmt.Errorf("WAYLAND_DISPLAY is not set and %s has no Wayland socket", dir)
	case 1:
		return socks[0], nil
	}
	names := make([]string, len(socks))
	for i, s := range socks {
		names[i] = filepath.Base(s)
	}
	return "", fmt.Errorf("WAYLAND_DISPLAY is not set and %s has several Wayland sockets (%s): set WAYLAND_DISPLAY for the host to the desktop's", dir, strings.Join(names, ", "))
}

// dialCompositor connects to the compositor and checks that it offers a
// seat and both managers.
func dialCompositor(ctx context.Context) (*wlclient.Conn, error) {
	path, err := CompositorSocket()
	if err != nil {
		return nil, err
	}
	c, err := wlclient.Dial(ctx, path)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, iface := range []string{ifPointers, ifKeyboards, ifSeat} {
		if len(c.Find(iface)) == 0 {
			missing = append(missing, iface)
		}
	}
	if len(missing) > 0 {
		c.Close()
		return nil, fmt.Errorf("%w: it lacks %s", ErrNoVirtualInput, strings.Join(missing, ", "))
	}
	return c, nil
}

// CheckWlrInput says whether the compositor takes input through the
// virtual pointer and keyboard protocols: nil when it does, else why not.
func CheckWlrInput(ctx context.Context) error {
	c, err := dialCompositor(ctx)
	if err != nil {
		return err
	}
	return c.Close()
}

// wlOutput is a monitor as the compositor describes it.
type wlOutput struct {
	id, xdg   uint32
	name      string
	x, y      int32 // wl_output.geometry: the position in the layout
	transform int32
	w, h      int32 // the current mode, in pixels, before the transform
	scale     int32
	// The logical position and size (zxdg_output_v1), when the
	// compositor has xdg-output.
	lx, ly, lw, lh int32
	logical        bool
}

// pixels is the output's size in pixels, turned as the monitor is.
func (o *wlOutput) pixels() (int32, int32) {
	if o.transform%2 == 1 { // 90 or 270 degrees, flipped or not
		return o.h, o.w
	}
	return o.w, o.h
}

// box is the output's place and size in the layout, in logical pixels.
func (o *wlOutput) box() (x, y, w, h int32) {
	if o.logical {
		return o.lx, o.ly, o.lw, o.lh
	}
	pw, ph := o.pixels()
	s := max(o.scale, 1)
	return o.x, o.y, pw / s, ph / s
}

// WlrInput is a virtual pointer and keyboard on a wlroots compositor (sway,
// Hyprland, river, labwc...). It implements the input of a desktop
// session as MutterSession and PortalSession do, with the pointer in the
// coordinates of one recorded monitor (Target). It has no clipboard: it
// types every character itself (TypeKeysyms).
type WlrInput struct {
	c     *wlclient.Conn
	start time.Time

	outMu   sync.Mutex // guards outputs, which the compositor's events update
	outputs []*wlOutput

	mu          sync.Mutex // one input event at a time; guards what follows
	seat        uint32
	pointers    uint32
	pointersVer uint32
	keyboard    uint32
	pointer     uint32 // 0 when there is none; pointerErr says why
	pointerErr  error
	stream      Stream
	onOutput    *wlOutput // the output the pointer is bound to (version 2)
	target      *wlOutput // the recorded monitor
	depressed   uint32    // modifier masks of the held and locked keys
	locked      uint32
	held        map[uint32]bool // evdev codes of the keys held down
	// overlay maps the keysyms bound to spare keys in the uploaded keymap
	// to their evdev codes; it is nil while the US keymap is up.
	overlay map[uint32]uint32
	symDown map[uint32]usKey // keys Keysym holds down, by keysym
}

// pointerVersion is the newest zwlr_virtual_pointer_manager_v1 WlrInput
// uses; a test sets it lower to try the first version's path.
var pointerVersion uint32 = 2

// OpenWlrInput connects to the compositor (CompositorSocket) and makes a
// virtual pointer and keyboard on its first seat. The pointer moves within
// the monitor st records. It fails with ErrNoVirtualInput when the
// compositor lacks the protocols.
func OpenWlrInput(ctx context.Context, st Stream) (_ *WlrInput, err error) {
	c, err := dialCompositor(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			c.Close()
		}
	}()
	w := &WlrInput{c: c, start: time.Now(), held: map[uint32]bool{}, symDown: map[uint32]usKey{}}
	if w.seat, err = c.Bind(c.Find(ifSeat)[0], 1, nil); err != nil {
		return nil, err
	}
	pg := c.Find(ifPointers)[0]
	w.pointersVer = min(pg.Version, pointerVersion)
	if w.pointers, err = c.Bind(pg, w.pointersVer, nil); err != nil {
		return nil, err
	}
	keyboards, err := c.Bind(c.Find(ifKeyboards)[0], 1, nil)
	if err != nil {
		return nil, err
	}
	if err := w.bindOutputs(); err != nil {
		return nil, err
	}
	w.keyboard = c.NewID(nil)
	if err := c.Send(keyboards, keyboardManagerCreate, w.seat, w.keyboard); err != nil {
		return nil, err
	}
	// A key before the keymap is a protocol error.
	if err := w.uploadKeymap(usKeymap); err != nil {
		return nil, err
	}
	// The outputs' descriptions, and any refusal.
	if err := c.Roundtrip(ctx); err != nil {
		return nil, fmt.Errorf("make a virtual keyboard: %w", err)
	}
	if err := w.Target(st); err != nil {
		return nil, err
	}
	if err := c.Roundtrip(ctx); err != nil {
		return nil, fmt.Errorf("make a virtual pointer: %w", err)
	}
	return w, nil
}

// bindOutputs binds every output, with its xdg-output where the compositor
// has that, and keeps their descriptions up to date.
func (w *WlrInput) bindOutputs() error {
	var xdgOutputs uint32
	if g := w.c.Find(ifXdgOutputs); len(g) > 0 {
		var err error
		if xdgOutputs, err = w.c.Bind(g[0], min(g[0].Version, 2), nil); err != nil {
			return err
		}
	}
	for _, g := range w.c.Find(ifOutput) {
		o := &wlOutput{scale: 1}
		id, err := w.c.Bind(g, min(g.Version, 4), func(e *wlclient.Event) { w.outputEvent(o, e) })
		if err != nil {
			return err
		}
		o.id = id
		if xdgOutputs != 0 {
			o.xdg = w.c.NewID(func(e *wlclient.Event) { w.xdgOutputEvent(o, e) })
			if err := w.c.Send(xdgOutputs, 1, o.xdg, id); err != nil { // get_xdg_output
				return err
			}
		}
		w.outMu.Lock()
		w.outputs = append(w.outputs, o)
		w.outMu.Unlock()
	}
	return nil
}

func (w *WlrInput) outputEvent(o *wlOutput, e *wlclient.Event) {
	w.outMu.Lock()
	defer w.outMu.Unlock()
	switch e.Opcode {
	case 0: // geometry
		x, y := e.Int(), e.Int()
		e.Int() // physical width
		e.Int() // physical height
		e.Int() // subpixel
		e.Str() // make
		e.Str() // model
		t := e.Int()
		if e.Err() == nil {
			o.x, o.y, o.transform = x, y, t
		}
	case 1: // mode
		flags, mw, mh := e.Uint(), e.Int(), e.Int()
		if flags&1 != 0 && e.Err() == nil { // current
			o.w, o.h = mw, mh
		}
	case 3: // scale
		if s := e.Int(); e.Err() == nil {
			o.scale = s
		}
	case 4: // name
		if n := e.Str(); e.Err() == nil && o.name == "" {
			o.name = n
		}
	}
}

func (w *WlrInput) xdgOutputEvent(o *wlOutput, e *wlclient.Event) {
	w.outMu.Lock()
	defer w.outMu.Unlock()
	switch e.Opcode {
	case 0: // logical_position
		x, y := e.Int(), e.Int()
		if e.Err() == nil {
			o.lx, o.ly, o.logical = x, y, true
		}
	case 1: // logical_size
		lw, lh := e.Int(), e.Int()
		if e.Err() == nil {
			o.lw, o.lh = lw, lh
		}
	case 3: // name
		if n := e.Str(); e.Err() == nil && o.name == "" {
			o.name = n
		}
	}
}

// pickOutput finds the output a portal stream records. The portal says
// the stream's size (wlroots' portal sends the monitor's pixels) and, in
// some portals, its position (wlroots' says 0, 0 for every monitor). So:
// the one output; else the one of the stream's size, in pixels or logical
// pixels; else among those the one at the stream's position, if it is not
// 0, 0. REMOHOP_WAYLAND_OUTPUT, an output's name, overrides it all.
func pickOutput(outs []*wlOutput, st Stream) (*wlOutput, error) {
	if name := strings.TrimSpace(os.Getenv("REMOHOP_WAYLAND_OUTPUT")); name != "" {
		for _, o := range outs {
			if o.name == name {
				return o, nil
			}
		}
		return nil, fmt.Errorf("REMOHOP_WAYLAND_OUTPUT=%s, but the compositor has no output of that name", name)
	}
	switch len(outs) {
	case 0:
		return nil, errors.New("the compositor reports no monitor")
	case 1:
		return outs[0], nil
	}
	var sized []*wlOutput
	for _, o := range outs {
		pw, ph := o.pixels()
		_, _, lw, lh := o.box()
		if int(pw) == st.Width && int(ph) == st.Height || int(lw) == st.Width && int(lh) == st.Height {
			sized = append(sized, o)
		}
	}
	if len(sized) == 1 {
		return sized[0], nil
	}
	if len(sized) > 1 && (st.X != 0 || st.Y != 0) {
		var at []*wlOutput
		for _, o := range sized {
			if x, y, _, _ := o.box(); int(x) == st.X && int(y) == st.Y {
				at = append(at, o)
			}
		}
		if len(at) == 1 {
			return at[0], nil
		}
	}
	if len(sized) == 0 {
		return nil, fmt.Errorf("the compositor has no monitor of the shared size %dx%d", st.Width, st.Height)
	}
	return nil, fmt.Errorf("the compositor has %d monitors of the shared size %dx%d and the portal does not say which one it shares: set REMOHOP_WAYLAND_OUTPUT for the host to the monitor's name", len(sized), st.Width, st.Height)
}

// Target makes the pointer move within the monitor st records: the
// pointer's absolute positions are in st's pixels. When the monitor cannot
// be told apart from the others, pointer input fails with the reason and
// the keyboard still works.
func (w *WlrInput) Target(st Stream) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stream = st
	w.outMu.Lock()
	out, err := pickOutput(w.outputs, st)
	w.outMu.Unlock()
	w.target, w.pointerErr = out, nil
	if err != nil {
		w.pointerErr = fmt.Errorf("pointer input is unavailable: %w", err)
	}
	if w.pointer != 0 && (out == nil || w.pointersVer >= 2 && out != w.onOutput) {
		// A pointer bound to another output.
		w.c.Send(w.pointer, pointerDestroy)
		w.c.Forget(w.pointer)
		w.pointer, w.onOutput = 0, nil
	}
	if out == nil || w.pointer != 0 {
		return nil
	}
	id := w.c.NewID(nil)
	if w.pointersVer >= 2 {
		err = w.c.Send(w.pointers, pointerManagerCreateWithOutput, w.seat, out.id, id)
		w.onOutput = out
	} else {
		err = w.c.Send(w.pointers, pointerManagerCreate, w.seat, id)
	}
	if err != nil {
		return err
	}
	w.pointer = id
	return nil
}

// noPointer is the error of pointer input without a pointer; w.mu is
// held.
func (w *WlrInput) noPointer() error {
	if w.pointerErr != nil {
		return w.pointerErr
	}
	return errors.New("pointer input is unavailable: the virtual pointer was not made")
}

// now is an event's timestamp in milliseconds.
func (w *WlrInput) now() uint32 { return uint32(time.Since(w.start).Milliseconds()) }

// pointerEvent sends a pointer request followed by a frame.
func (w *WlrInput) pointerEvent(opcode uint16, args ...any) error {
	if w.pointer == 0 {
		return w.noPointer()
	}
	if err := w.c.Send(w.pointer, opcode, args...); err != nil {
		return err
	}
	return w.c.Send(w.pointer, pointerFrame)
}

// Pointer moves the pointer to x, y in the recorded monitor's pixels (0,
// 0 is its top left corner).
func (w *WlrInput) Pointer(x, y float64) error {
	if math.IsNaN(x) || math.IsNaN(y) {
		return errors.New("pointer position is not a number")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	sw, sh := float64(w.stream.Width), float64(w.stream.Height)
	if sw <= 0 || sh <= 0 {
		return errors.New("the recorded monitor's size is unknown; pointer input is unavailable")
	}
	x, y = min(max(x, 0), sw-1), min(max(y, 0), sh-1)
	if w.pointersVer >= 2 {
		// The compositor maps the extent onto the output the pointer is
		// bound to, in its logical pixels: this holds on a scaled
		// monitor too.
		return w.pointerEvent(pointerMotionAbsolute, w.now(), uint32(math.Round(x)), uint32(math.Round(y)), uint32(sw), uint32(sh))
	}
	// The first version has no output: the extent is the whole layout.
	w.outMu.Lock()
	ox, oy, ow, oh := int32(0), int32(0), int32(0), int32(0)
	if w.target != nil {
		ox, oy, ow, oh = w.target.box()
	}
	var lx0, ly0, lx1, ly1 int32
	for i, o := range w.outputs {
		bx, by, bw, bh := o.box()
		if i == 0 {
			lx0, ly0, lx1, ly1 = bx, by, bx+bw, by+bh
			continue
		}
		lx0, ly0, lx1, ly1 = min(lx0, bx), min(ly0, by), max(lx1, bx+bw), max(ly1, by+bh)
	}
	w.outMu.Unlock()
	if ow <= 0 || oh <= 0 || lx1 <= lx0 || ly1 <= ly0 {
		return errors.New("the compositor did not describe its monitors; pointer input is unavailable")
	}
	px := float64(ox-lx0) + x*float64(ow)/sw
	py := float64(oy-ly0) + y*float64(oh)/sh
	return w.pointerEvent(pointerMotionAbsolute, w.now(), uint32(math.Round(px)), uint32(math.Round(py)), uint32(lx1-lx0), uint32(ly1-ly0))
}

// PointerBy moves the pointer by dx, dy pixels.
func (w *WlrInput) PointerBy(dx, dy float64) error {
	if math.IsNaN(dx) || math.IsNaN(dy) {
		return errors.New("pointer movement is not a number")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pointerEvent(pointerMotion, w.now(), wlclient.Fixed(dx), wlclient.Fixed(dy))
}

// Button presses or releases an evdev pointer button (BtnLeft, ...).
func (w *WlrInput) Button(code int32, down bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pointerEvent(pointerButton, w.now(), uint32(code), state(down))
}

// Wheel turns the wheel by steps notches on axis (AxisVert, AxisHoriz);
// positive steps scroll down or right.
func (w *WlrInput) Wheel(axis uint32, steps int32) error {
	if steps == 0 {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pointer == 0 {
		return w.noPointer()
	}
	if err := w.c.Send(w.pointer, pointerAxisSource, uint32(axisSourceWheel)); err != nil {
		return err
	}
	return w.pointerEvent(pointerAxisDiscrete, w.now(), axis, wlclient.Fixed(wheelStep*float64(steps)), steps)
}

// Real modifiers of an XKB keymap: their bit in a modifier mask is their
// index, which is fixed for these eight.
const (
	modShift   = 1 << 0
	modLock    = 1 << 1
	modControl = 1 << 2
	modMod1    = 1 << 3 // Alt
	modMod2    = 1 << 4 // Num Lock
	modMod4    = 1 << 6 // Super
)

// modifierOf is the modifier an evdev key sets in the US keymap, and
// whether it locks (toggles) rather than being held.
func modifierOf(code uint32) (mask uint32, lock bool) {
	switch code {
	case evdevLeftShift, 54:
		return modShift, false
	case 29, 97: // Ctrl
		return modControl, false
	case 56, 100: // Alt; the US keymap's right Alt is Alt too
		return modMod1, false
	case 125, 126: // Super
		return modMod4, false
	case 58: // Caps Lock
		return modLock, true
	case 69: // Num Lock
		return modMod2, true
	}
	return 0, false
}

// key sends a key and, for a modifier key, the new modifiers; w.mu is
// held.
func (w *WlrInput) key(code uint32, down bool) error {
	if err := w.c.Send(w.keyboard, keyboardKey, w.now(), code, state(down)); err != nil {
		return err
	}
	if down {
		w.held[code] = true
	} else {
		delete(w.held, code)
	}
	mask, lock := modifierOf(code)
	switch {
	case mask == 0:
		return nil
	case lock && down:
		w.locked ^= mask
	case lock:
		return nil
	case down:
		w.depressed |= mask
	default:
		w.depressed &^= mask
	}
	return w.sendModifiers()
}

func (w *WlrInput) sendModifiers() error {
	return w.c.Send(w.keyboard, keyboardModifiers, w.depressed, uint32(0), w.locked, uint32(0))
}

// Key presses or releases a key by its evdev code; it types what it types
// on a US keyboard.
func (w *WlrInput) Key(code uint32, down bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.key(code, down)
}

// uploadKeymap makes text the keyboard's keymap; w.mu is held or the
// keyboard is new.
func (w *WlrInput) uploadKeymap(text string) error {
	fd, err := unix.MemfdCreate("remohop-keymap", unix.MFD_CLOEXEC)
	if err != nil {
		return fmt.Errorf("keymap: %w", err)
	}
	f := os.NewFile(uintptr(fd), "keymap")
	defer f.Close()
	// The compositor reads a NUL-terminated string.
	if _, err := f.WriteString(text + "\x00"); err != nil {
		return fmt.Errorf("keymap: %w", err)
	}
	if err := w.c.Send(w.keyboard, keyboardKeymap, uint32(keymapFormatV1), wlclient.FD(f.Fd()), uint32(len(text)+1)); err != nil {
		return err
	}
	// A new keymap starts without modifiers.
	if w.depressed != 0 || w.locked != 0 {
		return w.sendModifiers()
	}
	return nil
}

// bind uploads the US keymap with syms on spare keys; w.mu is held.
func (w *WlrInput) bind(syms []uint32) error {
	km, err := keymapWith(syms)
	if err != nil {
		return err
	}
	if err := w.uploadKeymap(km); err != nil {
		return err
	}
	w.overlay = map[uint32]uint32{}
	for i, sym := range syms {
		w.overlay[sym] = spareKeys()[i].code - xkbKeycodeShift
	}
	return nil
}

// restore puts the US keymap back after bind; w.mu is held.
func (w *WlrInput) restore() error {
	if w.overlay == nil {
		return nil
	}
	w.overlay = nil
	return w.uploadKeymap(usKeymap)
}

// press presses (or releases) the key that types sym: a key of the US
// keyboard, with Shift where needed, or a spare key bound to it; w.mu is
// held.
func (w *WlrInput) press(sym uint32, down bool) error {
	if !down {
		k, ok := w.symDown[sym]
		if !ok {
			return nil
		}
		delete(w.symDown, sym)
		if err := w.key(k.code, false); err != nil {
			return err
		}
		if k.shift {
			return w.key(evdevLeftShift, false)
		}
		return nil
	}
	k, ok := usKeysyms()[sym]
	if !ok {
		code, bound := w.overlay[sym]
		if !bound {
			if err := w.bind([]uint32{sym}); err != nil {
				return err
			}
			code = w.overlay[sym]
		}
		k = usKey{code: code}
	}
	// Shift only where the key needs it and it is not held already.
	k.shift = k.shift && w.depressed&modShift == 0
	if k.shift {
		if err := w.key(evdevLeftShift, true); err != nil {
			return err
		}
	}
	w.symDown[sym] = k
	return w.key(k.code, true)
}

// Keysym presses or releases the key that types sym. A keysym the US
// keyboard lacks is bound to a spare key first; the US keymap is back once
// no such key is held.
func (w *WlrInput) Keysym(sym uint32, down bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.press(sym, down); err != nil {
		return err
	}
	if !down && len(w.symDown) == 0 {
		return w.restore()
	}
	return nil
}

// TypeKeysyms types syms one after the other, any character: those of a
// US keyboard on its keys, the others on spare keys bound to them, as many
// at a time as there are spare keys. The US keymap is back afterwards.
// stop, checked before each, ends the typing early.
func (w *WlrInput) TypeKeysyms(syms []uint32, stop func() bool) (err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	defer func() {
		if rerr := w.restore(); err == nil {
			err = rerr
		}
	}()
	for i, sym := range syms {
		if stop() {
			return nil
		}
		_, onUS := usKeysyms()[sym]
		if _, bound := w.overlay[sym]; !onUS && !bound {
			if err := w.bind(nextUnbound(syms[i:], len(spareKeys()))); err != nil {
				return err
			}
		}
		if err := w.press(sym, true); err != nil {
			return err
		}
		if err := w.press(sym, false); err != nil {
			return err
		}
	}
	return nil
}

// nextUnbound is the first n distinct keysyms of syms that a US keyboard
// lacks.
func nextUnbound(syms []uint32, n int) []uint32 {
	var out []uint32
	seen := map[uint32]bool{}
	for _, sym := range syms {
		if _, onUS := usKeysyms()[sym]; onUS || seen[sym] {
			continue
		}
		seen[sym] = true
		out = append(out, sym)
		if len(out) == n {
			break
		}
	}
	return out
}

// errWlrClipboard is the error of the clipboard of WlrInput.
var errWlrClipboard = errors.New("the virtual keyboard types every character itself and has no clipboard")

// SetClipboard is not offered: TypeKeysyms types every character.
func (w *WlrInput) SetClipboard(context.Context, string) (<-chan struct{}, error) {
	return nil, errWlrClipboard
}

// Clipboard is not offered.
func (w *WlrInput) Clipboard(context.Context) (string, error) {
	return "", errWlrClipboard
}

// Sync waits until the compositor has handled the input sent so far, and
// says whether it refused any.
func (w *WlrInput) Sync(ctx context.Context) error { return w.c.Roundtrip(ctx) }

// Close releases the keys and buttons still held and disconnects; the
// compositor removes the virtual devices.
func (w *WlrInput) Close() error {
	w.mu.Lock()
	for code := range w.held {
		w.c.Send(w.keyboard, keyboardKey, w.now(), code, state(false))
	}
	w.held = map[uint32]bool{}
	w.mu.Unlock()
	return w.c.Close()
}
