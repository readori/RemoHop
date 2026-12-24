package desktop

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/readori/RemoHop/internal/config"
	"github.com/readori/RemoHop/internal/signal"
)

// settingsFile holds the app's own settings in the config directory. The
// rendezvous server is not among them: it is the `signal` setting that the
// command line uses too, so the app and `remohop` agree on it.
const settingsFile = "desktop.json"

// OfficialServer is the public rendezvous server the first-run wizard
// offers. Nothing uses it unless the user picks it.
const OfficialServer = signal.OfficialAddr

// Limits on what the settings file keeps.
const (
	maxTrusted = 100
	maxSeen    = 300
)

// Settings are the app's choices, kept across runs.
type Settings struct {
	// Setup is true once the first-run wizard is done (or skipped).
	Setup bool `json:"setup"`
	// Lang is "zh", "en" or "" (follow the system).
	Lang string `json:"lang,omitempty"`
	// Theme is "light", "dark" or "" (follow the system).
	Theme string `json:"theme,omitempty"`
	// Incoming: others may connect to this computer while the app runs
	// (every connection still asks). Off until the user turns it on.
	Incoming bool `json:"incoming"`
	// Trusted are the devices the user chose to remember: their next
	// logins are let in with the access chosen then, without a question,
	// while incoming connections are on.
	Trusted []TrustedDevice `json:"trusted,omitempty"`
	// ServiceID is the Windows unattended-access service's ID, as the
	// elevated steps last found it (its state is administrators' only).
	ServiceID string `json:"service_id,omitempty"`
	// ServiceFFmpeg is the ffmpeg that service uses for screen sharing,
	// as the elevated steps last found it; empty when none was found or
	// nobody looked yet.
	ServiceFFmpeg string `json:"service_ffmpeg,omitempty"`
	// Seen are the devices that asked before, so a request can say
	// whether this one is new. Oldest first; bounded.
	Seen []SeenDevice `json:"seen,omitempty"`
	// UpdateCheck: the app looks once a day for a newer release. Unset
	// means on.
	UpdateCheck *bool `json:"update_check,omitempty"`
	// SkipVersion is a release the user chose not to be told about again.
	SkipVersion string `json:"skip_version,omitempty"`
	// AutoInstall: a newer release that a check finds is downloaded and
	// verified at once and put in place when nobody uses the app (or at
	// quit). Off unless the user turns it on.
	AutoInstall bool `json:"auto_install,omitempty"`
	// UpdatedTo is the release the app last put in place of itself, until
	// that version has started and told the user ("Updated to ...").
	UpdatedTo string `json:"updated_to,omitempty"`
	// UpdatedAt is when it did: a background service started before then
	// (macOS, Linux) still runs the old program.
	UpdatedAt time.Time `json:"updated_at,omitzero"`
	// OwnPassword is the password the user chose for incoming connections
	// instead of a new temporary one at every start (as typed; every
	// connection still asks). Not the command line's host-password, which
	// the app's host ignores, and not unattended access's.
	OwnPassword string `json:"own_password,omitempty"`
	// BannerCorner is the screen corner the "being controlled" banner
	// was dragged to ("bl", "tr", "tl"; empty: the bottom right), and
	// BannerMini that it was folded into a tab on the screen's edge. Both are kept so
	// that it does not come back over the host's tray area at each session.
	BannerCorner string `json:"banner_corner,omitempty"`
	BannerMini   bool   `json:"banner_mini,omitempty"`
}

// TrustedDevice is a remembered device.
type TrustedDevice struct {
	Identity string    `json:"identity"`
	Name     string    `json:"name,omitempty"`
	Control  bool      `json:"control"`
	Files    bool      `json:"files"`
	Added    time.Time `json:"added"`
}

// SeenDevice is a device that asked to connect before.
type SeenDevice struct {
	Identity string    `json:"identity"`
	First    time.Time `json:"first"`
	Last     time.Time `json:"last"`
}

func loadSettings(dir string) (Settings, error) {
	var s Settings
	b, err := config.ReadFile(filepath.Join(dir, settingsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return Settings{}, err
	}
	s.Lang = normLang(s.Lang)
	s.Theme = normTheme(s.Theme)
	return s, nil
}

func saveSettings(dir string, s Settings) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(filepath.Join(dir, settingsFile), append(b, '\n'), 0o600)
}

func normLang(l string) string {
	l = strings.ToLower(strings.TrimSpace(l))
	switch {
	case strings.HasPrefix(l, "zh"):
		return "zh"
	case strings.HasPrefix(l, "en"):
		return "en"
	}
	return ""
}

func normTheme(t string) string {
	switch t {
	case "light", "dark":
		return t
	}
	return ""
}

func (s *Settings) trusted(identity string) (TrustedDevice, bool) {
	for _, t := range s.Trusted {
		if t.Identity == identity {
			return t, true
		}
	}
	return TrustedDevice{}, false
}

func (s *Settings) trust(t TrustedDevice) {
	s.forget(t.Identity)
	s.Trusted = append(s.Trusted, t)
	if len(s.Trusted) > maxTrusted {
		s.Trusted = s.Trusted[len(s.Trusted)-maxTrusted:]
	}
}

func (s *Settings) forget(identity string) bool {
	for i, t := range s.Trusted {
		if t.Identity == identity {
			s.Trusted = append(s.Trusted[:i:i], s.Trusted[i+1:]...)
			return true
		}
	}
	return false
}

// see records that identity asked now and reports whether it had before.
func (s *Settings) see(identity string, now time.Time) (before bool) {
	for i, d := range s.Seen {
		if d.Identity == identity {
			s.Seen[i].Last = now
			return true
		}
	}
	s.Seen = append(s.Seen, SeenDevice{Identity: identity, First: now, Last: now})
	if len(s.Seen) > maxSeen {
		// Keep the most recently seen.
		sort.SliceStable(s.Seen, func(i, j int) bool { return s.Seen[i].Last.Before(s.Seen[j].Last) })
		s.Seen = s.Seen[len(s.Seen)-maxSeen:]
	}
	return false
}
