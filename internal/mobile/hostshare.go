package mobile

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/config"
)

// hostShareCarryFile holds what host mode carries from one share to the next.
const hostShareCarryFile = "host-share-carry"

// hostKeepSharesFile is present while the owner wants the carry kept.
const hostKeepSharesFile = "host-keep-shares"

// shareCarry is the state carried across shares. It holds the temporary
// password: never log it. With the owner's own password it holds no
// password, only OwnSalt and OwnHash, which tie the carried devices to
// that password: when the owner changes it, they are asked again.
type shareCarry struct {
	Password string          `json:"password,omitempty"`
	OwnSalt  string          `json:"own_salt,omitempty"`
	OwnHash  string          `json:"own_hash,omitempty"`
	Stopped  time.Time       `json:"stopped"`
	Devices  []carriedDevice `json:"devices,omitempty"`
}

// ownDigest is the salted hash of the owner's own password that a carry
// keeps instead of the password.
func ownDigest(salt, own string) string {
	h := sha256.New()
	h.Write([]byte("remohop share carry\x00"))
	h.Write([]byte(salt))
	h.Write([]byte{0})
	h.Write([]byte(auth.NormalizePassword(own)))
	return hex.EncodeToString(h.Sum(nil))
}

// tieToOwn ties c to the owner's own password own.
func (c *shareCarry) tieToOwn(own string) error {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	c.OwnSalt = hex.EncodeToString(salt)
	c.OwnHash = ownDigest(c.OwnSalt, own)
	return nil
}

// ownMatches reports whether c was saved with the owner's own password own.
func (c shareCarry) ownMatches(own string) bool {
	if c.OwnHash == "" || c.OwnSalt == "" || auth.NormalizePassword(own) == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(ownDigest(c.OwnSalt, own)), []byte(c.OwnHash)) == 1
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
// password or a tie to the owner's own one, always for a negative window,
// else if it stopped within window. A stop time after now (the clock was
// set back) is not within any window: it would keep the password until the
// clock caught up.
func (c shareCarry) fresh(now time.Time, window time.Duration) bool {
	if c.Password == "" && c.OwnHash == "" {
		return false
	}
	if window < 0 {
		return true
	}
	age := now.Sub(c.Stopped)
	return age >= 0 && age <= window
}

// carryByDefault is whether the carry is kept while the owner has not
// chosen. The carry is for a sharing that ends by itself, with the owner
// starting the next one: an iPhone's ends each time the phone locks. On
// Android host mode ends only when the owner turns it off, and that ends
// what they allowed: the app says that the temporary password is new each
// time and has no switch for a carry. So there is none there; before, the
// last password and the allowed devices came back with the next start.
var carryByDefault atomic.Bool

func init() { carryByDefault.Store(runtime.GOOS != "android") }

// keepAcrossShares reports whether the carry is kept: what the owner chose
// (the flag file says "1" or "0"), else carryByDefault.
func keepAcrossShares() bool {
	d, err := configDir()
	if err != nil {
		return false
	}
	b, err := os.ReadFile(filepath.Join(d, hostKeepSharesFile))
	if err != nil {
		return carryByDefault.Load()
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
// devices the owner allowed carry over to the next sharing (default: on,
// and off on Android). Off deletes what was carried.
func SetKeepAcrossShares(on bool) error { return setKeepAcrossShares(on) }

// KeepAcrossShares reports whether the carry is kept (default: on, and
// off on Android).
func KeepAcrossShares() bool { return keepAcrossShares() }
