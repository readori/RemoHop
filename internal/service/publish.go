package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/readori/RemoHop/internal/unattended"
)

// publishEvery is how often the Windows service looks for a new ID or
// online state to publish.
const publishEvery = 2 * time.Second

// hostStatusFile is the host's status file in its config directory
// (internal/hostd, status.go); the fields read here are its JSON names.
const hostStatusFile = "host.json"

// publishStatus keeps the Windows service's public file
// (unattended.PublicFile: its ID, online state, rendezvous server and that
// server's key, which the desktop app shows) in step with its host's status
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
		if p, ok := hostPublic(dir); ok && (last == nil || *last != p) {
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
		PID    int    `json:"pid"`
		ID     string `json:"id"`
		Online bool   `json:"online"`
		Signal string `json:"signal"`
		Pin    string `json:"signal_pin"`
	}
	if json.Unmarshal(b, &st) != nil || st.PID != os.Getpid() {
		return unattended.Public{}, false
	}
	return unattended.Public{ID: st.ID, Online: st.Online, Signal: st.Signal, Pin: st.Pin}, true
}
