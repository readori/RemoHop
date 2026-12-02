package wayland

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/wayland/waylandtest"
)

// startReading starts a session on the desktop's monitor with a reader of
// its stream: Mutter places absolute pointer motion on a stream that is
// read, as the host's capture always reads it.
func startReading(t *testing.T, h *waylandtest.Desktop) *MutterSession {
	t.Helper()
	if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
		t.Skip("gst-launch-1.0 is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := StartMutter(ctx, h.Bus, Capture{Cursor: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	gst := exec.Command("gst-launch-1.0", "-q", "pipewiresrc", fmt.Sprintf("path=%d", s.Stream().Node), "!", "fakesink")
	gst.Env = h.Env
	if err := gst.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gst.Process.Kill(); gst.Wait() })
	return s
}

// TestMutterInput sends each kind of input through a session and checks
// that Mutter emitted it (see waylandtest.WaitMutterLog).
func TestMutterInput(t *testing.T) {
	h := waylandtest.Start(t)
	s := startReading(t, h)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.Pointer(400, 300))
	must(s.Button(BtnLeft, true))
	must(s.Button(BtnLeft, false))
	h.WaitMutterLog(t, "", "abs=(400.000000, 300.000000)", "virtual button-press of button 0x110", "virtual button-release of button 0x110")
	must(s.PointerBy(10, -20))
	must(s.Button(BtnRight, true))
	must(s.Button(BtnRight, false))
	h.WaitMutterLog(t, "button-release of button 0x110", "rel=(10.000000, -20.000000)", "button-press of button 0x111")
	must(s.Wheel(AxisVert, 0)) // nothing: Mutter refuses 0
	must(s.Wheel(AxisVert, 2))
	h.WaitMutterLog(t, "button-press of button 0x111", "'scroll'")
	must(s.Key(30, true))
	must(s.Key(30, false))
	h.WaitMutterLog(t, "", "virtual key-press of key 0x1e", "virtual key-release of key 0x1e")
	must(s.Keysym('B', true))
	must(s.Keysym('B', false))
	h.WaitMutterLog(t, "virtual key-release of key 0x1e", "key-press", "key-release")
	if err := s.Pointer(nanValue(), 1); err == nil {
		t.Error("a pointer position that is not a number was sent")
	}
	if err := s.PointerBy(1, nanValue()); err == nil {
		t.Error("a movement that is not a number was sent")
	}
}

// TestMutterClipboard offers text on the desktop's clipboard from one
// session and reads it from a second one, the way a program pasting it
// would: Mutter asks the first session for it (SelectionTransfer).
func TestMutterClipboard(t *testing.T) {
	h := waylandtest.Start(t)
	a := startReading(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	served, err := a.SetClipboard(ctx, "中文 ✓ text")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a.Clipboard(ctx); err != nil || got != "中文 ✓ text" {
		t.Fatalf("the offer read back by its own session: %q, %v", got, err)
	}

	c2, err := connect(busAddress(h))
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	b, err := StartMutter(ctx, c2, Capture{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	got, err := b.Clipboard(ctx)
	if err != nil || got != "中文 ✓ text" {
		t.Fatalf("another session read %q, %v", got, err)
	}
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("the transfer was not reported as served")
	}

	// The second session takes the clipboard: the first one reads its
	// text through Mutter now.
	if _, err := b.SetClipboard(ctx, "second"); err != nil {
		t.Fatal(err)
	}
	waylandtest.WaitFor(t, "the first session to see the new owner", func() (bool, bool) {
		got, err := a.Clipboard(ctx)
		return true, err == nil && got == "second"
	})
}

// busAddress is the desktop's session bus, for a second connection.
func busAddress(h *waylandtest.Desktop) string {
	for _, kv := range h.Env {
		if a, ok := strings.CutPrefix(kv, "DBUS_SESSION_BUS_ADDRESS="); ok {
			return a
		}
	}
	return ""
}
