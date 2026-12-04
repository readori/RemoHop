package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/readori/RemoHop/internal/config"
)

// The two-step check of password logins (docs/design/host-totp.md): RFC
// 6238 time-based codes with the parameters every authenticator app uses
// by default.
const (
	// TOTPFile holds the host's secret in its config directory. Its
	// presence is what switches the check on.
	TOTPFile = "totp.json"
	// totpUsedFile remembers the step of the last code accepted, so that a
	// restarted host does not accept it again.
	totpUsedFile = "totp-used"
	// TOTPDigits, TOTPPeriod: 6 digits, 30-second steps, HMAC-SHA-1.
	TOTPDigits = 6
	TOTPPeriod = 30 * time.Second
	// TOTPIssuer is the issuer the setup URI names.
	TOTPIssuer = "RemoHop"
	// totpSkew is how many steps either side of the current one are
	// accepted.
	totpSkew = 1
	// totpSecretLen is 160 bits, the length RFC 4226 recommends.
	totpSecretLen = 20
)

// NewTOTPSecret returns a fresh random secret.
func NewTOTPSecret() ([]byte, error) {
	s := make([]byte, totpSecretLen)
	if _, err := rand.Read(s); err != nil {
		return nil, err
	}
	return s, nil
}

var totpB32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// EncodeTOTPSecret is the secret in the form authenticator apps take
// (base32, no padding).
func EncodeTOTPSecret(secret []byte) string { return totpB32.EncodeToString(secret) }

// DecodeTOTPSecret reverses EncodeTOTPSecret, ignoring case, spaces and
// padding.
func DecodeTOTPSecret(s string) ([]byte, error) {
	s = strings.ToUpper(strings.Map(func(r rune) rune {
		if r == '=' || r == '-' || unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s))
	b, err := totpB32.DecodeString(s)
	if err != nil || len(b) < 10 {
		return nil, errors.New("invalid TOTP secret")
	}
	return b, nil
}

// TOTPURI is the otpauth:// URI an authenticator app scans to add the
// secret. label names the host (its device name or ID).
func TOTPURI(secret []byte, label string) string {
	label = CleanText(label, MaxTokenName)
	if label == "" {
		label = "host"
	}
	// The path is "issuer:label". Each part is escaped on its own, and a
	// colon in the label as well (PathEscape leaves colons alone), so that
	// apps that split at the first colon find the issuer and the whole
	// label.
	path := url.PathEscape(TOTPIssuer) + ":" + strings.ReplaceAll(url.PathEscape(label), ":", "%3A")
	q := url.Values{}
	q.Set("secret", EncodeTOTPSecret(secret))
	q.Set("issuer", TOTPIssuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", strconv.Itoa(TOTPDigits))
	q.Set("period", strconv.Itoa(int(TOTPPeriod/time.Second)))
	return "otpauth://totp/" + path + "?" + q.Encode()
}

// totpStep is the RFC 6238 time step t falls in.
func totpStep(t time.Time) uint64 {
	u := t.Unix()
	if u < 0 {
		return 0
	}
	return uint64(u) / uint64(TOTPPeriod/time.Second)
}

// hotp is RFC 4226's HOTP value of counter, as a string of digits
// decimal digits.
func hotp(secret []byte, counter uint64, digits int) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	m := hmac.New(sha1.New, secret)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	mod := uint32(1)
	for range digits {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", digits, v%mod)
}

// TOTPCode is the code for time t.
func TOTPCode(secret []byte, t time.Time) string {
	return hotp(secret, totpStep(t), TOTPDigits)
}

// NormalizeTOTPCode drops the spaces and dashes people type in a code
// ("123 456"). It returns "" for anything that is not then TOTPDigits
// decimal digits.
func NormalizeTOTPCode(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '-' || unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
	if len(s) != TOTPDigits {
		return ""
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return ""
		}
	}
	return s
}

// TOTPMatch checks code against the steps around now. It returns the step
// the code belongs to; the latest one if several match. Every candidate is
// compared, in constant time, whatever matches.
func TOTPMatch(secret []byte, code string, now time.Time) (step uint64, ok bool) {
	code = NormalizeTOTPCode(code)
	if code == "" || len(secret) == 0 {
		return 0, false
	}
	cur := totpStep(now)
	for d := -totpSkew; d <= totpSkew; d++ {
		if d < 0 && cur < uint64(-d) {
			continue
		}
		s := uint64(int64(cur) + int64(d))
		if subtle.ConstantTimeCompare([]byte(hotp(secret, s, TOTPDigits)), []byte(code)) == 1 {
			step, ok = s, true
		}
	}
	return step, ok
}

// totpRecord is the content of TOTPFile.
type totpRecord struct {
	Secret  string    `json:"secret"`
	Created time.Time `json:"created"`
}

// TOTPStore is a host's two-step check: the secret in its config directory
// and the replay memory. The file is read at every check, so switching the
// check on or off (from another process) applies at once.
type TOTPStore struct {
	dir string
	// Now is the clock; tests replace it.
	Now func() time.Time

	mu   sync.Mutex
	last uint64 // step of the last code accepted
	read bool   // last has been loaded from totpUsedFile
}

// OpenTOTPStore returns the store of the config directory dir. Nothing is
// read until it is used.
func OpenTOTPStore(dir string) *TOTPStore { return &TOTPStore{dir: dir} }

func (s *TOTPStore) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *TOTPStore) path() string { return filepath.Join(s.dir, TOTPFile) }

// load reads the secret. ok is false when the check is off (no file). An
// unreadable or corrupt file is an error, which callers treat as "on, and
// no code is right": it must not open password logins up.
func (s *TOTPStore) load() (secret []byte, created time.Time, ok bool, err error) {
	b, err := config.ReadFile(s.path())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, time.Time{}, false, nil
	}
	if err != nil {
		return nil, time.Time{}, true, err
	}
	var r totpRecord
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, time.Time{}, true, fmt.Errorf("%s is corrupt", TOTPFile)
	}
	secret, err = DecodeTOTPSecret(r.Secret)
	if err != nil {
		return nil, time.Time{}, true, fmt.Errorf("%s is corrupt", TOTPFile)
	}
	return secret, r.Created, true, nil
}

// Required reports whether password logins need a code. It is true when
// the file exists, even if it cannot be read.
func (s *TOTPStore) Required() bool {
	if s == nil {
		return false
	}
	_, _, ok, _ := s.load()
	return ok
}

// Status reports whether the check is on and since when. err is set when
// the file exists but cannot be used (then on is true: logins with a
// password are refused until the owner switches it off).
func (s *TOTPStore) Status() (on bool, since time.Time, err error) {
	_, since, on, err = s.load()
	return on, since, err
}

// Check reports whether code is right now and has not been used: its step
// must be later than that of the last code accepted. An accepted code is
// spent.
func (s *TOTPStore) Check(code string) bool {
	if s == nil {
		return false
	}
	secret, _, ok, err := s.load()
	if !ok || err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.read {
		s.read = true
		if b, err := config.ReadFile(filepath.Join(s.dir, totpUsedFile)); err == nil {
			if v, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64); err == nil {
				s.last = v
			}
		}
	}
	step, ok := TOTPMatch(secret, code, s.now())
	if !ok || step <= s.last {
		return false
	}
	s.last = step
	// Best effort: the memory is what protects this run.
	_ = config.WriteFileAtomic(filepath.Join(s.dir, totpUsedFile), []byte(strconv.FormatUint(step, 10)+"\n"), 0o600)
	return true
}

// Enable saves secret and so switches the check on. The caller has had the
// owner confirm a code first (see VerifyTOTPSetup).
func (s *TOTPStore) Enable(secret []byte) error {
	if len(secret) < 10 {
		return errors.New("TOTP secret too short")
	}
	b, err := json.MarshalIndent(totpRecord{Secret: EncodeTOTPSecret(secret), Created: s.now().UTC()}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	// Mode 0600 means nothing on Windows: there the directory's access
	// list keeps the secret private, so refuse to write it where that
	// cannot be made so.
	if err := config.MakePrivate(s.dir); err != nil {
		return fmt.Errorf("cannot make %s private to this user: %w", s.dir, err)
	}
	return config.WriteFileAtomic(s.path(), append(b, '\n'), 0o600)
}

// Disable switches the check off and deletes the secret.
func (s *TOTPStore) Disable() error {
	err := config.Remove(s.path())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// VerifyTOTPSetup checks the code the owner typed while setting a secret
// up. It is not recorded as used: it was typed at the host itself.
func VerifyTOTPSetup(secret []byte, code string, now time.Time) bool {
	_, ok := TOTPMatch(secret, code, now)
	return ok
}
