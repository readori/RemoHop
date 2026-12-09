package waylandtest

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/readori/RemoHop/internal/wayland/wlclient"
)

// Sway is a private headless sway for one test: a wlroots compositor with
// the virtual pointer and keyboard protocols, without a GPU (the pixman
// renderer) and without input devices of its own.
type Sway struct {
	// Runtime is its runtime directory (XDG_RUNTIME_DIR) and Display the
	// name of its socket there (WAYLAND_DISPLAY).
	Runtime, Display string
	ipc              string
}

// StartSway starts sway with outputs headless monitors (HEADLESS-1, ...),
// configured by config (sway's configuration lines, such as "output
// HEADLESS-1 mode 1280x720"), stopped when the test ends. It skips the
// test with -short or when sway is not installed.
func StartSway(t testing.TB, outputs int, config string) *Sway {
	t.Helper()
	if testing.Short() {
		t.Skip("starts a headless compositor")
	}
	if _, err := exec.LookPath("sway"); err != nil {
		t.Skip("sway is not installed")
	}
	dir, err := os.MkdirTemp("", "rhsway")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	run := filepath.Join(dir, "run")
	if err := os.Mkdir(run, 0o700); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(dir, "config")
	base := "xwayland disable\ndefault_border none\ndefault_floating_border none\nfocus_follows_mouse no\n"
	if err := os.WriteFile(conf, []byte(base+config+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sway", "-c", conf)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "XDG_RUNTIME_DIR=" + run,
		"WLR_BACKENDS=headless", "WLR_LIBINPUT_NO_DEVICES=1", "WLR_RENDERER=pixman",
		fmt.Sprintf("WLR_HEADLESS_OUTPUTS=%d", outputs)}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var log bytes.Buffer
	var logMu sync.Mutex
	cmd.Stdout = writerFunc(func(p []byte) (int, error) { logMu.Lock(); defer logMu.Unlock(); return log.Write(p) })
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sway: %v", err)
	}
	t.Cleanup(func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
		if t.Failed() {
			logMu.Lock()
			t.Logf("sway's last output:\n%s", tail(log.Bytes(), 3000))
			logMu.Unlock()
		}
	})
	s := &Sway{Runtime: run}
	WaitFor(t, "sway's sockets", func() (bool, bool) {
		socks, _ := filepath.Glob(filepath.Join(run, "wayland-*"))
		for _, p := range socks {
			if !strings.HasSuffix(p, ".lock") {
				s.Display = filepath.Base(p)
			}
		}
		ipc, _ := filepath.Glob(filepath.Join(run, "sway-ipc.*.sock"))
		if len(ipc) > 0 {
			s.ipc = ipc[0]
		}
		return true, s.Display != "" && s.ipc != ""
	})
	// Configured once its IPC answers.
	WaitFor(t, "sway's outputs", func() (bool, bool) {
		out, err := s.msg("-t", "get_outputs")
		return true, err == nil && strings.Count(out, `"name"`) >= outputs
	})
	return s
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func (s *Sway) msg(args ...string) (string, error) {
	cmd := exec.Command("swaymsg", append([]string{"-s", s.ipc}, args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// Msg runs a sway command (swaymsg), such as "focus output HEADLESS-2".
func (s *Sway) Msg(t testing.TB, command string) {
	t.Helper()
	if out, err := s.msg(command); err != nil {
		t.Fatalf("swaymsg %s: %v %s", command, err, out)
	}
}

// Setenv makes sway this process's compositor for the rest of the test.
func (s *Sway) Setenv(t testing.TB) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", s.Runtime)
	t.Setenv("WAYLAND_DISPLAY", s.Display)
}

// Input is an input event a Window received.
type Input struct {
	// Kind is the event's name in wl_pointer or wl_keyboard: "enter",
	// "leave", "motion", "button", "axis", "axis_source",
	// "axis_discrete", "key", "modifiers"; "keymap" for a keyboard's new
	// keymap.
	Kind string
	// X, Y are the pointer's position on the surface (enter, motion).
	X, Y float64
	// Code is the button or the key (evdev code); State is pressed (1)
	// or released (0).
	Code, State uint32
	// Axis, Value and Discrete are the wheel's (axis, axis_discrete).
	Axis     uint32
	Value    float64
	Discrete int32
	// Depressed, Latched and Locked are the modifier masks (modifiers).
	Depressed, Latched, Locked uint32
	// Keysym is the name of the keysym the key types without modifiers,
	// in the keymap the keyboard had when the key came (key).
	Keysym string
}

// Window is a test client of a compositor: a toplevel window with a
// shared memory buffer that records the pointer and keyboard input it
// receives.
type Window struct {
	c    *wlclient.Conn
	shm  uint32
	surf uint32

	mu      sync.Mutex
	events  []Input
	keymap  map[uint32]string // evdev code to keysym name
	w, h    int32             // the configured size
	bufW    int32
	bufH    int32
	mapped  bool
	px, py  float64 // the pointer's position, once inside
	inside  bool
	pointer uint32
	kbd     uint32
}

// OpenWindow opens a window on s and waits until sway has shown it.
func OpenWindow(t testing.TB, s *Sway) *Window {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := wlclient.Dial(ctx, filepath.Join(s.Runtime, s.Display))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	w := &Window{c: c}
	global := func(iface string, version uint32, h wlclient.Handler) uint32 {
		g := c.Find(iface)
		if len(g) == 0 {
			t.Fatalf("the compositor has no %s", iface)
		}
		id, err := c.Bind(g[0], version, h)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	compositor := global("wl_compositor", 4, nil)
	w.shm = global("wl_shm", 1, nil)
	wm := global("xdg_wm_base", 1, func(e *wlclient.Event) {
		if e.Opcode == 0 { // ping
			c.Send(e.Object, 3, e.Uint()) // pong
		}
	})
	global("wl_seat", 5, w.seatEvent)
	w.surf = c.NewID(nil)
	must(t, c.Send(compositor, 0, w.surf)) // create_surface
	xdgSurf := c.NewID(func(e *wlclient.Event) {
		if e.Opcode == 0 { // configure
			w.configure(e.Object, e.Uint())
		}
	})
	must(t, c.Send(wm, 2, xdgSurf, w.surf)) // get_xdg_surface
	top := c.NewID(func(e *wlclient.Event) {
		if e.Opcode == 0 { // configure
			cw, ch := e.Int(), e.Int()
			w.mu.Lock()
			w.w, w.h = cw, ch
			w.mu.Unlock()
		}
	})
	must(t, c.Send(xdgSurf, 1, top))        // get_toplevel
	must(t, c.Send(top, 2, "remohop-test")) // set_title
	must(t, c.Send(w.surf, 6))              // commit, for the first configure
	WaitFor(t, "the test window", func() (bool, bool) {
		w.mu.Lock()
		defer w.mu.Unlock()
		return true, w.mapped
	})
	return w
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// configure answers a configure: a buffer of the configured size
// (640x480 when the compositor leaves it to the window), and a commit.
func (w *Window) configure(xdgSurf, serial uint32) {
	w.mu.Lock()
	cw, ch := w.w, w.h
	if cw <= 0 || ch <= 0 {
		cw, ch = 640, 480
	}
	resize := cw != w.bufW || ch != w.bufH
	w.bufW, w.bufH = cw, ch
	w.mu.Unlock()
	w.c.Send(xdgSurf, 4, serial) // ack_configure
	if resize {
		if err := w.attach(cw, ch); err != nil {
			return
		}
	}
	w.c.Send(w.surf, 6) // commit
	w.mu.Lock()
	w.mapped = true
	w.mu.Unlock()
}

// attach attaches a grey buffer of width×height.
func (w *Window) attach(width, height int32) error {
	stride := width * 4
	size := stride * height
	fd, err := unix.MemfdCreate("remohop-test-window", unix.MFD_CLOEXEC)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), "buffer")
	defer f.Close()
	if err := f.Truncate(int64(size)); err != nil {
		return err
	}
	pool := w.c.NewID(nil)
	if err := w.c.Send(w.shm, 0, pool, wlclient.FD(f.Fd()), size); err != nil { // create_pool
		return err
	}
	buf := w.c.NewID(nil)
	w.c.Send(pool, 0, buf, int32(0), width, height, stride, uint32(1)) // create_buffer, XRGB8888
	w.c.Send(pool, 1)                                                  // destroy
	w.c.Send(w.surf, 1, buf, int32(0), int32(0))                       // attach
	return w.c.Send(w.surf, 2, int32(0), int32(0), width, height)      // damage
}

func (w *Window) seatEvent(e *wlclient.Event) {
	if e.Opcode != 0 { // capabilities
		return
	}
	caps := e.Uint()
	w.mu.Lock()
	defer w.mu.Unlock()
	// A seat that lost its pointer or keyboard sends nothing more to the
	// old object: it is released, and a new one made when the seat has
	// one again.
	if caps&1 == 0 && w.pointer != 0 {
		w.c.Send(w.pointer, 1) // release
		w.c.Forget(w.pointer)
		w.pointer, w.inside = 0, false
	}
	if caps&2 == 0 && w.kbd != 0 {
		w.c.Send(w.kbd, 0) // release
		w.c.Forget(w.kbd)
		w.kbd, w.keymap = 0, nil
	}
	if caps&1 != 0 && w.pointer == 0 {
		w.pointer = w.c.NewID(w.pointerEvent)
		w.c.Send(e.Object, 0, w.pointer) // get_pointer
	}
	if caps&2 != 0 && w.kbd == 0 {
		w.kbd = w.c.NewID(w.keyboardEvent)
		w.c.Send(e.Object, 1, w.kbd) // get_keyboard
	}
}

func (w *Window) record(in Input) {
	w.mu.Lock()
	w.events = append(w.events, in)
	switch in.Kind {
	case "enter", "motion":
		w.px, w.py, w.inside = in.X, in.Y, true
	case "leave":
		w.inside = false
	}
	w.mu.Unlock()
}

// Pointer is where the pointer is on the window, as the last enter or
// motion said; ok is false before the pointer entered it.
func (w *Window) Pointer() (x, y float64, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.px, w.py, w.inside
}

func (w *Window) pointerEvent(e *wlclient.Event) {
	switch e.Opcode {
	case 0: // enter
		e.Uint()
		e.Uint()
		w.record(Input{Kind: "enter", X: e.Fixed(), Y: e.Fixed()})
	case 1: // leave
		w.record(Input{Kind: "leave"})
	case 2: // motion
		e.Uint()
		w.record(Input{Kind: "motion", X: e.Fixed(), Y: e.Fixed()})
	case 3: // button
		e.Uint()
		e.Uint()
		w.record(Input{Kind: "button", Code: e.Uint(), State: e.Uint()})
	case 4: // axis
		e.Uint()
		w.record(Input{Kind: "axis", Axis: e.Uint(), Value: e.Fixed()})
	case 6: // axis_source
		w.record(Input{Kind: "axis_source", Code: e.Uint()})
	case 8: // axis_discrete
		w.record(Input{Kind: "axis_discrete", Axis: e.Uint(), Discrete: e.Int()})
	}
}

func (w *Window) keyboardEvent(e *wlclient.Event) {
	switch e.Opcode {
	case 0: // keymap
		e.Uint()
		f := e.FD()
		size := e.Uint()
		if f == nil {
			return
		}
		b := make([]byte, size)
		n, _ := f.ReadAt(b, 0)
		f.Close()
		km := parseKeymap(string(b[:n]))
		w.mu.Lock()
		w.keymap = km
		w.mu.Unlock()
		w.record(Input{Kind: "keymap"})
	case 3: // key
		e.Uint()
		e.Uint()
		code, st := e.Uint(), e.Uint()
		w.mu.Lock()
		sym := w.keymap[code]
		w.mu.Unlock()
		w.record(Input{Kind: "key", Code: code, State: st, Keysym: sym})
	case 4: // modifiers
		e.Uint()
		w.record(Input{Kind: "modifiers", Depressed: e.Uint(), Latched: e.Uint(), Locked: e.Uint()})
	}
}

var (
	keymapCode = regexp.MustCompile(`(?m)^\s*<([^>]+)>\s*=\s*(\d+);`)
	keymapSyms = regexp.MustCompile(`key\s+<([^>]+)>\s*\{[^\[}]*\[\s*([^,\]\s]+)`)
)

// parseKeymap maps evdev codes to the name of the first keysym of their
// key, from a keymap as libxkbcommon writes it.
func parseKeymap(km string) map[uint32]string {
	codes := map[string]uint32{}
	for _, m := range keymapCode.FindAllStringSubmatch(km, -1) {
		if n, err := strconv.Atoi(m[2]); err == nil && n >= 8 {
			codes[m[1]] = uint32(n - 8)
		}
	}
	out := map[uint32]string{}
	if i := strings.Index(km, "xkb_symbols"); i >= 0 {
		for _, m := range keymapSyms.FindAllStringSubmatch(km[i:], -1) {
			if code, ok := codes[m[1]]; ok {
				out[code] = m[2]
			}
		}
	}
	return out
}

// Ready waits until the window has a pointer and a keyboard: the seat has
// them once a virtual pointer and keyboard exist.
func (w *Window) Ready(t testing.TB) {
	t.Helper()
	WaitFor(t, "the window's pointer and keyboard", func() (bool, bool) {
		w.mu.Lock()
		defer w.mu.Unlock()
		return true, w.pointer != 0 && w.kbd != 0 && w.keymap != nil
	})
}

// Gone waits until the window has neither pointer nor keyboard: the
// virtual devices are gone.
func (w *Window) Gone(t testing.TB) {
	t.Helper()
	WaitFor(t, "the seat without pointer and keyboard", func() (bool, bool) {
		w.mu.Lock()
		defer w.mu.Unlock()
		return true, w.pointer == 0 && w.kbd == 0
	})
}

// Size is the window's configured size.
func (w *Window) Size() (int, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return int(w.bufW), int(w.bufH)
}

// WaitSize waits until the window has its buffer at width×height. Its
// first configure may leave the size to the window; the compositor tiles
// it to the output's size with a later one.
func (w *Window) WaitSize(t testing.TB, width, height int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		gw, gh := w.Size()
		if gw == width && gh == height {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the window is %dx%d, not %dx%d", gw, gh, width, height)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Take returns the events received since the last Take.
func (w *Window) Take() []Input {
	w.mu.Lock()
	defer w.mu.Unlock()
	ev := w.events
	w.events = nil
	return ev
}

// WaitEvents takes events until done reports that those taken so far are
// all it waits for, and returns them; the test fails after 10 seconds.
func (w *Window) WaitEvents(t testing.TB, what string, done func([]Input) bool) []Input {
	t.Helper()
	var got []Input
	deadline := time.Now().Add(10 * time.Second)
	for {
		got = append(got, w.Take()...)
		if done(got) {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: the window received %+v", what, got)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
