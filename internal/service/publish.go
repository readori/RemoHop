package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/unattended"
)

// publishEvery is how often the Windows service looks for a new ID, online
// state or connected device to publish. A device that connects is told to
// the person at the computer from this, so it is short.
const publishEvery = time.Second

// hostStatusFile is the host's status file in its config directory
// (internal/hostd, status.go); the fields read here are its JSON names.
const hostStatusFile = "host.json"

// publishStatus keeps the Windows service's public file
// (unattended.PublicFile: its ID, online state, rendezvous server and that
// server's key, which the desktop app shows, and who is connected, which
// the desktop app tells the person at the computer) in step with its host's status
// file in dir, looking every interval, until ctx ends. A file left by an earlier run is removed
// first, and the file is removed at the end: nothing serves that ID then.
// write puts the file in place; one that fails is tried again the next time.
func publishStatus(ctx context.Context, dir string, every time.Duration, write func(unattended.Public) error) {
	path := filepath.Join(dir, unattended.PublicFile)
	os.Remove(path)
	defer os.Remove(path)
	var last *unattended.Public
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if p, ok := hostPublic(dir); ok && (last == nil || !last.Equal(p)) {
			if write(p) == nil {
				last = &p
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// hostPublic is what the host's status file in dir says that may be
// published; ok is false while there is none from the host this process
// runs (a file left by an earlier run is not its).
func hostPublic(dir string) (unattended.Public, bool) {
	b, err := os.ReadFile(filepath.Join(dir, hostStatusFile))
	if err != nil {
		return unattended.Public{}, false
	}
	var st struct {
		PID     int    `json:"pid"`
		ID      string `json:"id"`
		Online  bool   `json:"online"`
		Signal  string `json:"signal"`
		Pin     string `json:"signal_pin"`
		Clients []struct {
			Peer     string    `json:"peer"`
			Device   string    `json:"device"`
			Identity string    `json:"identity"`
			Since    time.Time `json:"since"`
		} `json:"clients"`
	}
	if json.Unmarshal(b, &st) != nil || st.PID != os.Getpid() {
		return unattended.Public{}, false
	}
	p := unattended.Public{ID: st.ID, Online: st.Online, Signal: st.Signal, Pin: st.Pin}
	// Who is connected: the service has no window to say so itself, so
	// the desktop app of whoever sits at the computer does, from this.
	for _, c := range st.Clients {
		if len(p.Sessions) == unattended.MaxPublicSessions {
			p.More++
			continue
		}
		s := unattended.PublicSession{Name: publicName(c.Device, c.Peer, c.Identity), Identity: publicWord(c.Identity)}
		if !c.Since.IsZero() {
			s.Since = max(c.Since.Unix(), 0)
		}
		p.Sessions = append(p.Sessions, s)
	}
	return p, true
}

// publicName is a connected device's name for the public file: the name it
// gave itself, else its pairing's, else its key's fingerprint, as one line
// that fits (the names come from the other side).
func publicName(device, peer, identity string) string {
	for _, s := range []string{device, strings.TrimPrefix(peer, "key "), identity} {
		s = strings.Join(strings.Fields(auth.CleanText(s, unattended.MaxPublicName)), " ")
		for len(s) > unattended.MaxPublicName {
			_, n := utf8.DecodeLastRuneInString(s)
			s = strings.TrimSpace(s[:len(s)-n])
		}
		if s != "" {
			return s
		}
	}
	return "?"
}

// publicWord is s if it is a short word without spaces (a fingerprint),
// else nothing.
func publicWord(s string) string {
	if len(s) > 64 || strings.ContainsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsGraphic(r) }) {
		return ""
	}
	return s
}
