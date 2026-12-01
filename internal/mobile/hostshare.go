package mobile

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/readori/RemoHop/internal/config"
)

// hostShareCarryFile holds what host mode carries from one share to the next.
const hostShareCarryFile = "host-share-carry"

// hostKeepSharesFile is present while the owner wants the carry kept.
const hostKeepSharesFile = "host-keep-shares"

// shareCarry is the state carried across shares. It holds the password:
// never log it.
type shareCarry struct {
	Password string          `json:"password"`
	Stopped  time.Time       `json:"stopped"`
	Devices  []carriedDevice `json:"devices,omitempty"`
}

// carriedDevice is a device the owner allowed.
type carriedDevice struct {
	Fingerprint string    `json:"fingerprint"`
	Name        string    `json:"name,omitempty"`
	Control     bool      `json:"control,omitempty"`
	LastSeen    time.Time `json:"last_seen"`
}

func saveShareCarry(c shareCarry) error {
	d, err := configDir()
	if err != nil {
		return err
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(filepath.Join(d, hostShareCarryFile), b, 0o600)
}

// loadShareCarry reads the carry; an unreadable or invalid file is deleted.
func loadShareCarry() (shareCarry, bool) {
	var c shareCarry
	d, err := configDir()
	if err != nil {
		return c, false
	}
	path := filepath.Join(d, hostShareCarryFile)
	b, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			os.Remove(path)
		}
		return shareCarry{}, false
	}
	if err := json.Unmarshal(b, &c); err != nil {
		os.Remove(path)
		return shareCarry{}, false
	}
	return c, true
}

func deleteShareCarry() error {
	d, err := configDir()
	if err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(d, hostShareCarryFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// fresh reports whether the carry may still be used: never without a
// password, always for a negative window, else if it stopped within window.
// A stop time after now (the clock was set back) is not within any window:
// it would keep the password until the clock caught up.
func (c shareCarry) fresh(now time.Time, window time.Duration) bool {
	if c.Password == "" {
		return false
	}
	if window < 0 {
		return true
	}
	age := now.Sub(c.Stopped)
	return age >= 0 && age <= window
}

// keepAcrossShares reports whether the carry is kept: on unless the owner
// turned it off (the flag file then says "0").
func keepAcrossShares() bool {
	d, err := configDir()
	if err != nil {
		return false
	}
	b, err := os.ReadFile(filepath.Join(d, hostKeepSharesFile))
	if err != nil {
		return true
	}
	return !strings.HasPrefix(strings.TrimSpace(string(b)), "0")
}

// setKeepAcrossShares turns keeping on or off; off also deletes the carry.
func setKeepAcrossShares(on bool) error {
	d, err := configDir()
	if err != nil {
		return err
	}
	path := filepath.Join(d, hostKeepSharesFile)
	if on {
		return config.WriteFileAtomic(path, []byte("1\n"), 0o600)
	}
	if err := config.WriteFileAtomic(path, []byte("0\n"), 0o600); err != nil {
		return err
	}
	return deleteShareCarry()
}

// SetKeepAcrossShares chooses whether the temporary password and the
// devices the owner allowed carry over to the next sharing (default on).
// Off deletes what was carried.
func SetKeepAcrossShares(on bool) error { return setKeepAcrossShares(on) }

// KeepAcrossShares reports whether the carry is kept (default on).
func KeepAcrossShares() bool { return keepAcrossShares() }
