package wayland

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
)

// The desktop's clipboard through the remote desktop session: Mutter asks
// the session for the text it offers (SelectionTransfer) each time a
// program pastes, and hands over what another program offers through a
// pipe (SelectionRead). Input uses it to type text the keyboard layout
// cannot type: the text is offered, then Ctrl+V is pressed.

// textTypes are the MIME types text is offered as, and read back as
// (the first one Mutter has).
var textTypes = []string{"text/plain;charset=utf-8", "text/plain", "UTF8_STRING", "STRING", "TEXT"}

// clipboard is the session's side of the clipboard; MutterSession.mu
// guards it.
type clipboard struct {
	enabled bool
	// offer is the text this session offers, while owned.
	offer []byte
	owned bool
	// served counts the transfers served since the last offer.
	served chan struct{}
}

// enableClipboard turns the clipboard on for the session once; s.mu is held.
func (s *MutterSession) enableClipboard(ctx context.Context) error {
	if s.clip.enabled {
		return nil
	}
	if err := s.rd.CallWithContext(ctx, mutterRD+".Session.EnableClipboard", 0, map[string]dbus.Variant{}).Err; err != nil {
		return fmt.Errorf("enable the clipboard: %w", err)
	}
	s.clip.enabled = true
	return nil
}

// SetClipboard makes text the desktop's clipboard, offered by this session
// until another program takes the clipboard or the session ends. The
// returned channel receives a value each time a program has read it.
func (s *MutterSession) SetClipboard(ctx context.Context, text string) (<-chan struct{}, error) {
	if err := s.alive(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enableClipboard(ctx); err != nil {
		return nil, err
	}
	served := make(chan struct{}, 8)
	s.clip.offer, s.clip.owned, s.clip.served = []byte(text), true, served
	if err := s.rd.CallWithContext(ctx, mutterRD+".Session.SetSelection", 0,
		map[string]dbus.Variant{"mime-types": dbus.MakeVariant(textTypes)}).Err; err != nil {
		s.clip.owned = false
		return nil, fmt.Errorf("set the clipboard: %w", err)
	}
	return served, nil
}

// Clipboard reads the desktop's clipboard as text. It fails when the
// clipboard is empty or holds no text.
func (s *MutterSession) Clipboard(ctx context.Context) (string, error) {
	if err := s.alive(); err != nil {
		return "", err
	}
	s.mu.Lock()
	if err := s.enableClipboard(ctx); err != nil {
		s.mu.Unlock()
		return "", err
	}
	if s.clip.owned {
		text := string(s.clip.offer)
		s.mu.Unlock()
		return text, nil
	}
	s.mu.Unlock()
	var lastErr error
	for _, mime := range textTypes[:2] {
		var fd dbus.UnixFD
		if err := s.rd.CallWithContext(ctx, mutterRD+".Session.SelectionRead", 0, mime).Store(&fd); err != nil {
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
				s.mu.Lock()
				offer, owned, served := s.clip.offer, s.clip.owned, s.clip.served
				s.mu.Unlock()
				go s.serve(serial, offer, owned, served)
			}
		}
		return true
	case mutterRD + ".Session.SelectionOwnerChanged":
		if len(sg.Body) == 1 {
			opts, _ := sg.Body[0].(map[string]dbus.Variant)
			mine, _ := opts["session-is-owner"].Value().(bool)
			if !mine {
				s.mu.Lock()
				s.clip.owned = false
				s.mu.Unlock()
			}
		}
		return true
	}
	return false
}

// serve writes the offered text for one transfer.
func (s *MutterSession) serve(serial uint32, offer []byte, owned bool, served chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*callTimeout)
	defer cancel()
	if !owned {
		s.rd.CallWithContext(ctx, mutterRD+".Session.SelectionWriteDone", 0, serial, false)
		return
	}
	var fd dbus.UnixFD
	if err := s.rd.CallWithContext(ctx, mutterRD+".Session.SelectionWrite", 0, serial).Store(&fd); err != nil {
		return
	}
	f := pipeFile(fd)
	f.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := f.Write(offer)
	f.Close()
	s.rd.CallWithContext(ctx, mutterRD+".Session.SelectionWriteDone", 0, serial, err == nil)
	if err == nil {
		select {
		case served <- struct{}{}:
		default:
		}
	}
}

// pipeFile is a pipe Mutter handed over. It is made non-blocking first, so
// that Go's poller serves it and its deadlines hold: a program that never
// reads or writes its end must not hang the session.
func pipeFile(fd dbus.UnixFD) *os.File {
	syscall.SetNonblock(int(fd), true)
	return os.NewFile(uintptr(fd), "clipboard")
}

// alive fails once the session has ended.
func (s *MutterSession) alive() error {
	select {
	case <-s.done:
		if err := s.Err(); err != nil {
			return err
		}
		return errors.New("the remote desktop session is closed")
	default:
		return nil
	}
}
