package unattended

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// PublicFile, in the Windows service's state directory, is what the service
// tells the computer's users about itself: its ID, whether it is online and
// the rendezvous server it uses, with the key it pins. The rest of that directory is for SYSTEM
// and the Administrators only (it holds the identity key and the password);
// this one file every user may read and none may change (WritePublic), so
// that the desktop app can show the service's ID without asking for an
// administrator.
const PublicFile = "service-id.json"

// Public is the content of PublicFile.
type Public struct {
	// ID is the service's 9-digit ID, empty until it has registered.
	ID string `json:"id,omitempty"`
	// Online reports whether it is connected to the rendezvous server.
	Online bool `json:"online"`
	// Signal is the rendezvous server it was started with, as given on
	// its command line; empty without one.
	Signal string `json:"signal,omitempty"`
	// Pin is that server's public key it insists on (--signal-pin); empty
	// when it checks none.
	Pin string `json:"signal_pin,omitempty"`
	// Sessions are the devices connected to the service right now (at
	// most MaxPublicSessions; More counts the rest). The service has no
	// window of its own, so the desktop app of whoever sits at the
	// computer says from these that it is being viewed or controlled.
	Sessions []PublicSession `json:"sessions,omitempty"`
	More     int             `json:"more_sessions,omitempty"`
}

// PublicSession is one connected device, as the service names it to the
// computer's users.
type PublicSession struct {
	// Name is the device's own name, else its pairing's name, else its
	// key's fingerprint.
	Name string `json:"name"`
	// Identity is the fingerprint of the device's key.
	Identity string `json:"identity,omitempty"`
	// Since is when it connected, in Unix seconds.
	Since int64 `json:"since,omitempty"`
}

// MaxPublicSessions bounds Public.Sessions, and MaxPublicName a session's
// name in bytes: the file stays well under what ReadPublic reads, also in
// an older desktop app, which knows nothing of sessions.
const (
	MaxPublicSessions = 8
	MaxPublicName     = 96
)

// Equal reports whether p and q say the same.
func (p Public) Equal(q Public) bool {
	if p.ID != q.ID || p.Online != q.Online || p.Signal != q.Signal || p.Pin != q.Pin || p.More != q.More || len(p.Sessions) != len(q.Sessions) {
		return false
	}
	for i := range p.Sessions {
		if p.Sessions[i] != q.Sessions[i] {
			return false
		}
	}
	return true
}

// ReadPublic reads PublicFile in dir. ok is false when there is none (no
// service, or one from before it wrote the file) or it does not read as one.
func ReadPublic(dir string) (p Public, ok bool) {
	b, err := os.ReadFile(filepath.Join(dir, PublicFile))
	if err != nil || len(b) > 4096 || json.Unmarshal(b, &p) != nil {
		return Public{}, false
	}
	if !plain(p.ID, 16, unicode.IsDigit) || !plain(p.Signal, 255, unicode.IsGraphic) || !plain(p.Pin, 64, unicode.IsGraphic) {
		return Public{}, false
	}
	if len(p.Sessions) > MaxPublicSessions || p.More < 0 {
		return Public{}, false
	}
	for _, s := range p.Sessions {
		if s.Name == "" || !line(s.Name, MaxPublicName) || !plain(s.Identity, 64, unicode.IsGraphic) || s.Since < 0 {
			return Public{}, false
		}
	}
	return p, true
}

// line reports whether s is at most n bytes of printable runes and single
// spaces within it: a name as one line of text.
func line(s string, n int) bool {
	if len(s) > n || strings.TrimSpace(s) != s || strings.Contains(s, "  ") {
		return false
	}
	for _, r := range s {
		if r != ' ' && (!unicode.IsGraphic(r) || unicode.IsSpace(r)) {
			return false
		}
	}
	return true
}

// plain reports whether s is at most n bytes of runes that pass ok.
func plain(s string, n int, ok func(rune) bool) bool {
	if len(s) > n {
		return false
	}
	for _, r := range s {
		if !ok(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}
