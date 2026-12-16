package unattended

import (
	"encoding/json"
	"os"
	"path/filepath"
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
	return p, true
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
