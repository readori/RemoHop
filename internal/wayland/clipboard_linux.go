package wayland

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
)

// The desktop's clipboard through the remote desktop session: the
// compositor asks the session for the text it offers (SelectionTransfer)
// each time a program pastes, and hands over what another program offers
// through a pipe (SelectionRead). Input uses it to type text the keyboard
// layout cannot type: the text is offered, then Ctrl+V is pressed. Mutter's
// remote desktop session and the portal's Clipboard interface have the
// same calls and signals; they differ in how a call names the session and
// in the spelling of two option keys.

// textTypes are the MIME types text is offered as, and read back as
// (the first one the desktop has).
var textTypes = []string{"text/plain;charset=utf-8", "text/plain", "UTF8_STRING", "STRING", "TEXT"}

// clipboard is a session's side of the clipboard.
type clipboard struct {
	// call calls a clipboard method of the session.
	call func(ctx context.Context, method string, args ...any) *dbus.Call
	// enable turns the clipboard on for the session; nil when it is on
	// from the start.
	enable func(ctx context.Context) error
	// ownerKey and typesKey are the option keys of SelectionOwnerChanged
	// and SetSelection ("session-is-owner" and "mime-types" for Mutter).
	ownerKey, typesKey string

	mu      sync.Mutex
	enabled bool
	// offer is the text this session offers, while owned.
	offer []byte
	owned bool
	// served counts the transfers served since the last offer.
	served chan struct{}
}

// on turns the clipboard on for the session once; c.mu is held.
func (c *clipboard) on(ctx context.Context) error {
	if c.enabled || c.enable == nil {
		return nil
	}
	if err := c.enable(ctx); err != nil {
		return fmt.Errorf("enable the clipboard: %w", err)
	}
	c.enabled = true
	return nil
}

// set makes text the desktop's clipboard, offered by this session until
// another program takes the clipboard or the session ends. The returned
// channel receives a value each time a program has read it.
func (c *clipboard) set(ctx context.Context, text string) (<-chan struct{}, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.on(ctx); err != nil {
		return nil, err
	}
	served := make(chan struct{}, 8)
	c.offer, c.owned, c.served = []byte(text), true, served
	if err := c.call(ctx, "SetSelection", map[string]dbus.Variant{c.typesKey: dbus.MakeVariant(textTypes)}).Err; err != nil {
		c.owned = false
		return nil, fmt.Errorf("set the clipboard: %w", err)
	}
	return served, nil
}

// read reads the desktop's clipboard as text. It fails when the clipboard
// is empty or holds no text.
func (c *clipboard) read(ctx context.Context) (string, error) {
	c.mu.Lock()
	if err := c.on(ctx); err != nil {
		c.mu.Unlock()
		return "", err
	}
	if c.owned {
		text := string(c.offer)
		c.mu.Unlock()
		return text, nil
	}
	c.mu.Unlock()
	var lastErr error
	for _, mime := range textTypes[:2] {
		var fd dbus.UnixFD
		if err := c.call(ctx, "SelectionRead", mime).Store(&fd); err != nil {
			lastErr = err
			continue
		}
		f := pipeFile(fd)
		if dl, ok := ctx.Deadline(); ok {
			f.SetReadDeadline(dl)
		} else {
			f.SetReadDeadline(time.Now().Add(2 * time.Second))
		}
		b, err := io.ReadAll(io.LimitReader(f, 16<<20))
		f.Close()
		if err != nil {
			return "", fmt.Errorf("read the clipboard: %w", err)
		}
		return string(b), nil
	}
	return "", fmt.Errorf("read the clipboard: %w", lastErr)
}

// transfer serves a program's paste (SelectionTransfer) of the text this
// session offers.
func (c *clipboard) transfer(serial uint32) {
	c.mu.Lock()
	offer, owned, served := c.offer, c.owned, c.served
	c.mu.Unlock()
	go c.serve(serial, offer, owned, served)
}

// ownerChanged notes another program taking the clipboard
// (SelectionOwnerChanged).
func (c *clipboard) ownerChanged(opts map[string]dbus.Variant) {
	mine, _ := opts[c.ownerKey].Value().(bool)
	if !mine {
		c.mu.Lock()
		c.owned = false
		c.mu.Unlock()
	}
}

// serve writes the offered text for one transfer.
func (c *clipboard) serve(serial uint32, offer []byte, owned bool, served chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*callTimeout)
	defer cancel()
	if !owned {
		c.call(ctx, "SelectionWriteDone", serial, false)
		return
	}
	var fd dbus.UnixFD
	if err := c.call(ctx, "SelectionWrite", serial).Store(&fd); err != nil {
		return
	}
	f := pipeFile(fd)
	f.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := f.Write(offer)
	f.Close()
	c.call(ctx, "SelectionWriteDone", serial, err == nil)
	if err == nil {
		select {
		case served <- struct{}{}:
		default:
		}
	}
}

// pipeFile is a pipe the compositor handed over. It is made non-blocking
// first, so that Go's poller serves it and its deadlines hold: a program
// that never reads or writes its end must not hang the session.
func pipeFile(fd dbus.UnixFD) *os.File {
	syscall.SetNonblock(int(fd), true)
	return os.NewFile(uintptr(fd), "clipboard")
}

// SetClipboard makes text the desktop's clipboard, offered by this session
// until another program takes the clipboard or the session ends. The
// returned channel receives a value each time a program has read it.
func (s *MutterSession) SetClipboard(ctx context.Context, text string) (<-chan struct{}, error) {
	if err := s.alive(); err != nil {
		return nil, err
	}
	return s.clip.set(ctx, text)
}

// Clipboard reads the desktop's clipboard as text. It fails when the
// clipboard is empty or holds no text.
func (s *MutterSession) Clipboard(ctx context.Context) (string, error) {
	if err := s.alive(); err != nil {
		return "", err
	}
	return s.clip.read(ctx)
}

// clipSignal serves the clipboard signals of this session; it reports
// whether sg was one.
func (s *MutterSession) clipSignal(sg *dbus.Signal) bool {
	if sg.Path != s.rd.Path() {
		return false
	}
	switch sg.Name {
	case mutterRD + ".Session.SelectionTransfer":
		if len(sg.Body) == 2 {
			if serial, ok := sg.Body[1].(uint32); ok {
				s.clip.transfer(serial)
			}
		}
		return true
	case mutterRD + ".Session.SelectionOwnerChanged":
		if len(sg.Body) == 1 {
			opts, _ := sg.Body[0].(map[string]dbus.Variant)
			s.clip.ownerChanged(opts)
		}
		return true
	}
	return false
}
