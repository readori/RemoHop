package desktop

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/readori/RemoHop/internal/inject"
	"github.com/readori/RemoHop/internal/wayland"
)

// Input on a Wayland desktop goes through the session that records the
// screen (Mutter's remote desktop session, or the portal's): the
// compositor takes pointer positions in the recorded stream's coordinates,
// so input needs that session. The capture hub starts one per run (or, for
// the portal, takes the one it keeps); waylandLive keeps the running one
// for each capture.
var waylandLive = struct {
	sync.Mutex
	m map[string]waylandSession
}{m: map[string]waylandSession{}}

func setLiveWayland(key string, s waylandSession) {
	waylandLive.Lock()
	waylandLive.m[key] = s
	waylandLive.Unlock()
}

// clearLiveWayland forgets s, unless a newer run has replaced it already.
func clearLiveWayland(key string, s waylandSession) {
	waylandLive.Lock()
	if waylandLive.m[key] == s {
		delete(waylandLive.m, key)
	}
	waylandLive.Unlock()
}

func liveWayland(key string) waylandSession {
	waylandLive.Lock()
	defer waylandLive.Unlock()
	return waylandLive.m[key]
}

// waylandSession is what the injector needs of a Mutter or portal session
// (a fake in unit tests).
type waylandSession interface {
	Pointer(x, y float64) error
	PointerBy(dx, dy float64) error
	Button(code int32, down bool) error
	Wheel(axis uint32, steps int32) error
	Key(code uint32, down bool) error
	Keysym(sym uint32, down bool) error
	SetClipboard(ctx context.Context, text string) (<-chan struct{}, error)
	Clipboard(ctx context.Context) (string, error)
}

var (
	_ waylandSession = (*wayland.MutterSession)(nil)
	_ waylandSession = (*wayland.PortalSession)(nil)
	_ waylandSession = (*wayland.WlrInput)(nil)
	_ keysymTyper    = (*wayland.WlrInput)(nil)
)

// keysymTyper is a session that types any keysym itself (the wlroots
// virtual keyboard), so typed text never goes through the clipboard.
type keysymTyper interface {
	TypeKeysyms(syms []uint32, stop func() bool) error
}

// waylandInjector is the injector of a Wayland desktop recorded through
// Mutter or the portal.
type waylandInjector struct {
	// session finds the session of the running capture.
	session func() (waylandSession, error)
	// wlr, when not nil, is the session: the compositor's virtual pointer
	// and keyboard, for a portal without remote input
	// (wayland_wlr_linux.go). The injector closes it.
	wlr *wayland.WlrInput

	mu      sync.Mutex
	spec    captureSpec
	wheel   wheelAcc
	rel     moveAcc
	keys    map[uint32]bool
	buttons map[int32]bool
}

func newWaylandInjector(spec captureSpec) *waylandInjector {
	m := &waylandInjector{spec: spec, keys: map[uint32]bool{}, buttons: map[int32]bool{}}
	m.session = func() (waylandSession, error) {
		m.mu.Lock()
		key := m.spec.wayland
		m.mu.Unlock()
		if s := liveWayland(key); s != nil {
			return s, nil
		}
		return nil, errors.New("the screen is not being recorded, so input has no remote desktop session to go through")
	}
	return m
}

// Evdev keys for the paste shortcut.
const (
	evdevLeftCtrl = 29
	evdevV        = 47
)

// domButtonToEvdev maps DOM MouseEvent.button numbers to evdev buttons.
func domButtonToEvdev(b int) (int32, bool) {
	switch b {
	case 0:
		return wayland.BtnLeft, true
	case 1:
		return wayland.BtnMiddle, true
	case 2:
		return wayland.BtnRight, true
	case 3:
		return wayland.BtnSide, true
	case 4:
		return wayland.BtnExtra, true
	}
	return 0, false
}

// point is nx, ny (fractions of the picture) in the stream's pixels.
func (m *waylandInjector) point(nx, ny float64) (float64, float64, error) {
	m.mu.Lock()
	w, h := m.spec.width, m.spec.height
	m.mu.Unlock()
	if w <= 0 || h <= 0 {
		return 0, 0, errors.New("the captured display's geometry is unknown; pointer input is unavailable")
	}
	return float64(int(clamp01(nx)*float64(w-1) + 0.5)), float64(int(clamp01(ny)*float64(h-1) + 0.5)), nil
}

func (m *waylandInjector) moveTo(s waylandSession, nx, ny float64) error {
	x, y, err := m.point(nx, ny)
	if err != nil {
		return err
	}
	return s.Pointer(x, y)
}

func (m *waylandInjector) inject(ev InputEvent) error {
	s, err := m.session()
	if err != nil {
		return err
	}
	switch ev.Kind {
	case InputMove:
		return m.moveTo(s, ev.X, ev.Y)
	case InputButton:
		b, ok := domButtonToEvdev(ev.Button)
		if !ok {
			return fmt.Errorf("unknown mouse button %d", ev.Button)
		}
		if !ev.Rel {
			if err := m.moveTo(s, ev.X, ev.Y); err != nil {
				return err
			}
		}
		if err := s.Button(b, ev.Down); err != nil {
			return err
		}
		m.mu.Lock()
		if ev.Down {
			m.buttons[b] = true
		} else {
			delete(m.buttons, b)
		}
		m.mu.Unlock()
		return nil
	case InputMoveBy:
		m.mu.Lock()
		dx, dy := m.rel.steps(ev.DX, ev.DY)
		m.mu.Unlock()
		if dx == 0 && dy == 0 {
			return nil
		}
		return s.PointerBy(float64(dx), float64(dy))
	case InputWheel:
		m.mu.Lock()
		sx, sy := m.wheel.steps(ev.DX, ev.DY)
		m.mu.Unlock()
		if err := s.Wheel(wayland.AxisVert, int32(sy)); err != nil {
			return err
		}
		return s.Wheel(wayland.AxisHoriz, int32(sx))
	case InputKey:
		code, ok := domToEvdev[ev.Code]
		if !ok {
			return fmt.Errorf("unknown key code %q", ev.Code)
		}
		return m.key(s, uint32(code), ev.Down)
	case InputReleaseAll:
		return m.releaseAll(s)
	}
	return fmt.Errorf("unknown input event %q", ev.Kind)
}

func (m *waylandInjector) key(s waylandSession, code uint32, down bool) error {
	if err := s.Key(code, down); err != nil {
		return err
	}
	m.mu.Lock()
	if down {
		m.keys[code] = true
	} else {
		delete(m.keys, code)
	}
	m.mu.Unlock()
	return nil
}

// releaseAll releases the keys and buttons this injector holds down.
func (m *waylandInjector) releaseAll(s waylandSession) error {
	m.mu.Lock()
	keys, buttons := m.keys, m.buttons
	m.keys, m.buttons = map[uint32]bool{}, map[int32]bool{}
	m.mu.Unlock()
	var first error
	for k := range keys {
		if err := s.Key(k, false); err != nil && first == nil {
			first = err
		}
	}
	for b := range buttons {
		if err := s.Button(b, false); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// typable says whether r is typed key by key: the characters of a US
// keyboard, which every Latin layout and most others can type. Mutter drops
// a keysym the host's layout lacks, so anything else is pasted.
func typable(r rune) bool {
	return r == '\n' || r == '\r' || r == '\t' || (r >= 0x20 && r <= 0x7e)
}

// typeText types text: characters of a US keyboard key by key (so that a
// password never goes through the clipboard when it need not), and runs of
// other characters by pasting them with Ctrl+V. Control characters are
// skipped, as on X11.
func (m *waylandInjector) typeText(text string, stop func() bool) error {
	s, err := m.session()
	if err != nil {
		return err
	}
	// Typing must not combine with modifiers the viewer still holds.
	if err := m.releaseAll(s); err != nil {
		return err
	}
	if t, ok := s.(keysymTyper); ok {
		return typeKeysyms(t, text, stop)
	}
	var skipped int
	var run []rune
	flush := func() error {
		if len(run) == 0 {
			return nil
		}
		err := pasteText(s, string(run))
		run = run[:0]
		return err
	}
	for _, r := range text {
		if stop() {
			return nil
		}
		if typable(r) {
			if err := flush(); err != nil {
				return err
			}
			sym, _ := inject.RuneKeysym(r)
			if err := s.Keysym(uint32(sym), true); err != nil {
				return err
			}
			if err := s.Keysym(uint32(sym), false); err != nil {
				return err
			}
			continue
		}
		if _, ok := inject.RuneKeysym(r); !ok {
			skipped++
			continue
		}
		run = append(run, r)
	}
	if err := flush(); err != nil {
		return err
	}
	if skipped > 0 {
		return fmt.Errorf("%d character(s) cannot be typed (control characters) and were skipped", skipped)
	}
	return nil
}

// typeKeysyms types text through a session that types any keysym itself:
// every character key by key, none pasted. Control characters are
// skipped, as on X11.
func typeKeysyms(t keysymTyper, text string, stop func() bool) error {
	var syms []uint32
	var skipped int
	for _, r := range text {
		sym, ok := inject.RuneKeysym(r)
		if !ok {
			skipped++
			continue
		}
		syms = append(syms, uint32(sym))
	}
	if err := t.TypeKeysyms(syms, stop); err != nil {
		return err
	}
	if skipped > 0 {
		return fmt.Errorf("%d character(s) cannot be typed (control characters) and were skipped", skipped)
	}
	return nil
}

// pasteWait is how long a paste waits for the program to read the text
// before the clipboard is put back.
var pasteWait = time.Second

// pasteText pastes text into the focused program: it is offered on the
// clipboard, Ctrl+V is pressed, and once the program has read it (or after
// pasteWait) the clipboard gets back the text it had. Putting it back right
// after Ctrl+V would race the paste. Terminals paste with Ctrl+Shift+V, so
// such text may not arrive in a terminal.
func pasteText(s waylandSession, text string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	old, oldErr := s.Clipboard(ctx)
	served, err := s.SetClipboard(ctx, text)
	if err != nil {
		return fmt.Errorf("paste: %w", err)
	}
	for _, k := range []struct {
		code uint32
		down bool
	}{{evdevLeftCtrl, true}, {evdevV, true}, {evdevV, false}, {evdevLeftCtrl, false}} {
		if err := s.Key(k.code, k.down); err != nil {
			s.Key(evdevLeftCtrl, false)
			return fmt.Errorf("paste: %w", err)
		}
	}
	select {
	case <-served:
	case <-time.After(pasteWait):
	}
	if oldErr == nil && old != "" {
		if _, err := s.SetClipboard(ctx, old); err != nil {
			return fmt.Errorf("put back the clipboard after pasting: %w", err)
		}
	}
	return nil
}

func (m *waylandInjector) retarget(spec captureSpec) {
	m.mu.Lock()
	m.spec = spec
	m.mu.Unlock()
	if m.wlr != nil {
		m.wlr.Target(specStream(spec))
	}
}

func (m *waylandInjector) close() {
	if s, err := m.session(); err == nil {
		m.releaseAll(s)
	}
	if m.wlr != nil {
		m.wlr.Close()
	}
}
